package v6

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"cep/argon4/cert"
)

func TestEncryptedAuthorityAndPrivatePermissions(t *testing.T) {
	a, e := cert.NewAuthority(nil, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	path := filepath.Join(t.TempDir(), "root.enc")
	if e = SaveAuthority(path, "test-only-password-123", a); e != nil {
		t.Fatal(e)
	}
	if _, e = LoadAuthority(path, "wrong"); e == nil {
		t.Fatal("wrong password accepted")
	}
	loaded, e := LoadAuthority(path, "test-only-password-123")
	if e != nil {
		t.Fatal(e)
	}
	c, e := loaded.Sign(cert.Certificate{Kind: cert.Revocations, NotBefore: time.Now().Unix(), NotAfter: time.Now().Add(time.Hour).Unix()})
	if e != nil {
		t.Fatal(e)
	}
	if e = cert.Verify(c, a.Certificate, time.Now()); e != nil {
		t.Fatal(e)
	}
	if e = os.Chmod(path, 0644); e != nil {
		t.Fatal(e)
	}
	if _, e = LoadAuthority(path, "test-only-password-123"); e == nil {
		t.Fatal("public secret accepted")
	}
}

func FuzzCertificateParser(f *testing.F) {
	f.Add([]byte{6, 3, 4})
	f.Fuzz(func(t *testing.T, b []byte) {
		c, e := cert.Parse(b)
		if e == nil {
			encoded, e := c.MarshalBinary()
			if e != nil || len(encoded) != len(b) {
				t.Fatal("invalid round trip")
			}
		}
	})
}
