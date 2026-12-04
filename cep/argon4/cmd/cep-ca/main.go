// cep-ca не выводит ключи и не перезаписывает существующие удостоверения.
package main

import (
	"encoding/hex"
	"encoding/json"
	"flag"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"cep/argon4/cert"
	"cep/argon4/v6"
)

func main() {
	dir := flag.String("state", "", "Каталог PKI")
	action := flag.String("action", "", "bootstrap, issue-client, refresh-crl")
	output := flag.String("output", "", "Новый файл ключа и сертификата клиента")
	revoked := flag.String("revoke", "", "ID для отзыва через запятую; существующие отзывы сохраняются")
	flag.Parse()
	password := os.Getenv("ARGON_MASTER_PASSWORD")
	if *dir == "" || password == "" {
		log.Fatal("требуются -state и ARGON_MASTER_PASSWORD")
	}
	if *action == "bootstrap" {
		if e := v6.Bootstrap(*dir, password); e != nil {
			log.Fatal(e)
		}
		return
	}
	var bundle v6.Bundle
	if e := v6.ReadPrivateJSON(filepath.Join(*dir, "runtime", "bundle.json"), &bundle); e != nil {
		log.Fatal(e)
	}
	switch *action {
	case "issue-client":
		if *output == "" {
			log.Fatal("требуется -output")
		}
		a, e := v6.LoadAuthority(filepath.Join(*dir, "intermediate.enc"), password)
		if e != nil {
			log.Fatal(e)
		}
		if e = cert.Verify(a.Certificate, bundle.Trust.Root, time.Now()); e != nil {
			log.Fatal(e)
		}
		d, e := v6.NewDevice(a, bundle.Node, time.Now())
		if e != nil {
			log.Fatal(e)
		}
		if e = v6.WritePrivateJSON(*output, d); e != nil {
			log.Fatal(e)
		}
	case "refresh-crl":
		root, e := v6.LoadAuthority(filepath.Join(*dir, "root.enc"), password)
		if e != nil {
			log.Fatal(e)
		}
		if root.Certificate.ID != bundle.Trust.Root.ID {
			log.Fatal("неверный корень")
		}
		ids := append([]byte(nil), bundle.Trust.CRL.Scope...)
		for _, s := range strings.Split(*revoked, ",") {
			if s == "" {
				continue
			}
			id, e := hex.DecodeString(s)
			if e != nil || len(id) != 16 {
				log.Fatal("неверный ID отзыва")
			}
			ids = append(ids, id...)
		}
		now := time.Now()
		crl, e := root.Sign(cert.Certificate{Kind: cert.Revocations, NotBefore: now.Add(-time.Minute).Unix(), NotAfter: now.Add(7 * 24 * time.Hour).Unix(), Scope: ids})
		if e != nil {
			log.Fatal(e)
		}
		bundle.Trust.CRL = crl
		b, e := json.Marshal(bundle)
		if e != nil {
			log.Fatal(e)
		}
		f, e := os.CreateTemp(filepath.Join(*dir, "runtime"), ".bundle-*")
		if e != nil {
			log.Fatal(e)
		}
		tmp := f.Name()
		defer os.Remove(tmp)
		if _, e = f.Write(b); e != nil {
			f.Close()
			log.Fatal(e)
		}
		if e = f.Sync(); e != nil {
			f.Close()
			log.Fatal(e)
		}
		if e = f.Close(); e != nil {
			log.Fatal(e)
		}
		if e = os.Rename(tmp, filepath.Join(*dir, "runtime", "bundle.json")); e != nil {
			log.Fatal(e)
		}
	default:
		log.Fatal("неизвестное действие")
	}
}
