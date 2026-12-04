package v6

import (
	"bytes"
	"testing"
)

func TestCoverRoundtripAndMTU(t *testing.T) {
	for _, kind := range []CoverKind{CoverTorrent, CoverMinecraft, CoverVideo} {
		for _, direction := range []bool{false, true} {
			for _, mtu := range []int{576, 1200, 1472} {
				capacity := CoverCapacity(kind, mtu)
				for _, n := range []int{1, 100, capacity} {
					payload := bytes.Repeat([]byte{0xa7}, n)
					wire, err := WrapCover(kind, direction, 15, payload, mtu)
					if err != nil {
						t.Fatal(kind, n, err)
					}
					got, err := UnwrapCover(kind, direction, wire, mtu)
					if err != nil || !bytes.Equal(got, payload) {
						t.Fatal(kind, n, err)
					}
					if len(wire) > mtu {
						t.Fatal("превышение MTU")
					}
					if _, err := UnwrapCover(kind, direction, append(wire, 0), mtu+1); err == nil {
						t.Fatal("хвостовые данные приняты")
					}
				}
				if _, err := WrapCover(kind, direction, 0, make([]byte, capacity+1), mtu); err == nil {
					t.Fatal("превышен бюджет оболочки")
				}
			}
		}
	}
}

func TestHybridCoverStablePerFlow(t *testing.T) {
	key := [32]byte{1}
	seen := map[CoverKind]bool{}
	for flow := uint64(0); flow < 100; flow++ {
		a := HybridCoverForFlow(key, flow)
		seen[a] = true
		if a != HybridCoverForFlow(key, flow) {
			t.Fatal("дрейф профиля")
		}
	}
	if len(seen) != 3 {
		t.Fatal("не работают три семейства")
	}
}

func FuzzCoverDecode(f *testing.F) {
	for _, kind := range []CoverKind{CoverTorrent, CoverMinecraft, CoverVideo} {
		w, _ := WrapCover(kind, false, 0, []byte("ciphertext"), 1472)
		f.Add(byte(kind), w)
	}
	f.Fuzz(func(t *testing.T, kind byte, wire []byte) {
		p, err := UnwrapCover(CoverKind(kind), false, wire, 1472)
		if err == nil && (len(p) == 0 || len(p) > MaxCoverPayload) {
			t.Fatal("неограниченный результат")
		}
	})
}
