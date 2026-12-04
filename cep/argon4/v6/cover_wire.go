package v6

import (
	"encoding/binary"
	"errors"
)

// CoverKind обозначает синтаксическую оболочку, не полноценную реализацию чужого протокола.
// Ни одна оболочка не аутентифицирует данные: после снятия обязателен внутренний AEAD.
type CoverKind byte

const (
	CoverTorrent    CoverKind = 1
	CoverMinecraft  CoverKind = 2
	CoverVideo      CoverKind = 3
	MaxCoverPayload           = 16 * 1024
)

var ErrCoverFrame = errors.New("некорректная экспериментальная оболочка")

func (k CoverKind) String() string {
	switch k {
	case CoverTorrent:
		return "torrent-piece"
	case CoverMinecraft:
		return "minecraft-1.12.2-plugin"
	case CoverVideo:
		return "video-ts-null"
	default:
		return "unknown"
	}
}

// HybridCoverForFlow сохраняет семейство оболочки на весь логический поток.
// stableKey — отдельный секрет соединения, а не изменяемый ключ текущей эпохи.
func HybridCoverForFlow(stableKey [32]byte, flow uint64) CoverKind {
	var id [8]byte
	binary.BigEndian.PutUint64(id[:], flow)
	h := refreshMAC(stableKey[:], "argon4-v6-cover-flow", id[:])
	return CoverKind(1 + binary.BigEndian.Uint64(h[:8])%3)
}

func appendVarint(dst []byte, n uint32) []byte {
	for n >= 128 {
		dst = append(dst, byte(n)|128)
		n >>= 7
	}
	return append(dst, byte(n))
}

func readVarint(src []byte) (int, int, bool) {
	var n uint32
	for i := 0; i < len(src) && i < 3; i++ {
		b := src[i]
		n |= uint32(b&127) << uint(7*i)
		if b&128 == 0 {
			if i > 0 && b == 0 {
				return 0, 0, false
			}
			return int(n), i + 1, true
		}
	}
	return 0, 0, false
}

// WrapCover только оформляет уже зашифрованный кадр. maxWire включает оболочку.
// Torrent: piece message BEP-3. Minecraft: CustomPayload 1.12.2, канал "data".
// Video: MPEG-TS null packets (188 Б). Воспроизводимого видео и категории контента нет.
func WrapCover(kind CoverKind, serverToClient bool, counter uint64, ciphertext []byte, maxWire int) ([]byte, error) {
	if len(ciphertext) == 0 || len(ciphertext) > MaxCoverPayload || maxWire <= 0 || maxWire > 65535 {
		return nil, ErrCoverFrame
	}
	var out []byte
	switch kind {
	case CoverTorrent:
		out = binary.BigEndian.AppendUint32(out, uint32(len(ciphertext)+9))
		out = append(out, 7)
		out = binary.BigEndian.AppendUint32(out, uint32(counter>>32))
		out = binary.BigEndian.AppendUint32(out, uint32(counter))
		out = append(out, ciphertext...)
	case CoverMinecraft:
		id := byte(0x09)
		if serverToClient {
			id = 0x18
		}
		out = appendVarint(out, uint32(6+len(ciphertext)))
		out = append(out, id, 4, 'd', 'a', 't', 'a')
		out = append(out, ciphertext...)
	case CoverVideo:
		body := binary.BigEndian.AppendUint16(nil, uint16(len(ciphertext)))
		body = append(body, ciphertext...)
		packets := (len(body) + 183) / 184
		out = make([]byte, packets*188)
		for i := 0; i < packets; i++ {
			o := i * 188
			out[o] = 0x47
			out[o+1] = 0x1f
			out[o+2] = 0xff
			out[o+3] = 0x10 | byte((counter+uint64(i))&15)
			for j := o + 4; j < o+188; j++ {
				out[j] = 0xff
			}
			start := i * 184
			end := min(start+184, len(body))
			copy(out[o+4:o+188], body[start:end])
		}
	default:
		return nil, ErrCoverFrame
	}
	if len(out) > maxWire {
		return nil, ErrCoverFrame
	}
	return out, nil
}

func UnwrapCover(kind CoverKind, serverToClient bool, wire []byte, maxWire int) ([]byte, error) {
	if len(wire) == 0 || len(wire) > maxWire || maxWire <= 0 || maxWire > 65535 {
		return nil, ErrCoverFrame
	}
	var payload []byte
	switch kind {
	case CoverTorrent:
		if len(wire) < 14 || binary.BigEndian.Uint32(wire) != uint32(len(wire)-4) || wire[4] != 7 {
			return nil, ErrCoverFrame
		}
		payload = wire[13:]
	case CoverMinecraft:
		n, off, ok := readVarint(wire)
		if !ok || n != len(wire)-off || n < 7 {
			return nil, ErrCoverFrame
		}
		id := byte(0x09)
		if serverToClient {
			id = 0x18
		}
		if wire[off] != id || wire[off+1] != 4 || string(wire[off+2:off+6]) != "data" {
			return nil, ErrCoverFrame
		}
		payload = wire[off+6:]
	case CoverVideo:
		if len(wire)%188 != 0 {
			return nil, ErrCoverFrame
		}
		body := make([]byte, 0, len(wire)/188*184)
		for o := 0; o < len(wire); o += 188 {
			if wire[o] != 0x47 || wire[o+1] != 0x1f || wire[o+2] != 0xff || wire[o+3]&0xf0 != 0x10 {
				return nil, ErrCoverFrame
			}
			if o > 0 && wire[o+3]&15 != (wire[o-188+3]+1)&15 {
				return nil, ErrCoverFrame
			}
			body = append(body, wire[o+4:o+188]...)
		}
		n := int(binary.BigEndian.Uint16(body))
		if n == 0 || n > len(body)-2 || (n+2+183)/184 != len(wire)/188 {
			return nil, ErrCoverFrame
		}
		for _, v := range body[n+2:] {
			if v != 0xff {
				return nil, ErrCoverFrame
			}
		}
		payload = body[2 : n+2]
	default:
		return nil, ErrCoverFrame
	}
	if len(payload) == 0 || len(payload) > MaxCoverPayload {
		return nil, ErrCoverFrame
	}
	return append([]byte(nil), payload...), nil
}

// CoverCapacity нужен до шифрования и выбора padding, чтобы не превысить path MTU.
func CoverCapacity(kind CoverKind, maxWire int) int {
	if maxWire <= 0 || maxWire > 65535 {
		return 0
	}
	for n := min(maxWire, MaxCoverPayload); n > 0; n-- {
		var size int
		switch kind {
		case CoverTorrent:
			size = n + 13
		case CoverMinecraft:
			size = n + 6 + len(appendVarint(nil, uint32(n+6)))
		case CoverVideo:
			size = (n + 2 + 183) / 184 * 188
		default:
			return 0
		}
		if size <= maxWire {
			return n
		}
	}
	return 0
}
