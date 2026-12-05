package main

import (
	"crypto/sha256"
	"fmt"
	"os/exec"
	"strings"
)

// networkGuard сохраняется между попытками: исчезновение TUN не открывает default route.
// Разрешены только конечный TUN, loopback и конкретные транспортные переходы цепочки.
type networkGuard struct {
	name      string
	plan      *Plan
	ips       [][]string
	physical  string
	run       func(string, []string, string) error
	installed []string
}

func newNetworkGuard(plan *Plan, ips [][]string, runDir string) (*networkGuard, error) {
	sum := sha256.Sum256([]byte(runDir))
	return &networkGuard{name: fmt.Sprintf("CEP6_%x", sum[:6]), plan: plan, ips: ips, run: func(tool string, args []string, input string) error {
		cmd := exec.Command(tool, args...)
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s: %w: %s", tool, err, strings.TrimSpace(string(out)))
		}
		return nil
	}}, nil
}
func hopInterface(index int, p Profile) string {
	prefix := "cepa"
	switch p.Proto {
	case "vless", "hysteria", "hysteria2":
		prefix = "ceps"
	case "openconnect":
		prefix = "cepc"
	case "openvpn":
		prefix = "cepo"
	}
	return fmt.Sprintf("%s%d", prefix, index)
}
func (g *networkGuard) rules(ipv6 bool) string {
	chain := g.name
	lines := []string{"*filter", ":" + chain + " - [0:0]", "-F " + chain, "-A " + chain + " -o lo -j RETURN"}
	if !ipv6 {
		lines = append(lines, "-A "+chain+" -o "+hopInterface(len(g.plan.Hops)-1, g.plan.Hops[len(g.plan.Hops)-1])+" -j RETURN")
		// DHCP нужен для восстановления физической сети; обычный DNS наружу запрещён.
		lines = append(lines, "-A "+chain+" -p udp --sport 68 --dport 67 -j RETURN")
		previous := g.physical
		redirect := false
		for i, p := range g.plan.Hops {
			if !redirect && previous != "" {
				port, _ := resolvedPortFor(p)
				proto := transportProtoFor(p)
				if p.UseArgon {
					port = argonUnderlayPort(p)
					proto = "udp"
				}
				if p.Proto == "transit" {
					proto = "tcp"
					if p.Password != "" {
						proto = "udp"
					}
				}
				for _, ip := range g.ips[i] {
					lines = append(lines, fmt.Sprintf("-A %s -o %s -d %s/32 -p %s --dport %d -j RETURN", chain, previous, ip, proto, port))
				}
			}
			if p.Proto == "transit" {
				redirect = true
				continue
			}
			redirect = false
			previous = hopInterface(i, p)
		}
	}
	lines = append(lines, "-A "+chain+" -j REJECT", "COMMIT", "")
	return strings.Join(lines, "\n")
}
func (g *networkGuard) install() error {
	for _, tool := range []string{"iptables", "ip6tables"} {
		if err := g.run(tool+"-restore", []string{"--noflush", "--wait", "5"}, g.rules(tool == "ip6tables")); err != nil {
			g.remove()
			return err
		}
		if err := g.run(tool, []string{"-w", "5", "-C", "OUTPUT", "-j", g.name}, ""); err != nil {
			if err = g.run(tool, []string{"-w", "5", "-I", "OUTPUT", "1", "-j", g.name}, ""); err != nil {
				g.remove()
				return err
			}
		}
		g.installed = append(g.installed, tool)
	}
	return nil
}
func (g *networkGuard) setPhysicalInterface(iface string) error {
	if iface == g.physical {
		return nil
	}
	if iface == "" || strings.ContainsAny(iface, " \t\r\n") {
		return fmt.Errorf("неверный сетевой интерфейс")
	}
	previous := g.physical
	g.physical = iface
	err := g.run("iptables-restore", []string{"--noflush", "--wait", "5"}, g.rules(false))
	if err != nil {
		g.physical = previous
	}
	return err
}
func (g *networkGuard) remove() {
	for _, tool := range g.installed {
		// Сначала убрать ссылку, затем только собственную цепочку. Чужие правила не менять.
		if g.run(tool, []string{"-w", "5", "-D", "OUTPUT", "-j", g.name}, "") == nil {
			g.run(tool, []string{"-w", "5", "-F", g.name}, "")
			g.run(tool, []string{"-w", "5", "-X", g.name}, "")
		}
	}
	g.installed = nil
}
