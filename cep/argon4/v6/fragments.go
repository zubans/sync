package v6

import (
	"encoding/binary"
	"errors"
	"sync"
	"time"
)

const (
	FragmentHeaderSize = 12
	MaxControlMessage  = 8192
	MaxAssemblies      = 4
)

var ErrFragment = errors.New("некорректный или избыточный фрагмент служебного обмена")

// FragmentControl использует свободный бюджет защищённого кадра; nonce задаёт Records.
// Полученные фрагменты всегда передаются как RecordControl, никогда открытым текстом.
func FragmentControl(id uint64, payload []byte, slot int) ([][]byte, error) {
	if id == 0 || len(payload) == 0 || len(payload) > MaxControlMessage || slot <= FragmentHeaderSize || slot > MaxControlMessage {
		return nil, ErrFragment
	}
	var result [][]byte
	for offset := 0; offset < len(payload); {
		end := min(offset+slot-FragmentHeaderSize, len(payload))
		f := binary.BigEndian.AppendUint64(nil, id)
		f = binary.BigEndian.AppendUint16(f, uint16(len(payload)))
		f = binary.BigEndian.AppendUint16(f, uint16(offset))
		f = append(f, payload[offset:end]...)
		result = append(result, f)
		offset = end
	}
	return result, nil
}

type assembly struct {
	data, seen []byte
	count      int
	expires    time.Time
}

// ControlAssembler принимает только уже аутентифицированные Records.Open фрагменты.
// TTL фиксируется первым фрагментом: дубликат не может продлить выделение памяти.
type ControlAssembler struct {
	mu    sync.Mutex
	items map[uint64]*assembly
	ttl   time.Duration
	last  time.Time
}

func NewControlAssembler(ttl time.Duration) (*ControlAssembler, error) {
	if ttl <= 0 || ttl > 30*time.Second {
		return nil, ErrFragment
	}
	return &ControlAssembler{items: make(map[uint64]*assembly), ttl: ttl}, nil
}

func (a *ControlAssembler) Add(fragment []byte, now time.Time) (uint64, []byte, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if now.After(a.last) {
		a.last = now
	}
	now = a.last
	for id, v := range a.items {
		if !now.Before(v.expires) {
			clear(v.data)
			delete(a.items, id)
		}
	}
	if len(fragment) <= FragmentHeaderSize || len(fragment) > MaxControlMessage {
		return 0, nil, ErrFragment
	}
	id := binary.BigEndian.Uint64(fragment)
	total := int(binary.BigEndian.Uint16(fragment[8:10]))
	offset := int(binary.BigEndian.Uint16(fragment[10:12]))
	part := fragment[12:]
	if id == 0 || total == 0 || total > MaxControlMessage || offset >= total || len(part) > total-offset {
		return 0, nil, ErrFragment
	}
	v := a.items[id]
	if v == nil {
		if len(a.items) >= MaxAssemblies {
			return 0, nil, ErrFragment
		}
		v = &assembly{data: make([]byte, total), seen: make([]byte, total), expires: now.Add(a.ttl)}
		a.items[id] = v
	} else if len(v.data) != total {
		return 0, nil, ErrFragment
	}
	for i, b := range part {
		p := offset + i
		if v.seen[p] != 0 && v.data[p] != b {
			return 0, nil, ErrFragment
		}
	}
	for i, b := range part {
		p := offset + i
		if v.seen[p] == 0 {
			v.seen[p] = 1
			v.data[p] = b
			v.count++
		}
	}
	if v.count != total {
		return id, nil, nil
	}
	delete(a.items, id)
	return id, v.data, nil
}

func (a *ControlAssembler) Close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, v := range a.items {
		clear(v.data)
		delete(a.items, id)
	}
}
