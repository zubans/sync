// cep-ca не выводит ключи и не перезаписывает существующие удостоверения.
package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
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
	action := flag.String("action", "", "bootstrap, issue-client, enroll-client, refresh-crl, recover-client, rotate-node, rollback-node, status, backup, verify-backup, restore, renew-root, renew-intermediate, rotate-intermediate, activate-runtime, activate-state")
	output := flag.String("output", "", "Новый файл ключа и сертификата клиента")
	revoked := flag.String("revoke", "", "ID для отзыва через запятую; существующие отзывы сохраняются")
	certificateFile := flag.String("certificate", "", "Файл прежнего сертификата для административного восстановления")
	publish := flag.String("publish", "", "Каталог публичного bundle для изолированного CA")
	previousRuntime := flag.String("previous-runtime", "", "Прежний runtime для подготовки безопасного отката узла")
	requestFile := flag.String("request", "", "Подписанный запрос аппаратного устройства")
	input := flag.String("input", "", "Резервная копия или подготовленный каталог для активации")
	jsonOutput := flag.Bool("json", false, "status: вывод JSON")
	var merge multiFlag
	flag.Var(&merge, "merge-bundle", "restore: более новый bundle (gateway, клиент) для объединения отзывов; можно несколько")
	th := v6.DefaultThresholds()
	flag.DurationVar(&th.CRLWarn, "warn-crl", th.CRLWarn, "status: предупреждение по CRL")
	flag.DurationVar(&th.CRLCrit, "crit-crl", th.CRLCrit, "status: авария по CRL")
	flag.DurationVar(&th.NodeWarn, "warn-node", th.NodeWarn, "status: предупреждение по сертификату узла")
	flag.DurationVar(&th.NodeCrit, "crit-node", th.NodeCrit, "status: авария по сертификату узла")
	flag.DurationVar(&th.IntermediateWarn, "warn-intermediate", th.IntermediateWarn, "status: предупреждение по промежуточному CA")
	flag.DurationVar(&th.IntermediateCrit, "crit-intermediate", th.IntermediateCrit, "status: авария по промежуточному CA")
	flag.DurationVar(&th.RootWarn, "warn-root", th.RootWarn, "status: предупреждение по корню")
	flag.DurationVar(&th.RootCrit, "crit-root", th.RootCrit, "status: авария по корню")
	flag.DurationVar(&th.ClientStale, "client-stale", th.ClientStale, "status: клиент не продлился за это время до окончания")
	flag.DurationVar(&th.OpMaxAge, "op-max-age", th.OpMaxAge, "status: допустимый возраст успешного обновления CRL и копии")
	flag.Parse()
	if *dir == "" {
		log.Fatal("требуется -state")
	}
	if *action == "status" {
		// Без пароля: читаются только публичные сертификаты, ключ узла и журналы.
		s := v6.InspectPKI(*dir, th, time.Now())
		if *jsonOutput {
			json.NewEncoder(os.Stdout).Encode(s)
		} else {
			for _, item := range s.Items {
				fmt.Printf("%-9s %-16s %s\n", item.Level, item.Name, item.Message)
			}
			fmt.Println("итог:", s.Level)
		}
		os.Exit(s.ExitCode())
	}
	password := os.Getenv("ARGON_MASTER_PASSWORD")
	if password == "" {
		log.Fatal("требуется ARGON_MASTER_PASSWORD")
	}
	backupPassword := os.Getenv("ARGON6_BACKUP_PASSWORD")
	switch *action {
	case "backup":
		if *output == "" || backupPassword == "" {
			log.Fatal("требуются -output и ARGON6_BACKUP_PASSWORD")
		}
		data, manifest, e := v6.CreateBackup(*dir, backupPassword, time.Now())
		if e != nil {
			log.Fatal(e)
		}
		// Проверка ключей CA паролем PKI до записи: непригодная копия не сохраняется.
		if _, e = v6.VerifyBackup(data, backupPassword, password, time.Now()); e != nil {
			log.Fatal("копия не прошла проверку: ", e)
		}
		if e = writeNewFile(*output, data); e != nil {
			log.Fatal(e)
		}
		json.NewEncoder(os.Stdout).Encode(manifest)
		return
	case "verify-backup", "restore":
		if *input == "" || backupPassword == "" {
			log.Fatal("требуются -input и ARGON6_BACKUP_PASSWORD")
		}
		data, e := os.ReadFile(*input)
		if e != nil {
			log.Fatal(e)
		}
		if *action == "verify-backup" {
			manifest, e := v6.VerifyBackup(data, backupPassword, password, time.Now())
			if e != nil {
				log.Fatal(e)
			}
			json.NewEncoder(os.Stdout).Encode(manifest)
			return
		}
		var newer []v6.Bundle
		for _, path := range merge {
			var b v6.Bundle
			if e = v6.ReadPrivateJSON(path, &b); e != nil {
				log.Fatal(path, ": ", e)
			}
			newer = append(newer, b)
		}
		report, e := v6.RestoreBackup(data, backupPassword, password, *dir, newer, time.Now())
		if e != nil {
			log.Fatal(e)
		}
		json.NewEncoder(os.Stdout).Encode(report)
		log.Print("PKI восстановлена в новый каталог; CRL переподписан с объединением отзывов")
		return
	case "renew-root", "renew-intermediate":
		c, e := v6.RenewAuthority(*dir, password, strings.TrimPrefix(*action, "renew-"), time.Now())
		if e != nil {
			log.Fatal(e)
		}
		log.Printf("сертификат продлён до %s с тем же ключом; перезапустите issuer, клиенты получат доверие при продлении", time.Unix(c.NotAfter, 0).UTC().Format(time.RFC3339))
		return
	case "rotate-intermediate":
		if *output == "" {
			log.Fatal("требуется -output: новый каталог")
		}
		report, e := v6.StageIntermediateRotation(*dir, *output, password, time.Now())
		if e != nil {
			log.Fatal(e)
		}
		json.NewEncoder(os.Stdout).Encode(report)
		log.Print("ротация подготовлена; активируйте -action activate-state в окно обслуживания")
		return
	case "activate-runtime", "activate-state":
		if *input == "" {
			log.Fatal("требуется -input с подготовленным каталогом")
		}
		var previous string
		var e error
		if *action == "activate-runtime" {
			previous, e = v6.ActivateRuntime(*dir, *input, time.Now())
		} else {
			previous, e = v6.ActivateState(*dir, *input, password, time.Now())
		}
		if e != nil {
			log.Fatal(e)
		}
		log.Printf("активировано; прежний runtime: %s. Пересоздайте контейнеры (--force-recreate)", previous)
		return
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
		unlock, e := v6.LockPKI(*dir)
		if e != nil {
			log.Fatal(e)
		}
		defer unlock()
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
		var next cert.Certificate
		if old.Issuer != bundle.Trust.Intermediate.ID {
			// Выдан прежним промежуточным CA до ротации: переподписываем с тем же сроком.
			retired, e := v6.RetiredIntermediate(*dir, old.Issuer)
			if e != nil {
				log.Fatal("издатель сертификата не найден среди прежних CA: ", e)
			}
			if next, e = v6.ReissueLeaf(a, bundle.Trust, old, retired, time.Now()); e != nil {
				log.Fatal(e)
			}
			if e = v6.WritePrivateJSON(*output, next); e != nil {
				log.Fatal(e)
			}
			log.Print("сертификат переподписан текущим CA; закрытый ключ устройства не изменён")
			return
		}
		next, e = v6.RenewLeaf(a, bundle.Trust, old, time.Now(), true)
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
		unlock, e := v6.LockPKI(*dir)
		if e != nil {
			log.Fatal(e)
		}
		defer unlock()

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
		unlock, e := v6.LockPKI(*dir)
		if e != nil {
			log.Fatal(e)
		}
		defer unlock()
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
		// Публичный сертификат — в журнал выдачи: мониторинг сроков и ротация CA его видят.
		if _, e = os.Stat(filepath.Join(*dir, "issued")); e == nil {
			if e = v6.WritePrivateJSON(filepath.Join(*dir, "issued", hex.EncodeToString(d.Certificate.ID[:])+".json"), d.Certificate); e != nil {
				log.Print("журнал выдачи не обновлён: ", e)
			}
		}
	case "refresh-crl":
		unlock, e := v6.LockPKI(*dir)
		if e != nil {
			log.Fatal(e)
		}
		defer unlock()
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

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// writeNewFile пишет копию атомарно и не перезаписывает существующую.
func writeNewFile(path string, data []byte) error {
	f, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return e
	}
	if _, e = f.Write(data); e == nil {
		e = f.Sync()
	}
	if ce := f.Close(); e == nil {
		e = ce
	}
	if e != nil {
		os.Remove(path)
	}
	return e
}
