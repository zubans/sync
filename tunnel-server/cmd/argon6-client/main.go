package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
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

func checksum(p []byte) uint16 {
	var sum uint32
	for len(p) > 1 {
		sum += uint32(binary.BigEndian.Uint16(p))
		p = p[2:]
	}
	if len(p) > 0 {
		sum += uint32(p[0]) << 8
	}
	for sum>>16 != 0 {
		sum = (sum & 65535) + (sum >> 16)
	}
	return ^uint16(sum)
}

func ping(src, dst net.IP, nonce []byte) []byte {
	b := make([]byte, 28+len(nonce))
	b[0] = 0x45
	binary.BigEndian.PutUint16(b[2:4], uint16(len(b)))
	b[8] = 64
	b[9] = 1
	copy(b[12:16], src.To4())
	copy(b[16:20], dst.To4())
	binary.BigEndian.PutUint16(b[10:12], checksum(b[:20]))
	b[20] = 8
	copy(b[24:28], nonce[:4])
	copy(b[28:], nonce)
	binary.BigEndian.PutUint16(b[22:24], checksum(b[20:]))
	return b
}

func probe(ctx context.Context, c net.Conn, auth *v6.Authenticated, cfg addressConfig, target string) error {
	dst := net.ParseIP(target).To4()
	src := net.ParseIP(cfg.Address).To4()
	if src == nil || dst == nil {
		return errors.New("неверный адрес проверки")
	}
	nonce := make([]byte, 32)
	if _, e := rand.Read(nonce); e != nil {
		return e
	}
	out := make(chan []byte, 4)
	reply := make(chan struct{}, 1)
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	if e := auth.Endpoint.QueueRefresh(256, time.Now()); e != nil {
		return e
	}
	receive := func(p []byte) error {
		if len(p) < 28 || p[0]>>4 != 4 {
			return nil
		}
		h := int(p[0]&15) * 4
		if h < 20 || h+8+len(nonce) != len(p) {
			return nil
		}
		if p[9] == 1 && p[h] == 0 && bytes.Equal(p[12:16], dst) && bytes.Equal(p[16:20], src) && bytes.Equal(p[h+8:], nonce) && checksum(p[h:]) == 0 {
			select {
			case reply <- struct{}{}:
			default:
			}
		}
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- v6.RunStream(ctx, c, auth, out, receive, nil, nil) }()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	out <- ping(src, dst, nonce)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case e := <-done:
			return e
		case <-tick.C:
			select {
			case out <- ping(src, dst, nonce):
			default:
			}
		case <-reply:
			if auth.Endpoint.Epoch() < 2 {
				continue
			}
			fmt.Printf("v6 probe passed: authenticated=true target=%s epoch=%d tun_nat_roundtrip=true\n", target, auth.Endpoint.Epoch())
			cancel()
			<-done
			return nil
		}
	}
}

func main() {
	dir := flag.String("state", "/var/lib/argon6", "Каталог bundle.json и ключа устройства")
	identity := flag.String("identity", "probe-device.json", "Имя файла ключа устройства")
	server := flag.String("server", "", "Адрес v6 или слепого транзита host:port")
	target := flag.String("probe", "", "Проверить ICMP через шлюз без локального TUN")
	cover := flag.Int("cover", 0, "Оболочка: 1 torrent, 2 Minecraft, 3 video; 0 из bundle")
	tunName := flag.String("tun", "argon6c", "Клиентский TUN")
	route := flag.String("route", "", "CIDR для маршрутизации через туннель; пусто — без изменения маршрутов")
	installCertificate := flag.String("install-certificate", "", "Установить восстановленный сертификат и завершиться")
	exportCertificate := flag.String("export-certificate", "", "Экспортировать только публичный сертификат и завершиться")
	installBundle := flag.String("install-bundle", "", "Проверить и установить bundle ротации узла; завершиться")
	renewOnly := flag.Bool("renew-only", false, "Обновить сертификат/CRL через v6 без TUN и завершиться")
	flag.Parse()
	if *server == "" && *installCertificate == "" && *exportCertificate == "" && *installBundle == "" {
		log.Fatal("требуется -server")
	}
	password := os.Getenv("ARGON_MASTER_PASSWORD")
	if password == "" && *installCertificate == "" && *exportCertificate == "" && *installBundle == "" {
		log.Fatal("требуется ARGON_MASTER_PASSWORD")
	}
	var b v6.Bundle
	var d v6.DiskIdentity
	if e := v6.ReadPrivateJSON(filepath.Join(*dir, "bundle.json"), &b); e != nil {
		log.Fatal(e)
	}
	if *installBundle != "" {
		var next v6.Bundle
		if e := v6.ReadPrivateJSON(*installBundle, &next); e != nil {
			log.Fatal(e)
		}
		if e := v6.InstallBundle(filepath.Join(*dir, "bundle.json"), next, time.Now()); e != nil {
			log.Fatal(e)
		}
		return
	}
	if e := v6.ReadPrivateJSON(filepath.Join(*dir, *identity), &d); e != nil {
		log.Fatal(e)
	}
	if *exportCertificate != "" {
		if e := v6.WritePrivateJSON(*exportCertificate, d.Certificate); e != nil {
			log.Fatal(e)
		}
		return
	}
	if *installCertificate != "" {
		var next cert.Certificate
		if e := v6.ReadPrivateJSON(*installCertificate, &next); e != nil {
			log.Fatal(e)
		}
		if e := v6.InstallDeviceCertificate(filepath.Join(*dir, *identity), b.Trust, next, time.Now()); e != nil {
			log.Fatal(e)
		}
		return
	}
	device, e := d.DeviceIdentity()
	if e != nil {
		log.Fatal(e)
	}
	p := b.Policy(password)
	if *cover != 0 {
		p.Cover = v6.CoverKind(*cover)
	}
	c, e := net.DialTimeout("tcp4", *server, 10*time.Second)
	if e != nil {
		log.Fatal(e)
	}
	defer c.Close()
	auth, e := v6.ClientHandshake(c, p, device)
	if e != nil {
		log.Fatal(e)
	}
	var cfg addressConfig
	if e = json.Unmarshal(auth.Configuration, &cfg); e != nil {
		log.Fatal(e)
	}
	if cfg.MTU != 1200 || net.ParseIP(cfg.Address).To4() == nil || net.ParseIP(cfg.Gateway).To4() == nil {
		log.Fatal("неверная конфигурация сервера")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	var control *v6.Control
	renewalSaved := make(chan struct{}, 1)
	if cfg.Renewal {
		renewal := &v6.ClientRenewal{Device: device, Trust: b.Trust, Binding: auth.Binding, Persist: func(next cert.Certificate, trust cert.Trust) error {
			updated := b
			updated.Trust = trust
			if e := v6.ReplacePrivateJSON(filepath.Join(*dir, "bundle.json"), updated); e != nil {
				return e
			}
			current := d
			current.Certificate = next
			if e := v6.ReplacePrivateJSON(filepath.Join(*dir, *identity), current); e != nil {
				log.Print("сертификат не записан; обновление будет повторено")
				return e
			}
			b = updated
			d = current
			select {
			case renewalSaved <- struct{}{}:
			default:
			}
			return nil
		}}
		renewal.Notify = func(message string) { log.Print(message) }
		control = renewal.Control()
	}

	if *renewOnly {
		if !cfg.Renewal {
			log.Fatal("шлюз не поддерживает продление")
		}
		renewalCtx, stop := context.WithTimeout(ctx, 2*time.Minute)
		defer stop()
		done := make(chan error, 1)
		go func() {
			done <- v6.RunStream(renewalCtx, c, auth, make(chan []byte), func([]byte) error { return nil }, nil, nil, control)
		}()
		select {
		case <-renewalSaved:
			stop()
			c.Close()
			<-done
			log.Print("сертификат и CRL проверены и атомарно сохранены")
			return
		case e := <-done:
			log.Fatalf("обновление не завершено: %v", e)
		case <-renewalCtx.Done():
			c.Close()
			<-done
			log.Fatal(renewalCtx.Err())
		}
	}
	if *target != "" {
		if e = probe(ctx, c, auth, cfg, *target); e != nil {
			log.Fatal(e)
		}
		return
	}
	dev, e := tunnel.OpenTun(*tunName)
	if e != nil {
		log.Fatal(e)
	}
	defer dev.Close()
	if e = tunnel.ConfigureInterface(dev.Name(), cfg.Address+"/24", cfg.Gateway, cfg.MTU, "", false, ""); e != nil {
		log.Fatal(e)
	}
	if *route != "" {
		if _, _, e = net.ParseCIDR(*route); e != nil {
			log.Fatal(e)
		}
		if e = exec.Command("ip", "route", "add", *route, "dev", dev.Name()).Run(); e != nil {
			log.Fatal(e)
		}
		defer exec.Command("ip", "route", "del", *route, "dev", dev.Name()).Run()
	}
	out := make(chan []byte, 256)
	go func() {
		buf := make([]byte, 65535)
		for {
			n, e := dev.Read(buf)
			if e != nil {
				cancel()
				return
			}
			packet := bytes.Clone(buf[:n])
			select {
			case out <- packet:
			case <-ctx.Done():
				return
			}
		}
	}()
	log.Printf("v6 client ready address=%s cover=%s", cfg.Address, p.Cover)
	e = v6.RunStream(ctx, c, auth, out, func(packet []byte) error { _, e := dev.Write(packet); return e }, nil, nil, control)
	if e != nil && !errors.Is(e, context.Canceled) {
		log.Print(e)
	}
}
