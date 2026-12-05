package main

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func v6Plan() *Plan {
	return &Plan{BlockIPv6: true, Hops: []Profile{{Proto: "vless", URI: "vless://id@192.0.2.1:443?security=tls", ID: "entry"}, {Proto: "argon6", ID: "exit", Server: "192.0.2.2:51820", Password: "test", ArgonState: "/state"}}}
}
func TestV6ProfileValidationAndTransport(t *testing.T) {
	p := v6Plan()
	if e := validatePlan(p); e != nil {
		t.Fatal(e)
	}
	if transportProtoFor(p.Hops[1]) != "tcp" {
		t.Fatal("v6 must use TCP")
	}
	p.Hops[1].Proto = "argon4"
	p.Hops[1].ArgonProtocolVersion = 6
	if e := validatePlan(p); e != nil || p.Hops[1].Proto != "argon6" {
		t.Fatal("version alias")
	}
	p.BlockIPv6 = false
	if validatePlan(p) == nil {
		t.Fatal("IPv6 leak policy")
	}
	p.BlockIPv6 = true
	p.Hops[1].ArgonIdentity = "../node.json"
	if validatePlan(p) == nil {
		t.Fatal("identity path escaped")
	}
}
func TestGuardAllowsOnlyEachTransportOnItsPrecedingInterface(t *testing.T) {
	p := v6Plan()
	g, _ := newNetworkGuard(p, [][]string{{"192.0.2.1"}, {"192.0.2.2"}}, "/run/test")
	g.physical = "eth0"
	rules := g.rules(false)
	for _, want := range []string{"-o eth0 -d 192.0.2.1/32 -p tcp --dport 443", "-o ceps0 -d 192.0.2.2/32 -p tcp --dport 51820", "-o cepa1 -j RETURN", "-j REJECT"} {
		if !strings.Contains(rules, want) {
			t.Fatalf("missing %q", want)
		}
	}
	if strings.Contains(rules, "-o eth0 -d 192.0.2.2") || strings.Contains(rules, "--dport 53") || strings.Contains(rules, "-o ceps0 -j RETURN") {
		t.Fatal("direct fallback permitted")
	}
	if strings.Contains(g.rules(true), "-o cepa") || !strings.Contains(g.rules(true), "-j REJECT") {
		t.Fatal("IPv6 leak")
	}
}
func TestGuardBlindTransitDoesNotPermitDirectGateway(t *testing.T) {
	p := v6Plan()
	p.Hops[0] = Profile{Proto: "transit", Server: "192.0.2.1:51820"}
	if e := validatePlan(p); e != nil {
		t.Fatal(e)
	}
	g, _ := newNetworkGuard(p, [][]string{{"192.0.2.1"}, {"192.0.2.2"}}, "/run/test")
	g.physical = "eth0"
	if strings.Contains(g.rules(false), "-d 192.0.2.2") {
		t.Fatal("blind relay bypass")
	}
}
func TestGuardRouteUpdateUsesAtomicRestoreAndRetriesFailure(t *testing.T) {
	g, _ := newNetworkGuard(v6Plan(), [][]string{{"192.0.2.1"}, {"192.0.2.2"}}, "/run/test")
	calls := 0
	g.run = func(tool string, args []string, input string) error {
		calls++
		if tool != "iptables-restore" || !strings.Contains(input, "COMMIT") {
			t.Fatal("non-atomic rules")
		}
		if calls == 1 {
			return errors.New("busy")
		}
		return nil
	}
	if g.setPhysicalInterface("eth1") == nil || g.physical != "" {
		t.Fatal("failed update cached")
	}
	if e := g.setPhysicalInterface("eth1"); e != nil || calls != 2 {
		t.Fatal("update not retried")
	}
}
func TestSuffixCleanupKeepsHealthyPrefix(t *testing.T) {
	// Никаких маршрутов в фикстуре: проверяется сохранение процессов до точки отказа.
	prefix := &childProcess{done: make(chan struct{})}
	exited := make(chan struct{})
	close(exited)
	suffix := &childProcess{done: exited}
	e := newEngine(v6Plan(), t.TempDir())
	e.ctx = context.Background()
	e.processes = [][]*childProcess{{prefix}, {suffix}}
	e.checkpoints = make([]hopCheckpoint, 2)
	e.cleanupSuffix(1)
	if len(e.processes) != 1 || e.processes[0][0] != prefix || e.resume != 1 {
		t.Fatal("healthy prefix discarded")
	}
}

func TestWizardCreatesCertificateProfileWithoutEchoingSecret(t *testing.T) {
	var output strings.Builder
	w := newWizard(strings.NewReader("8\nGateway\n192.0.2.1:51820\nprivate-test-password\n/var/lib/cep-client\n\n"), &output)
	p, e := w.promptProfile(1)
	if e != nil {
		t.Fatal(e)
	}
	if p.Proto != "argon6" || p.ArgonIdentity != "device.json" || p.ArgonState != "/var/lib/cep-client" {
		t.Fatal("wrong profile")
	}
	if strings.Contains(output.String(), "private-test-password") {
		t.Fatal("secret echoed")
	}
}
