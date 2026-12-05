package v6

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"cep/argon4/cert"
	"golang.org/x/crypto/argon2"
)

// LockPKI сериализует административные операции над каталогом PKI.
// Отдельный файл: .crl-refresh.lock держит снаружи скрипт cron.
func LockPKI(dir string) (func(), error) {
	f, e := os.OpenFile(filepath.Join(dir, ".pki.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	if e = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		f.Close()
		return nil, errors.New("каталог PKI занят другой операцией")
	}
	return func() { f.Close() }, nil
}

const (
	backupMagic   = "A6BK1"
	backupAAD     = "argon6-pki-backup"
	backupMaxSize = 64 << 20
)

// В копию входят только файлы обслуживания CA и узла. CA-ключи остаются
// зашифрованными паролем PKI; весь архив дополнительно шифруется паролем копии.
var backupFiles = []string{"root.enc", "intermediate.enc", "runtime/bundle.json", "runtime/node.json", "issuer-public/bundle.json"}
var backupDirs = []string{"issued", "enrollments", "retired"}

type BackupManifest struct {
	CreatedAt      int64
	RootID         string
	IntermediateID string
	NodeID         string
	CRLNotBefore   int64
	Revoked        int
	Files          []string
}

type backupArchive struct {
	Manifest BackupManifest
	Files    map[string][]byte
}

func sealPassword(password string, plain []byte) ([]byte, error) {
	salt := make([]byte, 32)
	if _, e := rand.Read(salt); e != nil {
		return nil, e
	}
	key := argon2.IDKey([]byte(password), salt, 3, 64*1024, 2, 32)
	defer clear(key)
	block, e := aes.NewCipher(key)
	if e != nil {
		return nil, e
	}
	gcm, e := cipher.NewGCM(block)
	if e != nil {
		return nil, e
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, e = rand.Read(nonce); e != nil {
		return nil, e
	}
	out := append(append([]byte(backupMagic), salt...), nonce...)
	return gcm.Seal(out, nonce, plain, []byte(backupAAD)), nil
}

func openPassword(password string, data []byte) ([]byte, error) {
	if len(data) > backupMaxSize || len(data) < 5+32+12+16 || string(data[:5]) != backupMagic {
		return nil, errors.New("это не резервная копия Argon6 PKI")
	}
	key := argon2.IDKey([]byte(password), data[5:37], 3, 64*1024, 2, 32)
	defer clear(key)
	block, e := aes.NewCipher(key)
	if e != nil {
		return nil, e
	}
	gcm, e := cipher.NewGCM(block)
	if e != nil {
		return nil, e
	}
	plain, e := gcm.Open(nil, data[37:49], data[49:], []byte(backupAAD))
	if e != nil {
		return nil, errors.New("неверный пароль копии или повреждённый файл")
	}
	return plain, nil
}

func readStateFile(dir, name string) ([]byte, error) {
	path := filepath.Join(dir, filepath.FromSlash(name))
	st, e := os.Lstat(path)
	if e != nil {
		return nil, e
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 1<<20 {
		return nil, fmt.Errorf("%s: требуется обычный файл 0600 не более 1 МиБ", name)
	}
	return os.ReadFile(path)
}

// CreateBackup проверяет состояние перед копированием: несогласованный runtime не сохраняется молча.
func CreateBackup(dir, password string, now time.Time) ([]byte, BackupManifest, error) {
	if len(password) < 16 {
		return nil, BackupManifest{}, errors.New("пароль копии должен быть не короче 16 байт")
	}
	unlock, e := LockPKI(dir)
	if e != nil {
		return nil, BackupManifest{}, e
	}
	defer unlock()
	a := backupArchive{Files: map[string][]byte{}}
	for _, name := range backupFiles {
		data, e := readStateFile(dir, name)
		if os.IsNotExist(e) && name == "issuer-public/bundle.json" {
			continue
		}
		if e != nil {
			return nil, BackupManifest{}, e
		}
		a.Files[name] = data
	}
	for _, sub := range backupDirs {
		entries, e := os.ReadDir(filepath.Join(dir, sub))
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return nil, BackupManifest{}, e
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			name := sub + "/" + entry.Name()
			data, e := readStateFile(dir, name)
			if e != nil {
				return nil, BackupManifest{}, e
			}
			a.Files[name] = data
		}
	}
	b, node, e := archiveRuntime(a.Files)
	if e != nil {
		return nil, BackupManifest{}, e
	}
	if e = runtimeConsistent(b, node); e != nil {
		return nil, BackupManifest{}, e
	}
	a.Manifest = manifestFor(b, now)
	for name := range a.Files {
		a.Manifest.Files = append(a.Manifest.Files, name)
	}
	sort.Strings(a.Manifest.Files)
	plain, e := json.Marshal(a)
	if e != nil {
		return nil, BackupManifest{}, e
	}
	defer clear(plain)
	sealed, e := sealPassword(password, plain)
	return sealed, a.Manifest, e
}

func manifestFor(b Bundle, now time.Time) BackupManifest {
	return BackupManifest{CreatedAt: now.Unix(), RootID: fmtID(b.Trust.Root.ID), IntermediateID: fmtID(b.Trust.Intermediate.ID), NodeID: fmtID(b.Node.ID), CRLNotBefore: b.Trust.CRL.NotBefore, Revoked: len(b.Trust.CRL.Scope) / 16}
}

func strictJSON(raw []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if e := d.Decode(v); e != nil {
		return e
	}
	if d.More() {
		return ErrHandshake
	}
	return nil
}

func archiveRuntime(files map[string][]byte) (Bundle, DiskIdentity, error) {
	var b Bundle
	var node DiskIdentity
	if e := strictJSON(files["runtime/bundle.json"], &b); e != nil {
		return b, node, fmt.Errorf("runtime/bundle.json: %w", e)
	}
	if e := strictJSON(files["runtime/node.json"], &node); e != nil {
		return b, node, fmt.Errorf("runtime/node.json: %w", e)
	}
	return b, node, nil
}

func openBackup(data []byte, password string) (backupArchive, error) {
	var a backupArchive
	plain, e := openPassword(password, data)
	if e != nil {
		return a, e
	}
	defer clear(plain)
	if e = strictJSON(plain, &a); e != nil {
		return a, e
	}
	for name := range a.Files {
		clean := filepath.ToSlash(filepath.Clean(name))
		allowed := false
		for _, f := range backupFiles {
			allowed = allowed || clean == f
		}
		for _, sub := range backupDirs {
			allowed = allowed || (strings.HasPrefix(clean, sub+"/") && strings.Count(clean, "/") == 1 && strings.HasSuffix(clean, ".json"))
		}
		if clean != name || !allowed {
			return a, fmt.Errorf("недопустимый путь в копии: %q", name)
		}
	}
	return a, nil
}

// VerifyBackup расшифровывает копию и проверяет ключи CA паролем PKI, ничего не записывая.
func VerifyBackup(data []byte, backupPassword, pkiPassword string, now time.Time) (BackupManifest, error) {
	a, e := openBackup(data, backupPassword)
	if e != nil {
		return BackupManifest{}, e
	}
	// Проверка в памяти: открытые ключи узла из копии не попадают во временные файлы.
	b, node, e := archiveRuntime(a.Files)
	if e != nil {
		return a.Manifest, e
	}
	_, _, e = checkState(b, node, a.Files["root.enc"], a.Files["intermediate.enc"], pkiPassword, now, true)
	return a.Manifest, e
}

func writeArchive(a backupArchive, target string) error {
	for _, sub := range append([]string{"runtime", "issuer-public"}, backupDirs...) {
		if e := os.MkdirAll(filepath.Join(target, sub), 0700); e != nil {
			return e
		}
	}
	for name, data := range a.Files {
		f, e := os.OpenFile(filepath.Join(target, filepath.FromSlash(name)), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			return e
		}
		_, e = f.Write(data)
		if e == nil {
			e = f.Sync()
		}
		if ce := f.Close(); e == nil {
			e = ce
		}
		if e != nil {
			return e
		}
	}
	return nil
}

// loadCheckedState проверяет, что корень, промежуточный CA, узел и bundle согласованы.
// allowExpiredCRL: восстановление допускает истёкший CRL, он будет переподписан.
func loadCheckedState(dir, password string, now time.Time, allowExpiredCRL bool) (root, intermediate *cert.Authority, b Bundle, e error) {
	if e = ReadPrivateJSON(filepath.Join(dir, "runtime", "bundle.json"), &b); e != nil {
		return
	}
	var node DiskIdentity
	if e = ReadPrivateJSON(filepath.Join(dir, "runtime", "node.json"), &node); e != nil {
		return
	}
	var rootRaw, intermediateRaw []byte
	if rootRaw, e = readStateFile(dir, "root.enc"); e != nil {
		return
	}
	if intermediateRaw, e = readStateFile(dir, "intermediate.enc"); e != nil {
		return
	}
	root, intermediate, e = checkState(b, node, rootRaw, intermediateRaw, password, now, allowExpiredCRL)
	return
}

func checkState(b Bundle, node DiskIdentity, rootRaw, intermediateRaw []byte, password string, now time.Time, allowExpiredCRL bool) (root, intermediate *cert.Authority, e error) {
	if root, e = DecodeAuthority(rootRaw, password); e != nil {
		return
	}
	if intermediate, e = DecodeAuthority(intermediateRaw, password); e != nil {
		return
	}
	if root.Certificate.ID != b.Trust.Root.ID || !bytes.Equal(root.Certificate.Public, b.Trust.Root.Public) {
		e = errors.New("root.enc не соответствует корню bundle")
		return
	}
	if intermediate.Certificate.ID != b.Trust.Intermediate.ID || !bytes.Equal(intermediate.Certificate.Public, b.Trust.Intermediate.Public) {
		e = errors.New("intermediate.enc не соответствует промежуточному CA bundle")
		return
	}
	if e = runtimeConsistent(b, node); e != nil {
		return
	}
	check := b.Trust
	if allowExpiredCRL {
		// Подпись CRL всё равно проверяется; срок — на момент выпуска.
		if e = cert.Verify(check.CRL, check.Root, time.Unix(check.CRL.NotBefore, 0)); e != nil {
			return
		}
		check.CRL.NotAfter = now.Add(time.Hour).Unix()
		if e = cert.Verify(check.Root, check.Root, now); e != nil {
			return
		}
		if e = cert.Verify(check.Intermediate, check.Root, now); e != nil {
			return
		}
		if check.Revoked(check.Intermediate.ID) || check.Revoked(b.Node.ID) {
			e = cert.ErrCertificate
		}
		return
	}
	e = b.Trust.VerifyLeaf(b.Node, cert.Node, now)
	return
}

// mergedCRL подписывает CRL с объединением отзывов. Время выпуска строго больше
// любого уже виденного, поэтому узлы, CA и клиенты не примут прежний список.
func mergedCRL(root *cert.Authority, trust cert.Trust, sources []cert.Trust, extra [][16]byte, now time.Time) (cert.Certificate, int, error) {
	seen := map[[16]byte]bool{}
	var ids []byte
	add := func(scope []byte) {
		for i := 0; i+16 <= len(scope); i += 16 {
			var id [16]byte
			copy(id[:], scope[i:i+16])
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id[:]...)
			}
		}
	}
	add(trust.CRL.Scope)
	base := len(seen)
	latest := trust.CRL.NotBefore
	for _, t := range sources {
		if !sameTrustAnchor(t, trust) {
			return cert.Certificate{}, 0, errors.New("CRL другого корня")
		}
		if e := cert.Verify(t.CRL, trust.Root, time.Unix(t.CRL.NotBefore, 0)); e != nil {
			return cert.Certificate{}, 0, fmt.Errorf("подпись дополнительного CRL: %w", e)
		}
		add(t.CRL.Scope)
		latest = max(latest, t.CRL.NotBefore)
	}
	for _, id := range extra {
		add(id[:])
	}
	notBefore := now.Add(-time.Minute).Unix()
	if notBefore <= latest {
		if latest+1 > now.Unix() {
			return cert.Certificate{}, 0, errors.New("известный CRL выпущен в будущем: проверьте часы")
		}
		notBefore = latest + 1
	}
	crl, e := root.Sign(cert.Certificate{Kind: cert.Revocations, NotBefore: notBefore, NotAfter: now.Add(7 * 24 * time.Hour).Unix(), Scope: ids})
	return crl, len(seen) - base, e
}

type RestoreReport struct {
	Manifest     BackupManifest
	AddedRevokes int
	Revoked      int
}

// RestoreBackup разворачивает копию в новый каталог. Отзывы не откатываются:
// CRL переподписывается с объединением отзывов копии и всех известных более новых bundle.
func RestoreBackup(data []byte, backupPassword, pkiPassword, target string, newer []Bundle, now time.Time) (RestoreReport, error) {
	var r RestoreReport
	a, e := openBackup(data, backupPassword)
	if e != nil {
		return r, e
	}
	r.Manifest = a.Manifest
	if e = os.Mkdir(target, 0700); e != nil {
		return r, e
	}
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(target)
		}
	}()
	if e = writeArchive(a, target); e != nil {
		return r, e
	}
	root, _, b, e := loadCheckedState(target, pkiPassword, now, true)
	if e != nil {
		return r, e
	}
	sources := make([]cert.Trust, 0, len(newer)+1)
	var published Bundle
	if ReadPrivateJSON(filepath.Join(target, "issuer-public", "bundle.json"), &published) == nil {
		sources = append(sources, published.Trust)
	}
	for _, n := range newer {
		sources = append(sources, n.Trust)
	}
	crl, added, e := mergedCRL(root, b.Trust, sources, nil, now)
	if e != nil {
		return r, e
	}
	b.Trust.CRL = crl
	if e = b.Trust.VerifyLeaf(b.Node, cert.Node, now); e != nil {
		return r, e
	}
	if e = ReplacePrivateJSON(filepath.Join(target, "runtime", "bundle.json"), b); e != nil {
		return r, e
	}
	if e = ReplacePrivateJSON(filepath.Join(target, "issuer-public", "bundle.json"), b); e != nil {
		return r, e
	}
	r.AddedRevokes, r.Revoked = added, len(crl.Scope)/16
	ok = true
	return r, nil
}

// replaceAuthority атомарно заменяет зашифрованный ключ CA (новый файл + rename).
func replaceAuthority(path, password string, a *cert.Authority) error {
	tmp := path + ".next"
	os.Remove(tmp)
	if e := SaveAuthority(tmp, password, a); e != nil {
		return e
	}
	if e := os.Rename(tmp, path); e != nil {
		os.Remove(tmp)
		return e
	}
	d, e := os.Open(filepath.Dir(path))
	if e != nil {
		return e
	}
	defer d.Close()
	return d.Sync()
}

// RenewAuthority продлевает сертификат корня или промежуточного CA с тем же ключом и ID.
// Клиенты принимают такое доверие при обычном продлении и обновлении CRL:
// корень закреплён по ID и ключу, а не по сроку.
func RenewAuthority(dir, password, which string, now time.Time) (cert.Certificate, error) {
	unlock, e := LockPKI(dir)
	if e != nil {
		return cert.Certificate{}, e
	}
	defer unlock()
	root, intermediate, b, e := loadCheckedState(dir, password, now, false)
	if e != nil {
		return cert.Certificate{}, e
	}
	var next cert.Certificate
	switch which {
	case "root":
		// NotBefore не меняется: выданные ранее сертификаты должны оставаться внутри срока издателя.
		c := root.Certificate
		c.NotAfter = now.Add(365 * 24 * time.Hour).Unix()
		if c.NotAfter <= root.Certificate.NotAfter {
			return c, errors.New("новый срок корня не дольше текущего")
		}
		signer := *root
		signer.Certificate.NotAfter = c.NotAfter
		if next, e = signer.Sign(c); e != nil {
			return next, e
		}
		root.Certificate = next
		b.Trust.Root = next
		if e = cert.Verify(b.Trust.Intermediate, next, now); e != nil {
			return next, e
		}
		if e = replaceAuthority(filepath.Join(dir, "root.enc"), password, root); e != nil {
			return next, e
		}
	case "intermediate":
		c := intermediate.Certificate
		c.NotAfter = min(now.Add(180*24*time.Hour).Unix(), root.Certificate.NotAfter)
		if c.NotAfter <= intermediate.Certificate.NotAfter {
			return c, errors.New("корень не позволяет продлить промежуточный CA: сначала продлите корень")
		}
		if next, e = root.Sign(c); e != nil {
			return next, e
		}
		intermediate.Certificate = next
		b.Trust.Intermediate = next
		if e = replaceAuthority(filepath.Join(dir, "intermediate.enc"), password, intermediate); e != nil {
			return next, e
		}
	default:
		return next, errors.New("ожидается root или intermediate")
	}
	// Новый CRL с прежними отзывами делает обновлённое доверие «более новым» для всех потребителей.
	if b.Trust.CRL, _, e = mergedCRL(root, b.Trust, nil, nil, now); e != nil {
		return next, e
	}
	if e = b.Trust.VerifyLeaf(b.Node, cert.Node, now); e != nil {
		return next, e
	}
	if e = ReplacePrivateJSON(filepath.Join(dir, "runtime", "bundle.json"), b); e != nil {
		return next, e
	}
	if _, e := os.Stat(filepath.Join(dir, "issuer-public")); e == nil {
		return next, ReplacePrivateJSON(filepath.Join(dir, "issuer-public", "bundle.json"), b)
	}
	return next, nil
}

type RotationReport struct {
	NewIntermediate string
	Reissued        int
	Skipped         int
}

// StageIntermediateRotation готовит полный новый каталог PKI с новым ключом
// промежуточного CA. Старый CA отзывается в CRL; узел и известные по журналам
// клиенты переподписываются с теми же ID, ключом, scope и сроком.
// Каталог не активируется: см. ActivateState.
func StageIntermediateRotation(dir, out, password string, now time.Time) (RotationReport, error) {
	var r RotationReport
	unlock, e := LockPKI(dir)
	if e != nil {
		return r, e
	}
	defer unlock()
	root, old, b, e := loadCheckedState(dir, password, now, false)
	if e != nil {
		return r, e
	}
	next, e := cert.NewAuthority(root, now)
	if e != nil {
		return r, fmt.Errorf("новый промежуточный CA не помещается в срок корня, сначала продлите корень: %w", e)
	}
	r.NewIntermediate = fmtID(next.Certificate.ID)
	trust := b.Trust
	trust.Intermediate = next.Certificate
	if trust.CRL, _, e = mergedCRL(root, b.Trust, nil, [][16]byte{old.Certificate.ID}, now); e != nil {
		return r, e
	}
	retired := b.Trust.Intermediate
	reissue := func(c cert.Certificate) (cert.Certificate, error) {
		return ReissueLeaf(next, trust, c, retired, now)
	}
	if b.Node, e = reissue(b.Node); e != nil {
		return r, fmt.Errorf("узел: %w", e)
	}
	b.Trust = trust
	var node DiskIdentity
	if e = ReadPrivateJSON(filepath.Join(dir, "runtime", "node.json"), &node); e != nil {
		return r, e
	}
	node.Certificate = b.Node
	if e = os.Mkdir(out, 0700); e != nil {
		return r, e
	}
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(out)
		}
	}()
	for _, sub := range append([]string{"runtime", "issuer-public", "reissued"}, backupDirs...) {
		if e = os.MkdirAll(filepath.Join(out, sub), 0700); e != nil {
			return r, e
		}
	}
	rootFile, e := readStateFile(dir, "root.enc")
	if e != nil {
		return r, e
	}
	if e = os.WriteFile(filepath.Join(out, "root.enc"), rootFile, 0600); e != nil {
		return r, e
	}
	if e = SaveAuthority(filepath.Join(out, "intermediate.enc"), password, next); e != nil {
		return r, e
	}
	if e = WritePrivateJSON(filepath.Join(out, "retired", "intermediate-"+fmtID(old.Certificate.ID)+".json"), old.Certificate); e != nil {
		return r, e
	}
	previousRetired, _ := os.ReadDir(filepath.Join(dir, "retired"))
	for _, entry := range previousRetired {
		data, e := readStateFile(dir, "retired/"+entry.Name())
		if e == nil {
			e = os.WriteFile(filepath.Join(out, "retired", entry.Name()), data, 0600)
		}
		if e != nil && !os.IsExist(e) {
			return r, e
		}
	}
	public := b
	for _, sub := range []string{"issued", "enrollments"} {
		entries, _ := os.ReadDir(filepath.Join(dir, sub))
		for _, entry := range entries {
			name := sub + "/" + entry.Name()
			if entry.Name() == "trust.json" {
				data, e := readStateFile(dir, name)
				if e != nil {
					return r, e
				}
				if e = os.WriteFile(filepath.Join(out, name), data, 0600); e != nil {
					return r, e
				}
				continue
			}
			var c cert.Certificate
			if entry.IsDir() || ReadPrivateJSON(filepath.Join(dir, name), &c) != nil || c.Kind != cert.Client {
				continue
			}
			fresh, e := reissue(c)
			if e != nil {
				r.Skipped++ // отозван, истёк или не нашего CA: перевыпуск не нужен
				continue
			}
			if e = WritePrivateJSON(filepath.Join(out, name), fresh); e != nil {
				return r, e
			}
			id := fmtID(fresh.ID)
			if _, e = os.Stat(filepath.Join(out, "reissued", id+".cert.json")); e == nil {
				continue
			}
			if e = WritePrivateJSON(filepath.Join(out, "reissued", id+".cert.json"), fresh); e != nil {
				return r, e
			}
			if e = WritePrivateJSON(filepath.Join(out, "reissued", id+".state.json"), PlatformState{Bundle: public, Certificate: fresh}); e != nil {
				return r, e
			}
			r.Reissued++
		}
	}
	if e = WritePrivateJSON(filepath.Join(out, "runtime", "node.json"), node); e != nil {
		return r, e
	}
	if e = WritePrivateJSON(filepath.Join(out, "runtime", "bundle.json"), b); e != nil {
		return r, e
	}
	if e = WritePrivateJSON(filepath.Join(out, "issuer-public", "bundle.json"), b); e != nil {
		return r, e
	}
	ok = true
	return r, nil
}

// ReissueLeaf переподписывает лист, выданный прежним (retired) промежуточным CA:
// ID, ключ, роль, scope и срок сохраняются; отзыв и истечение не обходятся.
func ReissueLeaf(a *cert.Authority, trust cert.Trust, old, retired cert.Certificate, now time.Time) (cert.Certificate, error) {
	if old.Issuer != retired.ID || (old.Kind != cert.Client && old.Kind != cert.Node) || trust.Revoked(old.ID) || old.NotAfter <= now.Add(time.Hour).Unix() {
		return cert.Certificate{}, ErrRenewal
	}
	if e := cert.Verify(old, retired, time.Unix(min(now.Unix(), old.NotAfter-1, retired.NotAfter-1), 0)); e != nil {
		return cert.Certificate{}, e
	}
	c := old
	c.NotBefore = max(now.Add(-time.Minute).Unix(), a.Certificate.NotBefore)
	c.NotAfter = min(old.NotAfter, a.Certificate.NotAfter)
	c, e := a.Sign(c)
	if e == nil {
		e = trust.VerifyLeaf(c, c.Kind, now)
	}
	return c, e
}

// RetiredIntermediate ищет публичный сертификат прежнего промежуточного CA.
func RetiredIntermediate(dir string, id [16]byte) (cert.Certificate, error) {
	var c cert.Certificate
	e := ReadPrivateJSON(filepath.Join(dir, "retired", "intermediate-"+fmtID(id)+".json"), &c)
	if e == nil && (c.Kind != cert.Intermediate || c.ID != id) {
		e = ErrRenewal
	}
	return c, e
}

// ActivateRuntime согласованно переключает runtime узла на подготовленный каталог
// (rotate-node, rollback-node). CRL берётся самый новый из текущего и подготовленного,
// поэтому отзывы, сделанные после подготовки, не теряются. Публичная копия CA
// обновляется тем же bundle. Возвращает каталог прежнего runtime.
func ActivateRuntime(dir, next string, now time.Time) (string, error) {
	unlock, e := LockPKI(dir)
	if e != nil {
		return "", e
	}
	defer unlock()
	var current, staged Bundle
	if e = ReadPrivateJSON(filepath.Join(dir, "runtime", "bundle.json"), &current); e != nil {
		return "", e
	}
	if e = ReadPrivateJSON(filepath.Join(next, "bundle.json"), &staged); e != nil {
		return "", e
	}
	var node DiskIdentity
	if e = ReadPrivateJSON(filepath.Join(next, "node.json"), &node); e != nil {
		return "", e
	}
	if !sameTrustAnchor(current.Trust, staged.Trust) || current.Node.ID != staged.Node.ID || current.Node.Roles != staged.Node.Roles || current.Trust.Intermediate.ID != staged.Trust.Intermediate.ID {
		return "", errors.New("подготовленный runtime относится к другому корню, CA или узлу")
	}
	keepRenewedAuthorities(current.Trust, &staged.Trust)
	if current.Trust.CRL.NotBefore > staged.Trust.CRL.NotBefore {
		staged.Trust.CRL = current.Trust.CRL
	}
	if e = staged.Trust.VerifyLeaf(staged.Node, cert.Node, now); e != nil {
		return "", e
	}
	if e = runtimeConsistent(staged, node); e != nil {
		return "", e
	}
	if e = ReplacePrivateJSON(filepath.Join(next, "bundle.json"), staged); e != nil {
		return "", e
	}
	previous := filepath.Join(dir, fmt.Sprintf("runtime.previous-%d", now.Unix()))
	if e = os.Rename(filepath.Join(dir, "runtime"), previous); e != nil {
		return "", e
	}
	if e = os.Rename(next, filepath.Join(dir, "runtime")); e != nil {
		if back := os.Rename(previous, filepath.Join(dir, "runtime")); back != nil {
			return "", fmt.Errorf("%v; возврат прежнего runtime: %v", e, back)
		}
		return "", e
	}
	if _, e = os.Stat(filepath.Join(dir, "issuer-public")); e == nil {
		if e = ReplacePrivateJSON(filepath.Join(dir, "issuer-public", "bundle.json"), staged); e != nil {
			return previous, e
		}
	}
	return previous, nil
}

// keepRenewedAuthorities: renew-root/renew-intermediate после подготовки продлевают
// сертификат того же ключа; подготовленный каталог не должен вернуть прежний срок.
func keepRenewedAuthorities(current cert.Trust, staged *cert.Trust) bool {
	changed := false
	if current.Root.ID == staged.Root.ID && bytes.Equal(current.Root.Public, staged.Root.Public) && current.Root.NotAfter > staged.Root.NotAfter {
		staged.Root, changed = current.Root, true
	}
	if current.Intermediate.ID == staged.Intermediate.ID && bytes.Equal(current.Intermediate.Public, staged.Intermediate.Public) && current.Intermediate.NotAfter > staged.Intermediate.NotAfter {
		staged.Intermediate, changed = current.Intermediate, true
	}
	return changed
}

// copyStateFile атомарно заменяет файл каталога PKI содержимым подготовленного.
func copyStateFile(from, dir, name string) error {
	data, e := readStateFile(from, name)
	if e != nil {
		return e
	}
	target := filepath.Join(dir, filepath.FromSlash(name))
	if e = os.MkdirAll(filepath.Dir(target), 0700); e != nil {
		return e
	}
	tmp := target + ".next"
	os.Remove(tmp)
	f, e := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return e
	}
	_, e = f.Write(data)
	if e == nil {
		e = f.Sync()
	}
	if ce := f.Close(); e == nil {
		e = ce
	}
	if e == nil {
		e = os.Rename(tmp, target)
	}
	if e != nil {
		os.Remove(tmp)
	}
	return e
}

// ActivateState переносит в рабочий каталог PKI результат StageIntermediateRotation.
// Переносятся только управляемые файлы: env, сокет CA и статусы остаются на месте.
// Подготовленный каталог не изменяется, кроме CRL, поэтому активацию можно повторить.
// Если после подготовки отзывались ID, они добавляются в новый CRL.
func ActivateState(dir, next, password string, now time.Time) (string, error) {
	unlock, e := LockPKI(dir)
	if e != nil {
		return "", e
	}
	defer unlock()
	var current Bundle
	if e = ReadPrivateJSON(filepath.Join(dir, "runtime", "bundle.json"), &current); e != nil {
		return "", e
	}
	root, nextCA, staged, e := loadCheckedState(next, password, now, false)
	if e != nil {
		return "", fmt.Errorf("подготовленный каталог: %w", e)
	}
	if !sameTrustAnchor(current.Trust, staged.Trust) || current.Node.ID != staged.Node.ID {
		return "", errors.New("подготовленный каталог относится к другому корню или узлу")
	}
	changed := keepRenewedAuthorities(current.Trust, &staged.Trust)
	if current.Trust.CRL.NotBefore >= staged.Trust.CRL.NotBefore {
		if staged.Trust.CRL, _, e = mergedCRL(root, staged.Trust, []cert.Trust{current.Trust}, nil, now); e != nil {
			return "", e
		}
		changed = true
	}
	if changed {
		if e = staged.Trust.VerifyLeaf(staged.Node, cert.Node, now); e != nil {
			return "", e
		}
		for _, name := range []string{"runtime/bundle.json", "issuer-public/bundle.json"} {
			if e = ReplacePrivateJSON(filepath.Join(next, filepath.FromSlash(name)), staged); e != nil {
				return "", e
			}
		}
	}
	// Порядок: публичные журналы и retired, затем ключ CA, затем runtime и копия для CA.
	// Сбой посередине обнаруживает InspectPKI; повтор активации доводит перенос до конца.
	for _, sub := range append([]string{"reissued"}, backupDirs...) {
		entries, _ := os.ReadDir(filepath.Join(next, sub))
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			if e = copyStateFile(next, dir, sub+"/"+entry.Name()); e != nil {
				return "", e
			}
		}
	}
	// Клиенты, выпущенные прежним CA после подготовки, переподписываются здесь же.
	if current.Trust.Intermediate.ID != staged.Trust.Intermediate.ID {
		for _, sub := range []string{"issued", "enrollments"} {
			entries, _ := os.ReadDir(filepath.Join(dir, sub))
			for _, entry := range entries {
				var c cert.Certificate
				path := filepath.Join(dir, sub, entry.Name())
				if entry.IsDir() || entry.Name() == "trust.json" || ReadPrivateJSON(path, &c) != nil || c.Kind != cert.Client || c.Issuer != current.Trust.Intermediate.ID {
					continue
				}
				fresh, e := ReissueLeaf(nextCA, staged.Trust, c, current.Trust.Intermediate, now)
				if e != nil {
					continue // отозван или истекает
				}
				id := fmtID(fresh.ID)
				for _, w := range []struct {
					path string
					v    any
				}{{path, fresh}, {filepath.Join(dir, "reissued", id+".cert.json"), fresh}, {filepath.Join(dir, "reissued", id+".state.json"), PlatformState{Bundle: staged, Certificate: fresh}}} {
					if e = os.MkdirAll(filepath.Dir(w.path), 0700); e == nil {
						e = ReplacePrivateJSON(w.path, w.v)
					}
					if e != nil {
						return "", e
					}
				}
			}
		}
	}
	if e = copyStateFile(next, dir, "intermediate.enc"); e != nil {
		return "", e
	}
	staging := filepath.Join(dir, "runtime.next")
	os.RemoveAll(staging)
	if e = os.Mkdir(staging, 0700); e != nil {
		return "", e
	}
	for _, name := range []string{"bundle.json", "node.json"} {
		if e = copyStateFile(filepath.Join(next, "runtime"), staging, name); e != nil {
			return "", e
		}
	}
	previous := filepath.Join(dir, fmt.Sprintf("runtime.previous-%d", now.Unix()))
	if e = os.Rename(filepath.Join(dir, "runtime"), previous); e != nil {
		return "", e
	}
	if e = os.Rename(staging, filepath.Join(dir, "runtime")); e != nil {
		if back := os.Rename(previous, filepath.Join(dir, "runtime")); back != nil {
			return "", fmt.Errorf("%v; возврат прежнего runtime: %v", e, back)
		}
		return "", e
	}
	if e = copyStateFile(next, dir, "issuer-public/bundle.json"); e != nil {
		return previous, e
	}
	return previous, nil
}
