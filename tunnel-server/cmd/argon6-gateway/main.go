// Argon6-gateway обслуживает только сертификатные v6-сессии поверх TCP.
package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"cep/argon4/cert"
	"cep/argon4/v6"
	"github.com/example/contactsync/tunnel-server/internal/tunnel"
)

type addressConfig struct {
	Address, Gateway string
	MTU              int
	Renewal          bool
}
type peer struct {
	queue  chan []byte
	id     [16]byte
	ip     [4]byte
	active bool
}
type gateway struct {
	mu       sync.Mutex
	peers    map[[4]byte]*peer
	ids      map[[16]byte]bool
	tun      *tunnel.TunDevice
	prefix   [3]byte
	crlSince int64
}
type shaping struct {
	Budget  v6.CoverBudget
	Catalog []v6.MeasuredShape
}

func (g *gateway) reserve(id [16]byte) (*peer, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ids[id] {
		return nil, errors.New("устройство уже подключено")
	}
	for i := 2; i < 255; i++ {
		ip := [4]byte{g.prefix[0], g.prefix[1], g.prefix[2], byte(i)}
		if g.peers[ip] == nil {
			p := &peer{queue: make(chan []byte, 256), id: id, ip: ip}
			g.peers[ip] = p
			return p, nil
		}
	}
	return nil, errors.New("пул адресов исчерпан")
}

// Идентификатор блокируется только после Finished: повтор записанного Hello
// не должен вытеснять ещё не подключившееся настоящее устройство.
func (g *gateway) activate(p *peer) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ids[p.id] {
		return errors.New("устройство уже подключено")
	}
	p.active = true
	g.ids[p.id] = true
	return nil
}

func (g *gateway) release(p *peer) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.peers, p.ip)
	if p.active {
		delete(g.ids, p.id)
	}
}

func ipv4(packet []byte) bool {
	return len(packet) >= 20 && packet[0]>>4 == 4 && int(packet[0]&15)*4 >= 20 && int(packet[0]&15)*4 <= len(packet) && int(packet[2])<<8|int(packet[3]) == len(packet)
}

func (g *gateway) route() error {
	buf := make([]byte, 65535)
	for {
		n, e := g.tun.Read(buf)
		if e != nil {
			return e
		}
		if !ipv4(buf[:n]) {
			continue
		}
		var dst [4]byte
		copy(dst[:], buf[16:20])
		g.mu.Lock()
		p := g.peers[dst]
		if p != nil && p.active {
			select {
			case p.queue <- append([]byte(nil), buf[:n]...):
			default:
			}
		}
		g.mu.Unlock()
	}
}

func load(dir, password string) (v6.Bundle, v6.HandshakePolicy, v6.NodeIdentity, error) {
	var b v6.Bundle
	var d v6.DiskIdentity
	if e := v6.ReadPrivateJSON(filepath.Join(dir, "bundle.json"), &b); e != nil {
		return b, v6.HandshakePolicy{}, v6.NodeIdentity{}, e
	}
	if e := v6.ReadPrivateJSON(filepath.Join(dir, "node.json"), &d); e != nil {
		return b, v6.HandshakePolicy{}, v6.NodeIdentity{}, e
	}
	n, e := d.NodeIdentity()
	return b, b.Policy(password), n, e
}

func (g *gateway) latestTrust(dir string, pinned cert.Trust) (cert.Trust, error) {
	var b v6.Bundle
	if e := v6.ReadPrivateJSON(filepath.Join(dir, "bundle.json"), &b); e != nil {
		return cert.Trust{}, e
	}
	if b.Trust.Root.ID != pinned.Root.ID || !bytes.Equal(b.Trust.Root.Public, pinned.Root.Public) {
		return cert.Trust{}, cert.ErrCertificate
	}
	if e := b.Trust.Validate(time.Now()); e != nil {
		return cert.Trust{}, e
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if b.Trust.CRL.NotBefore < g.crlSince {
		return cert.Trust{}, cert.ErrCertificate
	}
	g.crlSince = b.Trust.CRL.NotBefore
	return b.Trust, nil
}

func (g *gateway) serve(ctx context.Context, c net.Conn, dir string, policy v6.HandshakePolicy, node v6.NodeIdentity, shape *shaping, issuerSocket string) {
	defer c.Close()
	trust, e := g.latestTrust(dir, policy.Trust)
	if e != nil {
		log.Printf("v6 trust rejected: %v", e)
		return
	}
	policy.Trust = trust
	var p *peer
	auth, e := v6.ServerHandshake(c, policy, node, func(leaf cert.Certificate) ([]byte, error) {
		var err error
		p, err = g.reserve(leaf.ID)
		if err != nil {
			return nil, err
		}
		return json.Marshal(addressConfig{Address: net.IP(p.ip[:]).String(), Gateway: fmt.Sprintf("%d.%d.%d.1", g.prefix[0], g.prefix[1], g.prefix[2]), MTU: 1200, Renewal: issuerSocket != ""})
	})
	if p != nil {
		defer g.release(p)
	}
	if e != nil {
		log.Printf("v6 handshake rejected: %v", e)
		return
	}
	if e = g.activate(p); e != nil {
		auth.Endpoint.Close()
		log.Printf("v6 activation rejected: %v", e)
		return
	}
	var adaptive *v6.AdaptiveSender
	if shape != nil {
		adaptive, e = v6.NewAdaptiveSender(auth.Endpoint, shape.Budget, shape.Catalog)
		if e != nil {
			auth.Endpoint.Close()
			log.Printf("v6 shaping rejected: %v", e)
			return
		}
	}
	log.Printf("v6 session established device=%s address=%s", hex.EncodeToString(p.id[:]), net.IP(p.ip[:]))
	validate := func() error {
		latest, e := g.latestTrust(dir, policy.Trust)
		if e != nil {
			return e
		}
		if e := latest.VerifyLeaf(auth.Peer, cert.Client, time.Now()); e != nil {
			return e
		}
		return latest.VerifyLeaf(node.Certificate, cert.Node, time.Now())
	}
	receive := func(packet []byte) error {
		if !ipv4(packet) || len(packet) > 1200 {
			return errors.New("неверный IPv4-пакет")
		}
		var src [4]byte
		copy(src[:], packet[12:16])
		if src != p.ip {
			return errors.New("подмена адреса источника")
		}
		_, e := g.tun.Write(packet)
		return e
	}
	var control *v6.Control
	if issuerSocket != "" {
		control = v6.ServerRenewal(ctx, auth, func() (cert.Trust, error) { return g.latestTrust(dir, policy.Trust) }, node.Certificate, v6.UnixIssuerClient(issuerSocket))
	}
	e = v6.RunStream(ctx, c, auth, p.queue, receive, validate, adaptive, control)
	log.Printf("v6 session closed: %v", e)
}

func main() {
	dir := flag.String("state", "/var/lib/argon6", "Каталог сертификатов и ключей")
	listen := flag.String("listen", ":51820", "TCP-адрес v6")
	tunName := flag.String("tun", "argon6", "Интерфейс TUN")
	subnet := flag.String("subnet", "10.46.0.1/24", "IPv4 /24, адрес шлюза .1")
	out := flag.String("out-interface", "eth0", "Выходной интерфейс NAT")
	bootstrap := flag.Bool("bootstrap", false, "Создать новую PKI и завершиться")
	shapeFile := flag.String("shaping", "", "JSON измеренных профилей; пусто — без адаптивного шейпера")
	issuerSocket := flag.String("issuer-socket", "", "Unix-сокет сервиса продления; пусто — отключено")
	flag.Parse()
	password := os.Getenv("ARGON_MASTER_PASSWORD")
	if password == "" {
		log.Fatal("ARGON_MASTER_PASSWORD не задан")
	}
	if *bootstrap {
		if e := v6.Bootstrap(*dir, password); e != nil {
			log.Fatal(e)
		}
		log.Print("PKI создана; секреты не выводятся")
		return
	}
	_, policy, node, e := load(*dir, password)
	if e != nil {
		log.Fatal(e)
	}
	if e = policy.Trust.VerifyLeaf(node.Certificate, cert.Node, time.Now()); e != nil {
		log.Fatal(e)
	}
	ip, network, e := net.ParseCIDR(*subnet)
	if e != nil || ip.To4() == nil {
		log.Fatal("требуется IPv4 /24")
	}
	ones, bits := network.Mask.Size()
	if ones != 24 || bits != 32 || ip.To4()[3] != 1 {
		log.Fatal("требуется адрес .1/24")
	}
	var shape *shaping
	if *shapeFile != "" {
		shape = &shaping{}
		if e = v6.ReadPrivateJSON(*shapeFile, shape); e != nil {
			log.Fatal(e)
		}
	}
	dev, e := tunnel.OpenTun(*tunName)
	if e != nil {
		log.Fatal(e)
	}
	defer dev.Close()
	if e = tunnel.ConfigureInterface(dev.Name(), *subnet, ip.String(), 1200, *out, true, ""); e != nil {
		log.Fatal(e)
	}
	g := &gateway{peers: map[[4]byte]*peer{}, ids: map[[16]byte]bool{}, tun: dev}
	copy(g.prefix[:], ip.To4()[:3])
	ln, e := net.Listen("tcp4", *listen)
	if e != nil {
		log.Fatal(e)
	}
	defer ln.Close()
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	go func() { <-ctx.Done(); ln.Close(); dev.Close() }()
	go func() {
		if e := g.route(); e != nil {
			log.Printf("TUN stopped: %v", e)
			cancel()
		}
	}()
	slots := make(chan struct{}, 64)
	var wg sync.WaitGroup
	log.Printf("Argon6 gateway ready tcp=%s tun=%s certificates=required shaping=%t", ln.Addr(), dev.Name(), shape != nil)
	for {
		c, e := ln.Accept()
		if e != nil {
			break
		}
		select {
		case slots <- struct{}{}:
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-slots }()
				g.serve(ctx, c, *dir, policy, node, shape, *issuerSocket)
			}()
		default:
			c.Close()
		}
	}
	cancel()
	wg.Wait()
}
