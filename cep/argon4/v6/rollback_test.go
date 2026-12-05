package v6

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"cep/argon4/cert"
)

func TestNodeRollbackPreservesCurrentTrustAndRejectsInvalidKeys(t *testing.T) {
	f := lifecycleSetup(t)
	old, err := NewNode(f.ca, f.now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	f.bundle.Node = old.Certificate
	rotated := filepath.Join(t.TempDir(), "rotated")
	if err = StageNodeRotation(rotated, f.bundle, f.ca, f.now); err != nil {
		t.Fatal(err)
	}
	var current Bundle
	if err = ReadPrivateJSON(filepath.Join(rotated, "bundle.json"), &current); err != nil {
		t.Fatal(err)
	}
	current.Trust.CRL, err = f.root.Sign(cert.Certificate{Kind: cert.Revocations, NotBefore: f.now.Unix(), NotAfter: f.now.Add(time.Hour).Unix(), Scope: f.disk.Certificate.ID[:]})
	if err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "rollback")
	if err = StageNodeRollback(output, current, old, f.ca, f.now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var rolled Bundle
	if err = ReadPrivateJSON(filepath.Join(output, "bundle.json"), &rolled); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rolled.Node.Public, old.Certificate.Public) || !rolled.Trust.Revoked(f.disk.Certificate.ID) || rolled.Trust.CRL.NotBefore != current.Trust.CRL.NotBefore {
		t.Fatal("rollback changed key or lost current revocations")
	}
	current.Limits = EpochLimits{MaxBytes: 1 << 30, RefreshBytes: 1 << 29, MaxAge: time.Hour, RefreshAge: 30 * time.Minute}
	current.Cover, current.MaxWire = CoverVideo, 576
	rolled.Limits, rolled.Cover, rolled.MaxWire = current.Limits, current.Cover, current.MaxWire
	path := filepath.Join(t.TempDir(), "bundle.json")
	if err = WritePrivateJSON(path, current); err != nil {
		t.Fatal(err)
	}
	if err = InstallBundle(path, rolled, f.now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"wrong-key", "wrong-id", "revoked", "expired"} {
		t.Run(scenario, func(t *testing.T) {
			candidate, b := old, current
			switch scenario {
			case "wrong-key":
				candidate.X25519 = bytes.Repeat([]byte{7}, 32)
			case "wrong-id":
				candidate.Certificate.ID[0] ^= 1
			case "revoked":
				b.Trust.CRL, err = f.root.Sign(cert.Certificate{Kind: cert.Revocations, NotBefore: f.now.Unix(), NotAfter: f.now.Add(time.Hour).Unix(), Scope: old.Certificate.ID[:]})
				if err != nil {
					t.Fatal(err)
				}
			case "expired":
				candidate.Certificate.NotAfter = f.now.Add(-time.Second).Unix()
				candidate.Certificate, err = f.ca.Sign(candidate.Certificate)
				if err != nil {
					t.Fatal(err)
				}
			}
			target := filepath.Join(t.TempDir(), "rejected")
			if StageNodeRollback(target, b, candidate, f.ca, f.now) == nil {
				t.Fatal("unsafe rollback accepted")
			}
			if _, err := os.Stat(target); !os.IsNotExist(err) {
				t.Fatal("failed rollback wrote state")
			}
		})
	}
}
