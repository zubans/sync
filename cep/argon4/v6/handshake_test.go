package v6

import (
	"bytes"
	"crypto/rand"
	"net"
	"testing"
	"time"

	"cep/argon4/cert"
)

func identities(t *testing.T) (HandshakePolicy, NodeIdentity, DeviceIdentity, *cert.Authority) {
	t.Helper()
	now := time.Now()
	root, e := cert.NewAuthority(nil, now)
	if e != nil {
		t.Fatal(e)
	}
	issuer, e := cert.NewAuthority(root, now)
	if e != nil {
		t.Fatal(e)
	}
	nd, e := NewNode(issuer, now)
	if e != nil {
		t.Fatal(e)
	}
	dd, e := NewDevice(issuer, nd.Certificate, now)
	if e != nil {
		t.Fatal(e)
	}
	crl, e := root.Sign(cert.Certificate{Kind: cert.Revocations, NotBefore: now.Add(-time.Minute).Unix(), NotAfter: now.Add(time.Hour).Unix()})
	if e != nil {
		t.Fatal(e)
	}
	p := HandshakePolicy{Trust: cert.Trust{Root: root.Certificate, Intermediate: issuer.Certificate, CRL: crl}, Node: nd.Certificate, Cover: CoverTorrent, MaxWire: 1400, Limits: EpochLimits{MaxBytes: 1 << 20, RefreshBytes: 1 << 19, MaxAge: time.Minute, RefreshAge: 30 * time.Second}}
	rand.Read(p.PasswordKey[:])
	node, e := nd.NodeIdentity()
	if e != nil {
		t.Fatal(e)
	}
	device, e := dd.DeviceIdentity()
	if e != nil {
		t.Fatal(e)
	}
	return p, node, device, root
}

func TestCertificateHandshakeAndEpochData(t *testing.T) {
	p, node, device, _ := identities(t)
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	type result struct {
		auth *Authenticated
		err  error
	}
	done := make(chan result, 1)
	go func() {
		x, e := ServerHandshake(a, p, node, func(cert.Certificate) ([]byte, error) { return []byte("10.46.0.2"), nil })
		done <- result{x, e}
	}()
	client, e := ClientHandshake(b, p, device)
	if e != nil {
		t.Fatal(e)
	}
	server := <-done
	if server.err != nil {
		t.Fatal(server.err)
	}
	defer client.Endpoint.Close()
	defer server.auth.Endpoint.Close()
	if client.Binding != server.auth.Binding || string(client.Configuration) != "10.46.0.2" {
		t.Fatal("binding/config")
	}
	wire, e := client.Endpoint.Send([]byte("authenticated packet"), 0, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	got, e := server.auth.Endpoint.Receive(wire, time.Now())
	if e != nil || !bytes.Equal(got.Data, []byte("authenticated packet")) {
		t.Fatalf("data: %v", e)
	}
}

func TestHandshakeRejectsRevokedDevice(t *testing.T) {
	p, node, device, root := identities(t)
	now := time.Now()
	crl, e := root.Sign(cert.Certificate{Kind: cert.Revocations, NotBefore: now.Add(-time.Minute).Unix(), NotAfter: now.Add(time.Hour).Unix(), Scope: device.Certificate.ID[:]})
	if e != nil {
		t.Fatal(e)
	}
	serverPolicy := p
	serverPolicy.Trust.CRL = crl
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	done := make(chan error, 1)
	go func() {
		defer a.Close()
		_, e := ServerHandshake(a, serverPolicy, node, func(cert.Certificate) ([]byte, error) { t.Error("revoked callback"); return nil, nil })
		done <- e
	}()
	if _, e := ClientHandshake(b, p, device); e == nil {
		t.Fatal("revoked client accepted")
	}
	if e := <-done; e == nil {
		t.Fatal("revoked server accepted")
	}
}

func TestHybridCertificateRequiresBothSignatures(t *testing.T) {
	p, _, device, _ := identities(t)
	for _, pq := range []bool{false, true} {
		c := device.Certificate
		if pq {
			c.PQSignature = bytes.Clone(c.PQSignature)
			c.PQSignature[0] ^= 1
		} else {
			c.EdSignature = bytes.Clone(c.EdSignature)
			c.EdSignature[0] ^= 1
		}
		if p.Trust.VerifyLeaf(c, cert.Client, time.Now()) == nil {
			t.Fatal("invalid hybrid signature accepted")
		}
	}
	raw, e := device.Certificate.MarshalBinary()
	if e != nil {
		t.Fatal(e)
	}
	parsed, e := cert.Parse(raw)
	if e != nil {
		t.Fatal(e)
	}
	if e = p.Trust.VerifyLeaf(parsed, cert.Client, time.Now()); e != nil {
		t.Fatal(e)
	}
	for i := range raw {
		if _, e := cert.Parse(raw[:i]); e == nil {
			t.Fatalf("truncated certificate accepted: %d", i)
		}
	}
}

func TestExpiredCRLFailsClosed(t *testing.T) {
	p, _, device, _ := identities(t)
	if p.Trust.VerifyLeaf(device.Certificate, cert.Client, time.Now().Add(2*time.Hour)) == nil {
		t.Fatal("expired CRL accepted")
	}
}

func TestHandshakeRejectsWrongPasswordFactor(t *testing.T) {
	p, node, device, _ := identities(t)
	wrong := p
	wrong.PasswordKey[0] ^= 1
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	done := make(chan error, 1)
	go func() {
		defer a.Close()
		_, e := ServerHandshake(a, p, node, func(cert.Certificate) ([]byte, error) {
			t.Error("unauthenticated configuration allocation")
			return nil, nil
		})
		done <- e
	}()
	if _, e := ClientHandshake(b, wrong, device); e == nil {
		t.Fatal("wrong password accepted")
	}
	if e := <-done; e == nil {
		t.Fatal("server accepted wrong password")
	}
}
