package v6

import (
	"context"
	"testing"
	"time"
)

func TestAdaptiveSenderRequiresMeasuredSpecAndEnforcesActualBudget(t *testing.T) {
	now := time.Now()
	a, b := endpointPair(t, CoverTorrent, now)
	spec := ShapeSpec{Name: "measured", Cover: CoverTorrent, TargetCiphertextBytes: []int{100}, MaxDelay: time.Millisecond}
	evidence := CoverEvidence{Profile: spec.Name, Corpus: "independent", Evaluator: "v1", HeldOut: true, Samples: 100, LeakageAdvantage: .2, OverheadRatio: 1, AddedLatency: time.Millisecond, EnergyRatio: .1, MaxDatagram: 576}
	budget := CoverBudget{Corpus: evidence.Corpus, Evaluator: evidence.Evaluator, MinSamples: 50, MaxOverheadRatio: 1, MaxEnergyRatio: .2, MaxAddedLatency: time.Millisecond, MaxDatagram: 576}
	catalog := []MeasuredShape{{Spec: spec, Evidence: evidence, MeasuredDigest: spec.Digest()}}
	s, err := NewAdaptiveSender(a, budget, catalog)
	if err != nil {
		t.Fatal(err)
	}
	w, d, err := s.Send(context.Background(), make([]byte, 40))
	if err != nil {
		t.Fatal(err)
	}
	if len(w) != d.WireBytes || d.Padding != 22 || d.Delay > time.Millisecond {
		t.Fatal("неверный план", d, len(w))
	}
	if r, err := b.Receive(w, time.Now()); err != nil || len(r.Data) != 40 {
		t.Fatal(err)
	}
	if _, _, err := s.Send(context.Background(), []byte{1}); err != nil {
		t.Fatal("не использован накопленный запас", err)
	}
	if _, err := s.Plan(1, time.Now()); err != ErrCoverBudget {
		t.Fatal("не остановлен перерасход", err)
	}
	catalog[0].Spec.TargetCiphertextBytes[0] = 200
	if _, err := NewAdaptiveSender(a, budget, catalog); err == nil {
		t.Fatal("устаревшие измерения приняты")
	}
}

func TestAdaptiveSenderCancellation(t *testing.T) {
	now := time.Now()
	a, _ := endpointPair(t, CoverVideo, now)
	spec := ShapeSpec{Name: "video", Cover: CoverVideo}
	e := CoverEvidence{Profile: "video", Corpus: "x", Evaluator: "x", HeldOut: true, Samples: 1, MaxDatagram: 576}
	b := CoverBudget{Corpus: "x", Evaluator: "x", MinSamples: 1, MaxDatagram: 576, MaxOverheadRatio: 10}
	s, err := NewAdaptiveSender(a, b, []MeasuredShape{{Spec: spec, Evidence: e, MeasuredDigest: spec.Digest()}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := s.Send(ctx, []byte{1}); err != context.Canceled {
		t.Fatal(err)
	}
	if s.Stats().Packets != 0 {
		t.Fatal("отменённый вызов изменил статистику")
	}
}

func TestAdaptivePlansAndFailedSendsCannotCreateBudgetCredit(t *testing.T) {
	now := time.Now()
	a, _ := endpointPair(t, CoverTorrent, now)
	spec := ShapeSpec{Name: "fixed", Cover: CoverTorrent, TargetCiphertextBytes: []int{100}}
	e := CoverEvidence{Profile: "fixed", Corpus: "test", Evaluator: "test", HeldOut: true, Samples: 1, MaxDatagram: 576}
	b := CoverBudget{Corpus: "test", Evaluator: "test", MinSamples: 1, MaxDatagram: 576, MaxOverheadRatio: 1}
	s, err := NewAdaptiveSender(a, b, []MeasuredShape{{Spec: spec, Evidence: e, MeasuredDigest: spec.Digest()}})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		if _, err := s.Plan(100, now); err != nil {
			t.Fatal(err)
		}
	}
	if s.Stats().Packets != 0 || s.Stats().BaseBytes != 0 {
		t.Fatal("предварительные планы создали кредит")
	}
	if _, err := s.Plan(1, now); err != ErrCoverBudget {
		t.Fatal("padding использовал неотправленные байты", err)
	}
	if _, err := a.Send(make([]byte, 100), 0, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Send(context.Background(), make([]byte, 100)); err != ErrEpochExpired {
		t.Fatal(err)
	}
	if s.Stats().Packets != 0 || s.Stats().BaseBytes != 0 {
		t.Fatal("неуспешная отправка создала кредит")
	}
}
