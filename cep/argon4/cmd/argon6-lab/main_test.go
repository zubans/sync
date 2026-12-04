package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"cep/argon4/v6"
)

func TestEvaluateCommandRejectsSharedCapture(t *testing.T) {
	trace := func(id, label string, size int) v6.Trace {
		return v6.Trace{CaptureID: id, Label: label, Profile: "test", Packets: []v6.TracePacket{{Bytes: size, GapMicros: 1000}}}
	}
	corpus := struct{ Train, Test []v6.Trace }{Train: []v6.Trace{trace("a", "game", 64), trace("b", "video", 1200)}, Test: []v6.Trace{trace("c", "game", 64), trace("d", "video", 1200)}}
	path := filepath.Join(t.TempDir(), "corpus.json")
	write := func() {
		data, err := json.Marshal(corpus)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	var output bytes.Buffer
	if err := run([]string{"evaluate", "-input", path}, &output); err != nil {
		t.Fatal(err)
	}
	var result v6.TraceEvaluation
	if err := json.Unmarshal(output.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.LeakageAdvantage != 1 {
		t.Fatal("неверный отчёт", result)
	}
	corpus.Test[0].CaptureID = "a"
	write()
	if err := run([]string{"evaluate", "-input", path}, &output); err == nil {
		t.Fatal("принято пересечение train/test")
	}
}

func TestSelftestCannotBindExternalAddress(t *testing.T) {
	var output bytes.Buffer
	if err := run([]string{"selftest", "-listen", "0.0.0.0:51820"}, &output); err == nil {
		t.Fatal("разрешён внешний listener")
	}
}
