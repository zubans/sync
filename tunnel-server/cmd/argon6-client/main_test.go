package main

import (
	"net"
	"testing"
)

func TestProbePacketChecksums(t *testing.T) {
	p := ping(net.IPv4(10, 46, 0, 2), net.IPv4(1, 1, 1, 1), make([]byte, 32))
	if checksum(p[:20]) != 0 || checksum(p[20:]) != 0 || len(p) != 60 {
		t.Fatal("invalid probe packet")
	}
}
