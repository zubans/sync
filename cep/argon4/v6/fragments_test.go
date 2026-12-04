package v6

import (
	"bytes"
	"testing"
	"time"
)

func TestFragmentsBoundMemoryAndTTL(t *testing.T) {
	a, _ := NewControlAssembler(time.Second)
	defer a.Close()
	now := time.Now()
	for i := uint64(1); i <= MaxAssemblies; i++ {
		f, _ := FragmentControl(i, make([]byte, MaxControlMessage), 100)
		if _, _, err := a.Add(f[0], now); err != nil {
			t.Fatal(err)
		}
	}
	f, _ := FragmentControl(100, make([]byte, 100), 64)
	if _, _, err := a.Add(f[0], now); err != ErrFragment {
		t.Fatal("не ограничена память", err)
	}
	if _, _, err := a.Add(f[0], now.Add(time.Second)); err != nil {
		t.Fatal("не удалены истёкшие сборки", err)
	}
}

func TestFragmentsRejectConflictingDuplicates(t *testing.T) {
	a, _ := NewControlAssembler(time.Second)
	defer a.Close()
	now := time.Now()
	f, _ := FragmentControl(1, bytes.Repeat([]byte{7}, 120), 64)
	if _, _, err := a.Add(f[0], now); err != nil {
		t.Fatal(err)
	}
	bad := bytes.Clone(f[0])
	bad[12] ^= 1
	if _, _, err := a.Add(bad, now); err != ErrFragment {
		t.Fatal("принят конфликт", err)
	}
	if _, _, err := a.Add(f[0], now); err != nil {
		t.Fatal("идентичный дубликат отклонён", err)
	}
	var result []byte
	for _, p := range f[1:] {
		_, out, err := a.Add(p, now)
		if err != nil {
			t.Fatal(err)
		}
		if out != nil {
			result = out
		}
	}
	if !bytes.Equal(result, bytes.Repeat([]byte{7}, 120)) {
		t.Fatal("сборка повреждена")
	}
}

func FuzzAuthenticatedFragmentDecode(f *testing.F) {
	parts, _ := FragmentControl(1, []byte("control"), 100)
	f.Add(parts[0])
	f.Fuzz(func(t *testing.T, p []byte) {
		a, _ := NewControlAssembler(time.Second)
		defer a.Close()
		_, out, err := a.Add(p, time.Unix(1, 0))
		if err == nil && len(out) > MaxControlMessage {
			t.Fatal("неограниченный результат")
		}
	})
}
