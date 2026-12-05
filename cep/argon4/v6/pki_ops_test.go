package v6

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"cep/argon4/cert"
)

const testPKIPassword = "pki-test-password-0123456789"
const testBackupPassword = "backup-test-password-0123456789"

type pkiFixture struct {
	dir    string
	now    time.Time
	device *memoryDevice
	client PlatformState
}

func readBundle(t *testing.T, path string) Bundle {
	t.Helper()
	var b Bundle
	if e := ReadPrivateJSON(path, &b); e != nil {
		t.Fatal(e)
	}
	return b
}

// Новая PKI на диске + одно аппаратное устройство, зарегистрированное через журнал enrollments.
func newPKI(t *testing.T) pkiFixture {
	t.Helper()
	f := pkiFixture{dir: filepath.Join(t.TempDir(), "pki"), now: time.Now()}
	if e := Bootstrap(f.dir, testPKIPassword); e != nil {
		t.Fatal(e)
	}
	for _, sub := range []string{"issuer-public", "issued", ".ops"} {
		if e := os.Mkdir(filepath.Join(f.dir, sub), 0700); e != nil {
			t.Fatal(e)
		}
	}
	b := readBundle(t, filepath.Join(f.dir, "runtime", "bundle.json"))
	if e := WritePrivateJSON(filepath.Join(f.dir, "issuer-public", "bundle.json"), b); e != nil {
		t.Fatal(e)
	}
	a, e := LoadAuthority(filepath.Join(f.dir, "intermediate.enc"), testPKIPassword)
	if e != nil {
		t.Fatal(e)
	}
	f.device = memoryKey(t)
	request, e := NewEnrollment(f.device, "p", b, f.now)
	if e != nil {
		t.Fatal(e)
	}
	if f.client, e = IssueEnrollment(a, b, request, filepath.Join(f.dir, "enrollments"), f.now); e != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(f.client)
	if e = ImportPlatformState(f.device, "p", raw); e != nil {
		t.Fatal(e)
	}
	for _, op := range []string{"crl-refresh", "backup"} {
		raw, _ := json.Marshal(OpStatus{At: f.now.Unix(), OK: true})
		os.WriteFile(filepath.Join(f.dir, ".ops", op+".json"), raw, 0600)
	}
	return f
}

func (f pkiFixture) bundle(t *testing.T) Bundle {
	return readBundle(t, filepath.Join(f.dir, "runtime", "bundle.json"))
}

func (f pkiFixture) revoke(t *testing.T, id [16]byte) {
	t.Helper()
	root, e := LoadAuthority(filepath.Join(f.dir, "root.enc"), testPKIPassword)
	if e != nil {
		t.Fatal(e)
	}
	b := f.bundle(t)
	if b.Trust.CRL, _, e = mergedCRL(root, b.Trust, nil, [][16]byte{id}, time.Now()); e != nil {
		t.Fatal(e)
	}
	for _, name := range []string{"runtime/bundle.json", "issuer-public/bundle.json"} {
		if e = ReplacePrivateJSON(filepath.Join(f.dir, name), b); e != nil {
			t.Fatal(e)
		}
	}
}

func item(s PKIStatus, name string) StatusItem {
	for _, i := range s.Items {
		if i.Name == name {
			return i
		}
	}
	return StatusItem{}
}

func TestInspectPKISignalsExpiryAndInconsistency(t *testing.T) {
	f := newPKI(t)
	s := InspectPKI(f.dir, DefaultThresholds(), f.now)
	if s.Level != LevelOK || s.ExitCode() != 0 {
		t.Fatalf("fresh PKI: %+v", s)
	}
	// CRL выпускается на 7 дней: за 1 день до окончания — авария, за 3 — предупреждение.
	if got := InspectPKI(f.dir, DefaultThresholds(), f.now.Add(6*24*time.Hour)); item(got, "crl").Level != LevelCritical || got.ExitCode() != 2 {
		t.Fatalf("CRL expiry not critical: %+v", item(got, "crl"))
	}
	if got := InspectPKI(f.dir, DefaultThresholds(), f.now.Add(4*24*time.Hour)); item(got, "crl").Level != LevelWarning {
		t.Fatalf("CRL warning missing: %+v", item(got, "crl"))
	}
	// Клиент (30 дней) не продлился: за 2 дня до окончания — предупреждение.
	if got := InspectPKI(f.dir, DefaultThresholds(), f.now.Add(28*24*time.Hour)); item(got, "clients").Level != LevelWarning {
		t.Fatalf("stale client not reported: %+v", item(got, "clients"))
	}
	failed, _ := json.Marshal(OpStatus{At: f.now.Unix(), OK: false, Message: "exit 1"})
	os.WriteFile(filepath.Join(f.dir, ".ops", "crl-refresh.json"), failed, 0600)
	if got := InspectPKI(f.dir, DefaultThresholds(), f.now); item(got, "op:crl-refresh").Level != LevelCritical {
		t.Fatal("failed CRL refresh not critical")
	}
	// Подмена ключа узла в runtime без согласованного bundle.
	var other DiskIdentity
	a, _ := LoadAuthority(filepath.Join(f.dir, "intermediate.enc"), testPKIPassword)
	if other, _ = NewNode(a, f.now); true {
		ReplacePrivateJSON(filepath.Join(f.dir, "runtime", "node.json"), other)
	}
	if got := InspectPKI(f.dir, DefaultThresholds(), f.now); item(got, "runtime").Level != LevelCritical {
		t.Fatal("inconsistent runtime not critical")
	}
}

func TestBackupRestoreKeepsLaterRevocations(t *testing.T) {
	f := newPKI(t)
	data, manifest, e := CreateBackup(f.dir, testBackupPassword, f.now)
	if e != nil {
		t.Fatal(e)
	}
	if manifest.Revoked != 0 || len(manifest.Files) < 6 {
		t.Fatalf("manifest: %+v", manifest)
	}
	if _, e = VerifyBackup(data, testBackupPassword, testPKIPassword, f.now); e != nil {
		t.Fatal(e)
	}
	if _, e = VerifyBackup(data, "wrong-backup-password-000", testPKIPassword, f.now); e == nil {
		t.Fatal("wrong backup password accepted")
	}
	// Отзыв после копии: известен gateway, но не копии.
	time.Sleep(1100 * time.Millisecond)
	f.revoke(t, f.client.Certificate.ID)
	gateway := f.bundle(t)
	target := filepath.Join(t.TempDir(), "restored")
	if _, e = RestoreBackup(data, testBackupPassword, testPKIPassword, target, nil, time.Now()); e != nil {
		t.Fatal(e)
	}
	// Без сведений о новом CRL восстановление выдаёт CRL новее копии, но отзыв неизвестен.
	os.RemoveAll(target)
	report, e := RestoreBackup(data, testBackupPassword, testPKIPassword, target, []Bundle{gateway}, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	restored := readBundle(t, filepath.Join(target, "runtime", "bundle.json"))
	if report.AddedRevokes != 1 || !restored.Trust.Revoked(f.client.Certificate.ID) || restored.Trust.CRL.NotBefore <= gateway.Trust.CRL.NotBefore {
		t.Fatalf("revocation rolled back: %+v", report)
	}
	// Узел и клиенты примут восстановленное доверие как более новое.
	if e = InstallBundle(filepath.Join(f.dir, "runtime", "bundle.json"), restored, time.Now()); e != nil {
		t.Fatal(e)
	}
	if s := InspectPKI(target, DefaultThresholds(), time.Now()); item(s, "runtime").Level != LevelOK || item(s, "trust").Level == LevelCritical {
		t.Fatalf("restored state: %+v", s)
	}
	if _, e = RestoreBackup(data, testBackupPassword, testPKIPassword, target, nil, time.Now()); e == nil {
		t.Fatal("restore overwrote existing directory")
	}
}

func TestBackupRejectsPathTraversal(t *testing.T) {
	raw, _ := json.Marshal(backupArchive{Files: map[string][]byte{"../escape.json": []byte("{}")}})
	sealed, e := sealPassword(testBackupPassword, raw)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = openBackup(sealed, testBackupPassword); e == nil {
		t.Fatal("path traversal accepted")
	}
}

func TestRenewAuthoritiesKeepsClientsValid(t *testing.T) {
	f := newPKI(t)
	before := f.bundle(t)
	time.Sleep(1100 * time.Millisecond)
	if _, e := RenewAuthority(f.dir, testPKIPassword, "root", time.Now()); e != nil {
		t.Fatal(e)
	}
	inter, e := RenewAuthority(f.dir, testPKIPassword, "intermediate", time.Now())
	if e != nil {
		t.Fatal(e)
	}
	if after := f.bundle(t); inter.NotAfter > after.Trust.Root.NotAfter || inter.NotBefore != before.Trust.Intermediate.NotBefore {
		t.Fatal("intermediate outside root validity or NotBefore moved")
	}
	after := f.bundle(t)
	if inter.ID != before.Trust.Intermediate.ID || inter.NotAfter <= before.Trust.Intermediate.NotAfter || after.Trust.Root.NotAfter <= before.Trust.Root.NotAfter {
		t.Fatal("authority not extended with the same identity")
	}
	// Действующий сертификат клиента и узла проверяются новым доверием.
	if e = after.Trust.VerifyLeaf(f.client.Certificate, cert.Client, time.Now()); e != nil {
		t.Fatal(e)
	}
	next := f.client
	next.Bundle = after
	raw, _ := json.Marshal(next)
	if e = ImportPlatformState(f.device, "p", raw); e != nil {
		t.Fatal(e)
	}
	a, e := LoadAuthority(filepath.Join(f.dir, "intermediate.enc"), testPKIPassword)
	if e != nil || a.Certificate.NotAfter != inter.NotAfter {
		t.Fatal("intermediate.enc not updated")
	}
	if s := InspectPKI(f.dir, DefaultThresholds(), time.Now()); s.Level != LevelOK {
		t.Fatalf("after renewal: %+v", s)
	}
}

func TestIntermediateRotationReissuesAndKeepsRevocations(t *testing.T) {
	f := newPKI(t)
	// Второй клиент отзывается после подготовки ротации: активация обязана сохранить отзыв.
	second := memoryKey(t)
	b := f.bundle(t)
	a, _ := LoadAuthority(filepath.Join(f.dir, "intermediate.enc"), testPKIPassword)
	request, _ := NewEnrollment(second, "q", b, f.now)
	other, e := IssueEnrollment(a, b, request, filepath.Join(f.dir, "enrollments"), f.now)
	if e != nil {
		t.Fatal(e)
	}
	// Linux-клиент с ключом в файле, выпущенный issue-client и записанный в журнал.
	linux, e := NewDevice(a, b.Node, f.now)
	if e != nil {
		t.Fatal(e)
	}
	clientDir := t.TempDir()
	WritePrivateJSON(filepath.Join(clientDir, "device.json"), linux)
	WritePrivateJSON(filepath.Join(clientDir, "bundle.json"), b)
	WritePrivateJSON(filepath.Join(f.dir, "issued", fmtID(linux.Certificate.ID)+".json"), linux.Certificate)
	staged := filepath.Join(t.TempDir(), "next")
	report, e := StageIntermediateRotation(f.dir, staged, testPKIPassword, f.now)
	if e != nil {
		t.Fatal(e)
	}
	if report.Reissued != 3 {
		t.Fatalf("report: %+v", report)
	}
	// Регистрация прежним CA между подготовкой и активацией.
	late := memoryKey(t)
	lateRequest, _ := NewEnrollment(late, "l", b, f.now)
	lateState, e := IssueEnrollment(a, b, lateRequest, filepath.Join(f.dir, "enrollments"), f.now)
	if e != nil {
		t.Fatal(e)
	}
	time.Sleep(1100 * time.Millisecond)
	f.revoke(t, other.Certificate.ID)
	if _, e = ActivateState(f.dir, staged, testPKIPassword, time.Now()); e != nil {
		t.Fatal(e)
	}
	now := time.Now()
	active := f.bundle(t)
	var lateNext PlatformState
	if e = ReadPrivateJSON(filepath.Join(f.dir, "reissued", fmtID(lateState.Certificate.ID)+".state.json"), &lateNext); e != nil {
		t.Fatal("post-staging enrollment not reissued: ", e)
	}
	if e = active.Trust.VerifyLeaf(lateNext.Certificate, cert.Client, now); e != nil {
		t.Fatal(e)
	}
	if s := InspectPKI(f.dir, DefaultThresholds(), now); item(s, "clients-issuer").Level != "" {
		t.Fatalf("journal still has old-issuer clients: %+v", item(s, "clients-issuer"))
	}
	if active.Trust.Intermediate.ID == b.Trust.Intermediate.ID || !active.Trust.Revoked(b.Trust.Intermediate.ID) || !active.Trust.Revoked(other.Certificate.ID) {
		t.Fatal("rotation lost revocations or did not switch CA")
	}
	if s := InspectPKI(f.dir, DefaultThresholds(), now); item(s, "runtime").Level != LevelOK || item(s, "issuer-public").Level != LevelOK || item(s, "trust").Level == LevelCritical {
		t.Fatalf("activated state: %+v", s)
	}
	// Старый сертификат больше не проходит, перевыпущенный устанавливается на устройство.
	if active.Trust.VerifyLeaf(f.client.Certificate, cert.Client, now) == nil {
		t.Fatal("old-issuer certificate still valid")
	}
	var state PlatformState
	if e = ReadPrivateJSON(filepath.Join(f.dir, "reissued", fmtID(f.client.Certificate.ID)+".state.json"), &state); e != nil {
		t.Fatal(e)
	}
	state.Bundle = active
	raw, _ := json.Marshal(state)
	if e = ImportPlatformState(f.device, "p", raw); e != nil {
		t.Fatal(e)
	}
	signer, _ := PlatformSigner(f.device, "p")
	if e = ValidateClientState(active.Policy("x"), DeviceIdentity{state.Certificate, signer}); e != nil {
		t.Fatal(e)
	}
	var linuxNext cert.Certificate
	if e = ReadPrivateJSON(filepath.Join(f.dir, "reissued", fmtID(linux.Certificate.ID)+".cert.json"), &linuxNext); e != nil {
		t.Fatal(e)
	}
	if e = InstallBundle(filepath.Join(clientDir, "bundle.json"), active, now); e != nil {
		t.Fatal(e)
	}
	if e = InstallDeviceCertificate(filepath.Join(clientDir, "device.json"), active.Trust, linuxNext, now); e != nil {
		t.Fatal(e)
	}
	if InstallDeviceCertificate(filepath.Join(clientDir, "device.json"), active.Trust, linuxNext, now) == nil {
		t.Fatal("same certificate installed twice")
	}
	var installed DiskIdentity
	ReadPrivateJSON(filepath.Join(clientDir, "device.json"), &installed)
	identity, e := installed.DeviceIdentity()
	if e != nil {
		t.Fatal(e)
	}
	if e = ValidateClientState(active.Policy("x"), identity); e != nil {
		t.Fatal(e)
	}
	// Отозванный клиент перевыпуском не восстанавливается.
	retired, e := RetiredIntermediate(f.dir, b.Trust.Intermediate.ID)
	if e != nil {
		t.Fatal(e)
	}
	fresh, _ := LoadAuthority(filepath.Join(f.dir, "intermediate.enc"), testPKIPassword)
	if _, e = ReissueLeaf(fresh, active.Trust, other.Certificate, retired, now); e == nil {
		t.Fatal("revoked client reissued")
	}
	if _, e = ReissueLeaf(fresh, active.Trust, f.client.Certificate, retired, now); e != nil {
		t.Fatal(e)
	}
}

func TestActivateRuntimeKeepsNewerCRL(t *testing.T) {
	f := newPKI(t)
	a, _ := LoadAuthority(filepath.Join(f.dir, "intermediate.enc"), testPKIPassword)
	staged := filepath.Join(t.TempDir(), "node-next")
	if e := StageNodeRotation(staged, f.bundle(t), a, f.now); e != nil {
		t.Fatal(e)
	}
	time.Sleep(1100 * time.Millisecond)
	if _, e := RenewAuthority(f.dir, testPKIPassword, "intermediate", time.Now()); e != nil {
		t.Fatal(e)
	}
	renewed := f.bundle(t).Trust.Intermediate
	time.Sleep(1100 * time.Millisecond)
	f.revoke(t, f.client.Certificate.ID)
	previous, e := ActivateRuntime(f.dir, staged, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	active := f.bundle(t)
	if active.Trust.Intermediate.NotAfter != renewed.NotAfter {
		t.Fatal("activation reverted renewed intermediate certificate")
	}
	public := readBundle(t, filepath.Join(f.dir, "issuer-public", "bundle.json"))
	old := readBundle(t, filepath.Join(previous, "bundle.json"))
	if !active.Trust.Revoked(f.client.Certificate.ID) || public.Trust.CRL.NotBefore != active.Trust.CRL.NotBefore || string(public.Node.Public) != string(active.Node.Public) || string(old.Node.Public) == string(active.Node.Public) {
		t.Fatal("runtime switch lost revocation or left CA copy inconsistent")
	}
	if s := InspectPKI(f.dir, DefaultThresholds(), time.Now()); item(s, "runtime").Level != LevelOK || item(s, "issuer-public").Level != LevelOK {
		t.Fatalf("after activation: %+v", s)
	}
}
