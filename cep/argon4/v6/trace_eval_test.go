package v6

import "testing"

func TestTraceEvaluatorDetectsLeakageAndRejectsCaptureOverlap(t *testing.T) {
	trace := func(id, label string, size int) Trace {
		return Trace{CaptureID: id, Label: label, Profile: "baseline", Packets: []TracePacket{{Bytes: size, GapMicros: 1000, Outbound: true}}}
	}
	train := []Trace{trace("train-a", "game", 64), trace("train-b", "video", 1300)}
	test := []Trace{trace("test-a", "game", 70), trace("test-b", "video", 1200)}
	r, err := EvaluateTraces(train, test)
	if err != nil || r.BalancedAccuracy != 1 || r.LeakageAdvantage != 1 {
		t.Fatalf("утечка не обнаружена: %+v %v", r, err)
	}
	test[0].CaptureID = "train-a"
	if _, err := EvaluateTraces(train, test); err == nil {
		t.Fatal("допущена утечка train/test")
	}
}

func TestTraceEvaluatorBalancedChanceForIdenticalFeatures(t *testing.T) {
	trace := func(id, label string) Trace {
		return Trace{CaptureID: id, Label: label, Profile: "uniform", Packets: []TracePacket{{Bytes: 1200, GapMicros: 20000}}}
	}
	train := []Trace{trace("a", "game"), trace("b", "video")}
	test := []Trace{trace("c", "game"), trace("d", "video")}
	r, err := EvaluateTraces(train, test)
	if err != nil || r.BalancedAccuracy != .5 || r.LeakageAdvantage != 0 {
		t.Fatal(r, err)
	}
}

func TestTraceEvaluatorRejectsDuplicatedCapturesWithinSplit(t *testing.T) {
	trace := func(id, label string) Trace {
		return Trace{CaptureID: id, Label: label, Profile: "test", Packets: []TracePacket{{Bytes: 100, GapMicros: 1000}}}
	}
	train := []Trace{trace("a", "game"), trace("b", "video")}
	test := []Trace{trace("c", "game"), trace("d", "video")}
	if _, err := EvaluateTraces(append(train, train[0]), test); err == nil {
		t.Fatal("дубли train увеличили вес одного захвата")
	}
	if _, err := EvaluateTraces(train, append(test, test[0])); err == nil {
		t.Fatal("дубли test увеличили число независимых примеров")
	}
}
