// cep-ca не выводит ключи и не перезаписывает существующие удостоверения.
package main

import (
	"bytes"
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
	action := flag.String("action", "", "bootstrap, issue-client, refresh-crl, recover-client, rotate-node, rollback-node")
	output := flag.String("output", "", "Новый файл ключа и сертификата клиента")
	revoked := flag.String("revoke", "", "ID для отзыва через запятую; существующие отзывы сохраняются")
	certificateFile := flag.String("certificate", "", "Файл прежнего сертификата для административного восстановления")
	publish := flag.String("publish", "", "Каталог публичного bundle для изолированного CA")
	previousRuntime := flag.String("previous-runtime", "", "Прежний runtime для подготовки безопасного отката узла")
	requestFile := flag.String("request", "", "Подписанный запрос аппаратного устройства")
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
	publishBundle := func() {
		if *publish == "" {
			return
		}
		if e := os.MkdirAll(*publish, 0700); e != nil {
			log.Fatal(e)
		}
		if e := v6.ReplacePrivateJSON(filepath.Join(*publish, "bundle.json"), bundle); e != nil {
			log.Fatal(e)
		}
	}
	switch *action {
	case "publish-trust":
		if *publish == "" {
			log.Fatal("требуется -publish")
		}
		if e := bundle.Trust.Validate(time.Now()); e != nil {
			log.Fatal(e)
		}
		publishBundle()

	case "recover-client", "rotate-node", "rollback-node":
		if *output == "" {
			log.Fatal("требуется -output: новый файл или каталог")
		}
		a, e := v6.LoadAuthority(filepath.Join(*dir, "intermediate.enc"), password)
		if e != nil {
			log.Fatal(e)
		}
		if *action == "rollback-node" {
			if *previousRuntime == "" {
				log.Fatal("требуется -previous-runtime")
			}
			var previous v6.DiskIdentity
			if e = v6.ReadPrivateJSON(filepath.Join(*previousRuntime, "node.json"), &previous); e != nil {
				log.Fatal(e)
			}
			if e = v6.StageNodeRollback(*output, bundle, previous, a, time.Now()); e != nil {
				log.Fatal(e)
			}
			log.Print("откат подготовлен с актуальным доверием; переключите runtime и bundle согласованно")
			return
		}
		if *action == "rotate-node" {
			if e = v6.StageNodeRotation(*output, bundle, a, time.Now()); e != nil {
				log.Fatal(e)
			}
			log.Print("ротация подготовлена; доставьте новый bundle клиентам и переключите runtime в согласованное окно")
			return
		}
		if *certificateFile == "" {
			log.Fatal("требуется -certificate с прежним публичным сертификатом")
		}
		var old cert.Certificate
		if e = v6.ReadPrivateJSON(*certificateFile, &old); e != nil {
			log.Fatal(e)
		}
		if old.Kind != cert.Client || !bytes.Equal(old.Scope, bundle.Node.ID[:]) {
			log.Fatal("неверный тип или область сертификата")
		}
		if e = bundle.Trust.VerifyLeaf(bundle.Node, cert.Node, time.Now()); e != nil {
			log.Fatal(e)
		}
		next, e := v6.RenewLeaf(a, bundle.Trust, old, time.Now(), true)
		if e != nil {
			log.Fatal(e)
		}
		if e = v6.WritePrivateJSON(*output, next); e != nil {
			log.Fatal(e)
		}
		log.Print("сертификат восстановлен; закрытый ключ устройства не изменён")

	case "enroll-client":
		if *requestFile == "" || *output == "" {
			log.Fatal("требуются -request и новый -output")
		}
		var request v6.EnrollmentRequest
		if e := v6.ReadPrivateJSON(*requestFile, &request); e != nil {
			log.Fatal(e)
		}
		authority, e := v6.LoadAuthority(filepath.Join(*dir, "intermediate.enc"), password)
		if e != nil {
			log.Fatal(e)
		}
		result, e := v6.IssueEnrollment(authority, bundle, request, filepath.Join(*dir, "enrollments"), time.Now())
		if e != nil {
			log.Fatal(e)
		}
		if e = v6.WritePrivateJSON(*output, result); e != nil {
			log.Fatal(e)
		}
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
		if e = bundle.Trust.VerifyLeaf(bundle.Node, cert.Node, time.Now()); e != nil {
			log.Fatal(e)
		}
		if a.Certificate.ID != bundle.Trust.Intermediate.ID || !bytes.Equal(a.Certificate.Public, bundle.Trust.Intermediate.Public) {
			log.Fatal("неверный промежуточный CA")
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
		publishBundle()
	default:
		log.Fatal("неизвестное действие")
	}
}
