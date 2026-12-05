package v6

import (
	"bytes"
	"crypto/ecdh"
	"crypto/mlkem"
	"crypto/rand"
	"os"
	"path/filepath"
	"time"

	"cep/argon4/cert"
)

// StageNodeRotation сохраняет стабильный ID узла для ограничений клиентов,
// но создаёт новые X25519/ML-KEM ключи. Результат не активируется автоматически.
func StageNodeRotation(dir string, b Bundle, a *cert.Authority, now time.Time) error {
	next, e := RenewLeaf(a, b.Trust, b.Node, now, true)
	if e != nil {
		return e
	}
	x, e := ecdh.X25519().GenerateKey(rand.Reader)
	if e != nil {
		return e
	}
	kem, e := mlkem.GenerateKey768()
	if e != nil {
		return e
	}
	fresh := DiskIdentity{X25519: x.Bytes(), KEM: kem.Bytes()}
	next.Public = append(x.PublicKey().Bytes(), kem.EncapsulationKey().Bytes()...)
	next, e = a.Sign(next)
	if e != nil {
		return e
	}
	fresh.Certificate = next
	b.Node = next
	if e = b.Trust.VerifyLeaf(next, cert.Node, now); e != nil {
		return e
	}
	if e = os.Mkdir(dir, 0700); e != nil {
		return e
	}
	if e = WritePrivateJSON(filepath.Join(dir, "node.json"), fresh); e != nil {
		return e
	}
	return WritePrivateJSON(filepath.Join(dir, "bundle.json"), b)
}

// StageNodeRollback повторно удостоверяет прежний ключ актуальным CA и CRL.
// Снимок доверия из прежнего runtime не используется: отзывы не откатываются.
func StageNodeRollback(dir string, b Bundle, previous DiskIdentity, a *cert.Authority, now time.Time) error {
	if previous.Certificate.ID != b.Node.ID || previous.Certificate.Roles != b.Node.Roles {
		return ErrRenewal
	}
	if e := b.Trust.VerifyLeaf(b.Node, cert.Node, now); e != nil {
		return e
	}
	identity, e := previous.NodeIdentity()
	if e != nil {
		return e
	}
	public := append(identity.X25519.PublicKey().Bytes(), identity.KEM.EncapsulationKey().Bytes()...)
	if !bytes.Equal(public, previous.Certificate.Public) {
		return ErrRenewal
	}
	next, e := RenewLeaf(a, b.Trust, previous.Certificate, now, false)
	if e != nil {
		return e
	}
	if next.NotAfter < b.Node.NotAfter {
		return ErrRenewal
	}
	previous.Certificate = next
	b.Node = next
	if e = os.Mkdir(dir, 0700); e != nil {
		return e
	}
	if e = WritePrivateJSON(filepath.Join(dir, "node.json"), previous); e != nil {
		return e
	}
	return WritePrivateJSON(filepath.Join(dir, "bundle.json"), b)
}

// InstallDeviceCertificate не принимает изменение ключа, ID или прав устройства.
// Может применяться после ручного восстановления истёкшего сертификата.
func InstallDeviceCertificate(path string, trust cert.Trust, next cert.Certificate, now time.Time) error {
	var d DiskIdentity
	if e := ReadPrivateJSON(path, &d); e != nil {
		return e
	}
	if !acceptsReplacement(d.Certificate, next, true) {
		return ErrRenewal
	}
	if e := trust.VerifyLeaf(next, cert.Client, now); e != nil {
		return e
	}
	device, e := d.DeviceIdentity()
	if e != nil {
		return e
	}
	if !matchesDeviceKey(device.Signer, next.Public) {
		return ErrRenewal
	}
	d.Certificate = next
	return ReplacePrivateJSON(path, d)
}

// InstallBundle проверяет новую привязку узла перед административным переключением.
// Смена корня, ID узла или расширение его роли требует отдельного подключения.
func InstallBundle(path string, next Bundle, now time.Time) error {
	var old Bundle
	if e := ReadPrivateJSON(path, &old); e != nil {
		return e
	}
	if old.Trust.Root.ID != next.Trust.Root.ID || !bytes.Equal(old.Trust.Root.Public, next.Trust.Root.Public) || old.Node.ID != next.Node.ID || old.Node.Roles != next.Node.Roles || next.Node.NotAfter < old.Node.NotAfter || next.Trust.CRL.NotBefore < old.Trust.CRL.NotBefore {
		return ErrRenewal
	}
	if e := next.Trust.VerifyLeaf(next.Node, cert.Node, now); e != nil {
		return e
	}
	if e := validateBundleShape(next); e != nil {
		return e
	}
	return ReplacePrivateJSON(path, next)
}

// validateBundleShape — параметры оболочки, общие для Linux и аппаратных клиентов.
func validateBundleShape(b Bundle) error {
	if e := b.Limits.Validate(); e != nil {
		return e
	}
	if b.Cover < CoverTorrent || b.Cover > CoverVideo || b.MaxWire < 576 || b.MaxWire > 16384 {
		return ErrRenewal
	}
	return nil
}
