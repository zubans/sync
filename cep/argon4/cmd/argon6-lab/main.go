// argon6-lab проверяет экспериментальный слой после handshake; не запускает VPN
// и не подменяет сертификатную аутентификацию случайным ключом в рабочем клиенте.
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"cep/argon4/v6"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("использование: argon6-lab selftest | evaluate -input corpus.json")
	}
	switch args[0] {
	case "selftest":
		if len(args) != 1 {
			return errors.New("selftest не принимает адресов: разрешён только loopback")
		}
		var results []labResult
		for _, cover := range []v6.CoverKind{v6.CoverTorrent, v6.CoverMinecraft, v6.CoverVideo} {
			r, err := selftest(cover)
			if err != nil {
				return err
			}
			results = append(results, r)
		}
		return json.NewEncoder(out).Encode(results)
	case "evaluate":
		flags := flag.NewFlagSet("evaluate", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		path := flags.String("input", "", "корпус train/test JSON")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if *path == "" || flags.NArg() != 0 {
			return errors.New("нужен -input corpus.json")
		}
		file, err := os.Open(*path)
		if err != nil {
			return err
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, 16*1024*1024+1))
		if err != nil {
			return err
		}
		if len(data) > 16*1024*1024 {
			return errors.New("корпус больше 16 МиБ")
		}
		var corpus struct {
			Train []v6.Trace `json:"train"`
			Test  []v6.Trace `json:"test"`
		}
		d := json.NewDecoder(bytes.NewReader(data))
		d.DisallowUnknownFields()
		if err := d.Decode(&corpus); err != nil {
			return err
		}
		var extra any
		if err := d.Decode(&extra); err != io.EOF {
			return errors.New("лишние данные после корпуса")
		}
		r, err := v6.EvaluateTraces(corpus.Train, corpus.Test)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(r)
	default:
		return errors.New("неизвестная команда")
	}
}

type labResult struct {
	Cover          string `json:"cover"`
	Transport      string `json:"transport"`
	Authentication string `json:"authentication"`
	Epoch          uint64 `json:"epoch"`
	Datagrams      int    `json:"datagrams"`
	MaxWire        int    `json:"maxWire"`
	RoundTrip      bool   `json:"roundTrip"`
}

func selftest(cover v6.CoverKind) (labResult, error) {
	var keys v6.EpochKeys
	var binding [32]byte
	for _, k := range []*[32]byte{&keys.Root, &keys.ClientToServer, &keys.ServerToClient, &keys.Cover, &binding} {
		if _, err := rand.Read(k[:]); err != nil {
			return labResult{}, err
		}
	}
	defer keys.Clear()
	o := v6.EndpointOptions{Client: true, Keys: keys, Binding: binding, Cover: cover, MaxWire: 576, RefreshTimeout: 10 * time.Second, Limits: v6.EpochLimits{MaxBytes: 1 << 20, RefreshBytes: 1 << 19, MaxAge: time.Minute, RefreshAge: 30 * time.Second}}
	a, err := v6.NewEndpoint(o, time.Now())
	if err != nil {
		return labResult{}, err
	}
	defer a.Close()
	o.Client = false
	b, err := v6.NewEndpoint(o, time.Now())
	if err != nil {
		return labResult{}, err
	}
	defer b.Close()
	left, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		return labResult{}, err
	}
	defer left.Close()
	right, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		return labResult{}, err
	}
	defer right.Close()
	result := labResult{Cover: cover.String(), Transport: "udp4-loopback", Authentication: "test-fixture-only; certificate handshake not exercised"}
	transmit := func(sender, receiver net.PacketConn, target *v6.Endpoint, wires [][]byte) ([][]byte, []byte, error) {
		var outgoing [][]byte
		var payload []byte
		for _, w := range wires {
			if err := sender.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
				return nil, nil, err
			}
			if _, err := sender.WriteTo(w, receiver.LocalAddr()); err != nil {
				return nil, nil, err
			}
			if err := receiver.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				return nil, nil, err
			}
			buffer := make([]byte, 2048)
			n, _, err := receiver.ReadFrom(buffer)
			if err != nil {
				return nil, nil, err
			}
			result.Datagrams++
			result.MaxWire = max(result.MaxWire, n)
			r, err := target.Receive(buffer[:n], time.Now())
			if err != nil {
				return nil, nil, err
			}
			outgoing = append(outgoing, r.Outgoing...)
			if r.Data != nil {
				payload = r.Data
			}
		}
		return outgoing, payload, nil
	}
	wires, err := a.StartRefresh(time.Now())
	if err != nil {
		return result, err
	}
	for step := 0; step < 5; step++ {
		if step%2 == 0 {
			wires, _, err = transmit(left, right, b, wires)
		} else {
			wires, _, err = transmit(right, left, a, wires)
		}
		if err != nil {
			return result, err
		}
	}
	message := []byte("argon6 loopback confidential payload")
	w, err := a.Send(message, 8, time.Now())
	if err != nil {
		return result, err
	}
	_, got, err := transmit(left, right, b, [][]byte{w})
	if err != nil {
		return result, err
	}
	w, err = b.Send(got, 8, time.Now())
	if err != nil {
		return result, err
	}
	_, got, err = transmit(right, left, a, [][]byte{w})
	if err != nil {
		return result, err
	}
	result.Epoch = a.Epoch()
	result.RoundTrip = bytes.Equal(got, message) && a.Epoch() == b.Epoch()
	if !result.RoundTrip || result.Epoch != 2 || result.MaxWire > 576 {
		return result, errors.New("не пройдена проверка UDP-канала")
	}
	return result, nil
}
