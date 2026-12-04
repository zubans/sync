// Package v6 содержит независимые механизмы нового протокола Argon4.
// Аутентификация и получение начального секрета должны выполняться до их подключения.
package v6

import (
	"errors"
	"sync"
	"time"
)

var (
	ErrEpochExpired  = errors.New("исчерпан бюджет криптографической эпохи")
	ErrEpochOrder    = errors.New("нарушен порядок криптографических эпох")
	ErrInvalidBudget = errors.New("некорректный бюджет криптографической эпохи")
)

// EpochLimits ограничивает пользовательские данные отдельно в каждом направлении.
// Служебный обмен должен иметь собственный лимит и продолжаться после исчерпания данных.
type EpochLimits struct {
	MaxBytes     uint64
	MaxAge       time.Duration
	RefreshBytes uint64
	RefreshAge   time.Duration
}

func (l EpochLimits) Validate() error {
	if l.MaxBytes == 0 || l.MaxAge <= 0 || l.RefreshBytes == 0 || l.RefreshBytes >= l.MaxBytes || l.RefreshAge <= 0 || l.RefreshAge >= l.MaxAge {
		return ErrInvalidBudget
	}
	return nil
}

// EpochBudget не разрешает отправителю продлить эпоху из-за потери ответа rekey.
// Использовать монотонные часы; Advance допускается только после подтверждения новых ключей.
type EpochBudget struct {
	mu      sync.Mutex
	limits  EpochLimits
	epoch   uint64
	bytes   uint64
	started time.Time
	last    time.Time
}

type EpochUsage struct {
	Epoch      uint64
	Bytes      uint64
	Age        time.Duration
	RefreshDue bool
	Expired    bool
}

func NewEpochBudget(limits EpochLimits, epoch uint64, now time.Time) (*EpochBudget, error) {
	if err := limits.Validate(); err != nil {
		return nil, err
	}
	if epoch == 0 {
		return nil, ErrEpochOrder
	}
	return &EpochBudget{limits: limits, epoch: epoch, started: now, last: now}, nil
}

func (b *EpochBudget) age(now time.Time) time.Duration {
	// Ошибка или откат часов не восстанавливает уже израсходованный бюджет.
	if now.After(b.last) {
		b.last = now
	}
	return b.last.Sub(b.started)
}

// Reserve списывает бюджет до шифрования; ошибка отправки не возвращает его назад.
func (b *EpochBudget) Reserve(size uint64, now time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.age(now) >= b.limits.MaxAge || size > b.limits.MaxBytes-b.bytes {
		return ErrEpochExpired
	}
	b.bytes += size
	return nil
}

func (b *EpochBudget) Usage(now time.Time) EpochUsage {
	b.mu.Lock()
	defer b.mu.Unlock()
	age := b.age(now)
	return EpochUsage{Epoch: b.epoch, Bytes: b.bytes, Age: age,
		RefreshDue: b.bytes >= b.limits.RefreshBytes || age >= b.limits.RefreshAge,
		Expired:    b.bytes >= b.limits.MaxBytes || age >= b.limits.MaxAge}
}

// Advance должен вызываться владельцем канала после криптографического подтверждения эпохи.
func (b *EpochBudget) Advance(epoch uint64, now time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.epoch == ^uint64(0) || epoch != b.epoch+1 {
		return ErrEpochOrder
	}
	b.age(now)
	b.epoch, b.bytes, b.started = epoch, 0, b.last
	return nil
}
