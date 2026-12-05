package v6

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/asn1"
	"math/big"
)

// Платформенный signer возвращает DER ECDSA над готовым SHA-256 digest.
// Проверяем результат локально: неверный алгоритм/двойное хеширование не уходит в сеть.
func matchesDeviceKey(signer crypto.Signer, expected []byte) bool {
	if signer == nil {
		return false
	}
	key, ok := signer.Public().(*ecdsa.PublicKey)
	return ok && key != nil && key.Curve == elliptic.P256() && key.X != nil && key.Y != nil && key.Curve.IsOnCurve(key.X, key.Y) && bytes.Equal(elliptic.Marshal(key.Curve, key.X, key.Y), expected)
}

func signDeviceDigest(signer crypto.Signer, digest []byte) ([]byte, error) {
	if signer == nil || len(digest) != 32 {
		return nil, ErrHandshake
	}
	key, ok := signer.Public().(*ecdsa.PublicKey)
	if !ok || key == nil || key.Curve != elliptic.P256() || key.X == nil || key.Y == nil || !key.Curve.IsOnCurve(key.X, key.Y) {
		return nil, ErrHandshake
	}
	sig, err := signer.Sign(rand.Reader, digest, crypto.SHA256)
	if err != nil {
		return nil, err
	}
	if len(sig) > 80 || !ecdsa.VerifyASN1(key, digest, sig) {
		return nil, ErrHandshake
	}
	return sig, nil
}

func signDeviceProof(signer crypto.Signer, digest []byte) ([]byte, error) {
	der, err := signDeviceDigest(signer, digest)
	if err != nil {
		return nil, err
	}
	var pair struct{ R, S *big.Int }
	rest, err := asn1.Unmarshal(der, &pair)
	if err != nil || len(rest) != 0 || pair.R == nil || pair.S == nil {
		return nil, ErrHandshake
	}
	out := make([]byte, 64)
	pair.R.FillBytes(out[:32])
	pair.S.FillBytes(out[32:])
	return out, nil
}
