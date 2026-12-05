// argon6-fixture создаёт только новую тестовую PKI, не принимает рабочие ключи.
package main

import (
	"flag"
	"log"
	"os"
	"path/filepath"
	"time"

	"cep/argon4/cert"
	"cep/argon4/v6"
)

func main() {
	dir := flag.String("output", "", "Новый каталог изолированного стенда")
	flag.Parse()
	if *dir == "" {
		log.Fatal("требуется -output")
	}
	if err := generate(*dir); err != nil {
		log.Fatal(err)
	}
}

func generate(dir string) error {
	password := os.Getenv("ARGON_MASTER_PASSWORD")
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	pki := filepath.Join(dir, "pki")
	if err := v6.Bootstrap(pki, password); err != nil {
		return err
	}
	var b v6.Bundle
	if err := v6.ReadPrivateJSON(filepath.Join(pki, "runtime", "bundle.json"), &b); err != nil {
		return err
	}
	a, err := v6.LoadAuthority(filepath.Join(pki, "intermediate.enc"), password)
	if err != nil {
		return err
	}
	root, err := v6.LoadAuthority(filepath.Join(pki, "root.enc"), password)
	if err != nil {
		return err
	}
	now := time.Now()
	for _, name := range []string{"renew", "lost", "write", "revoke", "expired", "crl"} {
		d, err := v6.NewDevice(a, b.Node, now)
		if err != nil {
			return err
		}
		d.Certificate.NotAfter = now.Add(48 * time.Hour).Unix()
		if name == "expired" {
			d.Certificate.NotAfter = now.Add(-time.Second).Unix()
		}
		d.Certificate, err = a.Sign(d.Certificate)
		if err != nil {
			return err
		}
		state := filepath.Join(dir, name)
		if err = os.Mkdir(state, 0700); err != nil {
			return err
		}
		for file, value := range map[string]any{"bundle.json": b, "device.json": d, "before.json": d.Certificate} {
			if err = v6.WritePrivateJSON(filepath.Join(state, file), value); err != nil {
				return err
			}
		}
	}
	expired := b
	expired.Trust.CRL, err = root.Sign(cert.Certificate{Kind: cert.Revocations, NotBefore: now.Add(-30 * time.Second).Unix(), NotAfter: now.Add(-time.Second).Unix()})
	if err != nil {
		return err
	}
	return v6.WritePrivateJSON(filepath.Join(dir, "expired-crl.json"), expired)
}
