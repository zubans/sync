package v6

import (
	"context"
	"errors"
	"net"
	"time"
)

// RunStream сериализует записи TCP и обслуживает обновление эпох даже при простое.
// Очередь принадлежит вызывающему коду и должна иметь конечную ёмкость.
func RunStream(ctx context.Context, conn net.Conn, auth *Authenticated, out <-chan []byte, receive func([]byte) error, validate func() error, adaptive *AdaptiveSender, controls ...*Control) error {
	defer auth.Endpoint.Close()
	defer conn.Close()
	incoming := make(chan []byte, 8)
	readErr := make(chan error, 1)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			wire, e := ReadFrame(conn, 16384)
			if e != nil {
				readErr <- e
				return
			}
			select {
			case incoming <- wire:
			case <-stop:
				return
			}
		}
	}()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	last := time.Now()
	nextValidation := last
	write := func(wires [][]byte) error {
		if e := conn.SetWriteDeadline(time.Now().Add(10 * time.Second)); e != nil {
			return e
		}
		for _, w := range wires {
			if e := WriteFrame(conn, w); e != nil {
				return e
			}
		}
		return nil
	}
	var control *Control
	if len(controls) > 0 {
		control = controls[0]
	}
	nextHeartbeat := time.Now().Add(45 * time.Second)
	var assembly controlAssembly
	var controlQueue [][]byte
	enqueueControl := func(b []byte) error {
		if len(b) == 0 {
			return nil
		}
		if len(controlQueue) != 0 {
			return ErrRenewal
		}
		var e error
		controlQueue, e = controlFragments(b, auth.Endpoint.slot)
		return e
	}
	var pending []byte
	pendingControl := false
	for {
		now := time.Now()
		if assembly.data != nil && !now.Before(assembly.until) {
			return ErrRenewal
		}
		if control != nil && control.Tick != nil && len(controlQueue) == 0 {
			msg, e := control.Tick(now)
			if e != nil {
				return e
			}
			if e = enqueueControl(msg); e != nil {
				return e
			}
		}
		if control != nil && pending == nil && len(controlQueue) == 0 && !now.Before(nextHeartbeat) {
			pending = []byte{0, 7}
			pendingControl = true
			nextHeartbeat = now.Add(45 * time.Second)
		}
		if pending == nil && len(controlQueue) > 0 {
			pending = controlQueue[0]
			controlQueue = controlQueue[1:]
			pendingControl = true
		}
		if !now.Before(nextValidation) {
			if validate != nil {
				if e := validate(); e != nil {
					return e
				}
			}
			nextValidation = now.Add(10 * time.Second)
		}
		wires, e := auth.Endpoint.Poll(now)
		if e != nil {
			return e
		}
		if e = write(wires); e != nil {
			return e
		}
		if pending != nil {
			var wire []byte
			if adaptive != nil && !pendingControl {
				wire, _, e = adaptive.Send(ctx, pending)
			} else {
				wire, e = auth.Endpoint.Send(pending, 0, now)
			}
			if e == nil {
				if e = write([][]byte{wire}); e != nil {
					return e
				}
				pending = nil
				pendingControl = false
			} else if !errors.Is(e, ErrRefreshPending) && !errors.Is(e, ErrEpochExpired) {
				return e
			}
		}
		var send <-chan []byte
		if pending == nil && len(controlQueue) == 0 {
			send = out
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case e := <-readErr:
			return e
		case <-tick.C:
			if time.Since(last) > 2*time.Minute {
				return errors.New("таймаут неактивности Argon6")
			}
		case p, ok := <-send:
			if !ok {
				return nil
			}
			pending = p
		case wire := <-incoming:
			result, e := auth.Endpoint.Receive(wire, time.Now())
			if e != nil {
				return e
			}
			last = time.Now()
			if e = write(result.Outgoing); e != nil {
				return e
			}
			if len(result.Data) == 2 && result.Data[0] == 0 && result.Data[1] == 7 {
				continue
			}
			if len(result.Data) > 0 && result.Data[0] == 0 {
				if control == nil || control.Receive == nil {
					return ErrRenewal
				}
				msg, e := assembly.receive(result.Data, time.Now())
				if e != nil {
					return e
				}
				if msg != nil {
					reply, e := control.Receive(msg)
					if e != nil {
						return e
					}
					if e = enqueueControl(reply); e != nil {
						return e
					}
				}
				continue
			}
			if len(result.Data) > 0 {
				if e = receive(result.Data); e != nil {
					return e
				}
			}
		}
	}
}
