package v6

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"sync"
	"time"
)

const (
	refreshOffer   uint64 = 1
	refreshReply   uint64 = 2
	refreshConfirm uint64 = 3
	refreshAck     uint64 = 4
	refreshCommit  uint64 = 5
	refreshRequest uint64 = 6
)

var ErrRefreshPending = errors.New("ожидается подтверждение новой эпохи")
var ErrEndpointClosed = errors.New("канал закрыт; требуется новое аутентифицированное рукопожатие")

type cachedControl struct {
	wires             [][]byte
	expires, lastSent time.Time
}

type cachedMessage struct {
	hash    [32]byte
	result  ReceiveResult
	expires time.Time
}

type EndpointOptions struct {
	Client bool
	// Keys и Binding поступают из прошедшего проверку сертификатов Noise-handshake.
	Keys           EpochKeys
	Binding        [32]byte
	Cover          CoverKind
	Limits         EpochLimits
	MaxWire        int
	RefreshTimeout time.Duration
}

// Endpoint связывает эпохи, фрагменты, AEAD и снимаемую оболочку. Poll вызывается
// транспортом регулярно; скрытого fallback на v5 или парольный handshake нет.
type Endpoint struct {
	mu                        sync.Mutex
	client                    bool
	root, binding             [32]byte
	records                   *Records
	assembler                 *ControlAssembler
	maxWire, slot             int
	epoch                     uint64
	state                     uint64
	initiator                 *RefreshInitiator
	responder                 *RefreshResponder
	pending                   EpochKeys
	lastMessage               [][]byte
	queuedControl             [][]byte
	deadline, nextRetry, last time.Time
	timeout                   time.Duration
	cache                     map[[32]byte]cachedControl
	messages                  map[uint64]cachedMessage
	closed                    bool
}

type ReceiveResult struct {
	Data         []byte
	Outgoing     [][]byte
	EpochChanged bool
}

func NewEndpoint(o EndpointOptions, now time.Time) (*Endpoint, error) {
	if o.Keys.Root == [32]byte{} || o.RefreshTimeout <= 0 || o.RefreshTimeout > 30*time.Second {
		return nil, ErrRefresh
	}
	slot := CoverCapacity(o.Cover, o.MaxWire) - RecordOverhead
	if slot < 64 {
		return nil, ErrCoverFrame
	}
	r, err := NewRecords(o.Keys, o.Binding, o.Client, o.Cover, o.Limits, now)
	if err != nil {
		return nil, err
	}
	a, err := NewControlAssembler(o.RefreshTimeout)
	if err != nil {
		r.Close()
		return nil, err
	}
	return &Endpoint{
		client: o.Client, root: o.Keys.Root, binding: o.Binding,
		records: r, assembler: a,
		maxWire: o.MaxWire, slot: min(slot, MaxControlMessage),
		epoch: 1, timeout: o.RefreshTimeout, last: now,
		cache:    make(map[[32]byte]cachedControl),
		messages: make(map[uint64]cachedMessage),
	}, nil
}

func cloneWires(w [][]byte) [][]byte {
	out := make([][]byte, len(w))
	for i := range w {
		out[i] = append([]byte(nil), w[i]...)
	}
	return out
}

func (e *Endpoint) check(now time.Time) (time.Time, error) {
	if now.After(e.last) {
		e.last = now
	}
	now = e.last
	if e.closed {
		return now, ErrEndpointClosed
	}
	if e.state != 0 && !now.Before(e.deadline) {
		e.closeLocked()
		return now, ErrEndpointClosed
	}
	for k, c := range e.cache {
		if !now.Before(c.expires) {
			delete(e.cache, k)
		}
	}
	for k, c := range e.messages {
		if !now.Before(c.expires) {
			delete(e.messages, k)
		}
	}
	return now, nil
}

func (e *Endpoint) message(stage, epoch uint64, p []byte, now time.Time) ([][]byte, error) {
	if epoch == 0 || epoch > (^uint64(0)>>4) {
		return nil, ErrEpochOrder
	}
	fragments, err := FragmentControl(epoch<<4|stage, p, e.slot)
	if err != nil {
		return nil, err
	}
	var out [][]byte
	for _, f := range fragments {
		wire, err := e.records.Seal(RecordControl, f, 0, e.maxWire, now)
		if err != nil {
			return nil, err
		}
		out = append(out, wire)
	}
	return out, nil
}

func (e *Endpoint) remember(wires [][]byte, now time.Time) {
	e.lastMessage = cloneWires(wires)
	e.nextRetry = now.Add(time.Second)
}

func (e *Endpoint) begin(now time.Time) ([][]byte, error) {
	if !e.client || e.state != 0 {
		return nil, ErrRefreshPending
	}
	init, offer, err := BeginRefresh(e.root, e.binding, e.epoch+1)
	if err != nil {
		return nil, err
	}
	wires, err := e.message(refreshOffer, e.epoch+1, offer, now)
	if err != nil {
		init.Close()
		return nil, err
	}
	e.initiator = init
	e.state = refreshOffer
	e.deadline = now.Add(e.timeout)
	e.remember(wires, now)
	return wires, nil
}

// StartRefresh позволяет политике начать обновление до мягкого порога бюджета.
func (e *Endpoint) StartRefresh(now time.Time) ([][]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now, err := e.check(now)
	if err != nil {
		return nil, err
	}
	return e.begin(now)
}

// QueueRefresh размещает offer в свободном padding следующих пользовательских кадров.
// Если трафика нет или он теряется, Poll через секунду отправляет обычные фрагменты.
func (e *Endpoint) QueueRefresh(slot int, now time.Time) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	now, err := e.check(now)
	if err != nil {
		return err
	}
	if slot < 64 || slot > e.slot || !e.client || e.state != 0 {
		return ErrRefreshPending
	}
	init, offer, err := BeginRefresh(e.root, e.binding, e.epoch+1)
	if err != nil {
		return err
	}
	fragments, err := FragmentControl((e.epoch+1)<<4|refreshOffer, offer, slot)
	if err != nil {
		init.Close()
		return err
	}
	wires, err := e.message(refreshOffer, e.epoch+1, offer, now)
	if err != nil {
		init.Close()
		return err
	}
	e.initiator = init
	e.queuedControl = fragments
	e.state = refreshOffer
	e.deadline = now.Add(e.timeout)
	e.remember(wires, now)
	return nil
}

// Poll запускает раннее обновление и повторяет те же зашифрованные байты при потере.
func (e *Endpoint) Poll(now time.Time) ([][]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now, err := e.check(now)
	if err != nil {
		return nil, err
	}
	if e.state != 0 {
		if !now.Before(e.nextRetry) {
			e.nextRetry = now.Add(time.Second)
			return cloneWires(e.lastMessage), nil
		}
		return nil, nil
	}
	tx, rx, err := e.records.Usage(now)
	if err != nil {
		return nil, err
	}
	if !tx.RefreshDue && !rx.RefreshDue {
		return nil, nil
	}
	if e.client {
		return e.begin(now)
	}
	if now.Before(e.nextRetry) {
		return nil, nil
	}
	wires, err := e.message(refreshRequest, e.epoch+1, []byte{1}, now)
	e.nextRetry = now.Add(time.Second)
	return wires, err
}

func (e *Endpoint) Send(payload []byte, padding int, now time.Time) ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now, err := e.check(now)
	if err != nil {
		return nil, err
	}
	if e.state == refreshAck {
		return nil, ErrRefreshPending
	}
	if len(e.queuedControl) > 0 && len(e.queuedControl[0])+2 <= padding && len(payload) > 0 && len(payload) <= 65535 {
		f := e.queuedControl[0]
		combined := binary.BigEndian.AppendUint16(nil, uint16(len(payload)))
		combined = append(combined, payload...)
		combined = append(combined, f...)
		w, err := e.records.Seal(RecordCombined, combined, padding-len(f)-2, e.maxWire, now)
		if err == nil {
			e.queuedControl = e.queuedControl[1:]
		}
		return w, err
	}
	return e.records.Seal(RecordData, payload, padding, e.maxWire, now)
}

func (e *Endpoint) switchEpoch(keys EpochKeys, epoch uint64, now time.Time) error {
	if err := e.records.Advance(epoch, keys, 5*time.Second, now); err != nil {
		return err
	}
	clear(e.root[:])
	e.root = keys.Root
	e.epoch = epoch
	return nil
}

func (e *Endpoint) Receive(wire []byte, now time.Time) (ReceiveResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now, err := e.check(now)
	if err != nil {
		return ReceiveResult{}, err
	}
	if len(wire) == 0 || len(wire) > e.maxWire {
		return ReceiveResult{}, ErrRecord
	}
	h := sha256.Sum256(wire)
	if c, ok := e.cache[h]; ok {
		if now.Sub(c.lastSent) < 100*time.Millisecond {
			return ReceiveResult{}, nil
		}
		c.lastSent = now
		e.cache[h] = c
		return ReceiveResult{Outgoing: cloneWires(c.wires)}, nil
	}
	kind, p, recordEpoch, err := e.records.open(wire, e.maxWire, now)
	if err != nil {
		return ReceiveResult{}, err
	}
	if kind == RecordData {
		return ReceiveResult{Data: p}, nil
	}
	if kind == RecordDummy {
		return ReceiveResult{}, nil
	}
	var data []byte
	if kind == RecordCombined {
		data, p, err = splitCombined(p)
		if err != nil {
			return ReceiveResult{}, err
		}
	}
	// Commit подтверждает владение новой эпохой; MAC старой эпохи для него недостаточен.
	if len(p) <= FragmentHeaderSize {
		return ReceiveResult{Data: data}, ErrFragment
	}
	fragmentID := binary.BigEndian.Uint64(p)
	messageStage, messageEpoch := fragmentID&15, fragmentID>>4
	if messageStage < refreshOffer || messageStage > refreshRequest || messageEpoch < 2 {
		return ReceiveResult{Data: data}, ErrRefresh
	}
	expectedEpoch := messageEpoch - 1
	if messageStage == refreshCommit {
		expectedEpoch = messageEpoch
	}
	if recordEpoch != expectedEpoch {
		return ReceiveResult{Data: data}, ErrRefresh
	}
	id, message, err := e.assembler.Add(p, now)
	if err != nil || message == nil {
		return ReceiveResult{Data: data}, err
	}
	stage, epoch := id&15, id>>4
	mh := sha256.Sum256(message)
	if cached, ok := e.messages[id]; ok {
		if cached.hash != mh {
			return ReceiveResult{Data: data}, ErrRefresh
		}
		return ReceiveResult{Data: data, Outgoing: cloneWires(cached.result.Outgoing)}, nil
	}
	result, err := e.handle(stage, epoch, message, now)
	if err == nil {
		if len(e.messages) >= 16 {
			for k := range e.messages {
				delete(e.messages, k)
				break
			}
		}
		e.messages[id] = cachedMessage{hash: mh, result: ReceiveResult{Outgoing: cloneWires(result.Outgoing)}, expires: now.Add(e.timeout)}
	}
	result.Data = data
	if err == nil && len(result.Outgoing) > 0 {
		if len(e.cache) >= 16 {
			for k := range e.cache {
				delete(e.cache, k)
				break
			}
		}
		e.cache[h] = cachedControl{wires: cloneWires(result.Outgoing), expires: now.Add(e.timeout), lastSent: now}
	}
	return result, err
}

func (e *Endpoint) handle(stage, epoch uint64, message []byte, now time.Time) (ReceiveResult, error) {
	var result ReceiveResult
	switch stage {
	case refreshRequest:
		if !e.client || epoch != e.epoch+1 || len(message) != 1 || message[0] != 1 {
			return result, ErrRefresh
		}
		if e.state != 0 {
			return result, nil
		}
		w, err := e.begin(now)
		result.Outgoing = w
		return result, err
	case refreshOffer:
		if e.client || e.state != 0 || epoch != e.epoch+1 {
			return result, ErrRefresh
		}
		r, reply, err := AnswerRefresh(e.root, e.binding, epoch, message)
		if err != nil {
			return result, err
		}
		w, err := e.message(refreshReply, epoch, reply, now)
		if err != nil {
			r.Close()
			return result, err
		}
		e.responder = r
		e.state = refreshReply
		e.deadline = now.Add(e.timeout)
		e.remember(w, now)
		result.Outgoing = w
	case refreshReply:
		if !e.client || e.state != refreshOffer || epoch != e.epoch+1 {
			return result, ErrRefresh
		}
		keys, confirmation, err := e.initiator.Finish(message)
		if err != nil {
			return result, err
		}
		w, err := e.message(refreshConfirm, epoch, confirmation, now)
		if err != nil {
			keys.Clear()
			e.closeLocked()
			return result, err
		}
		e.initiator = nil
		e.queuedControl = nil
		e.pending = keys
		keys.Clear()
		e.state = refreshConfirm
		e.remember(w, now)
		result.Outgoing = w
	case refreshConfirm:
		if e.client || e.state != refreshReply || epoch != e.epoch+1 {
			return result, ErrRefresh
		}
		keys, err := e.responder.Confirm(message)
		if err != nil {
			return result, err
		}
		defer keys.Clear()
		ack := refreshMAC(keys.Root[:], "argon4-v6-refresh-ack", e.binding[:], binary.BigEndian.AppendUint64(nil, epoch))
		w, err := e.message(refreshAck, epoch, ack, now)
		if err != nil {
			e.closeLocked()
			return result, err
		}
		if err := e.switchEpoch(keys, epoch, now); err != nil {
			e.closeLocked()
			return result, err
		}
		e.responder = nil
		e.state = refreshAck
		e.remember(w, now)
		result.Outgoing = w
		result.EpochChanged = true
	case refreshAck:
		if !e.client || e.state != refreshConfirm || epoch != e.epoch+1 || !hmac.Equal(message, refreshMAC(e.pending.Root[:], "argon4-v6-refresh-ack", e.binding[:], binary.BigEndian.AppendUint64(nil, epoch))) {
			return result, ErrRefresh
		}
		if err := e.switchEpoch(e.pending, epoch, now); err != nil {
			return result, err
		}
		e.pending.Clear()
		w, err := e.message(refreshCommit, epoch, []byte{1}, now)
		if err != nil {
			e.closeLocked()
			return result, err
		}
		e.state = 0
		e.lastMessage = nil
		result.Outgoing = w
		result.EpochChanged = true
	case refreshCommit:
		if e.client || e.state != refreshAck || epoch != e.epoch || len(message) != 1 || message[0] != 1 {
			return result, ErrRefresh
		}
		e.state = 0
		e.lastMessage = nil
	default:
		return result, ErrRefresh
	}
	return result, nil
}

func (e *Endpoint) closeLocked() {
	e.closed = true
	e.records.Close()
	e.assembler.Close()
	if e.initiator != nil {
		e.initiator.Close()
		e.initiator = nil
	}
	if e.responder != nil {
		e.responder.Close()
		e.responder = nil
	}
	e.pending.Clear()
	clear(e.root[:])
	clear(e.binding[:])
	e.lastMessage = nil
	e.queuedControl = nil
	clear(e.cache)
	clear(e.messages)
}
func (e *Endpoint) Close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closeLocked()
}

func (e *Endpoint) Epoch() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.epoch
}
