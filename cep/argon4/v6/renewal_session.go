package v6

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"cep/argon4/cert"
)

// ServerRenewal проверяет привязку запроса к текущему сеансу до обращения к CA.
// Смена сертификата в auth сохраняет проверки CRL и срока для длительного соединения.
func ServerRenewal(ctx context.Context, auth *Authenticated, trust func() (cert.Trust, error), node cert.Certificate, issue func(context.Context, RenewalRequest) (RenewalResponse, error)) *Control {
	next := time.Time{}
	return &Control{Receive: func(data []byte) ([]byte, error) {
		var r RenewalRequest
		if e := decodeControl(data, &r); e != nil {
			return nil, e
		}
		denied := func() ([]byte, error) { return json.Marshal(RenewalResponse{Nonce: r.Nonce, Denied: true}) }
		now := time.Now()
		if now.Before(next) {
			return denied()
		}
		next = now.Add(10 * time.Second)
		current, e := trust()
		if e != nil {
			return denied()
		}
		if r.Binding != auth.Binding || !sameSubject(r.Certificate, auth.Peer) {
			return denied()
		}
		if e = VerifyRenewal(r, current, node, now); e != nil {
			return denied()
		}
		res, e := issue(ctx, r)
		if e != nil {
			return denied()
		}
		if e = checkRenewalResponse(res, r, current, now); e != nil {
			return denied()
		}
		auth.Peer = res.Certificate
		return json.Marshal(res)
	}}
}
func checkRenewalResponse(res RenewalResponse, req RenewalRequest, pinned cert.Trust, now time.Time) error {
	if res.Denied || res.Nonce != req.Nonce || res.Trust.Root.ID != pinned.Root.ID || !bytes.Equal(res.Trust.Root.Public, pinned.Root.Public) || res.Trust.CRL.NotBefore < pinned.CRL.NotBefore {
		return ErrRenewal
	}
	if !sameSubject(res.Certificate, req.Certificate) || res.Certificate.NotAfter < req.Certificate.NotAfter {
		return ErrRenewal
	}
	return res.Trust.VerifyLeaf(res.Certificate, cert.Client, now)
}

// ClientRenewal обновляет сертификат за семь дней до срока, а CRL — каждые шесть часов.
// Повторы ограничены экспоненциальной задержкой; запись выполняется до смены состояния.
type ClientRenewal struct {
	Device         DeviceIdentity
	Trust          cert.Trust
	Binding        [32]byte
	Persist        func(cert.Certificate, cert.Trust) error
	Notify         func(string)
	next, deadline time.Time
	pending        *RenewalRequest
	retry          time.Duration
}

func (c *ClientRenewal) failed(now time.Time) {
	if c.Notify != nil {
		c.Notify("продление не завершено; запланирована повторная попытка")
	}
	if c.retry == 0 {
		c.retry = 30 * time.Second
	} else {
		c.retry *= 2
	}
	if c.retry > 15*time.Minute {
		c.retry = 15 * time.Minute
	}
	c.next = now.Add(c.retry)
	c.pending = nil
}
func (c *ClientRenewal) Control() *Control { return &Control{Tick: c.tick, Receive: c.receive} }
func (c *ClientRenewal) tick(now time.Time) ([]byte, error) {
	if now.Unix() >= c.Device.Certificate.NotAfter {
		return nil, errors.New("сертификат истёк: требуется административное восстановление")
	}
	if c.pending != nil {
		if !now.Before(c.deadline) {
			c.failed(now)
		}
		return nil, nil
	}
	if now.Before(c.next) {
		return nil, nil
	}
	r, e := NewRenewalRequest(c.Device, c.Binding, now)
	if e != nil {
		return nil, e
	}
	c.pending = &r
	c.deadline = now.Add(120 * time.Second)
	return json.Marshal(r)
}
func (c *ClientRenewal) receive(data []byte) ([]byte, error) {
	var res RenewalResponse
	if e := decodeControl(data, &res); e != nil {
		return nil, e
	}
	if c.pending == nil || res.Nonce != c.pending.Nonce {
		return nil, nil
	}
	now := time.Now()
	if e := checkRenewalResponse(res, *c.pending, c.Trust, now); e != nil {
		c.failed(now)
		return nil, nil
	}
	if c.Persist == nil {
		return nil, ErrRenewal
	}
	if e := c.Persist(res.Certificate, res.Trust); e != nil {
		c.failed(now)
		return nil, nil
	}
	c.Device.Certificate = res.Certificate
	c.Trust = res.Trust
	c.pending = nil
	c.retry = 0
	c.next = now.Add(6 * time.Hour)
	due := time.Unix(res.Certificate.NotAfter, 0).Add(-RenewBefore)
	if due.After(now) && due.Before(c.next) {
		c.next = due
	}
	return nil, nil
}
