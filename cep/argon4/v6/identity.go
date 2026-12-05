package v6

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mlkem"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"time"

	"cep/argon4/cert"
	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"golang.org/x/crypto/argon2"
)

// DiskIdentity — Linux-хранилище ключа устройства с режимом 0600.
// На мобильных ОС Signer должен предоставляться аппаратным хранилищем.
type DiskIdentity struct {
	Certificate       cert.Certificate
	X25519, KEM, P256 []byte
}
type Bundle struct {
	Trust   cert.Trust
	Node    cert.Certificate
	Cover   CoverKind
	Limits  EpochLimits
	MaxWire int
}

func (b Bundle) Policy(password string) HandshakePolicy {
	return HandshakePolicy{Trust: b.Trust, Node: b.Node, PasswordKey: PasswordKey(password, b.Node.ID), Cover: b.Cover, Limits: b.Limits, MaxWire: b.MaxWire}
}

func (d DiskIdentity) NodeIdentity() (NodeIdentity, error) {
	x, e := ecdh.X25519().NewPrivateKey(d.X25519)
	if e != nil {
		return NodeIdentity{}, e
	}
	k, e := mlkem.NewDecapsulationKey768(d.KEM)
	return NodeIdentity{Certificate: d.Certificate, X25519: x, KEM: k}, e
}

func (d DiskIdentity) DeviceIdentity() (DeviceIdentity, error) {
	if len(d.P256) != 32 {
		return DeviceIdentity{}, ErrHandshake
	}
	n := new(big.Int).SetBytes(d.P256)
	if n.Sign() <= 0 || n.Cmp(elliptic.P256().Params().N) >= 0 {
		return DeviceIdentity{}, ErrHandshake
	}
	x, y := elliptic.P256().ScalarBaseMult(d.P256)
	return DeviceIdentity{Certificate: d.Certificate, Signer: &ecdsa.PrivateKey{PublicKey: ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}, D: n}}, nil
}

func NewNode(a *cert.Authority, now time.Time) (DiskIdentity, error) {
	x, e := ecdh.X25519().GenerateKey(rand.Reader)
	if e != nil {
		return DiskIdentity{}, e
	}
	k, e := mlkem.GenerateKey768()
	if e != nil {
		return DiskIdentity{}, e
	}
	c, e := a.Sign(cert.Certificate{Kind: cert.Node, Roles: cert.RoleExit, NotBefore: now.Add(-time.Minute).Unix(), NotAfter: now.Add(90 * 24 * time.Hour).Unix(), Public: append(x.PublicKey().Bytes(), k.EncapsulationKey().Bytes()...)})
	return DiskIdentity{Certificate: c, X25519: x.Bytes(), KEM: k.Bytes()}, e
}

func NewDevice(a *cert.Authority, node cert.Certificate, now time.Time) (DiskIdentity, error) {
	k, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if e != nil {
		return DiskIdentity{}, e
	}
	c, e := a.Sign(cert.Certificate{Kind: cert.Client, NotBefore: now.Add(-time.Minute).Unix(), NotAfter: now.Add(30 * 24 * time.Hour).Unix(), Public: elliptic.Marshal(elliptic.P256(), k.X, k.Y), Scope: node.ID[:]})
	d := make([]byte, 32)
	k.D.FillBytes(d)
	return DiskIdentity{Certificate: c, P256: d}, e
}

func WritePrivateJSON(path string, v any) error {
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	defer clear(b)
	f, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return e
	}
	_, e = f.Write(b)
	ce := f.Close()
	if e != nil {
		return e
	}
	return ce
}

func ReadPrivateJSON(path string, v any) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil {
		return e
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 256*1024 {
		return errors.New("файл ключа должен быть обычным файлом 0600, не более 256 КиБ")
	}
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if e := dec.Decode(v); e != nil {
		return e
	}
	if e := dec.Decode(new(any)); e != io.EOF {
		return ErrHandshake
	}
	return nil
}

type authorityDisk struct {
	Certificate cert.Certificate
	Ed, PQ      []byte
}

func SaveAuthority(path, password string, a *cert.Authority) error {
	b, e := json.Marshal(authorityDisk{a.Certificate, a.Ed, a.PQ.Bytes()})
	if e != nil {
		return e
	}
	defer clear(b)
	salt := make([]byte, 32)
	if _, e = rand.Read(salt); e != nil {
		return e
	}
	key := argon2.IDKey([]byte(password), salt, 3, 64*1024, 2, 32)
	defer clear(key)
	block, e := aes.NewCipher(key)
	if e != nil {
		return e
	}
	gcm, e := cipher.NewGCM(block)
	if e != nil {
		return e
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, e = rand.Read(nonce); e != nil {
		return e
	}
	out := append(append([]byte("A6CA1"), salt...), nonce...)
	out = gcm.Seal(out, nonce, b, []byte("argon6-authority"))
	f, e := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	_, e = f.Write(out)
	ce := f.Close()
	if e != nil {
		return e
	}
	return ce
}

func LoadAuthority(path, password string) (*cert.Authority, error) {
	st, e := os.Stat(path)
	if e != nil {
		return nil, e
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 32768 {
		return nil, ErrHandshake
	}
	b, e := os.ReadFile(path)
	if e != nil {
		return nil, e
	}
	return DecodeAuthority(b, password)
}

// DecodeAuthority расшифровывает ключ CA из байтов, не касаясь диска.
func DecodeAuthority(b []byte, password string) (*cert.Authority, error) {
	if len(b) > 32768 || len(b) < 5+32+12+16 || string(b[:5]) != "A6CA1" {
		return nil, ErrHandshake
	}
	key := argon2.IDKey([]byte(password), b[5:37], 3, 64*1024, 2, 32)
	defer clear(key)
	block, e := aes.NewCipher(key)
	if e != nil {
		return nil, e
	}
	gcm, e := cipher.NewGCM(block)
	if e != nil {
		return nil, e
	}
	plain, e := gcm.Open(nil, b[37:49], b[49:], []byte("argon6-authority"))
	if e != nil {
		return nil, ErrHandshake
	}
	defer clear(plain)
	var d authorityDisk
	if e = json.Unmarshal(plain, &d); e != nil {
		return nil, e
	}
	if len(d.Ed) != ed25519.PrivateKeySize {
		return nil, ErrHandshake
	}
	var pq mldsa65.PrivateKey
	if e = pq.UnmarshalBinary(d.PQ); e != nil {
		return nil, e
	}
	return &cert.Authority{Certificate: d.Certificate, Ed: ed25519.PrivateKey(d.Ed), PQ: &pq}, nil
}

// Bootstrap создаёт отдельную PKI. Повторный запуск не перезаписывает существующие ключи.
func Bootstrap(dir, password string) error {
	if len(password) < 16 {
		return errors.New("для инициализации требуется пароль не короче 16 байт")
	}
	if e := os.Mkdir(dir, 0700); e != nil {
		return e
	}
	if e := os.Mkdir(filepath.Join(dir, "runtime"), 0700); e != nil {
		return e
	}
	now := time.Now()
	root, e := cert.NewAuthority(nil, now)
	if e != nil {
		return e
	}
	intermediate, e := cert.NewAuthority(root, now)
	if e != nil {
		return e
	}
	node, e := NewNode(intermediate, now)
	if e != nil {
		return e
	}
	device, e := NewDevice(intermediate, node.Certificate, now)
	if e != nil {
		return e
	}
	crl, e := root.Sign(cert.Certificate{Kind: cert.Revocations, NotBefore: now.Add(-time.Minute).Unix(), NotAfter: now.Add(7 * 24 * time.Hour).Unix()})
	if e != nil {
		return e
	}
	b := Bundle{Trust: cert.Trust{Root: root.Certificate, Intermediate: intermediate.Certificate, CRL: crl}, Node: node.Certificate, Cover: CoverTorrent, MaxWire: 1400, Limits: EpochLimits{MaxBytes: 1 << 30, RefreshBytes: 768 << 20, MaxAge: 30 * time.Minute, RefreshAge: 20 * time.Minute}}
	for name, value := range map[string]any{"runtime/bundle.json": b, "runtime/node.json": node, "probe-device.json": device} {
		if e = WritePrivateJSON(filepath.Join(dir, name), value); e != nil {
			return e
		}
	}
	if e = SaveAuthority(filepath.Join(dir, "root.enc"), password, root); e != nil {
		return e
	}
	return SaveAuthority(filepath.Join(dir, "intermediate.enc"), password, intermediate)
}
