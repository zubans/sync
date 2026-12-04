package v6

import (
	"bytes"
	"crypto/rand"
	"testing"
)

func refreshFixture(t *testing.T) ([32]byte, [32]byte) {
	t.Helper()
	var root, binding [32]byte
	if _, err := rand.Read(root[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := rand.Read(binding[:]); err != nil {
		t.Fatal(err)
	}
	return root, binding
}

func TestHybridRefreshAgreementAndConfirmation(t *testing.T) {
	root, binding := refreshFixture(t)
	a, offer, err := BeginRefresh(root, binding, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, reply, err := AnswerRefresh(root, binding, 2, offer)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, err := b.Confirm(make([]byte, 32)); err == nil {
		t.Fatal("принято ложное подтверждение")
	}
	ka, confirm, err := a.Finish(reply)
	if err != nil {
		t.Fatal(err)
	}
	defer ka.Clear()
	kb, err := b.Confirm(confirm)
	if err != nil {
		t.Fatal(err)
	}
	defer kb.Clear()
	if ka != kb || ka.Root == root || ka.ClientToServer == ka.ServerToClient || ka.Root == ka.Cover {
		t.Fatal("ключи не согласованы или не разделены")
	}
	if _, err := b.Confirm(confirm); err == nil {
		t.Fatal("повторное подтверждение")
	}
	if _, _, err := a.Finish(reply); err == nil {
		t.Fatal("повторное завершение")
	}
}

func TestHybridRefreshRejectsBindingEpochAndTampering(t *testing.T) {
	root, binding := refreshFixture(t)
	a, offer, _ := BeginRefresh(root, binding, 2)
	defer a.Close()
	other := binding
	other[0] ^= 1
	if _, _, err := AnswerRefresh(root, other, 2, offer); err == nil {
		t.Fatal("смешаны сессии")
	}
	if _, _, err := AnswerRefresh(root, binding, 3, offer); err == nil {
		t.Fatal("смешаны эпохи")
	}
	for _, i := range []int{0, 8, 40, 72, len(offer) - 1} {
		bad := bytes.Clone(offer)
		bad[i] ^= 1
		if _, _, err := AnswerRefresh(root, binding, 2, bad); err == nil {
			t.Fatalf("изменённый offer принят: %d", i)
		}
	}
	b, reply, err := AnswerRefresh(root, binding, 2, offer)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	for _, i := range []int{0, 8, 40, 72, len(reply) - 1} {
		bad := bytes.Clone(reply)
		bad[i] ^= 1
		if k, _, err := a.Finish(bad); err == nil {
			k.Clear()
			t.Fatalf("изменённый reply принят: %d", i)
		}
	}
	if _, _, err := a.Finish(reply); err != nil {
		t.Fatal("повреждённые ответы испортили состояние", err)
	}
}

func TestHybridRefreshUsesFreshSecrets(t *testing.T) {
	root, binding := refreshFixture(t)
	a, first, _ := BeginRefresh(root, binding, 2)
	defer a.Close()
	b, second, _ := BeginRefresh(root, binding, 2)
	defer b.Close()
	if bytes.Equal(first, second) {
		t.Fatal("повтор эфемерных ключей")
	}
	if _, _, err := BeginRefresh([32]byte{}, binding, 2); err == nil {
		t.Fatal("принят пустой секрет")
	}
}
