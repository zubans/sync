package v6

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"sync"
	"time"
)

const (
	RecordData      byte   = 1
	RecordControl   byte   = 2
	RecordDummy     byte   = 3
	RecordCombined  byte   = 4
	RecordOverhead         = 17 + 16 + 5
	MaxControlBytes        = 64 * 1024
	MaxEpochPackets uint64 = 1<<32 - 1
)

var ErrRecord = errors.New("неверный или повторный кадр эпохи")

type recordEpoch struct {
	id                          uint64
	tx, rx                      cipher.AEAD
	seq, maxRx, bitmap          uint64
	controlMaxRx, controlBitmap uint64
	txControl, rxControl        int
	txBudget, rxBudget          *EpochBudget
}

// Records — слой данных после аутентифицированного рукопожатия v6, не сам handshake.
// Сертификаты/Noise обязаны проверить роли сторон до передачи сюда EpochKeys.
// Для каждого Records нужны уникальные ключи: один ключ нельзя использовать в двух
// объектах с одинаковым направлением, иначе счётчики nonce начнутся заново.
type Records struct {
	mu            sync.Mutex
	client        bool
	binding       [32]byte
	cover         CoverKind
	limits        EpochLimits
	current       *recordEpoch
	previous      *recordEpoch
	previousUntil time.Time
	last          time.Time
	closed        bool
}

func makeRecordEpoch(keys EpochKeys, client bool, id uint64, limits EpochLimits, now time.Time) (*recordEpoch, error) {
	if keys.ClientToServer == [32]byte{} || keys.ServerToClient == [32]byte{} || keys.ClientToServer == keys.ServerToClient {
		return nil, ErrRecord
	}
	txKey, rxKey := keys.ClientToServer, keys.ServerToClient
	if !client {
		txKey, rxKey = rxKey, txKey
	}
	defer clear(txKey[:])
	defer clear(rxKey[:])
	// Номер эпохи разделяет пространство nonce даже при ошибочном повторе ключевого материала.
	info := string(binary.BigEndian.AppendUint64([]byte("argon4-v6-record-epoch"), id))
	txDerived, err := hkdf.Key(sha256.New, txKey[:], nil, info, 32)
	if err != nil {
		return nil, err
	}
	defer clear(txDerived)
	rxDerived, err := hkdf.Key(sha256.New, rxKey[:], nil, info, 32)
	if err != nil {
		return nil, err
	}
	defer clear(rxDerived)
	txBlock, err := aes.NewCipher(txDerived)
	if err != nil {
		return nil, err
	}
	tx, err := cipher.NewGCM(txBlock)
	if err != nil {
		return nil, err
	}
	rxBlock, err := aes.NewCipher(rxDerived)
	if err != nil {
		return nil, err
	}
	rx, err := cipher.NewGCM(rxBlock)
	if err != nil {
		return nil, err
	}
	tb, err := NewEpochBudget(limits, id, now)
	if err != nil {
		return nil, err
	}
	rb, err := NewEpochBudget(limits, id, now)
	if err != nil {
		return nil, err
	}
	return &recordEpoch{id: id, tx: tx, rx: rx, txBudget: tb, rxBudget: rb}, nil
}

func NewRecords(keys EpochKeys, binding [32]byte, client bool, cover CoverKind, limits EpochLimits, now time.Time) (*Records, error) {
	if binding == [32]byte{} || cover < CoverTorrent || cover > CoverVideo {
		return nil, ErrRecord
	}
	e, err := makeRecordEpoch(keys, client, 1, limits, now)
	if err != nil {
		return nil, err
	}
	return &Records{client: client, binding: binding, cover: cover, limits: limits, current: e, last: now}, nil
}

func (r *Records) clock(now time.Time) time.Time {
	if now.After(r.last) {
		r.last = now
	}
	return r.last
}
func (r *Records) aad(header []byte, outgoing bool) []byte {
	direction := byte(0)
	if r.client != outgoing {
		direction = 1
	}
	a := append([]byte("argon4-v6-record"), r.binding[:]...)
	a = append(a, byte(r.cover), direction)
	return append(a, header...)
}
func recordNonce(seq uint64) []byte {
	n := make([]byte, 12)
	binary.BigEndian.PutUint64(n[4:], seq)
	return n
}

// Seal списывает пользовательский бюджет до шифрования; управляющие кадры имеют
// независимый жёсткий предел, чтобы обновление оставалось возможно после остановки данных.
func (r *Records) Seal(kind byte, payload []byte, padding int, maxWire int, now time.Time) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || padding < 0 || padding > 65535 || len(payload) > 65535 || kind < RecordData || kind > RecordCombined {
		return nil, ErrRecord
	}
	capacity := CoverCapacity(r.cover, maxWire)
	if len(payload)+padding+RecordOverhead > capacity || (kind == RecordDummy && len(payload) != 0) {
		return nil, ErrRecord
	}
	e := r.current
	if e.seq >= MaxEpochPackets {
		return nil, ErrRecord
	}
	dataBytes, controlBytes, err := recordCosts(kind, payload, padding)
	if err != nil || e.txControl > MaxControlBytes-controlBytes {
		return nil, ErrRecord
	}
	if dataBytes > 0 {
		if err := e.txBudget.Reserve(uint64(dataBytes), r.clock(now)); err != nil {
			return nil, err
		}
	}
	e.txControl += controlBytes
	e.seq++
	header := []byte{6}
	header = binary.BigEndian.AppendUint64(header, e.id)
	header = binary.BigEndian.AppendUint64(header, e.seq)
	body := []byte{kind}
	body = binary.BigEndian.AppendUint16(body, uint16(len(payload)))
	body = binary.BigEndian.AppendUint16(body, uint16(padding))
	body = append(body, payload...)
	body = append(body, make([]byte, padding)...)
	defer clear(body)
	packet := e.tx.Seal(header, recordNonce(e.seq), body, r.aad(header, true))
	return WrapCover(r.cover, !r.client, e.seq, packet, maxWire)
}

func seen(e *recordEpoch, seq uint64, control bool) bool {
	if seq == 0 || seq > MaxEpochPackets {
		return true
	}
	maximum, bitmap := e.maxRx, e.bitmap
	if control {
		maximum, bitmap = e.controlMaxRx, e.controlBitmap
	}
	if seq > maximum {
		return false
	}
	d := maximum - seq
	return d >= 64 || bitmap&(uint64(1)<<d) != 0
}
func accept(e *recordEpoch, seq uint64, control bool) {
	maximum, bitmap := &e.maxRx, &e.bitmap
	if control {
		maximum, bitmap = &e.controlMaxRx, &e.controlBitmap
	}
	if seq > *maximum {
		d := seq - *maximum
		if d >= 64 {
			*bitmap = 1
		} else {
			*bitmap = *bitmap<<d | 1
		}
		*maximum = seq
	} else {
		*bitmap |= uint64(1) << (*maximum - seq)
	}
}

// Open возвращает проверенные данные; координатор использует также номер эпохи из open.
func (r *Records) Open(wire []byte, maxWire int, now time.Time) (byte, []byte, error) {
	kind, payload, _, err := r.open(wire, maxWire, now)
	return kind, payload, err
}

func (r *Records) open(wire []byte, maxWire int, now time.Time) (byte, []byte, uint64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, nil, 0, ErrRecord
	}
	packet, err := UnwrapCover(r.cover, r.client, wire, maxWire)
	if err != nil || len(packet) < RecordOverhead || packet[0] != 6 {
		return 0, nil, 0, ErrRecord
	}
	now = r.clock(now)
	if r.previous != nil && !now.Before(r.previousUntil) {
		r.previous = nil
	}
	id := binary.BigEndian.Uint64(packet[1:9])
	seq := binary.BigEndian.Uint64(packet[9:17])
	e := r.current
	if id != e.id {
		e = r.previous
		if e == nil || id != e.id {
			return 0, nil, 0, ErrRecord
		}
	}
	if seq == 0 || seq > MaxEpochPackets {
		return 0, nil, 0, ErrRecord
	}
	body, err := e.rx.Open(nil, recordNonce(seq), packet[17:], r.aad(packet[:17], false))
	if err != nil || len(body) < 5 {
		return 0, nil, 0, ErrRecord
	}
	defer clear(body)
	kind := body[0]
	control := kind == RecordControl || kind == RecordDummy
	if seen(e, seq, control) {
		return 0, nil, 0, ErrRecord
	}
	n := int(binary.BigEndian.Uint16(body[1:3]))
	pad := int(binary.BigEndian.Uint16(body[3:5]))
	if kind < RecordData || kind > RecordCombined || n+pad != len(body)-5 || (kind == RecordDummy && n != 0) {
		return 0, nil, 0, ErrRecord
	}
	for _, v := range body[5+n:] {
		if v != 0 {
			return 0, nil, 0, ErrRecord
		}
	}
	dataBytes, controlBytes, costErr := recordCosts(kind, body[5:5+n], pad)
	if costErr != nil || e.rxControl > MaxControlBytes-controlBytes {
		return 0, nil, 0, ErrRecord
	}
	if dataBytes > 0 {
		if err := e.rxBudget.Reserve(uint64(dataBytes), now); err != nil {
			return 0, nil, 0, err
		}
	}
	e.rxControl += controlBytes
	accept(e, seq, control)
	return kind, append([]byte(nil), body[5:5+n]...), id, nil
}

// Advance вызывается координатором только после подтверждения ключей. Для приёма
// остаётся максимум одна старая эпоха и только на явно ограниченное время.
func (r *Records) Advance(epoch uint64, keys EpochKeys, grace time.Duration, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.current.id == ^uint64(0) || epoch != r.current.id+1 || grace < 0 || grace > 5*time.Second {
		return ErrEpochOrder
	}
	now = r.clock(now)
	e, err := makeRecordEpoch(keys, r.client, epoch, r.limits, now)
	if err != nil {
		return err
	}
	r.previous = r.current
	r.previous.tx = nil
	r.previousUntil = now.Add(grace)
	r.current = e
	if grace == 0 {
		r.previous = nil
	}
	return nil
}

func (r *Records) Usage(now time.Time) (EpochUsage, EpochUsage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return EpochUsage{}, EpochUsage{}, ErrRecord
	}
	now = r.clock(now)
	return r.current.txBudget.Usage(now), r.current.rxBudget.Usage(now), nil
}

func (r *Records) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	r.current = nil
	r.previous = nil
	clear(r.binding[:])
}

func recordCosts(kind byte, payload []byte, padding int) (int, int, error) {
	switch kind {
	case RecordData:
		if len(payload) == 0 {
			return 0, 0, ErrRecord
		}
		return len(payload), 0, nil
	case RecordCombined:
		data, control, err := splitCombined(payload)
		if err != nil {
			return 0, 0, err
		}
		return len(data), len(control) + 2, nil
	case RecordControl, RecordDummy:
		return 0, len(payload) + padding + RecordOverhead, nil
	default:
		return 0, 0, ErrRecord
	}
}

func splitCombined(payload []byte) ([]byte, []byte, error) {
	if len(payload) < 2 {
		return nil, nil, ErrRecord
	}
	n := int(binary.BigEndian.Uint16(payload))
	if n == 0 || n > len(payload)-2 || len(payload)-2-n <= FragmentHeaderSize {
		return nil, nil, ErrRecord
	}
	return payload[2 : 2+n], payload[2+n:], nil
}
