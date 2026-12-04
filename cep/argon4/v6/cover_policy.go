package v6

import (
	"errors"
	"math"
	"time"
)

var ErrNoCoverProfile = errors.New("нет проверенного профиля в заданном бюджете маскировки")

// CoverEvidence — результат независимого измерения, а не самооценка шейпера.
// LeakageAdvantage — преимущество классификатора над случайным угадыванием [0,1].
// Для выбора нужен корпус, не участвовавший в настройке профиля.
type CoverEvidence struct {
	Profile          string
	Corpus           string
	Evaluator        string
	HeldOut          bool
	Samples          int
	LeakageAdvantage float64
	OverheadRatio    float64
	AddedLatency     time.Duration
	EnergyRatio      float64
	MaxDatagram      int
}

type CoverBudget struct {
	MaxOverheadRatio float64
	MaxAddedLatency  time.Duration
	MaxEnergyRatio   float64
	MaxDatagram      int
	MinSamples       int
	Corpus           string
	Evaluator        string
}

func finiteNonnegative(x float64) bool {
	return !math.IsNaN(x) && !math.IsInf(x, 0) && x >= 0
}

// SelectCover выбирает наименьшее измеренное преимущество атакующего среди допустимых
// профилей. При отсутствии доказательств возвращает ошибку, а не обещание защиты.
// Сравниваются только результаты одного корпуса и одного оценщика.
func SelectCover(b CoverBudget, candidates []CoverEvidence) (CoverEvidence, error) {
	if !finiteNonnegative(b.MaxOverheadRatio) || !finiteNonnegative(b.MaxEnergyRatio) || b.MaxAddedLatency < 0 || b.MaxDatagram <= 0 || b.MinSamples <= 0 || b.Corpus == "" || b.Evaluator == "" {
		return CoverEvidence{}, ErrNoCoverProfile
	}
	var best CoverEvidence
	found := false
	for _, c := range candidates {
		if c.Profile == "" || !c.HeldOut || c.Corpus != b.Corpus || c.Evaluator != b.Evaluator || c.Samples < b.MinSamples ||
			!finiteNonnegative(c.LeakageAdvantage) || c.LeakageAdvantage > 1 ||
			!finiteNonnegative(c.OverheadRatio) || c.OverheadRatio > b.MaxOverheadRatio ||
			!finiteNonnegative(c.EnergyRatio) || c.EnergyRatio > b.MaxEnergyRatio ||
			c.AddedLatency < 0 || c.AddedLatency > b.MaxAddedLatency || c.MaxDatagram <= 0 || c.MaxDatagram > b.MaxDatagram {
			continue
		}
		if !found || c.LeakageAdvantage < best.LeakageAdvantage ||
			(c.LeakageAdvantage == best.LeakageAdvantage && (c.OverheadRatio < best.OverheadRatio ||
				(c.OverheadRatio == best.OverheadRatio && c.Profile < best.Profile))) {
			best, found = c, true
		}
	}
	if !found {
		return CoverEvidence{}, ErrNoCoverProfile
	}
	return best, nil
}
