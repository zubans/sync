package v6

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/mlkem"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"math/big"
	"net"
	"time"

	"cep/argon4/cert"
	"github.com/flynn/noise"
	"golang.org/x/crypto/argon2"
)

var ErrHandshake = errors.New("рукопожатие Argon6 отклонено")

type NodeIdentity struct {
	Certificate cert.Certificate
	X25519      *ecdh.PrivateKey
	KEM         *mlkem.DecapsulationKey768
}
type DeviceIdentity struct {
	Certificate cert.Certificate
	Signer      *ecdsa.PrivateKey
}
type HandshakePolicy struct {
	Trust       cert.Trust
	Node        cert.Certificate
	PasswordKey [32]byte
	Cover       CoverKind
	Limits      EpochLimits
	MaxWire     int
}
type Authenticated struct {
	Endpoint      *Endpoint
	Peer          cert.Certificate
	Binding       [32]byte
	Configuration []byte
}

// PasswordKey выполняется при загрузке конфигурации, а не для каждого сетевого пакета.
func PasswordKey(password string, nodeID [16]byte) [32]byte {
	b := argon2.IDKey([]byte(password), nodeID[:], 3, 64*1024, 2, 32)
	defer clear(b)
	var key [32]byte
	copy(key[:], b)
	return key
}

func WriteFrame(w io.Writer, b []byte) error {
	if len(b) == 0 || len(b) > 32768 {
		return ErrHandshake
	}
	frame := binary.BigEndian.AppendUint16(nil, uint16(len(b)))
	frame = append(frame, b...)
	for len(frame) > 0 {
		n, e := w.Write(frame)
		if e != nil {
			return e
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		frame = frame[n:]
	}
	return nil
}

func ReadFrame(r io.Reader, max int) ([]byte, error) {
	var h [2]byte
	if _, e := io.ReadFull(r, h[:]); e != nil {
		return nil, e
	}
	n := int(binary.BigEndian.Uint16(h[:]))
	if n == 0 || n > max || n > 32768 {
		return nil, ErrHandshake
	}
	b := make([]byte, n)
	_, e := io.ReadFull(r, b)
	return b, e
}

func handshakeSecret(password [32]byte, kem, prelude []byte) ([32]byte, cipher.AEAD, error) {
	b, e := hkdf.Key(sha256.New, kem, password[:], "argon6-IKpsk2-MLKEM768/"+string(prelude), 32)
	if e != nil {
		return [32]byte{}, nil, e
	}
	defer clear(b)
	var psk [32]byte
	copy(psk[:], b)
	block, e := aes.NewCipher(b)
	if e != nil {
		return psk, nil, e
	}
	a, e := cipher.NewGCM(block)
	return psk, a, e
}

func noiseState(client bool, static noise.DHKey, node cert.Certificate, psk [32]byte, prelude []byte) (*noise.HandshakeState, error) {
	cfg := noise.Config{CipherSuite: noise.NewCipherSuite(noise.DH25519, noise.CipherAESGCM, noise.HashSHA256), Pattern: noise.HandshakeIK, Initiator: client, StaticKeypair: static, PresharedKey: psk[:], PresharedKeyPlacement: 2, Prologue: append([]byte("argon6-v1/"), prelude...)}
	if client {
		cfg.PeerStatic = node.Public[:32]
	}
	return noise.NewHandshakeState(cfg)
}

func proofDigest(prelude, static []byte, node cert.Certificate) [32]byte {
	h := sha256.New()
	h.Write([]byte("argon6-device-proof"))
	h.Write(prelude)
	h.Write(static)
	h.Write(node.ID[:])
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func exportHandshake(hs *noise.HandshakeState, a, b *noise.CipherState) (EpochKeys, [32]byte, error) {
	ka, kb := a.UnsafeKey(), b.UnsafeKey()
	secret := append(append([]byte{}, ka[:]...), kb[:]...)
	defer clear(secret)
	var binding [32]byte
	copy(binding[:], hs.ChannelBinding())
	var keys EpochKeys
	for _, v := range []struct {
		name string
		out  *[32]byte
	}{{"root", &keys.Root}, {"c2s", &keys.ClientToServer}, {"s2c", &keys.ServerToClient}, {"cover", &keys.Cover}} {
		x, e := hkdf.Key(sha256.New, secret, binding[:], "argon6-initial/"+v.name, 32)
		if e != nil {
			return EpochKeys{}, binding, e
		}
		copy(v.out[:], x)
		clear(x)
	}
	return keys, binding, nil
}

func policyBytes(p HandshakePolicy) []byte {
	b := []byte{byte(p.Cover)}
	b = binary.BigEndian.AppendUint32(b, uint32(p.MaxWire))
	b = binary.BigEndian.AppendUint64(b, p.Limits.MaxBytes)
	b = binary.BigEndian.AppendUint64(b, uint64(p.Limits.MaxAge))
	b = binary.BigEndian.AppendUint64(b, p.Limits.RefreshBytes)
	return binary.BigEndian.AppendUint64(b, uint64(p.Limits.RefreshAge))
}

func validatePolicy(p HandshakePolicy) error {
	if p.PasswordKey == [32]byte{} || p.MaxWire < 576 || p.MaxWire > 16384 || CoverCapacity(p.Cover, p.MaxWire) < 256 || p.Node.Roles&cert.RoleExit == 0 {
		return ErrHandshake
	}
	if e := p.Limits.Validate(); e != nil {
		return e
	}
	return p.Trust.VerifyLeaf(p.Node, cert.Node, time.Now())
}

// ClientHandshake связывает сертификат устройства, Noise, KEM, политику и exporter.
// Внешнее KEM-шифрование защищает сертификат уже в первом сообщении IK.
func ClientHandshake(conn net.Conn, p HandshakePolicy, device DeviceIdentity) (*Authenticated, error) {
	if e := validatePolicy(p); e != nil {
		return nil, e
	}
	if e := p.Trust.VerifyLeaf(device.Certificate, cert.Client, time.Now()); e != nil {
		return nil, e
	}
	if device.Signer == nil || !bytes.Equal(elliptic.Marshal(elliptic.P256(), device.Signer.X, device.Signer.Y), device.Certificate.Public) || !bytes.Equal(device.Certificate.Scope, p.Node.ID[:]) {
		return nil, ErrHandshake
	}
	if e := conn.SetDeadline(time.Now().Add(15 * time.Second)); e != nil {
		return nil, e
	}
	defer conn.SetDeadline(time.Time{})
	ek, e := mlkem.NewEncapsulationKey768(p.Node.Public[32:])
	if e != nil {
		return nil, e
	}
	kem, ct := ek.Encapsulate()
	defer clear(kem)
	prelude := []byte{6}
	nonce := make([]byte, 32)
	if _, e = rand.Read(nonce); e != nil {
		return nil, e
	}
	prelude = append(prelude, nonce...)
	prelude = append(prelude, ct...)
	prelude = append(prelude, policyBytes(p)...)
	psk, outer, e := handshakeSecret(p.PasswordKey, kem, prelude)
	if e != nil {
		return nil, e
	}
	defer clear(psk[:])
	static, e := noise.DH25519.GenerateKeypair(rand.Reader)
	if e != nil {
		return nil, e
	}
	defer clear(static.Private)
	hs, e := noiseState(true, static, p.Node, psk, prelude)
	if e != nil {
		return nil, e
	}
	cb, e := device.Certificate.MarshalBinary()
	if e != nil {
		return nil, e
	}
	digest := proofDigest(prelude, static.Public, p.Node)
	r, s, e := ecdsa.Sign(rand.Reader, device.Signer, digest[:])
	if e != nil {
		return nil, e
	}
	payload := binary.BigEndian.AppendUint16(nil, uint16(len(cb)))
	payload = append(payload, cb...)
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	payload = append(payload, sig...)
	msg, _, _, e := hs.WriteMessage(nil, payload)
	if e != nil {
		return nil, e
	}
	request := append(bytes.Clone(prelude), outer.Seal(nil, make([]byte, 12), msg, prelude)...)
	request = append(request, refreshMAC(p.PasswordKey[:], "argon6-prefilter", request)...)
	if e = WriteFrame(conn, request); e != nil {
		return nil, e
	}
	response, e := ReadFrame(conn, 32768)
	if e != nil {
		return nil, e
	}
	config, a, b, e := hs.ReadMessage(nil, response)
	if e != nil || a == nil || b == nil {
		return nil, ErrHandshake
	}
	keys, binding, e := exportHandshake(hs, a, b)
	if e != nil {
		return nil, e
	}
	defer keys.Clear()
	finished := refreshMAC(keys.Root[:], "argon6-client-finished", binding[:])
	if e = WriteFrame(conn, finished); e != nil {
		return nil, e
	}
	ack, e := ReadFrame(conn, 32)
	if e != nil || !hmac.Equal(ack, refreshMAC(keys.Root[:], "argon6-server-finished", binding[:])) {
		return nil, ErrHandshake
	}
	ep, e := NewEndpoint(EndpointOptions{Client: true, Keys: keys, Binding: binding, Cover: p.Cover, Limits: p.Limits, MaxWire: p.MaxWire, RefreshTimeout: 10 * time.Second}, time.Now())
	if e != nil {
		return nil, e
	}
	return &Authenticated{Endpoint: ep, Peer: p.Node, Binding: binding, Configuration: config}, nil
}

func ServerHandshake(conn net.Conn, p HandshakePolicy, node NodeIdentity, config func(cert.Certificate) ([]byte, error)) (*Authenticated, error) {
	if e := validatePolicy(p); e != nil {
		return nil, e
	}
	if node.X25519 == nil || node.KEM == nil || node.Certificate.ID != p.Node.ID || !bytes.Equal(node.X25519.PublicKey().Bytes(), p.Node.Public[:32]) || !bytes.Equal(node.KEM.EncapsulationKey().Bytes(), p.Node.Public[32:]) {
		return nil, ErrHandshake
	}
	if e := conn.SetDeadline(time.Now().Add(15 * time.Second)); e != nil {
		return nil, e
	}
	defer conn.SetDeadline(time.Time{})
	request, e := ReadFrame(conn, 32768)
	if e != nil {
		return nil, e
	}
	plen := 1 + 32 + mlkem.CiphertextSize768 + len(policyBytes(p))
	// Семейство оболочки выбирает клиент; остальная политика фиксируется узлом.
	if len(request) >= plen {
		p.Cover = CoverKind(request[33+mlkem.CiphertextSize768])
		if p.Cover < CoverTorrent || p.Cover > CoverVideo {
			return nil, ErrHandshake
		}
	}
	if len(request) < plen+32+16 || request[0] != 6 || !hmac.Equal(request[len(request)-32:], refreshMAC(p.PasswordKey[:], "argon6-prefilter", request[:len(request)-32])) || !bytes.Equal(request[33+mlkem.CiphertextSize768:plen], policyBytes(p)) {
		return nil, ErrHandshake
	}
	prelude := request[:plen]
	kem, e := node.KEM.Decapsulate(request[33 : 33+mlkem.CiphertextSize768])
	if e != nil {
		return nil, ErrHandshake
	}
	defer clear(kem)
	psk, outer, e := handshakeSecret(p.PasswordKey, kem, prelude)
	if e != nil {
		return nil, e
	}
	defer clear(psk[:])
	msg, e := outer.Open(nil, make([]byte, 12), request[plen:len(request)-32], prelude)
	if e != nil {
		return nil, ErrHandshake
	}
	hs, e := noiseState(false, noise.DHKey{Private: node.X25519.Bytes(), Public: node.X25519.PublicKey().Bytes()}, p.Node, psk, prelude)
	if e != nil {
		return nil, e
	}
	payload, _, _, e := hs.ReadMessage(nil, msg)
	if e != nil || len(payload) < 2 {
		return nil, ErrHandshake
	}
	n := int(binary.BigEndian.Uint16(payload))
	if n > cert.MaxSize || len(payload) != 2+n+64 {
		return nil, ErrHandshake
	}
	peer, e := cert.Parse(payload[2 : 2+n])
	if e != nil {
		return nil, e
	}
	if e = p.Trust.VerifyLeaf(peer, cert.Client, time.Now()); e != nil {
		return nil, e
	}
	if !bytes.Equal(peer.Scope, p.Node.ID[:]) {
		return nil, ErrHandshake
	}
	x, y := elliptic.Unmarshal(elliptic.P256(), peer.Public)
	if x == nil {
		return nil, ErrHandshake
	}
	digest := proofDigest(prelude, hs.PeerStatic(), p.Node)
	sig := payload[2+n:]
	if !ecdsa.Verify(&ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return nil, ErrHandshake
	}
	configuration, e := config(peer)
	if e != nil {
		return nil, e
	}
	response, a, b, e := hs.WriteMessage(nil, configuration)
	if e != nil || a == nil || b == nil {
		return nil, ErrHandshake
	}
	keys, binding, e := exportHandshake(hs, a, b)
	if e != nil {
		return nil, e
	}
	defer keys.Clear()
	if e = WriteFrame(conn, response); e != nil {
		return nil, e
	}
	finished, e := ReadFrame(conn, 32)
	if e != nil || !hmac.Equal(finished, refreshMAC(keys.Root[:], "argon6-client-finished", binding[:])) {
		return nil, ErrHandshake
	}
	if e = WriteFrame(conn, refreshMAC(keys.Root[:], "argon6-server-finished", binding[:])); e != nil {
		return nil, e
	}
	ep, e := NewEndpoint(EndpointOptions{Keys: keys, Binding: binding, Cover: p.Cover, Limits: p.Limits, MaxWire: p.MaxWire, RefreshTimeout: 10 * time.Second}, time.Now())
	if e != nil {
		return nil, e
	}
	return &Authenticated{Endpoint: ep, Peer: peer, Binding: binding, Configuration: configuration}, nil
}
