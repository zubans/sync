package main

import (
	"encoding/hex"
	"testing"
)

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
	g := &gateway{peers: map[[4]byte]*peer{}, ids: map[[16]byte]bool{}, prefix: [3]byte{10, 46, 0}}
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

func TestPinnedClientRouteAndAntiSpoof(t *testing.T) {
	prefix := [3]byte{10, 46, 0}
	miniID := [16]byte{0xaa, 0xbb, 0xcc, 0xdd, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
	otherID := [16]byte{0x11, 0x22}

	policies, reserved, routes, err := parseClientRoutes(clientRoutesFile{
		Clients: []clientRouteEntry{
			{
				ID:     hex.EncodeToString(miniID[:]),
				IP:     "10.46.0.2",
				Routes: []string{"192.168.1.0/24", "192.168.1.128/25"},
			},
		},
	}, prefix)
	if err != nil {
		t.Fatalf("parseClientRoutes: %v", err)
	}
	if len(routes) != 2 {
		t.Fatalf("expected 2 routes, got %d", len(routes))
	}

	g := &gateway{
		peers:       map[[4]byte]*peer{},
		ids:         map[[16]byte]bool{},
		policies:    policies,
		reservedIPs: reserved,
		prefix:      prefix,
	}

	// Обычный динамический клиент не должен занять закреплённый за mini адрес 10.46.0.2.
	otherPeer, err := g.reserve(otherID)
	if err != nil {
		t.Fatal(err)
	}
	if otherPeer.ip != [4]byte{10, 46, 0, 3} {
		t.Fatalf("dynamic client took reserved IP: %v", otherPeer.ip)
	}
	if err := g.activate(otherPeer); err != nil {
		t.Fatal(err)
	}

	// Повтор неактивированного Hello не блокирует и клиента с закреплённым IP.
	replayMini, err := g.reserve(miniID)
	if err != nil {
		t.Fatal(err)
	}
	realMini, err := g.reserve(miniID)
	if err != nil {
		t.Fatalf("pending replay blocked pinned device: %v", err)
	}
	if realMini.ip != [4]byte{10, 46, 0, 2} {
		t.Fatalf("unexpected pinned IP: %v", realMini.ip)
	}
	if err := g.activate(realMini); err != nil {
		t.Fatal(err)
	}
	g.release(replayMini)

	// Проверка маршрутизации по точному IP и по подсети iroute (192.168.1.133).
	g.mu.Lock()
	gotLAN := g.lookupPeerLocked([4]byte{192, 168, 1, 133})
	gotOther := g.lookupPeerLocked([4]byte{10, 46, 0, 3})
	gotUnknown := g.lookupPeerLocked([4]byte{192, 168, 2, 10})
	g.mu.Unlock()
	if gotLAN != realMini {
		t.Fatal("iroute lookup did not resolve mini peer for 192.168.1.133")
	}
	if gotOther != otherPeer {
		t.Fatal("direct peer IP lookup broken")
	}
	if gotUnknown != nil {
		t.Fatal("unexpected route match for unconfigured subnet")
	}

	// Проверка анти-спуфинга: mini может отвечать с 10.46.0.2 и 192.168.1.133, но другой клиент — только со своего IP.
	if !realMini.allowsSource([4]byte{10, 46, 0, 2}) || !realMini.allowsSource([4]byte{192, 168, 1, 133}) {
		t.Fatal("valid source rejected for mini")
	}
	if realMini.allowsSource([4]byte{192, 168, 2, 1}) {
		t.Fatal("unauthorized source accepted for mini")
	}
	if otherPeer.allowsSource([4]byte{192, 168, 1, 133}) {
		t.Fatal("other client allowed to spoof mini LAN subnet")
	}

	// После отключения mini маршрут перестаёт резолвиться, а повторное подключение снова получает 10.46.0.2.
	g.release(realMini)
	g.mu.Lock()
	afterRelease := g.lookupPeerLocked([4]byte{192, 168, 1, 133})
	g.mu.Unlock()
	if afterRelease != nil {
		t.Fatal("released peer remained in iroute table")
	}
}

func TestParseClientRoutesRejectsInvalidConfigs(t *testing.T) {
	prefix := [3]byte{10, 46, 0}
	id1 := "0102030405060708090a0b0c0d0e0f10"
	id2 := "1112131415161718191a1b1c1d1e1f20"

	cases := []clientRoutesFile{
		{Clients: []clientRouteEntry{{ID: "short", Routes: []string{"192.168.1.0/24"}}}},
		{Clients: []clientRouteEntry{{ID: id1, IP: "10.46.0.1", Routes: []string{"192.168.1.0/24"}}}},
		{Clients: []clientRouteEntry{{ID: id1, IP: "10.99.0.2", Routes: []string{"192.168.1.0/24"}}}},
		{Clients: []clientRouteEntry{{ID: id1, Routes: []string{"0.0.0.0/0"}}}},
		{Clients: []clientRouteEntry{{ID: id1, Routes: []string{"192.168.1.133/24"}}}},
		{Clients: []clientRouteEntry{{ID: id1, Routes: []string{"10.46.0.0/24"}}}},
		{Clients: []clientRouteEntry{{ID: id1, Routes: []string{"127.0.0.0/8"}}}},
		{Clients: []clientRouteEntry{
			{ID: id1, Routes: []string{"192.168.0.0/16"}},
			{ID: id2, Routes: []string{"192.168.1.0/24"}},
		}},
		{Clients: []clientRouteEntry{
			{ID: id1, IP: "10.46.0.2"},
			{ID: id2, IP: "10.46.0.2"},
		}},
	}
	for i, tc := range cases {
		if _, _, _, err := parseClientRoutes(tc, prefix); err == nil {
			t.Fatalf("case %d: invalid config accepted", i)
		}
	}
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
