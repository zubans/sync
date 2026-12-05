package v6

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"cep/argon4/cert"
)

var ErrRenewal = errors.New("обновление сертификата отклонено")

const RenewBefore = 7 * 24 * time.Hour

// RenewalRequest подписан ключом устройства и привязан к действующему сеансу.
// Срок и права не принимаются от клиента: они определяются исходным сертификатом.
type RenewalRequest struct {
	Certificate cert.Certificate
	Binding     [32]byte
	Nonce       [32]byte
	IssuedAt    int64
	Signature   []byte
}
type RenewalResponse struct {
	Nonce       [32]byte
	Certificate cert.Certificate
	Trust       cert.Trust
	Denied      bool
}

func renewalDigest(r RenewalRequest) [32]byte {
	r.Signature = nil
	b, _ := json.Marshal(r)
	return sha256.Sum256(append([]byte("argon6-renew-v1/"), b...))
}
func NewRenewalRequest(d DeviceIdentity, binding [32]byte, now time.Time) (RenewalRequest, error) {
	r := RenewalRequest{Certificate: d.Certificate, Binding: binding, IssuedAt: now.Unix()}
	if d.Signer == nil || binding == [32]byte{} {
		return r, ErrRenewal
	}
	if _, e := rand.Read(r.Nonce[:]); e != nil {
		return r, e
	}
	digest := renewalDigest(r)
	sig, e := signDeviceDigest(d.Signer, digest[:])
	r.Signature = sig
	return r, e
}
func VerifyRenewal(r RenewalRequest, trust cert.Trust, node cert.Certificate, now time.Time) error {
	if r.Binding == [32]byte{} || r.Nonce == [32]byte{} || r.IssuedAt < now.Add(-2*time.Minute).Unix() || r.IssuedAt > now.Add(30*time.Second).Unix() {
		return ErrRenewal
	}
	if e := trust.VerifyLeaf(node, cert.Node, now); e != nil {
		return e
	}
	if e := trust.VerifyLeaf(r.Certificate, cert.Client, now); e != nil {
		return e
	}
	if !bytes.Equal(r.Certificate.Scope, node.ID[:]) {
		return ErrRenewal
	}
	x, y := elliptic.Unmarshal(elliptic.P256(), r.Certificate.Public)
	digest := renewalDigest(r)
	if x == nil || !ecdsa.VerifyASN1(&ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}, digest[:], r.Signature) {
		return ErrRenewal
	}
	return nil
}

// RenewLeaf сохраняет ID, ключ и ограничения: отзыв распространяется на все продления.
// Восстановление истёкшего сертификата разрешено только административному CLI.
func RenewLeaf(a *cert.Authority, trust cert.Trust, old cert.Certificate, now time.Time, recoverExpired bool) (cert.Certificate, error) {
	if a == nil || a.Certificate.ID != trust.Intermediate.ID || !bytes.Equal(a.Certificate.Public, trust.Intermediate.Public) {
		return cert.Certificate{}, ErrRenewal
	}
	if e := trust.Validate(now); e != nil {
		return cert.Certificate{}, e
	}
	at := now
	if recoverExpired && now.Unix() >= old.NotAfter {
		at = time.Unix(old.NotAfter-1, 0)
	}
	// VerifyLeaf проверяет форму и обе подписи; CRL всегда проверяется на текущее время.
	if old.Kind != cert.Client && old.Kind != cert.Node {
		return cert.Certificate{}, ErrRenewal
	}
	if e := cert.Verify(old, trust.Intermediate, at); e != nil {
		return cert.Certificate{}, e
	}
	if trust.Revoked(old.ID) {
		return cert.Certificate{}, ErrRenewal
	}
	duration := 30 * 24 * time.Hour
	if old.Kind == cert.Node {
		duration = 90 * 24 * time.Hour
	}
	c := old
	c.NotBefore = now.Add(-time.Minute).Unix()
	if c.NotBefore < a.Certificate.NotBefore {
		c.NotBefore = a.Certificate.NotBefore
	}
	c.NotAfter = now.Add(duration).Unix()
	if c.NotAfter > a.Certificate.NotAfter {
		c.NotAfter = a.Certificate.NotAfter
	}
	if c.NotAfter <= now.Add(24*time.Hour).Unix() {
		return cert.Certificate{}, ErrRenewal
	}
	c, e := a.Sign(c)
	if e == nil {
		e = trust.VerifyLeaf(c, c.Kind, now)
	}
	return c, e
}

// ReplacePrivateJSON не оставляет частично записанный файл при сбое.
// Родительский каталог должен принадлежать единственному процессу обслуживания.
func ReplacePrivateJSON(path string, value any) error {
	b, e := json.Marshal(value)
	if e != nil {
		return e
	}
	defer clear(b)
	f, e := os.CreateTemp(filepath.Dir(path), ".argon6-*")
	if e != nil {
		return e
	}
	name := f.Name()
	defer os.Remove(name)
	if _, e = f.Write(b); e != nil {
		f.Close()
		return e
	}
	if e = f.Sync(); e != nil {
		f.Close()
		return e
	}
	if e = f.Close(); e != nil {
		return e
	}
	if e = os.Rename(name, path); e != nil {
		return e
	}
	dir, e := os.Open(filepath.Dir(path))
	if e != nil {
		return e
	}
	defer dir.Close()
	return dir.Sync()
}

// Issuer обслуживает только локальный Unix-сокет. Корневой ключ ему не нужен.
// Журнал делает повтор одного продления идемпотентным после потери ответа/перезапуска.
type Issuer struct {
	Authority *cert.Authority
	Bundle    func() (Bundle, error)
	Journal   string
	mu        sync.Mutex
}

func (s *Issuer) Renew(r RenewalRequest, now time.Time) (RenewalResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, e := s.Bundle()
	if e != nil {
		return RenewalResponse{}, e
	}
	if e = VerifyRenewal(r, b.Trust, b.Node, now); e != nil {
		return RenewalResponse{}, e
	}
	if s.Authority.Certificate.ID != b.Trust.Intermediate.ID || !bytes.Equal(s.Authority.Certificate.Public, b.Trust.Intermediate.Public) {
		return RenewalResponse{}, ErrRenewal
	}
	// Сохраняем верхнюю границу CRL между перезапусками сервиса.
	checkpoint := filepath.Join(s.Journal, "trust.json")
	var previousTrust cert.Trust
	if e = ReadPrivateJSON(checkpoint, &previousTrust); e == nil {
		if previousTrust.Root.ID != b.Trust.Root.ID || !bytes.Equal(previousTrust.Root.Public, b.Trust.Root.Public) || b.Trust.CRL.NotBefore < previousTrust.CRL.NotBefore {
			return RenewalResponse{}, ErrRenewal
		}
	} else if !os.IsNotExist(e) {
		return RenewalResponse{}, e
	}
	if previousTrust.CRL.NotBefore != b.Trust.CRL.NotBefore {
		if e = ReplacePrivateJSON(checkpoint, b.Trust); e != nil {
			return RenewalResponse{}, e
		}
	}
	result := RenewalResponse{Nonce: r.Nonce, Certificate: r.Certificate, Trust: b.Trust}
	if time.Unix(r.Certificate.NotAfter, 0).Sub(now) > RenewBefore {
		return result, nil
	}
	name := filepath.Join(s.Journal, fmtID(r.Certificate.ID)+".json")
	var previous cert.Certificate
	if e = ReadPrivateJSON(name, &previous); e == nil {
		if !sameSubject(previous, r.Certificate) {
			return RenewalResponse{}, ErrRenewal
		}
		if previous.NotAfter > r.Certificate.NotAfter && b.Trust.VerifyLeaf(previous, cert.Client, now) == nil {
			result.Certificate = previous
			return result, nil
		}
	} else if !os.IsNotExist(e) {
		return RenewalResponse{}, e
	}
	next, e := RenewLeaf(s.Authority, b.Trust, r.Certificate, now, false)
	if e != nil {
		return RenewalResponse{}, e
	}
	if next.NotAfter <= r.Certificate.NotAfter {
		return result, nil
	}
	if e = ReplacePrivateJSON(name, next); e != nil {
		return RenewalResponse{}, e
	}
	result.Certificate = next
	return result, nil
}
func fmtID(id [16]byte) string {
	const digits = "0123456789abcdef"
	b := make([]byte, 32)
	for i, v := range id {
		b[2*i] = digits[v>>4]
		b[2*i+1] = digits[v&15]
	}
	return string(b)
}

// sameDevice — то же удостоверение, возможно переподписанное новым промежуточным CA.
func sameDevice(a, b cert.Certificate) bool {
	return a.ID == b.ID && a.Kind == b.Kind && a.Roles == b.Roles && bytes.Equal(a.Public, b.Public) && bytes.Equal(a.Scope, b.Scope)
}

// acceptsReplacement: при том же CA срок не уменьшается (строже — strict);
// после ротации промежуточного CA сертификат переподписан с прежним сроком.
func acceptsReplacement(old, next cert.Certificate, strict bool) bool {
	if !sameDevice(old, next) {
		return false
	}
	if old.Issuer != next.Issuer {
		return true
	}
	if strict {
		return next.NotAfter > old.NotAfter
	}
	return next.NotAfter >= old.NotAfter
}

func sameSubject(a, b cert.Certificate) bool {
	return a.ID == b.ID && a.Kind == b.Kind && a.Roles == b.Roles && a.Issuer == b.Issuer && bytes.Equal(a.Public, b.Public) && bytes.Equal(a.Scope, b.Scope)
}
func decodeControl(b []byte, v any) error {
	if len(b) > 65535 {
		return ErrRenewal
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if e := d.Decode(v); e != nil {
		return e
	}
	if d.Decode(new(any)) != io.EOF {
		return ErrRenewal
	}
	return nil
}
func (s *Issuer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" || r.URL.Path != "/renew" {
		http.NotFound(w, r)
		return
	}
	b, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 65535))
	if e != nil {
		http.Error(w, "rejected", 400)
		return
	}
	var req RenewalRequest
	if decodeControl(b, &req) != nil {
		http.Error(w, "rejected", 400)
		return
	}
	result, e := s.Renew(req, time.Now())
	if e != nil {
		http.Error(w, "rejected", 403)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}
func UnixIssuerClient(socket string) func(context.Context, RenewalRequest) (RenewalResponse, error) {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}, DisableKeepAlives: true}
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	return func(ctx context.Context, r RenewalRequest) (RenewalResponse, error) {
		b, e := json.Marshal(r)
		if e != nil {
			return RenewalResponse{}, e
		}
		req, e := http.NewRequestWithContext(ctx, "POST", "http://issuer/renew", bytes.NewReader(b))
		if e != nil {
			return RenewalResponse{}, e
		}
		res, e := client.Do(req)
		if e != nil {
			return RenewalResponse{}, e
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			return RenewalResponse{}, ErrRenewal
		}
		b, e = io.ReadAll(io.LimitReader(res.Body, 65536))
		if e != nil {
			return RenewalResponse{}, e
		}
		var result RenewalResponse
		e = decodeControl(b, &result)
		return result, e
	}
}
