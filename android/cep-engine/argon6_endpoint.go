package cepcore

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"cep/argon4/v6"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/endpoint"
	"github.com/sagernet/sing-box/common/dialer"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	packetdevice "github.com/sagernet/sing-box/transport/openconnect"
	"github.com/sagernet/sing/common/buf"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
)

type argon6Options struct {
	Server   string `json:"server"`
	Password string `json:"password"`
	KeyID    string `json:"key_id"`
	Detour   string `json:"detour"`
}

func withArgon6Endpoint(registry *endpoint.Registry) *endpoint.Registry {
	endpoint.Register[argon6Options](registry, "argon6", newArgon6Endpoint)
	return registry
}

type argon6Endpoint struct {
	endpoint.Adapter
	device  packetdevice.Device
	client  *v6.PlatformClient
	ctx     context.Context
	cancel  context.CancelFunc
	ready   atomic.Bool
	started bool
	group   sync.WaitGroup
	dns     adapter.DNSRouter
	logger  log.ContextLogger
}

func newArgon6Endpoint(ctx context.Context, _ adapter.Router, logger log.ContextLogger, tag string, o argon6Options) (adapter.Endpoint, error) {
	hardware, _ := ctx.Value(hardwareContextKey{}).(*hardwareContext)
	if hardware == nil || hardware.keys == nil {
		return nil, errors.New("Argon v6: аппаратное хранилище недоступно")
	}
	d, err := dialer.NewWithOptions(dialer.Options{Context: ctx, Options: option.DialerOptions{Detour: o.Detour}, NewDialer: true})
	if err != nil {
		return nil, err
	}
	loop, cancel := context.WithCancel(ctx)
	manager := service.FromContext[adapter.NetworkManager](ctx)
	device, err := packetdevice.NewDevice(packetdevice.DeviceOptions{Context: loop, Logger: logger, UDPTimeout: C.UDPTimeout, ICMPTimeout: C.ICMPTimeout, InterfaceFinder: manager.InterfaceFinder(), Name: tag, MTU: 1200, Configuration: packetdevice.Configuration{MTU: 1200}})
	if err != nil {
		cancel()
		return nil, err
	}
	var dependencies []string
	if o.Detour != "" {
		dependencies = append(dependencies, o.Detour)
	}
	e := &argon6Endpoint{Adapter: endpoint.NewAdapter("argon6", tag, []string{N.NetworkTCP, N.NetworkUDP}, dependencies), device: device, ctx: loop, cancel: cancel, dns: service.FromContext[adapter.DNSRouter](ctx), logger: logger}
	e.client = &v6.PlatformClient{Platform: hardware.keys, KeyID: o.KeyID, Server: o.Server, Password: o.Password, Out: make(chan []byte, 256), Dial: func(ctx context.Context, server string) (net.Conn, error) {
		conn, err := d.DialContext(ctx, N.NetworkTCP, M.ParseSocksaddr(server))
		if err != nil {
			return nil, err
		}
		return &deadlineConn{Conn: conn}, nil
	}, Ready: func(cfg v6.ClientConfiguration) error {
		ip, err := netip.ParseAddr(cfg.Address)
		if err != nil {
			return err
		}
		if err = e.device.UpdateConfiguration(packetdevice.Configuration{MTU: uint32(cfg.MTU), Addresses: []netip.Prefix{netip.PrefixFrom(ip, 24)}}); err != nil {
			return err
		}
		if !e.started {
			if err = e.device.Start(); err != nil {
				return err
			}
			e.started = true
		}
		e.ready.Store(true)
		logger.Info("Argon v6: соединение защищено сертификатом устройства")
		return nil
	}, Receive: func(packet []byte) error {
		b := buf.NewSize(len(packet))
		defer b.Release()
		b.Write(packet)
		return device.WriteInboundBuffers([]*buf.Buffer{b})
	}, Notify: func(err error, delay time.Duration) {
		e.ready.Store(false)
		logger.Warn("Argon v6: восстановление через ", delay, ": ", err)
	}}
	device.SetPacketWriter(func(packets []*buf.Buffer) error {
		defer buf.ReleaseMulti(packets)
		if !e.ready.Load() {
			return net.ErrClosed
		}
		for _, p := range packets {
			select {
			case e.client.Out <- append([]byte(nil), p.Bytes()...):
			default:
			}
		}
		return nil
	})
	hardware.add(e.client)
	return e, nil
}
func (e *argon6Endpoint) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if stage == adapter.StartStateInitialize {
		scope.Add(e.device.Close)
	}
	if stage == adapter.StartStatePostStart {
		// Туннель приложения остаётся поднят и блокирует выход при любых отказах v6.
		scope.Add(func() error { e.cancel(); e.client.NetworkChanged(); e.group.Wait(); return nil })
		e.group.Add(1)
		go func() {
			defer e.group.Done()
			err := e.client.Run(e.ctx)
			e.ready.Store(false)
			if err != nil && e.ctx.Err() == nil {
				e.logger.Error("Argon v6: доступ остановлен, требуется исправить удостоверение: ", err)
			}
		}()
	}
	return nil
}
func (e *argon6Endpoint) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	if !e.ready.Load() {
		return nil, net.ErrClosed
	}
	if destination.IsDomain() {
		ips, err := e.dns.Lookup(ctx, destination.Fqdn, adapter.DNSQueryOptions{})
		if err != nil {
			return nil, err
		}
		return N.DialSerial(ctx, e.device, network, destination, ips)
	}
	if !destination.IsIPv4() {
		return nil, errors.New("Argon v6: только IPv4")
	}
	return e.device.DialContext(ctx, network, destination)
}
func (e *argon6Endpoint) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	if !e.ready.Load() {
		return nil, net.ErrClosed
	}
	if destination.IsIPv6() {
		return nil, errors.New("Argon v6: только IPv4")
	}
	return e.device.ListenPacket(ctx, destination)
}

var _ adapter.Endpoint = (*argon6Endpoint)(nil)
