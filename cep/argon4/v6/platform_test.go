package v6

import (
	"bytes"
	"cep/argon4/cert"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

type memoryDevice struct {
	public []byte
	sign   func([]byte) ([]byte, error)
	state  []byte
	calls  int
}

func (m *memoryDevice) PublicKey(string) ([]byte, error) { return bytes.Clone(m.public), nil }
func (m *memoryDevice) SignDigest(_ string, digest []byte) ([]byte, error) {
	m.calls++
	return m.sign(digest)
}
func (m *memoryDevice) LoadState(string) ([]byte, error) { return bytes.Clone(m.state), nil }
func (m *memoryDevice) SaveState(_ string, data []byte) error {
	m.state = bytes.Clone(data)
	return nil
}
func memoryKey(t *testing.T) *memoryDevice {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &memoryDevice{public: elliptic.Marshal(elliptic.P256(), key.X, key.Y), sign: func(digest []byte) ([]byte, error) { return ecdsa.SignASN1(rand.Reader, key, digest) }}
}
func TestPlatformEnrollmentPinsTrustAndDoesNotTransferPrivateKey(t *testing.T) {
	f := lifecycleSetup(t)
	f.bundle.Cover = CoverVideo
	f.bundle.MaxWire = 576
	f.bundle.Limits = EpochLimits{MaxBytes: 1 << 30, RefreshBytes: 1 << 29, MaxAge: time.Hour, RefreshAge: 30 * time.Minute}
	hardware := memoryKey(t)
	request, err := NewEnrollment(hardware, "profile", f.bundle, f.now)
	if err != nil {
		t.Fatal(err)
	}
	journal := t.TempDir()
	// Подписанный собственным ключом запрос на чужой ID не принимается.
	stolen := request
	stolen.ID[0] ^= 1
	digest := enrollmentDigest(stolen)
	if stolen.Signature, err = hardware.sign(digest[:]); err != nil {
		t.Fatal(err)
	}
	if _, err = IssueEnrollment(f.ca, f.bundle, stolen, journal, f.now); err == nil {
		t.Fatal("foreign certificate ID accepted")
	}
	// Ручная передача оператору: сутки — норма, больше недели — понятный отказ.
	if _, err = IssueEnrollment(f.ca, f.bundle, request, t.TempDir(), f.now.Add(EnrollmentMaxAge+time.Minute)); !errors.Is(err, ErrEnrollmentExpired) {
		t.Fatal("stale enrollment: ", err)
	}
	if _, err = IssueEnrollment(f.ca, f.bundle, request, t.TempDir(), f.now.Add(2*time.Hour)); err != nil {
		t.Fatal("enrollment older than 30 minutes: ", err)
	}
	issued, err := IssueEnrollment(f.ca, f.bundle, request, journal, f.now)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := IssueEnrollment(f.ca, f.bundle, request, journal, f.now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	first, _ := json.Marshal(issued.Certificate)
	second, _ := json.Marshal(retry.Certificate)
	if !bytes.Equal(first, second) {
		t.Fatal("enrollment retry changed certificate")
	}
	raw, _ := json.Marshal(issued)
	if err = ImportPlatformState(hardware, "profile", raw); err != nil {
		t.Fatal(err)
	}
	cloned := memoryKey(t)
	cloned.state = bytes.Clone(hardware.state)
	if err = ImportPlatformState(cloned, "profile", raw); err == nil {
		t.Fatal("profile copy accepted without original key")
	}
	signer, err := PlatformSigner(hardware, "profile")
	if err != nil {
		t.Fatal(err)
	}
	identity := DeviceIdentity{issued.Certificate, signer}
	if err = ValidateClientState(f.bundle.Policy("password"), identity); err != nil {
		t.Fatal(err)
	}
	proof, err := NewRenewalRequest(identity, [32]byte{1}, f.now)
	if err != nil {
		t.Fatal(err)
	}
	if err = VerifyRenewal(proof, f.bundle.Trust, f.bundle.Node, f.now); err != nil {
		t.Fatal(err)
	}
	if hardware.calls < 2 {
		t.Fatal("native signer not called")
	}
	before := bytes.Clone(hardware.state)
	shape := issued
	shape.Bundle.MaxWire = 0
	if bad, _ := json.Marshal(shape); ImportPlatformState(hardware, "profile", bad) == nil {
		t.Fatal("invalid bundle shape accepted")
	}
	tampered := issued
	tampered.Bundle.Trust.Root.ID[0] ^= 1
	bad, _ := json.Marshal(tampered)
	if ImportPlatformState(hardware, "profile", bad) == nil || !bytes.Equal(before, hardware.state) {
		t.Fatal("trust substitution accepted")
	}
	f.bundle.Trust.CRL, err = f.root.Sign(cert.Certificate{Kind: cert.Revocations, NotBefore: f.now.Unix(), NotAfter: f.now.Add(time.Hour).Unix(), Scope: issued.Certificate.ID[:]})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = IssueEnrollment(f.ca, f.bundle, request, journal, f.now); err == nil {
		t.Fatal("revoked replay accepted")
	}
}
func TestPlatformSignerRejectsMalformedSignature(t *testing.T) {
	hardware := memoryKey(t)
	hardware.sign = func([]byte) ([]byte, error) { return []byte{1, 2, 3}, nil }
	signer, err := PlatformSigner(hardware, "profile")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = signDeviceProof(signer, make([]byte, 32)); err == nil {
		t.Fatal("malformed signature accepted")
	}
}
