package v6

import (
	"errors"
	"math"
	"sort"
)

var ErrTraceCorpus = errors.New("некорректный или пересекающийся корпус трасс")

// Trace содержит только внешние длины, интервалы и направление, без содержимого пакетов.
// CaptureID — независимая запись: окна одного захвата нельзя делить между train/test.
type Trace struct {
	CaptureID string        `json:"captureId"`
	Label     string        `json:"label"`
	Profile   string        `json:"profile"`
	Packets   []TracePacket `json:"packets"`
}
type TracePacket struct {
	Bytes     int   `json:"bytes"`
	GapMicros int64 `json:"gapMicros"`
	Outbound  bool  `json:"outbound"`
}

type TraceEvaluation struct {
	Evaluator        string  `json:"evaluator"`
	Classes          int     `json:"classes"`
	TestTraces       int     `json:"testTraces"`
	BalancedAccuracy float64 `json:"balancedAccuracy"`
	LeakageAdvantage float64 `json:"leakageAdvantage"`
}

const traceFeatureCount = 10

func traceFeatures(t Trace) ([traceFeatureCount]float64, error) {
	var f [traceFeatureCount]float64
	if t.CaptureID == "" || t.Label == "" || t.Profile == "" || len(t.Packets) == 0 || len(t.Packets) > 100000 {
		return f, ErrTraceCorpus
	}
	for _, p := range t.Packets {
		if p.Bytes <= 0 || p.Bytes > 65535 || p.GapMicros < 0 || p.GapMicros > 3600*1000000 {
			return f, ErrTraceCorpus
		}
		bin := 5
		for i, limit := range []int{128, 256, 512, 1024, 1280} {
			if p.Bytes <= limit {
				bin = i
				break
			}
		}
		f[bin]++
		f[6] += math.Log1p(float64(p.GapMicros))
		f[7] += float64(p.Bytes)
		if p.Outbound {
			f[8]++
		}
		if p.GapMicros <= 2000 {
			f[9]++
		}
	}
	for i := range f {
		f[i] /= float64(len(t.Packets))
	}
	return f, nil
}

// EvaluateTraces оценивает один конкретный атакующий классификатор ближайших центроидов.
// Нормализация обучается только на train. Результат не является доказательством
// неразличимости для других классификаторов или реального DPI.
func EvaluateTraces(train, test []Trace) (TraceEvaluation, error) {
	if len(train) < 2 || len(test) < 2 || len(train) > 10000 || len(test) > 10000 {
		return TraceEvaluation{}, ErrTraceCorpus
	}
	profile := train[0].Profile
	captures := map[string]bool{}
	classes := map[string]int{}
	sums := map[string][traceFeatureCount]float64{}
	var mean, squares [traceFeatureCount]float64
	for _, t := range train {
		if t.Profile != profile || captures[t.CaptureID] {
			return TraceEvaluation{}, ErrTraceCorpus
		}
		f, err := traceFeatures(t)
		if err != nil {
			return TraceEvaluation{}, err
		}
		captures[t.CaptureID] = true
		classes[t.Label]++
		s := sums[t.Label]
		for i, v := range f {
			s[i] += v
			mean[i] += v
			squares[i] += v * v
		}
		sums[t.Label] = s
	}
	if len(classes) < 2 {
		return TraceEvaluation{}, ErrTraceCorpus
	}
	labels := make([]string, 0, len(classes))
	for label := range classes {
		labels = append(labels, label)
	}
	sort.Strings(labels)
	var scale [traceFeatureCount]float64
	for i := range mean {
		mean[i] /= float64(len(train))
		variance := squares[i]/float64(len(train)) - mean[i]*mean[i]
		if variance > 1e-12 {
			scale[i] = math.Sqrt(variance)
		} else {
			scale[i] = 1
		}
	}
	for label, s := range sums {
		for i := range s {
			s[i] /= float64(classes[label])
		}
		sums[label] = s
	}
	totals, correct := map[string]int{}, map[string]int{}
	testCaptures := map[string]bool{}
	for _, t := range test {
		if captures[t.CaptureID] || testCaptures[t.CaptureID] || t.Profile != profile || classes[t.Label] == 0 {
			return TraceEvaluation{}, ErrTraceCorpus
		}
		testCaptures[t.CaptureID] = true
		f, err := traceFeatures(t)
		if err != nil {
			return TraceEvaluation{}, err
		}
		prediction := ""
		best := math.Inf(1)
		for _, label := range labels {
			s := sums[label]
			d := 0.0
			for i := range f {
				delta := (f[i] - s[i]) / scale[i]
				d += delta * delta
			}
			if d < best {
				best = d
				prediction = label
			}
		}
		totals[t.Label]++
		if prediction == t.Label {
			correct[t.Label]++
		}
	}
	balanced := 0.0
	for _, label := range labels {
		if totals[label] == 0 {
			return TraceEvaluation{}, ErrTraceCorpus
		}
		balanced += float64(correct[label]) / float64(totals[label])
	}
	balanced /= float64(len(labels))
	chance := 1 / float64(len(labels))
	advantage := max(0, (balanced-chance)/(1-chance))
	return TraceEvaluation{Evaluator: "nearest-centroid-size-timing-v1", Classes: len(labels), TestTraces: len(test), BalancedAccuracy: balanced, LeakageAdvantage: advantage}, nil
}
