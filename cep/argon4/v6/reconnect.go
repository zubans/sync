package v6

import (
	"bytes"
	"cep/argon4/cert"
	"context"
	"crypto/elliptic"
	"errors"
	"math/rand/v2"
	"time"
)

// PermanentError запрещает повторы при недействительном доверии или локальном состоянии.
type PermanentError struct{ Err error }

func (e PermanentError) Error() string { return e.Err.Error() }
func (e PermanentError) Unwrap() error { return e.Err }
func IsPermanent(err error) bool       { var p PermanentError; return errors.As(err, &p) }

// Reconnect удерживает внешние ресурсы (TUN, маршруты, блокировки) между сеансами.
// Задержка сбрасывается только после устойчивого соединения, а не одного handshake.
func Reconnect(ctx context.Context, attempt func(context.Context) error, notify func(error, time.Duration)) error {
	delay := time.Second
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		start := time.Now()
		err := attempt(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil || IsPermanent(err) {
			return err
		}
		if time.Since(start) >= time.Minute {
			delay = time.Second
		}
		wait := delay + time.Duration(rand.Int64N(int64(delay/4)+1))
		if notify != nil {
			notify(err, wait)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		delay = min(30*time.Second, delay*2)
	}
}

// ValidateClientState отличает локальную ошибку доверия от сетевого отказа.
func ValidateClientState(p HandshakePolicy, d DeviceIdentity) error {
	if e := validatePolicy(p); e != nil {
		return PermanentError{Err: e}
	}
	if e := p.Trust.VerifyLeaf(d.Certificate, cert.Client, time.Now()); e != nil {
		return PermanentError{Err: e}
	}
	if d.Signer == nil || !bytes.Equal(elliptic.Marshal(elliptic.P256(), d.Signer.X, d.Signer.Y), d.Certificate.Public) || !bytes.Equal(d.Certificate.Scope, p.Node.ID[:]) {
		return PermanentError{Err: ErrHandshake}
	}
	return nil
}
