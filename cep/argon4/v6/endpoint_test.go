package v6

import (
	"errors"
	"testing"
	"time"
)

func endpointPair(t *testing.T, cover CoverKind, now time.Time) (*Endpoint, *Endpoint) {
	t.Helper()
	ra, rb, k, binding := recordPair(t, cover, now)
	ra.Close()
	rb.Close()
	o := EndpointOptions{Client: true, Keys: k, Binding: binding, Cover: cover, Limits: testLimits(), MaxWire: 576, RefreshTimeout: 10 * time.Second}
	a, err := NewEndpoint(o, now)
	if err != nil {
		t.Fatal(err)
	}
	o.Client = false
	b, err := NewEndpoint(o, now)
	if err != nil {
		t.Fatal(err)
	}
	k.Clear()
	t.Cleanup(a.Close)
	t.Cleanup(b.Close)
	return a, b
}

func deliver(t *testing.T, to *Endpoint, wires [][]byte, now time.Time) [][]byte {
	t.Helper()
	var out [][]byte
	for i := len(wires) - 1; i >= 0; i-- {
		result, err := to.Receive(wires[i], now)
		if err != nil && !errors.Is(err, ErrRecord) {
			t.Fatal(err)
		}
		out = append(out, result.Outgoing...)
	}
	return out
}

func TestEndpointRefreshLossAtEveryStage(t *testing.T) {
	for _, cover := range []CoverKind{CoverTorrent, CoverMinecraft, CoverVideo} {
		for loss := 0; loss < 5; loss++ {
			now := time.Now()
			a, b := endpointPair(t, cover, now)
			wires, err := a.StartRefresh(now)
			if err != nil {
				t.Fatal(err)
			}
			from, to := a, b
			for step := 0; step < 5; step++ {
				if step == loss {
					now = now.Add(time.Second)
					if step == 4 { // Commit не имеет своего таймера: сервер повторяет Ack.
						ack, e := b.Poll(now)
						if e != nil {
							t.Fatal(e)
						}
						wires = deliver(t, a, ack, now)
					} else {
						var e error
						wires, e = from.Poll(now)
						if e != nil {
							t.Fatal(e)
						}
					}
				}
				if len(wires) == 0 {
					t.Fatalf("нет сообщения шага %d, потеря %d", step, loss)
				}
				wires = deliver(t, to, wires, now)
				from, to = to, from
			}
			if a.Epoch() != 2 || b.Epoch() != 2 {
				t.Fatal("эпохи не переключились")
			}
			for _, p := range [][2]*Endpoint{{a, b}, {b, a}} {
				w, e := p[0].Send([]byte("secret"), 0, now)
				if e != nil {
					t.Fatal(e)
				}
				r, e := p[1].Receive(w, now)
				if e != nil || string(r.Data) != "secret" {
					t.Fatal(e)
				}
			}
		}
	}
}

func TestEndpointBudgetTriggersRefreshAndTimeoutCloses(t *testing.T) {
	now := time.Now()
	a, b := endpointPair(t, CoverTorrent, now)
	w, err := a.Send(make([]byte, 70), 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.Receive(w, now); err != nil {
		t.Fatal(err)
	}
	wires, err := a.Poll(now)
	if err != nil || len(wires) == 0 {
		t.Fatal("не начато раннее обновление", err)
	}
	if _, err := a.Send(make([]byte, 31), 0, now); err != ErrEpochExpired {
		t.Fatal("превышен бюджет", err)
	}
	if _, err := a.Poll(now.Add(10 * time.Second)); err != ErrEndpointClosed {
		t.Fatal("не закрыта зависшая эпоха", err)
	}
	if _, err := a.Send([]byte{1}, 0, now); err != ErrEndpointClosed {
		t.Fatal("откат времени открыл канал")
	}
}

func TestEndpointServerRequestsRefresh(t *testing.T) {
	now := time.Now()
	a, b := endpointPair(t, CoverMinecraft, now)
	w, err := b.Send(make([]byte, 70), 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Receive(w, now); err != nil {
		t.Fatal(err)
	}
	wires, err := b.Poll(now)
	if err != nil {
		t.Fatal(err)
	}
	wires = deliver(t, a, wires, now)
	for i := 0; i < 5; i++ {
		if i%2 == 0 {
			wires = deliver(t, b, wires, now)
		} else {
			wires = deliver(t, a, wires, now)
		}
	}
	if a.Epoch() != 2 || b.Epoch() != 2 {
		t.Fatal("не выполнен запрос сервера")
	}
}

func TestEndpointRefreshUsesPaddingAndRecoversMissingFragment(t *testing.T) {
	for _, dropFirst := range []bool{false, true} {
		now := time.Now()
		a, b := endpointPair(t, CoverTorrent, now)
		if err := a.QueueRefresh(64, now); err != nil {
			t.Fatal(err)
		}
		var replies [][]byte
		for i := 0; i < 80; i++ {
			wire, err := a.Send([]byte{1}, 100, now)
			if err != nil {
				t.Fatal(err)
			}
			if len(wire) != coverWireSize(CoverTorrent, 1+100+RecordOverhead) {
				t.Fatal("фрагмент увеличил внешний кадр")
			}
			if dropFirst && i == 0 {
				continue
			}
			r, err := b.Receive(wire, now)
			if err != nil {
				t.Fatal(err)
			}
			if len(r.Data) != 1 {
				t.Fatal("потеря пользовательских данных")
			}
			if len(r.Outgoing) > 0 {
				replies = r.Outgoing
				break
			}
		}
		if dropFirst {
			if len(replies) != 0 {
				t.Fatal("сборка завершилась без фрагмента")
			}
			now = now.Add(time.Second)
			wires, err := a.Poll(now)
			if err != nil {
				t.Fatal(err)
			}
			replies = deliver(t, b, wires, now)
		}
		if len(replies) == 0 {
			t.Fatal("нет ответа на обновление")
		}
		wires := deliver(t, a, replies, now)
		wires = deliver(t, b, wires, now)
		wires = deliver(t, a, wires, now)
		deliver(t, b, wires, now)
		if a.Epoch() != 2 || b.Epoch() != 2 {
			t.Fatal("не завершено обновление")
		}
	}
}

func TestEndpointCommitRequiresNewRecordEpoch(t *testing.T) {
	now := time.Now()
	a, b := endpointPair(t, CoverTorrent, now)
	offer, err := a.StartRefresh(now)
	if err != nil {
		t.Fatal(err)
	}
	reply := deliver(t, b, offer, now)
	confirm := deliver(t, a, reply, now)
	ack := deliver(t, b, confirm, now)
	if b.Epoch() != 2 || a.Epoch() != 1 {
		t.Fatal("неверный этап теста")
	}
	forged, err := a.message(refreshCommit, 2, []byte{1}, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range forged {
		if _, err := b.Receive(w, now); err != ErrRefresh {
			t.Fatal("Commit принят под старым ключом", err)
		}
	}
	if _, err := b.Send([]byte("data"), 0, now); err != ErrRefreshPending {
		t.Fatal("сервер преждевременно разрешил данные", err)
	}
	commit := deliver(t, a, ack, now)
	deliver(t, b, commit, now)
	if _, err := b.Send([]byte("data"), 0, now); err != nil {
		t.Fatal("валидный Commit отклонён", err)
	}
}
