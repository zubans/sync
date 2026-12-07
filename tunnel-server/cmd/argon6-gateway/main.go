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
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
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

type clientRouteEntry struct {
	ID     string   `json:"id"`
	IP     string   `json:"ip,omitempty"`
	Routes []string `json:"routes"`
}

type clientRoutesFile struct {
	Clients []clientRouteEntry `json:"clients"`
}

type clientPolicy struct {
	id      [16]byte
	hasIP   bool
	ip      [4]byte
	iroutes []net.IPNet
}

type peer struct {
	queue   chan []byte
	id      [16]byte
	ip      [4]byte
	iroutes []net.IPNet
	active  bool
}

type gateway struct {
	mu          sync.Mutex
	peers       map[[4]byte]*peer
	pendingIPs  map[[4]byte]int
	activePeers []*peer
	ids         map[[16]byte]bool
	policies    map[[16]byte]clientPolicy
	reservedIPs map[[4]byte][16]byte
	tun         *tunnel.TunDevice
	prefix      [3]byte
	crlSince    int64
}

type shaping struct {
	Budget  v6.CoverBudget
	Catalog []v6.MeasuredShape
}

func netsOverlap(a, b net.IPNet) bool {
	return a.Contains(b.IP) || b.Contains(a.IP)
}

func parseClientRoutes(cfg clientRoutesFile, prefix [3]byte) (map[[16]byte]clientPolicy, map[[4]byte][16]byte, []net.IPNet, error) {
	policies := make(map[[16]byte]clientPolicy, len(cfg.Clients))
	reservedIPs := make(map[[4]byte][16]byte, len(cfg.Clients))
	var allRoutes []net.IPNet
	type ownedNet struct {
		owner [16]byte
		net   net.IPNet
	}
	var seenNets []ownedNet
	tunNet := net.IPNet{
		IP:   net.IPv4(prefix[0], prefix[1], prefix[2], 0).To4(),
		Mask: net.CIDRMask(24, 32),
	}

	for _, entry := range cfg.Clients {
		rawID := strings.TrimSpace(entry.ID)
		idBytes, err := hex.DecodeString(rawID)
		if err != nil || len(idBytes) != 16 {
			return nil, nil, nil, fmt.Errorf("некорректный ID сертификата клиента %q: ожидается 32 hex-символа", entry.ID)
		}
		var id [16]byte
		copy(id[:], idBytes)
		if _, exists := policies[id]; exists {
			return nil, nil, nil, fmt.Errorf("дублирующийся ID сертификата клиента %s", hex.EncodeToString(id[:]))
		}
		pol := clientPolicy{id: id}
		if rawIP := strings.TrimSpace(entry.IP); rawIP != "" {
			parsedIP := net.ParseIP(rawIP).To4()
			if parsedIP == nil {
				return nil, nil, nil, fmt.Errorf("некорректный IPv4-адрес клиента %q", entry.IP)
			}
			if parsedIP[0] != prefix[0] || parsedIP[1] != prefix[1] || parsedIP[2] != prefix[2] || parsedIP[3] < 2 || parsedIP[3] > 254 {
				return nil, nil, nil, fmt.Errorf("адрес клиента %s вне пула подсети %d.%d.%d.2..254", rawIP, prefix[0], prefix[1], prefix[2])
			}
			copy(pol.ip[:], parsedIP)
			if other, taken := reservedIPs[pol.ip]; taken {
				return nil, nil, nil, fmt.Errorf("адрес %s уже закреплён за клиентом %s", rawIP, hex.EncodeToString(other[:]))
			}
			pol.hasIP = true
			reservedIPs[pol.ip] = id
		}
		for _, rawCIDR := range entry.Routes {
			trimmed := strings.TrimSpace(rawCIDR)
			ip, ipNet, err := net.ParseCIDR(trimmed)
			if err != nil || ip == nil || ip.To4() == nil || ipNet == nil || len(ipNet.Mask) != 4 {
				return nil, nil, nil, fmt.Errorf("некорректная IPv4-подсеть iroute %q", rawCIDR)
			}
			ip4 := ip.To4()
			netIP4 := ipNet.IP.To4()
			ones, bits := ipNet.Mask.Size()
			if bits != 32 || ones < 8 || ones > 32 {
				return nil, nil, nil, fmt.Errorf("подсеть iroute %s должна иметь маску /8../32", trimmed)
			}
			if !ip4.Equal(netIP4) {
				return nil, nil, nil, fmt.Errorf("подсеть iroute %s должна указывать базовый адрес сети (%s/%d)", trimmed, netIP4.String(), ones)
			}
			if netIP4[0] == 0 || netIP4[0] == 127 || netIP4[0] >= 224 {
				return nil, nil, nil, fmt.Errorf("запрещённый диапазон подсети iroute %s", trimmed)
			}
			normalized := net.IPNet{IP: netIP4, Mask: ipNet.Mask}
			if netsOverlap(normalized, tunNet) {
				return nil, nil, nil, fmt.Errorf("подсеть iroute %s пересекается с подсетью туннеля %s", trimmed, tunNet.String())
			}
			for _, prev := range seenNets {
				if prev.owner != id && netsOverlap(normalized, prev.net) {
					return nil, nil, nil, fmt.Errorf("подсеть iroute %s пересекается с подсетью %s другого клиента", trimmed, prev.net.String())
				}
			}
			pol.iroutes = append(pol.iroutes, normalized)
			seenNets = append(seenNets, ownedNet{owner: id, net: normalized})
			allRoutes = append(allRoutes, normalized)
		}
		policies[id] = pol
	}
	return policies, reservedIPs, allRoutes, nil
}

func (p *peer) allowsSource(src [4]byte) bool {
	if src == p.ip {
		return true
	}
	if len(p.iroutes) == 0 {
		return false
	}
	srcIP := net.IP(src[:])
	for _, r := range p.iroutes {
		if r.Contains(srcIP) {
			return true
		}
	}
	return false
}

func (g *gateway) ensureMapsLocked() {
	if g.peers == nil {
		g.peers = map[[4]byte]*peer{}
	}
	if g.pendingIPs == nil {
		g.pendingIPs = map[[4]byte]int{}
	}
	if g.ids == nil {
		g.ids = map[[16]byte]bool{}
	}
}

func (g *gateway) reserve(id [16]byte) (*peer, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.ensureMapsLocked()
	if g.ids[id] {
		return nil, errors.New("устройство уже подключено")
	}
	if pol, ok := g.policies[id]; ok {
		var iroutes []net.IPNet
		if len(pol.iroutes) > 0 {
			iroutes = append([]net.IPNet(nil), pol.iroutes...)
		}
		if pol.hasIP {
			if active := g.peers[pol.ip]; active != nil && active.id != id {
				return nil, errors.New("закреплённый адрес занят")
			}
			g.pendingIPs[pol.ip]++
			return &peer{queue: make(chan []byte, 256), id: id, ip: pol.ip, iroutes: iroutes}, nil
		}
		p, err := g.reserveDynamicLocked(id, iroutes)
		return p, err
	}
	return g.reserveDynamicLocked(id, nil)
}

func (g *gateway) reserveDynamicLocked(id [16]byte, iroutes []net.IPNet) (*peer, error) {
	for i := 2; i < 255; i++ {
		ip := [4]byte{g.prefix[0], g.prefix[1], g.prefix[2], byte(i)}
		if owner, pinned := g.reservedIPs[ip]; pinned && owner != id {
			continue
		}
		if g.peers[ip] == nil && g.pendingIPs[ip] == 0 {
			g.pendingIPs[ip]++
			return &peer{queue: make(chan []byte, 256), id: id, ip: ip, iroutes: iroutes}, nil
		}
	}
	return nil, errors.New("пул адресов исчерпан")
}

// Идентификатор блокируется только после Finished: повтор записанного Hello
// не должен вытеснять ещё не подключившееся настоящее устройство.
func (g *gateway) activate(p *peer) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.ensureMapsLocked()
	if g.ids[p.id] {
		return errors.New("устройство уже подключено")
	}
	if existing := g.peers[p.ip]; existing != nil && existing.active {
		return errors.New("адрес уже используется активной сессией")
	}
	p.active = true
	g.ids[p.id] = true
	g.peers[p.ip] = p
	g.activePeers = append(g.activePeers, p)
	return nil
}

func (g *gateway) release(p *peer) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.ensureMapsLocked()
	if g.pendingIPs[p.ip] > 1 {
		g.pendingIPs[p.ip]--
	} else {
		delete(g.pendingIPs, p.ip)
	}
	if !p.active {
		return
	}
	delete(g.ids, p.id)
	if g.peers[p.ip] == p {
		delete(g.peers, p.ip)
	}
	for i, candidate := range g.activePeers {
		if candidate == p {
			g.activePeers = append(g.activePeers[:i], g.activePeers[i+1:]...)
			break
		}
	}
}

func (g *gateway) lookupPeerLocked(dst [4]byte) *peer {
	if p := g.peers[dst]; p != nil && p.active {
		return p
	}
	if len(g.activePeers) == 0 {
		return nil
	}
	dstIP := net.IP(dst[:])
	var best *peer
	bestOnes := -1
	for _, p := range g.activePeers {
		if !p.active || len(p.iroutes) == 0 {
			continue
		}
		for _, r := range p.iroutes {
			if r.Contains(dstIP) {
				if ones, _ := r.Mask.Size(); ones > bestOnes {
					bestOnes = ones
					best = p
				}
			}
		}
	}
	return best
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
		p := g.lookupPeerLocked(dst)
		if p != nil {
			select {
			case p.queue <- append([]byte(nil), buf[:n]...):
			default:
			}
		}
		g.mu.Unlock()
	}
}

func ensureIptablesRule(table string, checkArgs, insertArgs []string) error {
	base := []string{"-w", "5"}
	if table != "" {
		base = append(base, "-t", table)
	}
	if err := exec.Command("iptables", append(base, checkArgs...)...).Run(); err == nil {
		return nil
	}
	out, err := exec.Command("iptables", append(base, insertArgs...)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("iptables %v: %w (%s)", insertArgs, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// configureClientRoutes добавляет маршруты iroute в интерфейс TUN, зажимает TCP MSS под MTU 1200
// и включает MASQUERADE в сторону клиента, чтобы обратные пакеты шли на адрес шлюза туннеля.
func configureClientRoutes(tunName string, routes []net.IPNet) error {
	if len(routes) == 0 {
		return nil
	}
	if err := ensureIptablesRule("filter",
		[]string{"-C", "FORWARD", "-p", "tcp", "--tcp-flags", "SYN,RST", "SYN", "-j", "TCPMSS", "--clamp-mss-to-pmtu"},
		[]string{"-I", "FORWARD", "1", "-p", "tcp", "--tcp-flags", "SYN,RST", "SYN", "-j", "TCPMSS", "--clamp-mss-to-pmtu"},
	); err != nil {
		return err
	}
	for _, r := range routes {
		cidr := r.String()
		if out, err := exec.Command("ip", "route", "replace", cidr, "dev", tunName).CombinedOutput(); err != nil {
			return fmt.Errorf("ip route replace %s dev %s: %w (%s)", cidr, tunName, err, strings.TrimSpace(string(out)))
		}
		if err := ensureIptablesRule("filter",
			[]string{"-C", "FORWARD", "-o", tunName, "-d", cidr, "-j", "ACCEPT"},
			[]string{"-I", "FORWARD", "1", "-o", tunName, "-d", cidr, "-j", "ACCEPT"},
		); err != nil {
			return err
		}
		if err := ensureIptablesRule("filter",
			[]string{"-C", "FORWARD", "-i", tunName, "-s", cidr, "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"},
			[]string{"-I", "FORWARD", "1", "-i", tunName, "-s", cidr, "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"},
		); err != nil {
			return err
		}
		if err := ensureIptablesRule("nat",
			[]string{"-C", "POSTROUTING", "-o", tunName, "-d", cidr, "-j", "MASQUERADE"},
			[]string{"-A", "POSTROUTING", "-o", tunName, "-d", cidr, "-j", "MASQUERADE"},
		); err != nil {
			return err
		}
	}
	return nil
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
	log.Printf("v6 session established device=%s address=%s iroutes=%d", hex.EncodeToString(p.id[:]), net.IP(p.ip[:]), len(p.iroutes))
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
		if !p.allowsSource(src) {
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
	clientRoutesPath := flag.String("client-routes", "", "JSON закреплённых IP и подсетей iroute по ID сертификата; по умолчанию client-routes.json в -state, если есть")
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
	var prefix [3]byte
	copy(prefix[:], ip.To4()[:3])

	routesFile := *clientRoutesPath
	if routesFile == "" {
		candidate := filepath.Join(*dir, "client-routes.json")
		if _, statErr := os.Stat(candidate); statErr == nil {
			routesFile = candidate
		} else if !os.IsNotExist(statErr) {
			log.Fatal(statErr)
		}
	}
	var (
		policies    map[[16]byte]clientPolicy
		reservedIPs map[[4]byte][16]byte
		allRoutes   []net.IPNet
	)
	if routesFile != "" {
		var rawRoutes clientRoutesFile
		if e = v6.ReadPrivateJSON(routesFile, &rawRoutes); e != nil {
			log.Fatal(e)
		}
		policies, reservedIPs, allRoutes, e = parseClientRoutes(rawRoutes, prefix)
		if e != nil {
			log.Fatal(e)
		}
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
	if e = configureClientRoutes(dev.Name(), allRoutes); e != nil {
		log.Fatal(e)
	}
	g := &gateway{
		peers:       map[[4]byte]*peer{},
		pendingIPs:  map[[4]byte]int{},
		ids:         map[[16]byte]bool{},
		policies:    policies,
		reservedIPs: reservedIPs,
		tun:         dev,
		prefix:      prefix,
	}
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
	log.Printf("Argon6 gateway ready tcp=%s tun=%s certificates=required shaping=%t iroutes=%d", ln.Addr(), dev.Name(), shape != nil, len(allRoutes))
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
