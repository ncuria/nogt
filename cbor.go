package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// cborDecode reads one CBOR item (RFC 8949) from the start of b, as passkeys need it: the
// attestation object and the public key a passkey registers. It returns the item and what's left
// of b. Maps become map[any]any (keys are int64 or string), arrays []any, byte strings []byte,
// text strings string, integers int64 (or uint64 above that), booleans bool, null nil.
// Indefinite lengths, tags beyond skipping them, and floats other than as values aren't needed
// and are refused, as is anything nested more than 16 deep or longer than the input.
func cborDecode(b []byte) (any, []byte, error) { return cborItem(b, 0) }

var errCBOR = errors.New("malformed CBOR")

func cborItem(b []byte, depth int) (any, []byte, error) {
	if depth > 16 {
		return nil, nil, fmt.Errorf("%w: nested too deep", errCBOR)
	}
	if len(b) == 0 {
		return nil, nil, fmt.Errorf("%w: ran out", errCBOR)
	}
	major, info := b[0]>>5, b[0]&0x1f
	b = b[1:]
	if major == 7 { // simple values and floats
		switch info {
		case 20:
			return false, b, nil
		case 21:
			return true, b, nil
		case 22, 23:
			return nil, b, nil
		case 25, 26, 27:
			n := map[byte]int{25: 2, 26: 4, 27: 8}[info]
			if len(b) < n {
				return nil, nil, fmt.Errorf("%w: ran out", errCBOR)
			}
			var f float64
			switch n {
			case 4:
				f = float64(math.Float32frombits(binary.BigEndian.Uint32(b)))
			case 8:
				f = math.Float64frombits(binary.BigEndian.Uint64(b))
			} // half floats: kept as 0; nothing nogt reads uses one
			return f, b[n:], nil
		}
		return nil, nil, fmt.Errorf("%w: simple value %d", errCBOR, info)
	}
	var arg uint64
	switch {
	case info < 24:
		arg = uint64(info)
	case info <= 27:
		n := 1 << (info - 24)
		if len(b) < n {
			return nil, nil, fmt.Errorf("%w: ran out", errCBOR)
		}
		for _, c := range b[:n] {
			arg = arg<<8 | uint64(c)
		}
		b = b[n:]
	default:
		return nil, nil, fmt.Errorf("%w: indefinite or reserved length", errCBOR)
	}
	switch major {
	case 0:
		if arg > math.MaxInt64 {
			return arg, b, nil
		}
		return int64(arg), b, nil
	case 1:
		if arg > math.MaxInt64 {
			return nil, nil, fmt.Errorf("%w: negative integer out of range", errCBOR)
		}
		return -1 - int64(arg), b, nil
	case 2, 3:
		if arg > uint64(len(b)) {
			return nil, nil, fmt.Errorf("%w: string longer than the input", errCBOR)
		}
		s := b[:arg]
		if major == 3 {
			return string(s), b[arg:], nil
		}
		return append([]byte(nil), s...), b[arg:], nil
	case 4:
		if arg > uint64(len(b)) { // each element takes at least a byte
			return nil, nil, fmt.Errorf("%w: array longer than the input", errCBOR)
		}
		out := make([]any, 0, arg)
		for range arg {
			v, rest, err := cborItem(b, depth+1)
			if err != nil {
				return nil, nil, err
			}
			out, b = append(out, v), rest
		}
		return out, b, nil
	case 5:
		if arg > uint64(len(b))/2 {
			return nil, nil, fmt.Errorf("%w: map longer than the input", errCBOR)
		}
		out := make(map[any]any, arg)
		for range arg {
			k, rest, err := cborItem(b, depth+1)
			if err != nil {
				return nil, nil, err
			}
			switch k.(type) {
			case int64, string:
			default:
				return nil, nil, fmt.Errorf("%w: map key of type %T", errCBOR, k)
			}
			v, rest, err := cborItem(rest, depth+1)
			if err != nil {
				return nil, nil, err
			}
			out[k], b = v, rest
		}
		return out, b, nil
	case 6: // a tag: skipped, its content kept
		return cborItem(b, depth+1)
	}
	return nil, nil, fmt.Errorf("%w: major type %d", errCBOR, major)
}
