// Package cert реализует ограниченный бинарный формат сертификатов Argon6.
// Обе подписи обязательны; разбор не использует ASN.1 и не доверяет полям до проверки.
package cert

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
)

const (
	Root         byte = 1
	Intermediate byte = 2
	Node         byte = 3
	Client       byte = 4
	Revocations  byte = 5
	RoleEntry    byte = 1
	RoleRelay    byte = 2
	RoleExit     byte = 4
	MaxSize           = 32768
)

var ErrCertificate = errors.New("недействительный сертификат Argon6")

type Certificate struct {
	Kind, Roles         byte
	ID, Issuer          [16]byte
	NotBefore, NotAfter int64
	// Public содержит ключи CA, X25519+ML-KEM узла либо P-256 устройства.
	Public []byte
	// Scope для клиента — ID разрешённого узла, для CRL — список ID.
	Scope                    []byte
	EdSignature, PQSignature []byte
}

type Authority struct {
	Certificate Certificate
	Ed          ed25519.PrivateKey
	PQ          *mldsa65.PrivateKey
}

func (c Certificate) body() ([]byte, error) {
	if c.Kind < Root || c.Kind > Revocations || len(c.Public) > 4096 || len(c.Scope) > 16384 || c.ID == [16]byte{} || c.NotAfter <= c.NotBefore {
		return nil, ErrCertificate
	}
	b := []byte{6, c.Kind, c.Roles}
	b = append(b, c.ID[:]...)
	b = append(b, c.Issuer[:]...)
	b = binary.BigEndian.AppendUint64(b, uint64(c.NotBefore))
	b = binary.BigEndian.AppendUint64(b, uint64(c.NotAfter))
	for _, p := range [][]byte{c.Public, c.Scope} {
		b = binary.BigEndian.AppendUint16(b, uint16(len(p)))
		b = append(b, p...)
	}
	return b, nil
}

func (c Certificate) MarshalBinary() ([]byte, error) {
	b, e := c.body()
	if e != nil {
		return nil, e
	}
	if len(c.EdSignature) != ed25519.SignatureSize || len(c.PQSignature) != mldsa65.SignatureSize {
		return nil, ErrCertificate
	}
	b = append(b, c.EdSignature...)
	return append(b, c.PQSignature...), nil
}

func Parse(b []byte) (Certificate, error) {
	var c Certificate
	if len(b) < 55+ed25519.SignatureSize+mldsa65.SignatureSize || len(b) > MaxSize || b[0] != 6 {
		return c, ErrCertificate
	}
	c.Kind, c.Roles = b[1], b[2]
	copy(c.ID[:], b[3:19])
	copy(c.Issuer[:], b[19:35])
	c.NotBefore = int64(binary.BigEndian.Uint64(b[35:43]))
	c.NotAfter = int64(binary.BigEndian.Uint64(b[43:51]))
	pos := 51
	for _, dst := range []*[]byte{&c.Public, &c.Scope} {
		if pos+2 > len(b) {
			return Certificate{}, ErrCertificate
		}
		n := int(binary.BigEndian.Uint16(b[pos:]))
		pos += 2
		if n > len(b)-pos {
			return Certificate{}, ErrCertificate
		}
		*dst = bytes.Clone(b[pos : pos+n])
		pos += n
	}
	if len(b)-pos != ed25519.SignatureSize+mldsa65.SignatureSize {
		return Certificate{}, ErrCertificate
	}
	c.EdSignature = bytes.Clone(b[pos : pos+ed25519.SignatureSize])
	c.PQSignature = bytes.Clone(b[pos+ed25519.SignatureSize:])
	if _, e := c.body(); e != nil {
		return Certificate{}, e
	}
	return c, nil
}

func NewAuthority(parent *Authority, now time.Time) (*Authority, error) {
	ep, es, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		return nil, e
	}
	pp, ps, e := mldsa65.GenerateKey(rand.Reader)
	if e != nil {
		return nil, e
	}
	a := &Authority{Ed: es, PQ: ps}
	c := Certificate{Kind: Root, NotBefore: now.Add(-time.Minute).Unix(), NotAfter: now.Add(365 * 24 * time.Hour).Unix(), Public: append(ep, pp.Bytes()...)}
	if _, e = rand.Read(c.ID[:]); e != nil {
		return nil, e
	}
	if parent == nil {
		c.Issuer = c.ID
		a.Certificate = c
		c, e = a.Sign(c)
	} else {
		c.Kind = Intermediate
		c.NotAfter = now.Add(180 * 24 * time.Hour).Unix()
		c, e = parent.Sign(c)
	}
	a.Certificate = c
	return a, e
}

func (a *Authority) Sign(c Certificate) (Certificate, error) {
	c.Issuer = a.Certificate.ID
	if c.ID == [16]byte{} {
		if _, e := rand.Read(c.ID[:]); e != nil {
			return Certificate{}, e
		}
	}
	if c.NotBefore < a.Certificate.NotBefore || c.NotAfter > a.Certificate.NotAfter {
		return Certificate{}, ErrCertificate
	}
	b, e := c.body()
	if e != nil {
		return Certificate{}, e
	}
	c.EdSignature = ed25519.Sign(a.Ed, b)
	c.PQSignature = make([]byte, mldsa65.SignatureSize)
	if e = mldsa65.SignTo(a.PQ, b, []byte("argon6-certificate"), true, c.PQSignature); e != nil {
		return Certificate{}, e
	}
	return c, nil
}

func Verify(c, issuer Certificate, now time.Time) error {
	if issuer.Kind != Root && issuer.Kind != Intermediate {
		return ErrCertificate
	}
	if c.Issuer != issuer.ID || now.Unix() < c.NotBefore || now.Unix() >= c.NotAfter || c.NotBefore < issuer.NotBefore || c.NotAfter > issuer.NotAfter || len(issuer.Public) != 32+mldsa65.PublicKeySize {
		return ErrCertificate
	}
	b, e := c.body()
	if e != nil {
		return e
	}
	if !ed25519.Verify(issuer.Public[:32], b, c.EdSignature) {
		return ErrCertificate
	}
	var pk mldsa65.PublicKey
	if e = pk.UnmarshalBinary(issuer.Public[32:]); e != nil || !mldsa65.Verify(&pk, b, []byte("argon6-certificate"), c.PQSignature) {
		return ErrCertificate
	}
	return nil
}

// Trust проверяет цепочку фиксированной глубины и свежий подписанный CRL.
// Пустой либо просроченный CRL не означает разрешение доступа.
type Trust struct{ Root, Intermediate, CRL Certificate }

func (t Trust) Validate(now time.Time) error {
	if t.Root.Kind != Root || t.Root.Issuer != t.Root.ID || t.Intermediate.Kind != Intermediate || t.CRL.Kind != Revocations || len(t.CRL.Scope)%16 != 0 || len(t.CRL.Public) != 0 {
		return ErrCertificate
	}
	if e := Verify(t.Root, t.Root, now); e != nil {
		return e
	}
	if e := Verify(t.Intermediate, t.Root, now); e != nil {
		return e
	}
	if e := Verify(t.CRL, t.Root, now); e != nil {
		return e
	}
	if t.Revoked(t.Intermediate.ID) {
		return ErrCertificate
	}
	return nil
}

func (t Trust) Revoked(id [16]byte) bool {
	for i := 0; i+16 <= len(t.CRL.Scope); i += 16 {
		if bytes.Equal(id[:], t.CRL.Scope[i:i+16]) {
			return true
		}
	}
	return false
}

func (t Trust) VerifyLeaf(c Certificate, kind byte, now time.Time) error {
	if e := t.Validate(now); e != nil {
		return e
	}
	if c.Kind != kind || t.Revoked(c.ID) {
		return ErrCertificate
	}
	if kind == Node && (len(c.Public) != 32+1184 || c.Roles == 0 || c.Roles & ^byte(7) != 0 || c.NotAfter-c.NotBefore > int64((90*24*time.Hour+time.Minute)/time.Second)) {
		return ErrCertificate
	}
	if kind == Client && (len(c.Public) != 65 || len(c.Scope) != 16 || c.Roles != 0 || c.NotAfter-c.NotBefore > int64((30*24*time.Hour+time.Minute)/time.Second)) {
		return ErrCertificate
	}
	return Verify(c, t.Intermediate, now)
}
