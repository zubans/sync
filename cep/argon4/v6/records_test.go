package v6

import (
	"bytes"
	"crypto/rand"
	"testing"
	"time"
)

func recordPair(t *testing.T, cover CoverKind, now time.Time) (*Records, *Records, EpochKeys, [32]byte) {
	t.Helper()
	var k EpochKeys
	for _, v := range []*[32]byte{&k.Root, &k.ClientToServer, &k.ServerToClient, &k.Cover} {
		if _, err := rand.Read(v[:]); err != nil {
			t.Fatal(err)
		}
	}
	_, binding := refreshFixture(t)
	a, err := NewRecords(k, binding, true, cover, testLimits(), now)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewRecords(k, binding, false, cover, testLimits(), now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	t.Cleanup(b.Close)
	return a, b, k, binding
}

func TestRecordsAllCoversRejectReplayReflectionAndMutation(t *testing.T) {
	for _, cover := range []CoverKind{CoverTorrent, CoverMinecraft, CoverVideo} {
		now := time.Now()
		a, b, _, _ := recordPair(t, cover, now)
		wire, err := a.Seal(RecordData, []byte("private data"), 17, 1200, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := a.Open(wire, 1200, now); err == nil {
			t.Fatal("принято отражение направления")
		}
		inner, err := UnwrapCover(cover, false, wire, 1200)
		if err != nil {
			t.Fatal(err)
		}
		inner[len(inner)-1] ^= 1
		bad, _ := WrapCover(cover, false, 1, inner, 1200)
		if _, _, err := b.Open(bad, 1200, now); err == nil {
			t.Fatal("нарушена целостность")
		}
		kind, payload, err := b.Open(wire, 1200, now)
		if err != nil || kind != RecordData || string(payload) != "private data" {
			t.Fatal(err)
		}
		if _, _, err := b.Open(wire, 1200, now); err == nil {
			t.Fatal("принят повтор")
		}
		if bytes.Contains(wire, []byte("private data")) {
			t.Fatal("открытые данные")
		}
	}
}

func TestRecordsHardBudgetKeepsControlAvailable(t *testing.T) {
	now := time.Now()
	a, b, _, _ := recordPair(t, CoverTorrent, now)
	wire, err := a.Seal(RecordData, make([]byte, 100), 0, 1200, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.Open(wire, 1200, now); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Seal(RecordData, []byte{1}, 0, 1200, now); err != ErrEpochExpired {
		t.Fatal("нет остановки данных", err)
	}
	wire, err = a.Seal(RecordControl, []byte("refresh"), 0, 1200, now)
	if err != nil {
		t.Fatal(err)
	}
	if k, p, e := b.Open(wire, 1200, now); e != nil || k != RecordControl || string(p) != "refresh" {
		t.Fatal(e)
	}
}

func TestRecordsHybridRefreshThroughFragmentedCovers(t *testing.T) {
	for _, cover := range []CoverKind{CoverTorrent, CoverMinecraft, CoverVideo} {
		now := time.Now()
		a, b, old, binding := recordPair(t, cover, now)
		transport := func(from, to *Records, id uint64, message []byte) []byte {
			fs, err := FragmentControl(id, message, 200)
			if err != nil {
				t.Fatal(err)
			}
			assembly, _ := NewControlAssembler(time.Second)
			defer assembly.Close()
			var wires [][]byte
			for _, f := range fs {
				w, e := from.Seal(RecordControl, f, 0, 576, now)
				if e != nil {
					t.Fatal(e)
				}
				wires = append(wires, w)
			}
			var result []byte
			for i := len(wires) - 1; i >= 0; i-- {
				k, p, e := to.Open(wires[i], 576, now)
				if e != nil || k != RecordControl {
					t.Fatal(e)
				}
				_, out, e := assembly.Add(p, now)
				if e != nil {
					t.Fatal(e)
				}
				if out != nil {
					result = out
				}
			}
			return result
		}
		init, offer, err := BeginRefresh(old.Root, binding, 2)
		if err != nil {
			t.Fatal(err)
		}
		defer init.Close()
		response, reply, err := AnswerRefresh(old.Root, binding, 2, transport(a, b, 1, offer))
		if err != nil {
			t.Fatal(err)
		}
		defer response.Close()
		ka, confirm, err := init.Finish(transport(b, a, 2, reply))
		if err != nil {
			t.Fatal(err)
		}
		kb, err := response.Confirm(transport(a, b, 3, confirm))
		if err != nil {
			t.Fatal(err)
		}
		// Координатор обязан доставить подтверждение перехода; тест переключает обе стороны.
		if err := a.Advance(2, ka, time.Second, now); err != nil {
			t.Fatal(err)
		}
		if err := b.Advance(2, kb, time.Second, now); err != nil {
			t.Fatal(err)
		}
		ka.Clear()
		kb.Clear()
		old.Clear()
		w, err := a.Seal(RecordData, []byte("epoch two"), 0, 576, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, p, e := b.Open(w, 576, now); e != nil || string(p) != "epoch two" {
			t.Fatal(e)
		}
	}
}

func TestRecordsPreviousEpochExpires(t *testing.T) {
	now := time.Now()
	a, b, k, _ := recordPair(t, CoverTorrent, now)
	w, _ := a.Seal(RecordData, []byte("delayed"), 0, 1200, now)
	k.ClientToServer[0] ^= 1
	k.ServerToClient[0] ^= 1
	if err := b.Advance(2, k, time.Second, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.Open(w, 1200, now.Add(time.Second)); err == nil {
		t.Fatal("старая эпоха живёт бесконечно")
	}
}
