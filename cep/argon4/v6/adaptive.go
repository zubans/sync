package v6

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"sync"
	"time"
)

var ErrCoverBudget = errors.New("превышен бюджет маскировки")

// ShapeSpec фиксирует параметры, для которых получены измерения. Digest предотвращает
// случайное использование старой оценки после изменения профиля.
type ShapeSpec struct {
	Name                  string
	Cover                 CoverKind
	TargetCiphertextBytes []int
	MaxDelay              time.Duration
}

func (s ShapeSpec) Digest() [32]byte {
	b := binary.BigEndian.AppendUint32(nil, uint32(len(s.Name)))
	b = append(b, s.Name...)
	b = append(b, byte(s.Cover))
	b = binary.BigEndian.AppendUint64(b, uint64(s.MaxDelay))
	for _, n := range s.TargetCiphertextBytes {
		b = binary.BigEndian.AppendUint64(b, uint64(n))
	}
	return sha256.Sum256(b)
}

type MeasuredShape struct {
	Spec           ShapeSpec
	Evidence       CoverEvidence
	MeasuredDigest [32]byte
}

type ShapeDecision struct {
	Profile   string
	Padding   int
	Delay     time.Duration
	WireBytes int
}

type AdaptiveStats struct {
	Packets, BaseBytes, WireBytes uint64
	Profile                       string
}

// AdaptiveSender применяет только измеренный профиль и дополнительно ограничивает
// фактические байты на проводе. Оценка энергии остаётся внешним измерением: здесь
// нет датчика батареи и нет обещания ограничить физическое энергопотребление.
type AdaptiveSender struct {
	mu       sync.Mutex
	sendMu   sync.Mutex
	endpoint *Endpoint
	budget   CoverBudget
	profile  ShapeSpec
	stats    AdaptiveStats
	counter  uint64
}

func NewAdaptiveSender(endpoint *Endpoint, budget CoverBudget, catalog []MeasuredShape) (*AdaptiveSender, error) {
	if endpoint == nil {
		return nil, ErrNoCoverProfile
	}
	endpoint.mu.Lock()
	if endpoint.closed {
		endpoint.mu.Unlock()
		return nil, ErrEndpointClosed
	}
	cover, maxWire := endpoint.records.cover, min(endpoint.maxWire, budget.MaxDatagram)
	endpoint.mu.Unlock()
	capacity := CoverCapacity(cover, maxWire)
	var evidence []CoverEvidence
	profiles := map[string]ShapeSpec{}
	for _, p := range catalog {
		if p.Spec.Cover != cover || p.Evidence.MaxDatagram != maxWire || p.Spec.Name == "" || p.Spec.Name != p.Evidence.Profile || p.MeasuredDigest != p.Spec.Digest() || p.Spec.MaxDelay < 0 || p.Spec.MaxDelay > time.Second || p.Spec.MaxDelay > budget.MaxAddedLatency || len(p.Spec.TargetCiphertextBytes) > 64 {
			continue
		}
		valid := true
		for _, n := range p.Spec.TargetCiphertextBytes {
			if n < RecordOverhead || n > capacity {
				valid = false
			}
		}
		if !valid {
			continue
		}
		if _, exists := profiles[p.Spec.Name]; exists {
			return nil, ErrNoCoverProfile
		}
		spec := p.Spec
		spec.TargetCiphertextBytes = append([]int(nil), spec.TargetCiphertextBytes...)
		profiles[spec.Name] = spec
		evidence = append(evidence, p.Evidence)
	}
	selected, err := SelectCover(budget, evidence)
	if err != nil {
		return nil, err
	}
	return &AdaptiveSender{endpoint: endpoint, budget: budget, profile: profiles[selected.Profile], stats: AdaptiveStats{Profile: selected.Profile}}, nil
}

func coverWireSize(kind CoverKind, n int) int {
	switch kind {
	case CoverTorrent:
		return n + 13
	case CoverMinecraft:
		return n + 6 + len(appendVarint(nil, uint32(n+6)))
	case CoverVideo:
		return (n + 2 + 183) / 184 * 188
	}
	return 0
}

// Plan предварительно проверяет бюджет без начисления байтов. Учёт выполняется
// только после успешного формирования кадра в Send; план не является резервированием.
// Энтропия расписания отделена меткой от ключей шифрования и обновляется с эпохой.
func (s *AdaptiveSender) Plan(payloadLen int, now time.Time) (ShapeDecision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if payloadLen < 0 || payloadLen > MaxCoverPayload || s.counter == ^uint64(0) || s.stats.BaseBytes > 1<<40 {
		return ShapeDecision{}, ErrCoverBudget
	}
	s.endpoint.mu.Lock()
	_, err := s.endpoint.check(now)
	if err != nil {
		s.endpoint.mu.Unlock()
		return ShapeDecision{}, err
	}
	cover, maxWire := s.endpoint.records.cover, s.endpoint.maxWire
	var count [8]byte
	binary.BigEndian.PutUint64(count[:], s.counter)
	random := refreshMAC(s.endpoint.root[:], "argon4-v6-shape-schedule", count[:])
	s.endpoint.mu.Unlock()
	maxWire = min(maxWire, s.budget.MaxDatagram)
	capacity := CoverCapacity(cover, maxWire)
	base := payloadLen + RecordOverhead
	if base > capacity {
		return ShapeDecision{}, ErrCoverBudget
	}
	target := base
	if len(s.profile.TargetCiphertextBytes) > 0 {
		index := int(binary.BigEndian.Uint64(random[:8]) % uint64(len(s.profile.TargetCiphertextBytes)))
		target = max(base, s.profile.TargetCiphertextBytes[index])
		target = min(target, capacity)
	}
	wire := coverWireSize(cover, target)
	newBase := s.stats.BaseBytes + uint64(base)
	newWire := s.stats.WireBytes + uint64(wire)
	// Нельзя молча уменьшить padding: тогда измерения выбранного профиля неприменимы.
	if float64(newWire-newBase) > float64(newBase)*s.budget.MaxOverheadRatio {
		return ShapeDecision{}, ErrCoverBudget
	}
	delay := time.Duration(0)
	if s.profile.MaxDelay > 0 {
		delay = time.Duration(binary.BigEndian.Uint64(random[8:16]) % uint64(s.profile.MaxDelay+1))
	}
	s.counter++
	return ShapeDecision{Profile: s.profile.Name, Padding: target - base, Delay: delay, WireBytes: wire}, nil
}

// Send применяет запланированную задержку с отменой и возвращает готовый внешний кадр.
// Вызывающий транспорт обязан продолжать Endpoint.Poll независимо от пользовательских отправок.
func (s *AdaptiveSender) Send(ctx context.Context, payload []byte) ([]byte, ShapeDecision, error) {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, ShapeDecision{}, err
	}
	d, err := s.Plan(len(payload), time.Now())
	if err != nil {
		return nil, d, err
	}
	if d.Delay > 0 {
		t := time.NewTimer(d.Delay)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return nil, d, ctx.Err()
		case <-t.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, d, err
	}
	w, err := s.endpoint.Send(payload, d.Padding, time.Now())
	if err == nil {
		s.mu.Lock()
		s.stats.Packets++
		s.stats.BaseBytes += uint64(len(payload) + RecordOverhead)
		s.stats.WireBytes += uint64(len(w))
		s.mu.Unlock()
	}
	return w, d, err
}

func (s *AdaptiveSender) Stats() AdaptiveStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

// Reconfigure сохраняет расход байтов и счётчик расписания при смене политики.
// Ошибка не меняет действующий профиль; вызывающая сторона решает, останавливать ли поток.
func (s *AdaptiveSender) Reconfigure(budget CoverBudget, catalog []MeasuredShape) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	updated, err := NewAdaptiveSender(s.endpoint, budget, catalog)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if float64(s.stats.WireBytes-s.stats.BaseBytes) > float64(s.stats.BaseBytes)*budget.MaxOverheadRatio {
		return ErrCoverBudget
	}
	s.budget = updated.budget
	s.profile = updated.profile
	s.stats.Profile = updated.profile.Name
	return nil
}
