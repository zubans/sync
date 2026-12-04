package v6

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testLimits() EpochLimits {
	return EpochLimits{MaxBytes: 100, RefreshBytes: 70, MaxAge: time.Minute, RefreshAge: 40 * time.Second}
}

func TestEpochBudgetDoesNotOverspendConcurrently(t *testing.T) {
	now := time.Now()
	b, err := NewEpochBudget(testLimits(), 1, now)
	if err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if b.Reserve(1, now) == nil {
				accepted.Add(1)
			}
		}()
	}
	wg.Wait()
	if accepted.Load() != 100 || !b.Usage(now).Expired {
		t.Fatalf("превышен бюджет: %d", accepted.Load())
	}
	if !errors.Is(b.Reserve(^uint64(0), now), ErrEpochExpired) {
		t.Fatal("переполнение бюджета")
	}
}

func TestEpochBudgetTimeRollbackAndConfirmation(t *testing.T) {
	now := time.Now()
	b, _ := NewEpochBudget(testLimits(), 1, now)
	if b.Usage(now.Add(41*time.Second)).RefreshDue != true {
		t.Fatal("нет раннего обновления")
	}
	if !errors.Is(b.Reserve(1, now.Add(time.Minute)), ErrEpochExpired) {
		t.Fatal("истёкшая эпоха принята")
	}
	if !errors.Is(b.Reserve(1, now), ErrEpochExpired) {
		t.Fatal("откат часов восстановил эпоху")
	}
	if b.Advance(3, now) == nil {
		t.Fatal("пропущена эпоха")
	}
	if err := b.Advance(2, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := b.Reserve(70, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	u := b.Usage(now.Add(time.Minute))
	if u.Epoch != 2 || u.Bytes != 70 || !u.RefreshDue || u.Expired {
		t.Fatalf("неверный сброс: %+v", u)
	}
}

func TestEpochBudgetRejectsInvalidLimits(t *testing.T) {
	limits := testLimits()
	limits.RefreshBytes = limits.MaxBytes
	if _, err := NewEpochBudget(limits, 1, time.Now()); err == nil {
		t.Fatal("нет запаса на обновление")
	}
}
