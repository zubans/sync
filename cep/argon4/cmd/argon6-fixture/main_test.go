package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"cep/argon4/cert"
	"cep/argon4/v6"
)

func TestFixtureCreatesDueAndExpiredCertificatesWithoutChangingClock(t *testing.T) {
	t.Setenv("ARGON_MASTER_PASSWORD", "fixture-test-only-password")
	dir := filepath.Join(t.TempDir(), "fixture")
	if err := generate(dir); err != nil {
		t.Fatal(err)
	}
	if err := generate(dir); err == nil {
		t.Fatal("existing PKI overwritten")
	}
	for _, name := range []string{"renew", "lost", "write", "revoke", "expired", "crl"} {
		var b v6.Bundle
		var d v6.DiskIdentity
		if err := v6.ReadPrivateJSON(filepath.Join(dir, name, "bundle.json"), &b); err != nil {
			t.Fatal(err)
		}
		if err := v6.ReadPrivateJSON(filepath.Join(dir, name, "device.json"), &d); err != nil {
			t.Fatal(err)
		}
		err := b.Trust.VerifyLeaf(d.Certificate, cert.Client, time.Now())
		if (err == nil) == (name == "expired") {
			t.Fatalf("unexpected validity: %s %v", name, err)
		}
		if time.Until(time.Unix(d.Certificate.NotAfter, 0)) > v6.RenewBefore {
			t.Fatal("not in renewal window")
		}
		info, err := os.Stat(filepath.Join(dir, name, "device.json"))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("private state permissions")
		}
	}
}
