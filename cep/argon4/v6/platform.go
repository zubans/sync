package v6

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"cep/argon4/cert"
)

// DevicePlatform хранит только публичное состояние; закрытый ключ остаётся в ОС.
// SaveState должен атомарно заменять весь снимок и сохранять режим доступа приложения.
type DevicePlatform interface {
	PublicKey(keyID string) ([]byte, error)
	SignDigest(keyID string, digest []byte) ([]byte, error)
	LoadState(keyID string) ([]byte, error)
	SaveState(keyID string, state []byte) error
}

type PlatformState struct {
	Bundle      Bundle
	Certificate cert.Certificate
}

type platformSigner struct {
	platform DevicePlatform
	keyID    string
	public   *ecdsa.PublicKey
}

func (s *platformSigner) Public() crypto.PublicKey { return s.public }
func (s *platformSigner) Sign(_ io.Reader, digest []byte, opts crypto.SignerOpts) ([]byte, error) {
	if len(digest) != 32 || opts.HashFunc() != crypto.SHA256 {
		return nil, ErrHandshake
	}
	return s.platform.SignDigest(s.keyID, append([]byte(nil), digest...))
}
func PlatformSigner(p DevicePlatform, keyID string) (crypto.Signer, error) {
	raw, err := p.PublicKey(keyID)
	if err != nil {
		return nil, err
	}
	x, y := elliptic.Unmarshal(elliptic.P256(), raw)
	if x == nil {
		return nil, ErrHandshake
	}
	return &platformSigner{p, keyID, &ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}}, nil
}
func LoadPlatformState(p DevicePlatform, keyID string) (PlatformState, error) {
	var state PlatformState
	raw, err := p.LoadState(keyID)
	if err != nil {
		return state, err
	}
	if len(raw) == 0 {
		return state, ErrNoPlatformState
	}
	if err = decodeControlPlatform(raw, &state); err != nil {
		return state, fmt.Errorf("%w: %v", ErrInvalidPlatformState, err)
	}
	return state, nil
}
func decodeControlPlatform(raw []byte, out any) error {
	if len(raw) > 256*1024 {
		return ErrHandshake
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return ErrHandshake
	}
	return nil
}

// ImportPlatformState закрепляет корень/узел и ключ; публичный профиль не переносит доступ.
var platformStateMu sync.Mutex

func ImportPlatformState(p DevicePlatform, keyID string, raw []byte) error {
	platformStateMu.Lock()
	defer platformStateMu.Unlock()
	var next PlatformState
	if err := decodeControlPlatform(raw, &next); err != nil {
		return err
	}
	if err := validateBundleShape(next.Bundle); err != nil {
		return err
	}
	signer, err := PlatformSigner(p, keyID)
	if err != nil {
		return err
	}
	if err = ValidateClientState(next.Bundle.Policy("validation-only"), DeviceIdentity{next.Certificate, signer}); err != nil {
		return err
	}
	old, err := LoadPlatformState(p, keyID)
	if err == nil {
		if old.Bundle.Trust.Root.ID != next.Bundle.Trust.Root.ID || !bytes.Equal(old.Bundle.Trust.Root.Public, next.Bundle.Trust.Root.Public) || old.Bundle.Node.ID != next.Bundle.Node.ID || old.Bundle.Node.Roles != next.Bundle.Node.Roles || next.Bundle.Trust.CRL.NotBefore < old.Bundle.Trust.CRL.NotBefore || next.Bundle.Node.NotAfter < old.Bundle.Node.NotAfter || !acceptsReplacement(old.Certificate, next.Certificate, false) {
			return ErrRenewal
		}
	} else {
		return err
	}
	canonical, err := json.Marshal(next)
	if err != nil {
		return err
	}
	return p.SaveState(keyID, canonical)
}

var (
	ErrNoPlatformState      = errors.New("состояние устройства ещё не зарегистрировано")
	ErrInvalidPlatformState = errors.New("состояние устройства повреждено")
)

// platformError: ошибки содержимого (нет регистрации, повреждено, неверный ключ) постоянны,
// сбои IPC брокера и Keystore повторяются с backoff.
func platformError(err error) error {
	if errors.Is(err, ErrNoPlatformState) || errors.Is(err, ErrInvalidPlatformState) || errors.Is(err, ErrHandshake) {
		return PermanentError{err}
	}
	return err
}

type ClientConfiguration struct {
	Address, Gateway string
	MTU              int
	Renewal          bool
}

// PlatformClient держит очередь и туннель между TCP-сеансами; смена сети закрывает только транспорт.
type PlatformClient struct {
	Platform                DevicePlatform
	KeyID, Password, Server string
	Dial                    func(context.Context, string) (net.Conn, error)
	Ready                   func(ClientConfiguration) error
	Receive                 func([]byte) error
	Notify                  func(error, time.Duration)
	Out                     chan []byte
	mu                      sync.Mutex
	conn                    net.Conn
}

func (c *PlatformClient) NetworkChanged() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		c.conn.Close()
	}
}
func (c *PlatformClient) Run(ctx context.Context) error {
	return Reconnect(ctx, func(ctx context.Context) error {
		state, err := LoadPlatformState(c.Platform, c.KeyID)
		if err != nil {
			return platformError(err)
		}
		signer, err := PlatformSigner(c.Platform, c.KeyID)
		if err != nil {
			return platformError(err)
		}
		device := DeviceIdentity{state.Certificate, signer}
		policy := state.Bundle.Policy(c.Password)
		if err = ValidateClientState(policy, device); err != nil {
			return err
		}
		conn, err := c.Dial(ctx, c.Server)
		if err != nil {
			return err
		}
		c.mu.Lock()
		c.conn = conn
		c.mu.Unlock()
		defer func() { c.mu.Lock(); c.conn = nil; c.mu.Unlock(); conn.Close() }()
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		defer stop()
		auth, err := ClientHandshake(conn, policy, device)
		if err != nil {
			return err
		}
		defer auth.Endpoint.Close()
		var cfg ClientConfiguration
		if err = json.Unmarshal(auth.Configuration, &cfg); err != nil {
			return PermanentError{err}
		}
		if net.ParseIP(cfg.Address).To4() == nil || net.ParseIP(cfg.Gateway).To4() == nil || cfg.MTU != 1200 || !cfg.Renewal {
			return PermanentError{ErrHandshake}
		}
		for len(c.Out) > 0 {
			<-c.Out
		}
		if err = c.Ready(cfg); err != nil {
			return PermanentError{err}
		}
		renewal := &ClientRenewal{Device: device, Trust: state.Bundle.Trust, Binding: auth.Binding, Persist: func(next cert.Certificate, trust cert.Trust) error {
			updated := state
			updated.Certificate = next
			updated.Bundle.Trust = trust
			data, err := json.Marshal(updated)
			if err != nil {
				return err
			}
			if err = ImportPlatformState(c.Platform, c.KeyID, data); err != nil {
				return err
			}
			state = updated
			return nil
		}}
		validate := func() error {
			if err := state.Bundle.Trust.VerifyLeaf(state.Certificate, cert.Client, time.Now()); err != nil {
				return PermanentError{err}
			}
			return nil
		}
		return RunStream(ctx, conn, auth, c.Out, c.Receive, validate, nil, renewal.Control())
	}, c.Notify)
}
