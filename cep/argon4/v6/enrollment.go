package v6

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"cep/argon4/cert"
)

// EnrollmentRequest — публичный запрос с доказательством владения аппаратным ключом.
// Выпуск требует отдельной административной авторизации, запрос не является разрешением.
type EnrollmentRequest struct {
	ID, NodeID [16]byte
	RootHash   [32]byte
	Public     []byte
	IssuedAt   int64
	Signature  []byte
}

// EnrollmentID выводится из публичного ключа: устройство не может занять чужой ID,
// а журналы продления и отзыв однозначно относятся к одному аппаратному ключу.
func EnrollmentID(public []byte) [16]byte {
	sum := sha256.Sum256(append([]byte("argon6-enrollment-id-v1/"), public...))
	var id [16]byte
	copy(id[:], sum[:16])
	return id
}

func enrollmentDigest(r EnrollmentRequest) [32]byte {
	r.Signature = nil
	b, _ := json.Marshal(r)
	return sha256.Sum256(append([]byte("argon6-enrollment-v1/"), b...))
}
func NewEnrollment(p DevicePlatform, keyID string, b Bundle, now time.Time) (EnrollmentRequest, error) {
	platformStateMu.Lock()
	defer platformStateMu.Unlock()
	var r EnrollmentRequest
	if err := b.Trust.VerifyLeaf(b.Node, cert.Node, now); err != nil {
		return r, err
	}
	if err := validateBundleShape(b); err != nil {
		return r, err
	}
	s, err := PlatformSigner(p, keyID)
	if err != nil {
		return r, err
	}
	r.Public, err = p.PublicKey(keyID)
	if err != nil {
		return r, err
	}
	r.ID = EnrollmentID(r.Public)
	r.NodeID = b.Node.ID
	r.RootHash = sha256.Sum256(b.Trust.Root.Public)
	r.IssuedAt = now.Unix()
	old, stateErr := LoadPlatformState(p, keyID)
	if stateErr == nil {
		if len(old.Certificate.EdSignature) > 0 || old.Bundle.Trust.Root.ID != b.Trust.Root.ID || !bytes.Equal(old.Bundle.Trust.Root.Public, b.Trust.Root.Public) || old.Bundle.Node.ID != b.Node.ID || !bytes.Equal(old.Certificate.Public, r.Public) {
			return r, ErrRenewal
		}
	} else if stateErr != ErrNoPlatformState {
		return r, stateErr
	}
	pending := PlatformState{Bundle: b, Certificate: cert.Certificate{Kind: cert.Client, ID: r.ID, Issuer: b.Trust.Intermediate.ID, Public: r.Public, Scope: r.NodeID[:]}}
	raw, err := json.Marshal(pending)
	if err != nil {
		return r, err
	}
	if err = p.SaveState(keyID, raw); err != nil {
		return r, err
	}
	digest := enrollmentDigest(r)
	r.Signature, err = signDeviceDigest(s, digest[:])
	return r, err
}

// IssueEnrollment использует локальный журнал: повтор административного выпуска идемпотентен.
// Запрос передают оператору вручную, поэтому окно — неделя; повтор защищён журналом по ID из ключа.
const EnrollmentMaxAge = 7 * 24 * time.Hour

var ErrEnrollmentExpired = errors.New("запрос на регистрацию устарел, создайте новый")

func IssueEnrollment(a *cert.Authority, b Bundle, r EnrollmentRequest, journal string, now time.Time) (PlatformState, error) {
	fail := PlatformState{}
	if r.ID != EnrollmentID(r.Public) || r.NodeID != b.Node.ID || r.RootHash != sha256.Sum256(b.Trust.Root.Public) || r.IssuedAt > now.Add(30*time.Second).Unix() {
		return fail, ErrRenewal
	}
	if r.IssuedAt < now.Add(-EnrollmentMaxAge).Unix() {
		return fail, ErrEnrollmentExpired
	}
	if err := b.Trust.VerifyLeaf(b.Node, cert.Node, now); err != nil {
		return fail, err
	}
	if a == nil || a.Certificate.ID != b.Trust.Intermediate.ID || !bytes.Equal(a.Certificate.Public, b.Trust.Intermediate.Public) || b.Trust.Revoked(r.ID) {
		return fail, ErrRenewal
	}
	x, y := elliptic.Unmarshal(elliptic.P256(), r.Public)
	digest := enrollmentDigest(r)
	if x == nil || len(r.Signature) > 80 || !ecdsa.VerifyASN1(&ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}, digest[:], r.Signature) {
		return fail, ErrRenewal
	}
	if err := os.MkdirAll(journal, 0700); err != nil {
		return fail, err
	}
	unlock, err := LockState(journal)
	if err != nil {
		return fail, err
	}
	defer unlock()
	path := filepath.Join(journal, fmtID(r.ID)+".json")
	var previous cert.Certificate
	if err = ReadPrivateJSON(path, &previous); err == nil {
		if !bytes.Equal(previous.Public, r.Public) || !bytes.Equal(previous.Scope, r.NodeID[:]) {
			return fail, ErrRenewal
		}
		if err = b.Trust.VerifyLeaf(previous, cert.Client, now); err != nil {
			return fail, err
		}
		return PlatformState{b, previous}, nil
	} else if !os.IsNotExist(err) {
		return fail, err
	}
	expiry := now.Add(30 * 24 * time.Hour).Unix()
	if expiry > a.Certificate.NotAfter {
		expiry = a.Certificate.NotAfter
	}
	if expiry <= now.Add(24*time.Hour).Unix() {
		return fail, ErrRenewal
	}
	next, err := a.Sign(cert.Certificate{Kind: cert.Client, ID: r.ID, NotBefore: max(now.Add(-time.Minute).Unix(), a.Certificate.NotBefore), NotAfter: expiry, Public: r.Public, Scope: r.NodeID[:]})
	if err != nil {
		return fail, err
	}
	if err = b.Trust.VerifyLeaf(next, cert.Client, now); err != nil {
		return fail, err
	}
	if err = ReplacePrivateJSON(path, next); err != nil {
		return fail, err
	}
	return PlatformState{b, next}, nil
}
