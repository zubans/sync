package v6

import (
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/mlkem"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"sync"
)

const (
	RefreshOfferSize = 8 + 32 + 32 + mlkem.EncapsulationKeySize768 + 32
	RefreshReplySize = 8 + 32 + 32 + mlkem.CiphertextSize768 + 32
)

var ErrRefresh = errors.New("неверное подтверждение постквантового обновления")

// EpochKeys получаются только после обмена внутри уже аутентифицированной сессии.
// Root не используется как ключ AES; отдельные метки исключают смешивание назначений.
type EpochKeys struct {
	Root           [32]byte
	ClientToServer [32]byte
	ServerToClient [32]byte
	Cover          [32]byte
}

func (k *EpochKeys) Clear() {
	clear(k.Root[:])
	clear(k.ClientToServer[:])
	clear(k.ServerToClient[:])
	clear(k.Cover[:])
}

func refreshMAC(key []byte, label string, parts ...[]byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(label))
	for _, p := range parts {
		m.Write(p)
	}
	return m.Sum(nil)
}

func deriveEpoch(root [32]byte, dh, kem, offer, reply []byte) (EpochKeys, [32]byte, error) {
	transcript := sha256.New()
	transcript.Write([]byte("argon4-v6-refresh-transcript"))
	transcript.Write(offer)
	transcript.Write(reply)
	th := transcript.Sum(nil)
	ikm := append(append(make([]byte, 0, 64), dh...), kem...)
	defer clear(ikm)
	secret, err := hkdf.Extract(sha256.New, ikm, root[:])
	if err != nil {
		return EpochKeys{}, [32]byte{}, err
	}
	defer clear(secret)
	var keys EpochKeys
	var finished [32]byte
	outputs := []struct {
		label string
		out   *[32]byte
	}{
		{"root", &keys.Root}, {"c2s", &keys.ClientToServer}, {"s2c", &keys.ServerToClient}, {"cover", &keys.Cover}, {"finished", &finished},
	}
	for _, o := range outputs {
		v, e := hkdf.Expand(sha256.New, secret, "argon4-v6-refresh/"+o.label+string(th), 32)
		if e != nil {
			keys.Clear()
			clear(finished[:])
			return EpochKeys{}, [32]byte{}, e
		}
		copy(o.out[:], v)
		clear(v)
	}
	return keys, finished, nil
}

// RefreshInitiator хранит эфемерные секреты одной попытки. Offer повторяется побайтно;
// повторный BeginRefresh для той же эпохи не является повторной отправкой.
// Это механизм rekey, не замена сертификатного рукопожатия Noise.
type RefreshInitiator struct {
	mu     sync.Mutex
	root   [32]byte
	dh     *ecdh.PrivateKey
	kem    *mlkem.DecapsulationKey768
	offer  []byte
	closed bool
}

func BeginRefresh(root, binding [32]byte, nextEpoch uint64) (*RefreshInitiator, []byte, error) {
	if nextEpoch < 2 || root == [32]byte{} || binding == [32]byte{} {
		return nil, nil, ErrRefresh
	}
	dh, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	kem, err := mlkem.GenerateKey768()
	if err != nil {
		return nil, nil, err
	}
	offer := make([]byte, 0, RefreshOfferSize)
	offer = binary.BigEndian.AppendUint64(offer, nextEpoch)
	offer = append(offer, binding[:]...)
	offer = append(offer, dh.PublicKey().Bytes()...)
	offer = append(offer, kem.EncapsulationKey().Bytes()...)
	offer = append(offer, refreshMAC(root[:], "argon4-v6-refresh-offer", offer)...)
	return &RefreshInitiator{root: root, dh: dh, kem: kem, offer: offer}, append([]byte(nil), offer...), nil
}

// RefreshResponder не выдаёт новые ключи до подтверждения владения обоими секретами.
type RefreshResponder struct {
	mu        sync.Mutex
	keys      EpochKeys
	finished  [32]byte
	replyHash [32]byte
	closed    bool
}

func AnswerRefresh(root, binding [32]byte, nextEpoch uint64, offer []byte) (*RefreshResponder, []byte, error) {
	if nextEpoch < 2 || root == [32]byte{} || binding == [32]byte{} || len(offer) != RefreshOfferSize || binary.BigEndian.Uint64(offer) != nextEpoch ||
		!hmac.Equal(offer[8:40], binding[:]) || !hmac.Equal(offer[len(offer)-32:], refreshMAC(root[:], "argon4-v6-refresh-offer", offer[:len(offer)-32])) {
		return nil, nil, ErrRefresh
	}
	peer, err := ecdh.X25519().NewPublicKey(offer[40:72])
	if err != nil {
		return nil, nil, ErrRefresh
	}
	pub, err := mlkem.NewEncapsulationKey768(offer[72 : len(offer)-32])
	if err != nil {
		return nil, nil, ErrRefresh
	}
	dh, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	dhSecret, err := dh.ECDH(peer)
	if err != nil {
		return nil, nil, ErrRefresh
	}
	defer clear(dhSecret)
	kemSecret, ciphertext := pub.Encapsulate()
	defer clear(kemSecret)
	reply := make([]byte, 0, RefreshReplySize)
	reply = binary.BigEndian.AppendUint64(reply, nextEpoch)
	reply = append(reply, binding[:]...)
	reply = append(reply, dh.PublicKey().Bytes()...)
	reply = append(reply, ciphertext...)
	keys, finished, err := deriveEpoch(root, dhSecret, kemSecret, offer, reply)
	if err != nil {
		return nil, nil, err
	}
	reply = append(reply, refreshMAC(finished[:], "argon4-v6-refresh-server", offer, reply)...)
	return &RefreshResponder{keys: keys, finished: finished, replyHash: sha256.Sum256(reply)}, reply, nil
}

func (r *RefreshInitiator) Finish(reply []byte) (EpochKeys, []byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || len(reply) != RefreshReplySize || !hmac.Equal(reply[:40], r.offer[:40]) {
		return EpochKeys{}, nil, ErrRefresh
	}
	peer, err := ecdh.X25519().NewPublicKey(reply[40:72])
	if err != nil {
		return EpochKeys{}, nil, ErrRefresh
	}
	dhSecret, err := r.dh.ECDH(peer)
	if err != nil {
		return EpochKeys{}, nil, ErrRefresh
	}
	defer clear(dhSecret)
	kemSecret, err := r.kem.Decapsulate(reply[72 : len(reply)-32])
	if err != nil {
		return EpochKeys{}, nil, ErrRefresh
	}
	defer clear(kemSecret)
	keys, finished, err := deriveEpoch(r.root, dhSecret, kemSecret, r.offer, reply[:len(reply)-32])
	if err != nil {
		return EpochKeys{}, nil, err
	}
	defer clear(finished[:])
	if !hmac.Equal(reply[len(reply)-32:], refreshMAC(finished[:], "argon4-v6-refresh-server", r.offer, reply[:len(reply)-32])) {
		keys.Clear()
		return EpochKeys{}, nil, ErrRefresh
	}
	h := sha256.Sum256(reply)
	confirm := refreshMAC(finished[:], "argon4-v6-refresh-client", h[:])
	r.closeLocked()
	return keys, confirm, nil
}

func (r *RefreshResponder) Confirm(confirm []byte) (EpochKeys, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || !hmac.Equal(confirm, refreshMAC(r.finished[:], "argon4-v6-refresh-client", r.replyHash[:])) {
		return EpochKeys{}, ErrRefresh
	}
	keys := r.keys
	r.closeLocked()
	return keys, nil
}

func (r *RefreshInitiator) closeLocked() {
	r.closed = true
	clear(r.root[:])
	r.dh = nil
	r.kem = nil
	clear(r.offer)
	r.offer = nil
}
func (r *RefreshInitiator) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closeLocked()
}
func (r *RefreshResponder) closeLocked() {
	r.closed = true
	r.keys.Clear()
	clear(r.finished[:])
}
func (r *RefreshResponder) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closeLocked()
}
