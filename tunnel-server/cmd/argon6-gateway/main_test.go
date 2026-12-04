package main

import "testing"

func TestAddressPoolRejectsDuplicateAndReleases(t *testing.T) {
	g := &gateway{peers: map[[4]byte]*peer{}, ids: map[[16]byte]bool{}, prefix: [3]byte{10, 46, 0}}
	id := [16]byte{1}
	p, e := g.reserve(id)
	if e != nil {
		t.Fatal(e)
	}
	if p.ip != [4]byte{10, 46, 0, 2} {
		t.Fatal("wrong allocation")
	}
	if e = g.activate(p); e != nil {
		t.Fatal(e)
	}
	if _, e = g.reserve(id); e == nil {
		t.Fatal("duplicate accepted")
	}
	g.release(p)
	if _, e = g.reserve(id); e != nil {
		t.Fatal(e)
	}
}

func TestPendingReplayDoesNotReserveDeviceIdentity(t *testing.T) {
	g := &gateway{peers: map[[4]byte]*peer{}, ids: map[[16]byte]bool{}}
	id := [16]byte{1}
	replay, e := g.reserve(id)
	if e != nil {
		t.Fatal(e)
	}
	real, e := g.reserve(id)
	if e != nil {
		t.Fatal("pending replay blocked device", e)
	}
	if e = g.activate(real); e != nil {
		t.Fatal(e)
	}
	g.release(replay)
	if !g.ids[id] {
		t.Fatal("replay release removed active identity")
	}
	g.release(real)
}

func TestIPv4RejectsMalformedLengths(t *testing.T) {
	p := make([]byte, 20)
	p[0] = 0x45
	p[3] = 20
	if !ipv4(p) {
		t.Fatal("valid packet rejected")
	}
	for _, mutate := range []func([]byte){func(b []byte) { b[0] = 0x65 }, func(b []byte) { b[0] = 0x44 }, func(b []byte) { b[0] = 0x4f }, func(b []byte) { b[3] = 21 }} {
		bad := append([]byte(nil), p...)
		mutate(bad)
		if ipv4(bad) {
			t.Fatal("malformed packet accepted")
		}
	}
}
