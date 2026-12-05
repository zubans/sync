package main

import (
	"cep/argon4"
	"cep/argon4/v6"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type hopCheckpoint struct {
	previous                      string
	relay                         *transitEndpoint
	redirect, budget, hosts, nets int
}
type Engine struct {
	original           defaultRoute
	checkpoints        []hopCheckpoint
	resume, currentHop int
	serverIPs          [][]string
	guard              *networkGuard
	plan               *Plan
	runDir             string
	privateDir         string
	ctx                context.Context

	processes   [][]*childProcess
	hostRoutes  []string
	netRoutes   []string
	v6Added     bool
	dns         *DNSManager
	argonRoutes map[int][]string
}

type defaultRoute struct {
	Gateway   string `json:"gateway"`
	Interface string `json:"dev"`
}

type transitEndpoint struct {
	ip   string
	port int
}

type argonReady struct {
	Mode      string   `json:"mode,omitempty"`
	Listen    string   `json:"listen,omitempty"`
	Port      int      `json:"port,omitempty"`
	Target    string   `json:"target,omitempty"`
	Interface string   `json:"interface"`
	Address   string   `json:"address"`
	ServerIP  string   `json:"server_ip"`
	MTU       int      `json:"mtu"`
	PathMTU   int      `json:"path_mtu,omitempty"`
	InnerMTU  int      `json:"inner_mtu,omitempty"`
	DNS       []string `json:"dns"`
	Routes    []string `json:"routes"`
}

func newEngine(plan *Plan, runDir string) *Engine {
	return &Engine{
		plan: plan, runDir: runDir, privateDir: filepath.Join(runDir, "private"),
		argonRoutes: make(map[int][]string),
	}
}

func (e *Engine) log(format string, args ...any) {
	log.Printf(format, args...)
}

func (e *Engine) Run(ctx context.Context) error {
	e.ctx = ctx
	if err := validatePlan(e.plan); err != nil {
		return err
	}
	if err := os.MkdirAll(e.runDir, 0o700); err != nil {
		return fmt.Errorf("создание каталога запуска: %w", err)
	}
	if err := os.Chmod(e.runDir, 0o700); err != nil {
		return fmt.Errorf("защита каталога запуска: %w", err)
	}
	unlock, err := v6.LockState(e.runDir)
	if err != nil {
		return err
	}
	defer unlock()
	_ = os.RemoveAll(e.privateDir)
	if err := os.Mkdir(e.privateDir, 0o700); err != nil {
		return fmt.Errorf("создание защищённого каталога: %w", err)
	}
	if !hasV6(e.plan) {
		defer e.teardown()
		if err := e.connect(); err != nil {
			return err
		}
		return e.supervise()
	}
	if err := e.preflight(); err != nil {
		return err
	}
	e.serverIPs = make([][]string, len(e.plan.Hops))
	for i, hop := range e.plan.Hops {
		ep, _ := endpointFor(hop)
		ips, err := resolveIPv4(ep.Host)
		if err != nil {
			return err
		}
		e.serverIPs[i] = ips
	}
	guard, err := newNetworkGuard(e.plan, e.serverIPs, e.runDir)
	if err != nil {
		return err
	}
	e.guard = guard
	if err = guard.install(); err != nil {
		return err
	}
	defer guard.remove()
	defer e.teardown()
	e.checkpoints = make([]hopCheckpoint, len(e.plan.Hops))
	err = v6.Reconnect(ctx, func(context.Context) error {
		e.currentHop = e.resume
		err := e.connect()
		if err == nil {
			err = e.supervise()
		}
		if err != nil {
			e.cleanupSuffix(e.currentHop)
		}
		return classifyChildError(err)
	}, func(err error, delay time.Duration) {
		e.log("цепочка прервана: %v; повтор через %s; прямой выход заблокирован", err, delay)
	})
	if v6.IsPermanent(err) {
		e.log("восстановление остановлено: %v; блокировка выхода действует до Ctrl-C", err)
		<-ctx.Done()
	}
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func (e *Engine) preflight() error {
	if _, err := exec.LookPath("ip"); err != nil {
		return fmt.Errorf("не найдена утилита ip: установите пакет iproute2")
	}
	if len(e.plan.DNS) > 0 {
		if _, err := exec.LookPath("resolvectl"); err != nil {
			return fmt.Errorf("не найден resolvectl: установите systemd-resolved или задайте пустой dns в цепочке")
		}
	}
	for _, hop := range e.plan.Hops {
		tools := []string{}
		switch hop.Proto {
		case "argon6":
			tools = append(tools, "argon6-client", "iptables", "ip6tables")
		case "argon4":
			tools = append(tools, "cep-argon4")
		case "transit":
			if strings.TrimSpace(hop.Password) != "" {
				tools = append(tools, "cep-argon4")
			}
		case "vless":
			tools = append(tools, "xray", "sing-box")
		case "hysteria2", "hysteria":
			tools = append(tools, "sing-box")
		case "openconnect", "openvpn":
			tools = append(tools, hop.Proto)
		}
		if hop.UseArgon {
			tools = append(tools, "cep-argon4")
		}
		for _, tool := range tools {
			if _, err := locateTool(tool); err != nil {
				return fmt.Errorf("«%s»: %w", hop.Name, err)
			}
		}
	}
	return nil
}

func nextNestedUDPBudget(configuredPathMTU, currentBudget int) int {
	budget := configuredPathMTU
	if budget <= 0 {
		budget = argon4.DefaultPathMTU
	}
	if currentBudget > 0 && currentBudget < budget {
		budget = currentBudget
	}
	budget -= 64
	if budget < argon4.MinPathMTU {
		return argon4.MinPathMTU
	}
	return budget
}

func withNestedUDPBudget(profile Profile, nestedUDPBudget int) Profile {
	if nestedUDPBudget <= 0 {
		return profile
	}
	effective := profile.ArgonPathMTU
	if effective <= 0 {
		effective = argon4.DefaultPathMTU
	}
	if effective > nestedUDPBudget {
		effective = nestedUDPBudget
	}
	if effective < argon4.MinPathMTU {
		effective = argon4.MinPathMTU
	}
	profile.ArgonPathMTU = effective
	return profile
}

func (e *Engine) connect() error {
	if err := validatePlan(e.plan); err != nil {
		return err
	}
	if err := e.preflight(); err != nil {
		return err
	}
	original, err := readDefaultRoute()
	if err != nil {
		return err
	}
	if e.resume > 0 && original != e.original {
		e.cleanupSuffix(0)
	}
	e.original = original
	e.log("исходный маршрут: %s через %s", original.Gateway, original.Interface)

	serverIPs := e.serverIPs
	if serverIPs == nil {
		serverIPs = make([][]string, len(e.plan.Hops))
		for i, hop := range e.plan.Hops {
			endpoint, _ := endpointFor(hop)
			serverIPs[i], err = resolveIPv4(endpoint.Host)
			if err != nil {
				return err
			}
		}
	}
	if e.guard != nil {
		if err = e.guard.setPhysicalInterface(original.Interface); err != nil {
			return err
		}
	}

	previousInterface := ""
	var blindRelay *transitEndpoint
	pendingRedirect := 0
	nestedUDPBudget := 0
	if e.resume > 0 {
		cp := e.checkpoints[e.resume]
		previousInterface = cp.previous
		blindRelay = cp.relay
		pendingRedirect = cp.redirect
		nestedUDPBudget = cp.budget
	}
	for i, hop := range e.plan.Hops {
		if i < e.resume {
			continue
		}
		e.currentHop = i
		if e.checkpoints != nil {
			e.checkpoints[i] = hopCheckpoint{previous: previousInterface, relay: blindRelay, redirect: pendingRedirect, budget: nestedUDPBudget, hosts: len(e.hostRoutes), nets: len(e.netRoutes)}
		}
		if err := e.ctx.Err(); err != nil {
			return err
		}
		if hop.Proto == "transit" {
			transitEP, err := parseArgonEndpoint(hop.Server)
			if err != nil {
				return fmt.Errorf("узел %d «%s»: %w", i+1, hop.Name, err)
			}
			connectIP := serverIPs[i][0]
			connectPort := transitEP.Port
			if blindRelay != nil {
				connectIP = blindRelay.ip
				connectPort = blindRelay.port
				if strings.TrimSpace(hop.Password) == "" {
					e.log("узел %d «%s»: слепой транзит цепочкой через первый ретранслятор %s:%d", i+1, hop.Name, connectIP, connectPort)
					continue
				}
				blindRelay = nil
			} else if pendingRedirect > 0 {
				connectIP = "127.0.0.1"
				connectPort = pendingRedirect
				pendingRedirect = 0
			} else {
				if err := e.addHostRoutes(serverIPs[i], previousInterface, original); err != nil {
					return fmt.Errorf("узел %d, транзит: %w", i+1, err)
				}
			}
			if strings.TrimSpace(hop.Password) == "" {
				blindRelay = &transitEndpoint{ip: connectIP, port: connectPort}
				effectiveOuter := hop.ArgonPathMTU
				if effectiveOuter <= 0 {
					nextProto := "udp"
					if i+1 < len(e.plan.Hops) && !e.plan.Hops[i+1].UseArgon {
						nextProto = transportProtoFor(e.plan.Hops[i+1])
					}
					pctx, pcancel := context.WithTimeout(e.ctx, 1500*time.Millisecond)
					probeRes := argon4.ProbeNodeMTU(pctx, argon4.ProbeNodeMTURequest{
						Proto:        "transit",
						Server:       fmt.Sprintf("%s:%d", connectIP, connectPort),
						TransitProto: nextProto,
						PrecedingMTU: nestedUDPBudget,
						TimeoutMs:    1200,
					})
					pcancel()
					if probeRes.OK && probeRes.OptimalPathMTU > 0 {
						effectiveOuter = probeRes.OptimalPathMTU
					}
				}
				if effectiveOuter > 0 {
					nestedUDPBudget = nextNestedUDPBudget(effectiveOuter, nestedUDPBudget)
				}
				e.log("узел %d «%s»: слепой транзит → %s:%d (внешн_mtu=%d, бюджет=%d)", i+1, hop.Name, connectIP, connectPort, effectiveOuter, nestedUDPBudget)
				continue
			}
			nextHop := e.plan.Hops[i+1]
			nextPort := argonUnderlayPort(nextHop)
			targetProto := "udp"
			if !nextHop.UseArgon {
				var portErr error
				nextPort, portErr = resolvedPortFor(nextHop)
				if portErr != nil {
					return fmt.Errorf("узел %d «%s», цель: %w", i+1, hop.Name, portErr)
				}
				targetProto = transportProtoFor(nextHop)
			}
			effectiveHop := withNestedUDPBudget(hop, nestedUDPBudget)
			target := fmt.Sprintf("%s:%d", serverIPs[i+1][0], nextPort)
			ready, err := e.startArgon(i, effectiveHop, connectIP, connectPort, false, "transit", target, targetProto, "127.0.0.1:0")
			if err != nil {
				return fmt.Errorf("узел %d «%s», транзит: %w", i+1, hop.Name, err)
			}
			if ready.Mode != "transit" || ready.Port <= 0 {
				return fmt.Errorf("узел %d «%s»: транзитный узел вернул неожиданный режим %q (порт %d)", i+1, hop.Name, ready.Mode, ready.Port)
			}
			pendingRedirect = ready.Port
			probedOuter := effectiveHop.ArgonPathMTU
			if ready.PathMTU > 0 && (probedOuter <= 0 || ready.PathMTU < probedOuter) {
				probedOuter = ready.PathMTU
			}
			if targetProto == "udp" {
				nestedUDPBudget = nextNestedUDPBudget(probedOuter, nestedUDPBudget)
			} else {
				nestedUDPBudget = 0
			}
			e.log("узел %d «%s»: L4-транзит готов на 127.0.0.1:%d → %s (path_mtu=%d, влож_бюджет=%d)", i+1, hop.Name, ready.Port, target, ready.PathMTU, nestedUDPBudget)
			continue
		}

		nextInterface := previousInterface
		hopDialIP := serverIPs[i][0]
		hopPortOverride := 0
		effectiveHop := withNestedUDPBudget(hop, nestedUDPBudget)
		if hop.UseArgon {
			hopPort, err := resolvedPortFor(hop)
			if err != nil {
				return fmt.Errorf("узел %d «%s»: %w", i+1, hop.Name, err)
			}
			argonIP := serverIPs[i][0]
			argonPort := argonUnderlayPort(hop)
			usedRelay := false
			if blindRelay != nil {
				argonIP, argonPort = blindRelay.ip, blindRelay.port
				blindRelay = nil
				usedRelay = true
			} else if pendingRedirect > 0 {
				argonIP, argonPort = "127.0.0.1", pendingRedirect
				pendingRedirect = 0
				usedRelay = true
			} else {
				if err := e.addHostRoutes(serverIPs[i], nextInterface, original); err != nil {
					return fmt.Errorf("узел %d, Argon4-надстройка: %w", i+1, err)
				}
			}
			target := fmt.Sprintf("%s:%d", serverIPs[i][0], hopPort)
			ready, err := e.startArgon(i, effectiveHop, argonIP, argonPort, true, "auto", target, transportProtoFor(hop), "127.0.0.1:0")
			if err != nil {
				return fmt.Errorf("узел %d «%s», Argon4-надстройка: %w", i+1, hop.Name, err)
			}
			if ready.Mode == "transit" && ready.Port > 0 {
				hopDialIP = "127.0.0.1"
				hopPortOverride = ready.Port
				if ready.PathMTU > 0 && transportProtoFor(hop) == "udp" {
					effectiveHop.ArgonPathMTU = nextNestedUDPBudget(ready.PathMTU, nestedUDPBudget)
				}
				e.log("узел %d «%s»: Argon4-надстройка в режиме L4-транзита на 127.0.0.1:%d (path_mtu=%d)", i+1, hop.Name, ready.Port, ready.PathMTU)
			} else {
				if ready.Interface == "" || ready.Address == "" {
					return fmt.Errorf("узел %d «%s»: Argon4 вернул пустой интерфейс или адрес", i+1, hop.Name)
				}
				if ready.MTU > 0 && (effectiveHop.ArgonPathMTU <= 0 || ready.MTU < effectiveHop.ArgonPathMTU) {
					effectiveHop.ArgonPathMTU = ready.MTU
				}
				e.log("узел %d «%s»: Argon4-надстройка поднята на %s (%s, mtu=%d)", i+1, hop.Name, ready.Interface, ready.Address, ready.MTU)
				nextInterface = ready.Interface
				if usedRelay {
					if err := e.addHostRoutes(serverIPs[i], nextInterface, original); err != nil {
						return fmt.Errorf("узел %d «%s»: %w", i+1, hop.Name, err)
					}
				} else if ready.ServerIP != "" {
					hopDialIP = ready.ServerIP
				}
			}
		} else if blindRelay != nil {
			hopDialIP = blindRelay.ip
			hopPortOverride = blindRelay.port
			blindRelay = nil
		} else if pendingRedirect > 0 {
			hopDialIP = "127.0.0.1"
			hopPortOverride = pendingRedirect
			pendingRedirect = 0
		} else {
			if err := e.addHostRoutes(serverIPs[i], nextInterface, original); err != nil {
				return fmt.Errorf("узел %d «%s»: %w", i+1, hop.Name, err)
			}
		}
		nestedUDPBudget = 0

		interfaceName, address, err := e.startHop(i, effectiveHop, hopDialIP, hopPortOverride)
		if err != nil {
			return fmt.Errorf("узел %d «%s»: %w", i+1, hop.Name, err)
		}
		e.log("узел %d «%s» поднят на %s (%s)", i+1, hop.Name, interfaceName, address)
		e.routeInner(i, hop, interfaceName)
		previousInterface = interfaceName
	}
	if previousInterface == "" {
		return fmt.Errorf("пустая цепочка")
	}
	for _, network := range []string{"0.0.0.0/1", "128.0.0.0/1"} {
		if err := e.addNetRoute(network, previousInterface); err != nil {
			return fmt.Errorf("маршрут по умолчанию: %w", err)
		}
	}
	if e.plan.BlockIPv6 {
		if output, err := exec.Command("ip", "-6", "route", "add", "blackhole", "2000::/3").CombinedOutput(); err == nil {
			e.v6Added = true
		} else {
			e.log("IPv6 blackhole не добавлен: %s", strings.TrimSpace(string(output)))
		}
	}
	e.dns = newDNSManager(previousInterface, e.plan.DNS)
	if err := e.dns.apply(); err != nil {
		return err
	}
	if len(e.plan.DNS) > 0 {
		e.log("DNS: %s", strings.Join(e.plan.DNS, ", "))
	}
	return nil
}

func (e *Engine) startHop(index int, profile Profile, ip string, portOverride int) (string, string, error) {
	switch profile.Proto {
	case "vless", "hysteria2", "hysteria":
		return e.startProxy(index, profile, ip, portOverride)
	case "openconnect":
		return e.startOpenConnect(index, profile, ip, portOverride)
	case "openvpn":
		return e.startOpenVPN(index, profile, ip, portOverride)
	case "argon6":
		return e.startArgon6(index, profile, ip, portOverride)
	case "argon4":
		ready, err := e.startArgon(index, profile, ip, portOverride, false, "", "", "", "")
		return ready.Interface, ready.Address, err
	case "transit":
		return "", "", fmt.Errorf("внутренняя ошибка: транзит обрабатывается до startHop")
	default:
		return "", "", fmt.Errorf("неподдерживаемый протокол %s", profile.Proto)
	}
}

func (e *Engine) startArgon(index int, profile Profile, ip string, portOverride int, underlay bool, mode, target, proto, listen string) (argonReady, error) {
	var result argonReady
	readyFile := e.privateFile(index, "argon-ready.json")
	if underlay {
		readyFile = e.privateFile(index, "argon-underlay-ready.json")
	}
	_ = os.Remove(readyFile)
	password := profile.Password
	tunName := fmt.Sprintf("cepa%d", index)
	if underlay {
		password = profile.ArgonPassword
		tunName = fmt.Sprintf("cepu%d", index)
	}
	port := portOverride
	if port <= 0 {
		if underlay && mode == "auto" {
			port = argonUnderlayPort(profile)
		} else {
			endpoint, err := parseArgonEndpoint(profile.Server)
			if err != nil {
				return result, err
			}
			port = endpoint.Port
		}
	}
	clientID := strings.TrimSpace(profile.ClientID)
	if clientID == "" {
		clientID = profile.ID
	}
	if underlay {
		clientID += "-underlay"
	}
	configuration := map[string]any{
		"server":        fmt.Sprintf("%s:%d", ip, port),
		"password":      password,
		"client_id":     clientID,
		"client_secret": profile.ClientSecret,
		"ready_file":    readyFile,
		"tun_name":      tunName,
	}
	if mode != "" {
		configuration["mode"] = mode
	}
	if target != "" {
		configuration["target"] = target
	}
	if proto != "" {
		configuration["proto"] = proto
	}
	if listen != "" {
		configuration["listen"] = listen
	}
	if profile.ArgonProtocolVersion != 0 {
		configuration["protocol_version"] = profile.ArgonProtocolVersion
	}
	if profile.ArgonPaddingProfile != "" {
		configuration["padding_profile"] = profile.ArgonPaddingProfile
	}
	if profile.ArgonFirstPacketProfile != "" {
		configuration["first_packet_profile"] = profile.ArgonFirstPacketProfile
	}
	if profile.ArgonPathMTU != 0 {
		configuration["path_mtu"] = profile.ArgonPathMTU
	}
	if profile.ArgonHandshakeMaxAttempts != 0 {
		configuration["handshake_max_attempts"] = profile.ArgonHandshakeMaxAttempts
	}
	if profile.ArgonHandshakeInitialTimeoutMs != 0 {
		configuration["handshake_initial_timeout_ms"] = profile.ArgonHandshakeInitialTimeoutMs
	}
	if profile.ArgonHandshakeMaxTimeoutMs != 0 {
		configuration["handshake_max_timeout_ms"] = profile.ArgonHandshakeMaxTimeoutMs
	}
	if profile.ArgonKeepaliveMinIdleSec != 0 {
		configuration["keepalive_min_idle_sec"] = profile.ArgonKeepaliveMinIdleSec
	}
	if profile.ArgonKeepaliveMaxIdleSec != 0 {
		configuration["keepalive_max_idle_sec"] = profile.ArgonKeepaliveMaxIdleSec
	}
	if profile.ArgonBehaviorProfile != "" {
		configuration["behavior_profile"] = profile.ArgonBehaviorProfile
	}
	if profile.ArgonLowPowerMode {
		configuration["low_power_mode"] = true
	}
	if profile.ArgonVideoCallMaxDurationSec != 0 {
		configuration["video_call_max_duration_sec"] = profile.ArgonVideoCallMaxDurationSec
	}
	configFile := e.privateFile(index, "argon.json")
	if underlay {
		configFile = e.privateFile(index, "argon-underlay.json")
	}
	if err := writeSecretJSON(configFile, configuration); err != nil {
		return result, err
	}
	if err := e.spawn(index, "cep-argon4", []string{"--config", configFile}, "", nil); err != nil {
		return result, err
	}
	if err := e.wait(index, "Argon4 handshake", 60*time.Second, func() (bool, error) {
		data, err := os.ReadFile(readyFile)
		if os.IsNotExist(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if err := json.Unmarshal(data, &result); err != nil {
			return false, nil
		}
		if result.Mode == "transit" {
			return result.Port > 0, nil
		}
		return result.Interface != "" && result.Address != "", nil
	}); err != nil {
		return result, err
	}
	if len(result.Routes) > 0 {
		e.argonRoutes[index] = result.Routes
	}
	return result, nil
}

func (e *Engine) startProxy(index int, profile Profile, ip string, portOverride int) (string, string, error) {
	link, err := parseProxyLink(profile.URI)
	if err != nil {
		return "", "", err
	}
	var outbound map[string]any
	if link.Scheme == "vless" {
		port := 20800 + index
		config, err := xrayConfigWithPort(link, ip, portOverride, port)
		if err != nil {
			return "", "", err
		}
		path := e.privateFile(index, "xray.json")
		if err := writeSecretJSON(path, config); err != nil {
			return "", "", err
		}
		if err := e.spawn(index, "xray", []string{"run", "-c", path}, "", nil); err != nil {
			return "", "", err
		}
		if err := e.waitForPort(index, port); err != nil {
			return "", "", err
		}
		outbound = socksOutbound(port)
	} else {
		outbound, err = singBoxOutboundWithPort(link, ip, portOverride)
		if err != nil {
			return "", "", err
		}
	}
	interfaceName := fmt.Sprintf("ceps%d", index)
	address := fmt.Sprintf("172.19.%d.1", index)
	tunMTU := 1400
	if profile.ArgonPathMTU > 0 {
		candidate := profile.ArgonPathMTU - 64
		if candidate < argon4.MinPathMTU {
			candidate = argon4.MinPathMTU
		}
		if candidate < tunMTU {
			tunMTU = candidate
		}
	}
	config := singBoxConfigWithMTU(interfaceName, address+"/30", outbound, tunMTU)
	path := e.privateFile(index, "sing-box.json")
	if err := writeSecretJSON(path, config); err != nil {
		return "", "", err
	}
	if err := e.spawn(index, "sing-box", []string{"run", "-c", path, "-D", e.privateDir, "--disable-color"}, "", nil); err != nil {
		return "", "", err
	}
	if err := e.waitInterface(index, interfaceName); err != nil {
		return "", "", err
	}
	return interfaceName, address, nil
}

func (e *Engine) startOpenConnect(index int, profile Profile, ip string, portOverride int) (string, string, error) {
	script := e.privateFile(index, "openconnect.sh")
	innerFile := e.privateFile(index, "openconnect-inner")
	readyFile := e.privateFile(index, "openconnect-ready")
	scriptText := `#!/bin/sh
case "$reason" in
  connect)
    ip addr replace "$INTERNAL_IP4_ADDRESS/32" dev "$TUNDEV"
    OC_MTU="${CEP_FORCE_MTU:-${INTERNAL_IP4_MTU:-1300}}"
    if [ -n "$INTERNAL_IP4_MTU" ] && [ "$INTERNAL_IP4_MTU" -lt "$OC_MTU" ] 2>/dev/null; then
      OC_MTU="$INTERNAL_IP4_MTU"
    fi
    ip link set dev "$TUNDEV" mtu "$OC_MTU" up
    {
      n=0
      while [ "$n" -lt "${CISCO_SPLIT_INC:-0}" ]; do
        eval "echo INC=\${CISCO_SPLIT_INC_${n}_ADDR}/\${CISCO_SPLIT_INC_${n}_MASKLEN}"
        n=$((n + 1))
      done
      echo "DNS=$INTERNAL_IP4_DNS"
      echo "DOMAIN=$CISCO_DEF_DOMAIN $CISCO_SPLIT_DNS"
    } > "$CEP_INNER_FILE.tmp" && mv "$CEP_INNER_FILE.tmp" "$CEP_INNER_FILE"
    printf '%s\n%s\n' "$TUNDEV" "$INTERNAL_IP4_ADDRESS" > "$CEP_READY_FILE.tmp" &&
      mv "$CEP_READY_FILE.tmp" "$CEP_READY_FILE" ;;
  disconnect)
    ip link set dev "$TUNDEV" down 2>/dev/null ;;
esac
exit 0
`
	if err := os.WriteFile(script, []byte(scriptText), 0o700); err != nil {
		return "", "", err
	}
	flavor := defaultString(profile.OpenConnectFlavor, "anyconnect")
	interfaceName := fmt.Sprintf("cepc%d", index)
	args := []string{
		"--protocol=" + flavor, "--non-inter", "--passwd-on-stdin",
		"--script=" + script, "--no-dtls", "--interface=" + interfaceName,
	}
	endpoint, _ := parseHostPort(profile.Server)
	if endpoint.Host != ip {
		args = append(args, "--resolve="+endpoint.Host+":"+ip)
	}
	if profile.Username != "" {
		args = append(args, "--user="+profile.Username)
	}
	if profile.ServerCert != "" {
		args = append(args, "--servercert="+profile.ServerCert)
	}
	if profile.AuthGroup != "" {
		args = append(args, "--authgroup="+profile.AuthGroup)
	}
	if profile.IgnoreCertErrors {
		args = append(args, "--no-cert-check")
	}
	targetServer := strings.TrimSpace(profile.Server)
	if portOverride > 0 {
		targetServer = rewriteServerPort(targetServer, portOverride)
	}
	args = append(args, targetServer)
	environment := []string{"CEP_INNER_FILE=" + innerFile, "CEP_READY_FILE=" + readyFile}
	if profile.ArgonPathMTU > 0 {
		forceMTU := profile.ArgonPathMTU - 64
		if forceMTU < argon4.MinPathMTU {
			forceMTU = argon4.MinPathMTU
		}
		environment = append(environment, "CEP_FORCE_MTU="+strconv.Itoa(forceMTU))
	}
	if err := e.spawn(index, "openconnect", args, profile.Password+"\n", environment); err != nil {
		return "", "", err
	}
	address := ""
	if err := e.wait(index, "интерфейс OpenConnect", 60*time.Second, func() (bool, error) {
		data, err := os.ReadFile(readyFile)
		if os.IsNotExist(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		if len(lines) < 2 {
			return false, nil
		}
		interfaceName, address = lines[0], lines[1]
		return interfaceName != "" && address != "", nil
	}); err != nil {
		return "", "", err
	}
	return interfaceName, address, nil
}

func (e *Engine) startOpenVPN(index int, profile Profile, ip string, portOverride int) (string, string, error) {
	interfaceName := fmt.Sprintf("cepo%d", index)
	config, err := pinOpenVPNRemoteWithPort(profile.Config, ip, portOverride, interfaceName)
	if err != nil {
		return "", "", err
	}
	path := e.privateFile(index, "openvpn.conf")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		return "", "", err
	}
	args := []string{
		"--config", path, "--route-noexec", "--pull-filter", "ignore", "redirect-gateway",
		"--pull-filter", "ignore", "dhcp-option", "--connect-retry-max", "3", "--verb", "3",
		"--script-security", "1",
	}
	if profile.Username != "" {
		auth := e.privateFile(index, "openvpn-auth")
		if err := os.WriteFile(auth, []byte(profile.Username+"\n"+profile.Password+"\n"), 0o600); err != nil {
			return "", "", err
		}
		args = append(args, "--auth-user-pass", auth, "--auth-nocache")
	}
	nestedOpenVPNMTU := 0
	if profile.ArgonPathMTU > 0 {
		nestedOpenVPNMTU = profile.ArgonPathMTU - 64
		if nestedOpenVPNMTU < argon4.MinPathMTU {
			nestedOpenVPNMTU = argon4.MinPathMTU
		}
		mssFix := nestedOpenVPNMTU - 60
		if mssFix < 480 {
			mssFix = 480
		}
		args = append(args, "--mssfix", strconv.Itoa(mssFix))
	}
	if err := e.spawn(index, "openvpn", args, "", nil); err != nil {
		return "", "", err
	}
	if err := e.waitInterface(index, interfaceName); err != nil {
		return "", "", err
	}
	if nestedOpenVPNMTU > 0 && nestedOpenVPNMTU < 1500 {
		_ = exec.Command("ip", "link", "set", "dev", interfaceName, "mtu", strconv.Itoa(nestedOpenVPNMTU)).Run()
	}
	address, _ := interfaceAddress(interfaceName)
	return interfaceName, address, nil
}

func (e *Engine) routeInner(index int, profile Profile, interfaceName string) {
	var inner innerNetwork
	switch profile.Proto {
	case "openconnect":
		data, _ := os.ReadFile(e.privateFile(index, "openconnect-inner"))
		inner = parseOpenConnectInner(string(data))
	case "openvpn":
		data, _ := os.ReadFile(filepath.Join(e.runDir, fmt.Sprintf("hop%d.log", index+1)))
		inner = parseOpenVPNInner(string(data), profile.Config)
	case "argon4", "argon6":
		for _, value := range e.argonRoutes[index] {
			route, err := normalizeRoute(value, true)
			if err == nil && route != "" {
				inner.Routes = append(inner.Routes, route)
			}
		}
	}
	profileRoutes, _ := parseProfileRoutes(profile.Routes)
	for _, route := range profileRoutes {
		if !contains(inner.Routes, route) {
			inner.Routes = append(inner.Routes, route)
		}
	}
	for _, route := range inner.Routes {
		if err := e.addNetRoute(route, interfaceName); err != nil {
			e.log("узел %d: маршрут %s не добавлен: %v", index+1, route, err)
		} else {
			e.log("узел %d: через %s — %s", index+1, interfaceName, route)
		}
	}
}

func (e *Engine) addHostRoutes(ips []string, previousInterface string, original defaultRoute) error {
	for _, ip := range ips {
		args := []string{"route", "add", ip + "/32"}
		if previousInterface != "" {
			args = append(args, "dev", previousInterface)
		} else if original.Gateway != "" {
			args = append(args, "via", original.Gateway, "dev", original.Interface)
		} else {
			args = append(args, "dev", original.Interface)
		}
		if err := runIP(args...); err != nil {
			return err
		}
		e.hostRoutes = append(e.hostRoutes, ip+"/32")
	}
	return nil
}

func (e *Engine) addNetRoute(network, interfaceName string) error {
	if err := runIP("route", "add", network, "dev", interfaceName); err != nil {
		return err
	}
	e.netRoutes = append(e.netRoutes, network)
	return nil
}

func runIP(args ...string) error {
	output, err := exec.Command("ip", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("ip %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return nil
}

func readDefaultRoute() (defaultRoute, error) {
	output, err := exec.Command("ip", "-j", "-4", "route", "show", "default").CombinedOutput()
	if err != nil {
		return defaultRoute{}, fmt.Errorf("чтение маршрута по умолчанию: %w: %s", err, output)
	}
	var routes []defaultRoute
	if err := json.Unmarshal(output, &routes); err != nil || len(routes) == 0 {
		return defaultRoute{}, fmt.Errorf("нет маршрута по умолчанию — нет сети?")
	}
	if routes[0].Interface == "" {
		return defaultRoute{}, fmt.Errorf("не удалось определить интерфейс маршрута по умолчанию")
	}
	return routes[0], nil
}

func resolveIPv4(host string) ([]string, error) {
	if isIPv4(host) {
		return []string{host}, nil
	}
	addresses, err := net.LookupIP(host)
	if err != nil {
		return nil, fmt.Errorf("DNS %s: %w", host, err)
	}
	var result []string
	for _, address := range addresses {
		if ip := address.To4(); ip != nil && !contains(result, ip.String()) {
			result = append(result, ip.String())
		}
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("DNS %s не вернул IPv4-адресов", host)
	}
	return result, nil
}

func interfaceAddress(interfaceName string) (string, bool) {
	output, err := exec.Command("ip", "-4", "-o", "addr", "show", "dev", interfaceName).CombinedOutput()
	if err != nil {
		return "", false
	}
	fields := strings.Fields(string(output))
	for i, field := range fields {
		if field == "inet" && i+1 < len(fields) {
			address, _, _ := strings.Cut(fields[i+1], "/")
			return address, true
		}
	}
	return "", false
}

func (e *Engine) waitInterface(index int, interfaceName string) error {
	return e.wait(index, "интерфейс "+interfaceName, 60*time.Second, func() (bool, error) {
		_, ok := interfaceAddress(interfaceName)
		return ok, nil
	})
}

func (e *Engine) waitForPort(index, port int) error {
	return e.wait(index, fmt.Sprintf("локальный порт %d", port), 10*time.Second, func() (bool, error) {
		connection, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond)
		if err != nil {
			return false, nil
		}
		_ = connection.Close()
		return true, nil
	})
}

func (e *Engine) wait(index int, what string, timeout time.Duration, probe func() (bool, error)) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := e.ctx.Err(); err != nil {
			return err
		}
		ready, err := probe()
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		if ready {
			return nil
		}
		if index < len(e.processes) {
			for hop := 0; hop <= index; hop++ {
				for _, process := range e.processes[hop] {
					if err, exited := process.exitError(); exited {
						e.currentHop = hop
						return fmt.Errorf("%s: %w; %s", what, err, e.logTail(hop))
					}
				}
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("не дождались: %s за %s; %s", what, timeout, e.logTail(index))
}

func (e *Engine) logTail(index int) string {
	data, err := os.ReadFile(filepath.Join(e.runDir, fmt.Sprintf("hop%d.log", index+1)))
	if err != nil || len(data) == 0 {
		return "журнал пуст"
	}
	if len(data) > 4000 {
		data = data[len(data)-4000:]
	}
	return "журнал: " + strings.TrimSpace(string(data))
}

func (e *Engine) supervise() error {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-e.ctx.Done():
			e.log("получена команда остановки")
			return nil
		case <-ticker.C:
			if e.guard != nil {
				current, err := readDefaultRoute()
				if err != nil || current != e.original {
					e.currentHop = 0
					return fmt.Errorf("изменился исходный маршрут сети")
				}
			}
			for i, processes := range e.processes {
				for _, process := range processes {
					if err, exited := process.exitError(); exited {
						e.currentHop = i
						return fmt.Errorf("узел %d «%s»: %w", i+1, e.plan.Hops[i].Name, err)
					}
				}
			}
		}
	}
}

func (e *Engine) teardown() {
	if e.dns != nil {
		e.dns.restore()
	}
	for i := len(e.netRoutes) - 1; i >= 0; i-- {
		_ = exec.Command("ip", "route", "del", e.netRoutes[i]).Run()
	}
	for i := len(e.processes) - 1; i >= 0; i-- {
		for j := len(e.processes[i]) - 1; j >= 0; j-- {
			e.processes[i][j].stop()
		}
	}
	for i := len(e.hostRoutes) - 1; i >= 0; i-- {
		_ = exec.Command("ip", "route", "del", e.hostRoutes[i]).Run()
	}
	if e.v6Added {
		_ = exec.Command("ip", "-6", "route", "del", "blackhole", "2000::/3").Run()
	}
	_ = os.RemoveAll(e.privateDir)
	e.processes = nil
	e.hostRoutes = nil
	e.netRoutes = nil
	e.v6Added = false
	e.dns = nil
	e.argonRoutes = make(map[int][]string)
	e.log("остановлено")
}

func (e *Engine) privateFile(index int, name string) string {
	return filepath.Join(e.privateDir, fmt.Sprintf("hop%d-%s", index+1, name))
}

func writeSecretJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func hasV6(plan *Plan) bool {
	for _, p := range plan.Hops {
		if p.Proto == "argon6" {
			return true
		}
	}
	return false
}
func classifyChildError(err error) error {
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 78 {
		return v6.PermanentError{Err: err}
	}
	return err
}
func (e *Engine) startArgon6(index int, p Profile, ip string, port int) (string, string, error) {
	if port == 0 {
		ep, err := endpointFor(p)
		if err != nil {
			return "", "", err
		}
		port = ep.Port
	}
	ready := e.privateFile(index, "argon6-ready.json")
	os.Remove(ready)
	identity := p.ArgonIdentity
	if identity == "" {
		identity = "device.json"
	}
	args := []string{"-server", net.JoinHostPort(ip, strconv.Itoa(port)), "-state", p.ArgonState, "-identity", identity, "-tun", fmt.Sprintf("cepa%d", index), "-ready-file", ready}
	if err := e.spawn(index, "argon6-client", args, "", []string{"ARGON_MASTER_PASSWORD=" + p.Password}); err != nil {
		return "", "", err
	}
	var result argonReady
	err := e.wait(index, "v6 handshake", 60*time.Second, func() (bool, error) {
		b, err := os.ReadFile(ready)
		if os.IsNotExist(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if err = json.Unmarshal(b, &result); err != nil {
			return false, nil
		}
		return result.Interface != "" && result.Address != "", nil
	})
	return result.Interface, result.Address, err
}

// cleanupSuffix сохраняет здоровые процессы и маршруты до места отказа.
func (e *Engine) cleanupSuffix(index int) {
	if index < 0 || index >= len(e.checkpoints) {
		index = 0
	}
	cp := e.checkpoints[index]
	if index == 0 {
		cp = hopCheckpoint{}
	}
	if e.dns != nil {
		e.dns.restore()
		e.dns = nil
	}
	for i := len(e.netRoutes) - 1; i >= cp.nets; i-- {
		exec.Command("ip", "route", "del", e.netRoutes[i]).Run()
	}
	e.netRoutes = e.netRoutes[:min(cp.nets, len(e.netRoutes))]
	for i := len(e.processes) - 1; i >= index; i-- {
		for j := len(e.processes[i]) - 1; j >= 0; j-- {
			e.processes[i][j].stop()
		}
	}
	e.processes = e.processes[:min(index, len(e.processes))]
	for i := len(e.hostRoutes) - 1; i >= cp.hosts; i-- {
		exec.Command("ip", "route", "del", e.hostRoutes[i]).Run()
	}
	e.hostRoutes = e.hostRoutes[:min(cp.hosts, len(e.hostRoutes))]
	if e.v6Added {
		exec.Command("ip", "-6", "route", "del", "blackhole", "2000::/3").Run()
		e.v6Added = false
	}
	for i := index; i < len(e.plan.Hops); i++ {
		delete(e.argonRoutes, i)
	}
	e.resume = index
}
