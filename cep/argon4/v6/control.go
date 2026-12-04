package v6

import (
	"encoding/binary"
	"errors"
	"time"
)

// Control обслуживается единственным циклом RunStream. Служебные сообщения
// передаются внутри AEAD records, отдельно от IPv4, с ограниченной сборкой.
type Control struct {
	Tick    func(time.Time) ([]byte, error)
	Receive func([]byte) ([]byte, error)
}
type controlAssembly struct {
	data        []byte
	total, next int
	until       time.Time
}

func controlFragments(b []byte, capacities ...int) ([][]byte, error) {
	if len(b) == 0 {
		return nil, nil
	}
	if len(b) > 65535 {
		return nil, ErrRenewal
	}
	var out [][]byte
	chunk := 900
	if len(capacities) > 0 {
		chunk = min(chunk, capacities[0]-6)
	}
	if chunk < 1 {
		return nil, ErrRenewal
	}
	for pos := 0; pos < len(b); pos += chunk {
		end := pos + chunk
		if end > len(b) {
			end = len(b)
		}
		p := []byte{0, 6}
		p = binary.BigEndian.AppendUint16(p, uint16(len(b)))
		p = binary.BigEndian.AppendUint16(p, uint16(pos))
		p = append(p, b[pos:end]...)
		out = append(out, p)
	}
	return out, nil
}
func (a *controlAssembly) receive(p []byte, now time.Time) ([]byte, error) {
	if len(p) < 7 || len(p) > 906 || p[0] != 0 || p[1] != 6 {
		return nil, ErrRenewal
	}
	total, pos := int(binary.BigEndian.Uint16(p[2:4])), int(binary.BigEndian.Uint16(p[4:6]))
	if total <= 0 || total > 65535 || pos+len(p)-6 > total {
		return nil, ErrRenewal
	}
	if a.data == nil {
		if pos != 0 {
			return nil, ErrRenewal
		}
		a.total = total
		a.next = 0
		a.until = now.Add(90 * time.Second)
		a.data = make([]byte, 0, total)
	}
	if !now.Before(a.until) || total != a.total || pos != a.next {
		return nil, errors.New("неверная сборка служебного сообщения")
	}
	a.data = append(a.data, p[6:]...)
	a.next += len(p) - 6
	if a.next != a.total {
		return nil, nil
	}
	b := a.data
	*a = controlAssembly{}
	return b, nil
}
