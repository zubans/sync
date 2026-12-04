// cep-ca-server выпускает сертификаты только через закрытый Unix-сокет шлюза.
package main

import (
	"bytes"
	"context"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"cep/argon4/cert"
	"cep/argon4/v6"
)

func main() {
	state := flag.String("state", "/var/lib/argon6", "Каталог публичного bundle.json")
	authority := flag.String("authority", "/var/lib/argon6-ca/intermediate.enc", "Зашифрованный промежуточный CA")
	journal := flag.String("journal", "/var/lib/argon6-ca/issued", "Журнал выдачи")
	socket := flag.String("socket", "/run/argon6-ca/issuer.sock", "Закрытый Unix-сокет")
	flag.Parse()
	password := os.Getenv("ARGON_CA_PASSWORD")
	if password == "" {
		log.Fatal("требуется ARGON_CA_PASSWORD")
	}
	a, e := v6.LoadAuthority(*authority, password)
	if e != nil {
		log.Fatal(e)
	}
	var pinned v6.Bundle
	if e = v6.ReadPrivateJSON(filepath.Join(*state, "bundle.json"), &pinned); e != nil {
		log.Fatal(e)
	}
	if e = pinned.Trust.Validate(time.Now()); e != nil {
		log.Fatal(e)
	}
	if a.Certificate.Kind != cert.Intermediate || a.Certificate.ID != pinned.Trust.Intermediate.ID || !bytes.Equal(a.Certificate.Public, pinned.Trust.Intermediate.Public) {
		log.Fatal("неверный промежуточный CA")
	}
	if e = os.MkdirAll(*journal, 0700); e != nil {
		log.Fatal(e)
	}
	if e = os.MkdirAll(filepath.Dir(*socket), 0700); e != nil {
		log.Fatal(e)
	}
	// Блокировка переживает аварийное завершение: ядро освобождает её автоматически.
	lock, e := os.OpenFile(*socket+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		log.Fatal(e)
	}
	defer lock.Close()
	if e = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		log.Fatal("CA уже запущен")
	}
	if st, e := os.Lstat(*socket); e == nil {
		if st.Mode()&os.ModeSocket == 0 {
			log.Fatal("путь сокета занят обычным файлом")
		}
		if e = os.Remove(*socket); e != nil {
			log.Fatal(e)
		}
	} else if !os.IsNotExist(e) {
		log.Fatal(e)
	}
	ln, e := net.Listen("unix", *socket)
	if e != nil {
		log.Fatal(e)
	}
	defer ln.Close()
	defer os.Remove(*socket)
	if e = os.Chmod(*socket, 0600); e != nil {
		log.Fatal(e)
	}
	issuer := &v6.Issuer{Authority: a, Journal: *journal, Bundle: func() (v6.Bundle, error) {
		var b v6.Bundle
		e := v6.ReadPrivateJSON(filepath.Join(*state, "bundle.json"), &b)
		if e == nil && (b.Trust.Root.ID != pinned.Trust.Root.ID || !bytes.Equal(b.Trust.Root.Public, pinned.Trust.Root.Public) || b.Trust.CRL.NotBefore < pinned.Trust.CRL.NotBefore) {
			e = v6.ErrRenewal
		}
		return b, e
	}}
	server := &http.Server{Handler: issuer, ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second, MaxHeaderBytes: 4096}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	go func() {
		<-ctx.Done()
		stop, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		server.Shutdown(stop)
	}()
	log.Print("CA ready: Unix socket, intermediate only")
	if e = server.Serve(ln); e != nil && e != http.ErrServerClosed {
		log.Print(e)
	}
}
