//go:build darwin

// argon6-platform обслуживает utun; ключ и публичное состояние остаются у пользовательского брокера.
package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"cep/argon4/v6"
	"github.com/sagernet/wireguard-go/tun"
)

type broker struct{ path string }

func (b broker) call(op, keyID string, data []byte) ([]byte, error) {
	conn, err := net.DialTimeout("unix", b.path, 5*time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	raw, err := json.Marshal(struct {
		Op    string `json:"op"`
		KeyID string `json:"keyID"`
		Data  []byte `json:"data"`
	}{op, keyID, data})
	if err != nil {
		return nil, err
	}
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(raw)))
	frame = append(frame, raw...)
	if _, err = io.Copy(conn, bytes.NewReader(frame)); err != nil {
		return nil, err
	}
	var size [4]byte
	if _, err = io.ReadFull(conn, size[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(size[:])
	if n > 400000 {
		return nil, errors.New("слишком большой ответ IPC")
	}
	reply := make([]byte, n)
	if _, err = io.ReadFull(conn, reply); err != nil {
		return nil, err
	}
	var result struct {
		Data  []byte
		Error string
	}
	if err = json.Unmarshal(reply, &result); err != nil {
		return nil, err
	}
	if result.Error != "" {
		return nil, errors.New(result.Error)
	}
	return result.Data, nil
}
func (b broker) PublicKey(id string) ([]byte, error) { return b.call("public", id, nil) }
func (b broker) SignDigest(id string, digest []byte) ([]byte, error) {
	return b.call("sign", id, digest)
}
func (b broker) LoadState(id string) ([]byte, error) { return b.call("load", id, nil) }
func (b broker) SaveState(id string, data []byte) error {
	_, err := b.call("save", id, data)
	return err
}

type config struct{ Socket, KeyID, Server, Password, ReadyFile string }

func main() {
	if err := run(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
func run() error {
	file := flag.String("config", "", "Приватный конфиг helper")
	socket := flag.String("socket", "", "Unix socket пользовательского приложения")
	key := flag.String("key", "", "ID профиля")
	action := flag.String("action", "run", "run, request, import")
	input := flag.String("input", "", "Публичный bundle или ответ CA")
	flag.Parse()
	if *action != "run" {
		data, err := os.ReadFile(*input)
		if err != nil {
			return err
		}
		if len(data) > 262144 {
			return v6.ErrHandshake
		}
		b := broker{*socket}
		switch *action {
		case "request":
			var bundle v6.Bundle
			if err = json.Unmarshal(data, &bundle); err != nil {
				return err
			}
			r, err := v6.NewEnrollment(b, *key, bundle, time.Now())
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(r)
		case "import":
			return v6.ImportPlatformState(b, *key, data)
		default:
			return errors.New("неизвестное действие")
		}
	}
	var cfg config
	if err := v6.ReadPrivateJSON(*file, &cfg); err != nil {
		return err
	}
	if cfg.Socket == "" || cfg.KeyID == "" || cfg.Server == "" || cfg.ReadyFile == "" {
		return errors.New("неполный конфиг v6")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	// Интерфейс существует и при reconnect; маршруты CEP продолжают указывать в него.
	dev, err := tun.CreateTUN("utun", 1200)
	if err != nil {
		return err
	}
	defer dev.Close()
	name, err := dev.Name()
	if err != nil {
		return err
	}
	out := make(chan []byte, 256)
	var readers sync.WaitGroup
	readers.Add(1)
	go func() {
		defer readers.Done()
		packet := make([]byte, 65539)
		for {
			sizes := []int{0}
			n, err := dev.Read([][]byte{packet}, sizes, 4)
			if err != nil {
				return
			}
			if n > 0 {
				select {
				case out <- append([]byte(nil), packet[4:4+sizes[0]]...):
				default:
				}
			}
		}
	}()
	defer func() { dev.Close(); readers.Wait() }()
	defer os.Remove(cfg.ReadyFile)
	client := &v6.PlatformClient{Platform: broker{cfg.Socket}, KeyID: cfg.KeyID, Server: cfg.Server, Password: cfg.Password, Out: out,
		Dial: func(ctx context.Context, address string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp4", address)
		},
		Ready: func(c v6.ClientConfiguration) error {
			command := exec.Command("/sbin/ifconfig", name, "inet", c.Address, c.Gateway, "netmask", "255.255.255.0", "mtu", "1200", "up")
			if data, err := command.CombinedOutput(); err != nil {
				return fmt.Errorf("utun: %w: %s", err, data)
			}
			return v6.ReplacePrivateJSON(cfg.ReadyFile, map[string]any{"interface": name, "address": c.Address, "serverIP": c.Gateway, "mtu": 1200, "routes": []string{"0.0.0.0/0"}})
		}, Receive: func(packet []byte) error {
			raw := make([]byte, 4+len(packet))
			copy(raw[4:], packet)
			_, err := dev.Write([][]byte{raw}, 4)
			return err
		},
		Notify: func(err error, delay time.Duration) {
			log.Printf("Argon v6: восстановление через %s: %v", delay, err)
		}}
	// Смена физического default route и sleep/wake вызывают новый транспортный handshake.
	go func() {
		last := ""
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				raw, err := exec.CommandContext(ctx, "/sbin/route", "-n", "get", "default").Output()
				if err == nil {
					value := ""
					for _, line := range strings.Split(string(raw), "\n") {
						line = strings.TrimSpace(line)
						if strings.HasPrefix(line, "gateway:") || strings.HasPrefix(line, "interface:") {
							value += line + "\n"
						}
					}
					if last != "" && last != value {
						client.NetworkChanged()
					}
					last = value
				}
			}
		}
	}()
	err = client.Run(ctx)
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("Argon v6: доступ остановлен: %v; интерфейс сохранён до отключения", err)
		<-ctx.Done()
	}
	return nil
}
