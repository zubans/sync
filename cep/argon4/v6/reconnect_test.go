package v6

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestReconnectRecoversAndStopsOnPermanentError(t *testing.T) {
	calls := 0
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	err := Reconnect(ctx, func(context.Context) error {
		calls++
		if calls == 1 {
			return errors.New("network")
		}
		return PermanentError{Err: ErrHandshake}
	}, func(_ error, wait time.Duration) {
		if wait < time.Second || wait > 1250*time.Millisecond {
			t.Errorf("backoff=%s", wait)
		}
	})
	if calls != 2 || !IsPermanent(err) {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}
func TestReconnectCancellationInterruptsBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	start := time.Now()
	err := Reconnect(ctx, func(context.Context) error { calls++; return errors.New("network") }, func(error, time.Duration) { cancel() })
	if !errors.Is(err, context.Canceled) || calls != 1 || time.Since(start) > time.Second {
		t.Fatalf("cancellation: %v", err)
	}
}
func TestStateLockExcludesClientAndAdministrativeImport(t *testing.T) {
	dir := t.TempDir()
	release, e := LockState(dir)
	if e != nil {
		t.Fatal(e)
	}
	if second, e := LockState(dir); e == nil {
		second()
		t.Fatal("second writer accepted")
	}
	release()
	release, e = LockState(dir)
	if e != nil {
		t.Fatal(e)
	}
	release()
}

func TestReconnectDoesNotRetryInvalidLocalTrust(t *testing.T) {
	p, _, device, root := identities(t)
	crl := p.Trust.CRL
	crl.Scope = device.Certificate.ID[:]
	p.Trust.CRL, _ = root.Sign(crl)
	calls := 0
	err := Reconnect(context.Background(), func(context.Context) error { calls++; return ValidateClientState(p, device) }, nil)
	if calls != 1 || !IsPermanent(err) {
		t.Fatal("revoked local identity retried")
	}
}
