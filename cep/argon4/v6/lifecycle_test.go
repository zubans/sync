package v6

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"cep/argon4/cert"
)

type lifecycleFixture struct {
	now      time.Time
	root, ca *cert.Authority
	bundle   Bundle
	disk     DiskIdentity
	device   DeviceIdentity
	issuer   *Issuer
}

func lifecycleSetup(t *testing.T) *lifecycleFixture {
	t.Helper()
	now := time.Now().Truncate(time.Second)
	root, e := cert.NewAuthority(nil, now.Add(-40*24*time.Hour))
	if e != nil {
		t.Fatal(e)
	}
	ca, e := cert.NewAuthority(root, now.Add(-40*24*time.Hour))
	if e != nil {
		t.Fatal(e)
	}
	node, e := NewNode(ca, now.Add(-10*24*time.Hour))
	if e != nil {
		t.Fatal(e)
	}
	disk, e := NewDevice(ca, node.Certificate, now.Add(-25*24*time.Hour))
	if e != nil {
		t.Fatal(e)
	}
	crl, e := root.Sign(cert.Certificate{Kind: cert.Revocations, NotBefore: now.Add(-time.Minute).Unix(), NotAfter: now.Add(7 * 24 * time.Hour).Unix()})
	if e != nil {
		t.Fatal(e)
	}
	device, e := disk.DeviceIdentity()
	if e != nil {
		t.Fatal(e)
	}
	f := &lifecycleFixture{now: now, root: root, ca: ca, disk: disk, device: device, bundle: Bundle{Trust: cert.Trust{Root: root.Certificate, Intermediate: ca.Certificate, CRL: crl}, Node: node.Certificate}}
	f.issuer = &Issuer{Authority: ca, Journal: t.TempDir(), Bundle: func() (Bundle, error) { return f.bundle, nil }}
	return f
}
func TestRenewalPreservesSubjectAndRetriesAfterRestart(t *testing.T) {
	f := lifecycleSetup(t)
	r, e := NewRenewalRequest(f.device, [32]byte{1}, f.now)
	if e != nil {
		t.Fatal(e)
	}
	a, e := f.issuer.Renew(r, f.now)
	if e != nil {
		t.Fatal(e)
	}
	if !sameSubject(a.Certificate, r.Certificate) || a.Certificate.NotAfter <= r.Certificate.NotAfter {
		t.Fatal("subject/expiry")
	}
	second := &Issuer{Authority: f.ca, Journal: f.issuer.Journal, Bundle: f.issuer.Bundle}
	b, e := second.Renew(r, f.now.Add(time.Second))
	if e != nil {
		t.Fatal(e)
	}
	ab, _ := a.Certificate.MarshalBinary()
	bb, _ := b.Certificate.MarshalBinary()
	if !bytes.Equal(ab, bb) {
		t.Fatal("retry issued different certificate")
	}
	raw, _ := json.Marshal(a)
	if len(raw) > 65535 {
		t.Fatalf("response too large: %d", len(raw))
	}
	fragments, e := controlFragments(raw)
	if e != nil {
		t.Fatal(e)
	}
	var assembly controlAssembly
	var joined []byte
	for _, fragment := range fragments {
		joined, e = assembly.receive(fragment, f.now)
		if e != nil {
			t.Fatal(e)
		}
	}
	if !bytes.Equal(raw, joined) {
		t.Fatal("fragmented certificate lost")
	}
}
func TestRenewalRejectsInvalidProofScopeExpiryAndRevocation(t *testing.T) {
	for _, kind := range []string{"proof", "scope", "expired", "revoked", "intermediate", "stale-request", "node-revoked"} {
		t.Run(kind, func(t *testing.T) {
			f := lifecycleSetup(t)
			d := f.device
			switch kind {
			case "scope":
				d.Certificate.Scope = make([]byte, 16)
				d.Certificate, _ = f.ca.Sign(d.Certificate)
			case "expired":
				d.Certificate.NotBefore = f.now.Add(-31 * 24 * time.Hour).Unix()
				d.Certificate.NotAfter = f.now.Add(-time.Second).Unix()
				d.Certificate, _ = f.ca.Sign(d.Certificate)
			case "revoked", "intermediate", "node-revoked":
				id := d.Certificate.ID
				if kind == "intermediate" {
					id = f.ca.Certificate.ID
				}
				if kind == "node-revoked" {
					id = f.bundle.Node.ID
				}
				crl := f.bundle.Trust.CRL
				crl.Scope = id[:]
				f.bundle.Trust.CRL, _ = f.root.Sign(crl)
			}
			r, _ := NewRenewalRequest(d, [32]byte{1}, f.now)
			if kind == "proof" {
				r.Signature[0] ^= 1
			}
			if kind == "stale-request" {
				r, _ = NewRenewalRequest(d, [32]byte{1}, f.now.Add(-3*time.Minute))
			}
			if _, e := f.issuer.Renew(r, f.now); e == nil {
				t.Fatal("invalid renewal accepted")
			}
		})
	}
}
func TestServerRenewalBindsSessionAndRefusesPrivilegeChange(t *testing.T) {
	f := lifecycleSetup(t)
	auth := &Authenticated{Peer: f.device.Certificate, Binding: [32]byte{1}}
	calls := 0
	control := ServerRenewal(context.Background(), auth, func() (cert.Trust, error) { return f.bundle.Trust, nil }, f.bundle.Node, func(_ context.Context, r RenewalRequest) (RenewalResponse, error) {
		calls++
		return f.issuer.Renew(r, time.Now())
	})
	r, _ := NewRenewalRequest(f.device, [32]byte{2}, time.Now())
	raw, _ := json.Marshal(r)
	reply, e := control.Receive(raw)
	if e != nil {
		t.Fatal(e)
	}
	var response RenewalResponse
	json.Unmarshal(reply, &response)
	if !response.Denied || calls != 0 {
		t.Fatal("request from other session reached CA")
	}
	r, _ = NewRenewalRequest(f.device, [32]byte{1}, time.Now())
	response, _ = f.issuer.Renew(r, time.Now())
	response.Certificate.Scope = make([]byte, 16)
	response.Certificate, _ = f.ca.Sign(response.Certificate)
	if checkRenewalResponse(response, r, f.bundle.Trust, time.Now()) == nil {
		t.Fatal("scope expansion accepted")
	}
}
func TestClientRenewalRetriesAndAtomicallyInstalls(t *testing.T) {
	f := lifecycleSetup(t)
	path := filepath.Join(t.TempDir(), "device.json")
	if e := WritePrivateJSON(path, f.disk); e != nil {
		t.Fatal(e)
	}
	attempts := 0
	client := &ClientRenewal{Device: f.device, Trust: f.bundle.Trust, Binding: [32]byte{1}, Persist: func(c cert.Certificate, _ cert.Trust) error {
		attempts++
		return InstallDeviceCertificate(path, f.bundle.Trust, c, time.Now())
	}}
	raw, e := client.tick(f.now)
	if e != nil {
		t.Fatal(e)
	}
	var req RenewalRequest
	json.Unmarshal(raw, &req)
	res, e := f.issuer.Renew(req, f.now)
	if e != nil {
		t.Fatal(e)
	}
	reply, _ := json.Marshal(res)
	if _, e = client.receive(reply); e != nil {
		t.Fatal(e)
	}
	var disk DiskIdentity
	if e = ReadPrivateJSON(path, &disk); e != nil {
		t.Fatal(e)
	}
	if attempts != 1 || !bytes.Equal(disk.P256, f.disk.P256) || disk.Certificate.NotAfter != res.Certificate.NotAfter {
		t.Fatal("installation")
	}
	st, _ := os.Stat(path)
	if st.Mode().Perm() != 0600 {
		t.Fatal("permissions")
	}
	if b, e := client.tick(f.now.Add(3 * time.Minute)); e != nil || len(b) != 0 {
		t.Fatal("early retry")
	}
	// Потеря ответа не вызывает непрерывную отправку.
	client.next = f.now
	client.tick(f.now)
	client.tick(f.now.Add(3 * time.Minute))
	if client.pending != nil || client.retry != 30*time.Second {
		t.Fatal("timeout/backoff")
	}
}
func TestExpiredRecoveryAndFreshNodeRotation(t *testing.T) {
	f := lifecycleSetup(t)
	old := f.device.Certificate
	old.NotBefore = f.now.Add(-31 * 24 * time.Hour).Unix()
	old.NotAfter = f.now.Add(-time.Hour).Unix()
	old, _ = f.ca.Sign(old)
	if _, e := RenewLeaf(f.ca, f.bundle.Trust, old, f.now, false); e == nil {
		t.Fatal("expired automatic renewal")
	}
	next, e := RenewLeaf(f.ca, f.bundle.Trust, old, f.now, true)
	if e != nil {
		t.Fatal(e)
	}
	if !sameSubject(old, next) {
		t.Fatal("recovery changed identity")
	}
	crl := f.bundle.Trust.CRL
	crl.Scope = old.ID[:]
	revoked := f.bundle.Trust
	revoked.CRL, _ = f.root.Sign(crl)
	if _, e = RenewLeaf(f.ca, revoked, old, f.now, true); e == nil {
		t.Fatal("recovered revoked device")
	}
	stage := filepath.Join(t.TempDir(), "next")
	if e = StageNodeRotation(stage, f.bundle, f.ca, f.now); e != nil {
		t.Fatal(e)
	}
	var b Bundle
	var d DiskIdentity
	ReadPrivateJSON(filepath.Join(stage, "bundle.json"), &b)
	ReadPrivateJSON(filepath.Join(stage, "node.json"), &d)
	if b.Node.ID != f.bundle.Node.ID || bytes.Equal(b.Node.Public, f.bundle.Node.Public) {
		t.Fatal("node rotation")
	}
	node, e := d.NodeIdentity()
	if e != nil || !bytes.Equal(node.X25519.PublicKey().Bytes(), b.Node.Public[:32]) {
		t.Fatal("node keys")
	}
	if e = StageNodeRotation(stage, f.bundle, f.ca, f.now); e == nil {
		t.Fatal("overwrote staged keys")
	}
}
func TestControlRejectsMissingReorderedAndOversizedFragments(t *testing.T) {
	raw := bytes.Repeat([]byte{1}, 1801)
	parts, _ := controlFragments(raw)
	var a controlAssembly
	if _, e := a.receive(parts[1], time.Now()); e == nil {
		t.Fatal("missing fragment")
	}
	a = controlAssembly{}
	a.receive(parts[0], time.Now())
	if _, e := a.receive(parts[0], time.Now()); e == nil {
		t.Fatal("duplicate")
	}
	a = controlAssembly{}
	a.receive(parts[0], time.Now())
	if _, e := a.receive(parts[1], time.Now().Add(2*time.Minute)); e == nil {
		t.Fatal("expiry")
	}
	if _, e := controlFragments(make([]byte, 65536)); e == nil {
		t.Fatal("size")
	}
}
func TestRenewalOverAuthenticatedStream(t *testing.T) {
	f := lifecycleSetup(t)
	// Реальное Noise-рукопожатие, фрагментированный запрос и ответ, запись сертификата.
	nd, e := NewNode(f.ca, f.now)
	if e != nil {
		t.Fatal(e)
	}
	f.bundle.Node = nd.Certificate
	f.disk.Certificate.Scope = nd.Certificate.ID[:]
	f.disk.Certificate, _ = f.ca.Sign(f.disk.Certificate)
	f.device, _ = f.disk.DeviceIdentity()
	node, _ := nd.NodeIdentity()
	p := HandshakePolicy{Trust: f.bundle.Trust, Node: nd.Certificate, Cover: CoverVideo, MaxWire: 576, Limits: EpochLimits{MaxBytes: 1 << 24, RefreshBytes: 1 << 23, MaxAge: time.Hour, RefreshAge: 30 * time.Minute}, PasswordKey: [32]byte{1}}
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	serverDone := make(chan error, 1)
	go func() {
		auth, e := ServerHandshake(left, p, node, func(cert.Certificate) ([]byte, error) { return nil, nil })
		if e != nil {
			serverDone <- e
			return
		}
		control := ServerRenewal(ctx, auth, func() (cert.Trust, error) { return f.bundle.Trust, nil }, nd.Certificate, func(_ context.Context, r RenewalRequest) (RenewalResponse, error) {
			return f.issuer.Renew(r, time.Now())
		})
		serverDone <- RunStream(ctx, left, auth, make(chan []byte), func([]byte) error { return nil }, nil, nil, control)
	}()
	auth, e := ClientHandshake(right, p, f.device)
	if e != nil {
		t.Fatal(e)
	}
	saved := make(chan cert.Certificate, 1)
	client := &ClientRenewal{Device: f.device, Trust: f.bundle.Trust, Binding: auth.Binding, Persist: func(c cert.Certificate, _ cert.Trust) error { saved <- c; return nil }}
	clientDone := make(chan error, 1)
	go func() {
		clientDone <- RunStream(ctx, right, auth, make(chan []byte), func([]byte) error { return nil }, nil, nil, client.Control())
	}()
	select {
	case c := <-saved:
		if c.NotAfter <= f.device.Certificate.NotAfter {
			t.Fatal("not renewed")
		}
	case e := <-clientDone:
		t.Fatalf("client: %v", e)
	case e := <-serverDone:
		t.Fatalf("server: %v", e)
	case <-ctx.Done():
		t.Fatal("renewal timeout")
	}
	cancel()
	left.Close()
	right.Close()
	<-clientDone
	<-serverDone
}
func TestInstallRejectsMismatchedLocalPrivateKey(t *testing.T) {
	f := lifecycleSetup(t)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	f.disk.P256 = key.D.FillBytes(make([]byte, 32))
	path := filepath.Join(t.TempDir(), "device.json")
	WritePrivateJSON(path, f.disk)
	next, _ := RenewLeaf(f.ca, f.bundle.Trust, f.disk.Certificate, f.now, false)
	if e := InstallDeviceCertificate(path, f.bundle.Trust, next, f.now); e == nil {
		t.Fatal("wrong key")
	}
}

func TestIssuerRejectsCRLRollbackAfterRestart(t *testing.T) {
	f := lifecycleSetup(t)
	r, _ := NewRenewalRequest(f.device, [32]byte{1}, f.now)
	if _, e := f.issuer.Renew(r, f.now); e != nil {
		t.Fatal(e)
	}
	crl := f.bundle.Trust.CRL
	crl.NotBefore -= 60
	f.bundle.Trust.CRL, _ = f.root.Sign(crl)
	restarted := &Issuer{Authority: f.ca, Journal: f.issuer.Journal, Bundle: f.issuer.Bundle}
	if _, e := restarted.Renew(r, f.now); e == nil {
		t.Fatal("CRL rollback")
	}
}
func TestClientFailedPersistenceKeepsOldCertificateAndRetries(t *testing.T) {
	f := lifecycleSetup(t)
	client := &ClientRenewal{Device: f.device, Trust: f.bundle.Trust, Binding: [32]byte{1}, Persist: func(cert.Certificate, cert.Trust) error { return os.ErrPermission }}
	raw, _ := client.tick(f.now)
	var req RenewalRequest
	json.Unmarshal(raw, &req)
	res, e := f.issuer.Renew(req, f.now)
	if e != nil {
		t.Fatal(e)
	}
	reply, _ := json.Marshal(res)
	client.receive(reply)
	if client.Device.Certificate.NotAfter != f.device.Certificate.NotAfter || client.retry == 0 || client.pending != nil {
		t.Fatal("failed persistence advanced identity")
	}
	client.Persist = func(cert.Certificate, cert.Trust) error { return nil }
	raw, e = client.tick(client.next)
	if e != nil || len(raw) == 0 {
		t.Fatal("retry absent")
	}
	json.Unmarshal(raw, &req)
	res, e = f.issuer.Renew(req, client.next)
	if e != nil {
		t.Fatal(e)
	}
	reply, _ = json.Marshal(res)
	client.receive(reply)
	if client.Device.Certificate.NotAfter != res.Certificate.NotAfter || client.retry != 0 {
		t.Fatal("retry installation")
	}
}
func TestBundleRotationPinsRootAndNode(t *testing.T) {
	f := lifecycleSetup(t)
	f.bundle.Cover = CoverTorrent
	f.bundle.MaxWire = 1400
	f.bundle.Limits = EpochLimits{MaxBytes: 1 << 24, RefreshBytes: 1 << 23, MaxAge: time.Hour, RefreshAge: 30 * time.Minute}
	dir := t.TempDir()
	path := filepath.Join(dir, "bundle.json")
	WritePrivateJSON(path, f.bundle)
	stage := filepath.Join(dir, "next")
	if e := StageNodeRotation(stage, f.bundle, f.ca, f.now); e != nil {
		t.Fatal(e)
	}
	var next Bundle
	ReadPrivateJSON(filepath.Join(stage, "bundle.json"), &next)
	if e := InstallBundle(path, next, f.now); e != nil {
		t.Fatal(e)
	}
	malicious := next
	malicious.Node.ID[0] ^= 1
	malicious.Node, _ = f.ca.Sign(malicious.Node)
	if e := InstallBundle(path, malicious, f.now); e == nil {
		t.Fatal("changed node ID")
	}
}
func TestMaximumCRLFitsLifecycleEnvelope(t *testing.T) {
	f := lifecycleSetup(t)
	crl := f.bundle.Trust.CRL
	crl.Scope = make([]byte, 16384)
	f.bundle.Trust.CRL, _ = f.root.Sign(crl)
	r, _ := NewRenewalRequest(f.device, [32]byte{1}, f.now)
	res, e := f.issuer.Renew(r, f.now)
	if e != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(res)
	if _, e = controlFragments(raw); e != nil {
		t.Fatalf("maximum CRL: bytes=%d error=%v", len(raw), e)
	}
}

func TestUnixIssuerTransport(t *testing.T) {
	f := lifecycleSetup(t)
	// Короткий путь: Darwin ограничивает длину Unix socket примерно сотней байт.
	dir, e := os.MkdirTemp("", "a6ca-")
	if e != nil {
		t.Fatal(e)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "ca.sock")
	ln, e := net.Listen("unix", socket)
	if e != nil {
		t.Fatal(e)
	}
	server := &http.Server{Handler: f.issuer}
	defer server.Close()
	go server.Serve(ln)
	req, _ := NewRenewalRequest(f.device, [32]byte{1}, time.Now())
	res, e := UnixIssuerClient(socket)(context.Background(), req)
	if e != nil {
		t.Fatal(e)
	}
	if e = checkRenewalResponse(res, req, f.bundle.Trust, time.Now()); e != nil {
		t.Fatal(e)
	}
	req.Signature[0] ^= 1
	if _, e = UnixIssuerClient(socket)(context.Background(), req); e == nil {
		t.Fatal("HTTP accepted bad proof")
	}
}
