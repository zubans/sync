package v6

import (
	"math"
	"testing"
	"time"
)

func TestCoverSelectionRequiresComparableHeldOutEvidence(t *testing.T) {
	b := CoverBudget{MaxOverheadRatio: .25, MaxAddedLatency: 10 * time.Millisecond, MaxEnergyRatio: .2, MaxDatagram: 1200, MinSamples: 100, Corpus: "held-out", Evaluator: "classifier-v1"}
	base := CoverEvidence{Profile: "baseline", Corpus: b.Corpus, Evaluator: b.Evaluator, HeldOut: true, Samples: 1000, LeakageAdvantage: .4, OverheadRatio: .1, AddedLatency: time.Millisecond, EnergyRatio: .1, MaxDatagram: 1200}
	better := base
	better.Profile = "adaptive"
	better.LeakageAdvantage = .2
	tooCostly := base
	tooCostly.Profile = "expensive"
	tooCostly.LeakageAdvantage = .01
	tooCostly.OverheadRatio = .3
	training := base
	training.Profile = "training"
	training.LeakageAdvantage = 0
	training.HeldOut = false
	foreign := base
	foreign.Profile = "foreign"
	foreign.LeakageAdvantage = 0
	foreign.Corpus = "training"
	nan := base
	nan.Profile = "nan"
	nan.LeakageAdvantage = math.NaN()
	chosen, err := SelectCover(b, []CoverEvidence{base, tooCostly, training, foreign, nan, better})
	if err != nil || chosen.Profile != "adaptive" {
		t.Fatalf("выбор: %+v %v", chosen, err)
	}
	if _, err := SelectCover(b, []CoverEvidence{tooCostly, training, foreign, nan}); err == nil {
		t.Fatal("недоказанная защита")
	}
	b.MaxDatagram = 1100
	if _, err := SelectCover(b, []CoverEvidence{base}); err == nil {
		t.Fatal("превышен MTU")
	}
}

func TestCoverSelectionRejectsInvalidBudget(t *testing.T) {
	if _, err := SelectCover(CoverBudget{}, nil); err == nil {
		t.Fatal("принят пустой бюджет")
	}
}
