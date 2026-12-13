// Package passkey implements the server half of WebAuthn Level 2 passkeys with
// nothing but the Go standard library: a bomb-safe CBOR decoder, COSE public key
// parsing, registration and assertion verification, and a bounded single-use
// challenge store.
//
// Every byte the browser sends is untrusted. The decoder therefore refuses
// indefinite lengths, trailing garbage, absurd lengths, deep nesting and
// excessive item counts before any of it reaches the verifier, so a hostile
// registration body can fail but cannot allocate or recurse its way through the
// process.
package passkey

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

const (
	// maxCBORInput caps one decoded buffer. An authenticator payload is a few
	// hundred bytes, so 64 KiB is two orders of magnitude of headroom.
	maxCBORInput = 64 << 10
	// maxCBORDepth caps nesting so a crafted document cannot walk the stack.
	maxCBORDepth = 16
	// maxCBORItems caps the total number of values decoded from one buffer, and
	// with it the number of map entries or array slots any header can claim.
	maxCBORItems = 1024
)

// Sentinel errors returned by the CBOR decoder.
var (
	ErrCBORTooLarge     = errors.New("passkey: CBOR input is too large")
	ErrCBORTruncated    = errors.New("passkey: CBOR item is truncated")
	ErrCBORIndefinite   = errors.New("passkey: CBOR indefinite length is unsupported")
	ErrCBORDepth        = errors.New("passkey: CBOR nesting is too deep")
	ErrCBORItems        = errors.New("passkey: CBOR item count exceeds the limit")
	ErrCBORType         = errors.New("passkey: CBOR type is unsupported")
	ErrCBORKey          = errors.New("passkey: CBOR map key is not a scalar")
	ErrCBORDuplicateKey = errors.New("passkey: CBOR map repeats a key")
	ErrCBORTrailing     = errors.New("passkey: CBOR input has trailing bytes")
)

// SimpleValue is a CBOR simple value other than true, false or null.
type SimpleValue uint8

// Decode decodes exactly one CBOR item and rejects anything that follows it.
func Decode(data []byte) (any, error) {
	val, rest, err := DecodeOne(data)
	if err != nil {
		return nil, err
	}
	if len(rest) != 0 {
		return nil, fmt.Errorf("%w: %d byte(s) after the item", ErrCBORTrailing, len(rest))
	}
	return val, nil
}

// DecodeOne decodes one CBOR item and returns the bytes that follow it.
//
// WebAuthn needs this: authenticator data is a fixed header followed by a COSE
// key of unspecified encoding length, optionally followed by extensions, so the
// only way to find the boundary is to decode the key and see where it ended.
func DecodeOne(data []byte) (val any, rest []byte, err error) {
	if len(data) > maxCBORInput {
		return nil, nil, fmt.Errorf("%w: %d bytes", ErrCBORTooLarge, len(data))
	}
	d := decoder{}
	return d.item(data, 0)
}

// decoder tracks the total number of decoded values so a header cannot ask for
// more work than the input could ever justify.
type decoder struct {
	items int
}

func (d *decoder) item(data []byte, depth int) (any, []byte, error) {
	if depth > maxCBORDepth {
		return nil, nil, fmt.Errorf("%w: depth %d", ErrCBORDepth, depth)
	}
	if len(data) == 0 {
		return nil, nil, ErrCBORTruncated
	}
	d.items++
	if d.items > maxCBORItems {
		return nil, nil, fmt.Errorf("%w: more than %d values", ErrCBORItems, maxCBORItems)
	}

	major := data[0] >> 5
	info := data[0] & 0x1f
	body := data[1:]

	// Major type 7 carries its own meaning in the additional information byte,
	// including the floats this decoder deliberately does not accept.
	if major == 7 {
		return simpleValue(info, body)
	}

	arg, rest, err := headArgument(body, info)
	if err != nil {
		return nil, nil, err
	}

	switch major {
	case 0: // unsigned integer
		return arg, rest, nil
	case 1: // negative integer
		if arg > math.MaxInt64 {
			return nil, nil, fmt.Errorf("%w: negative integer out of range", ErrCBORType)
		}
		return -1 - int64(arg), rest, nil
	case 2, 3: // byte string, text string
		if arg > uint64(len(rest)) {
			return nil, nil, fmt.Errorf("%w: %d byte strings wanted, %d left", ErrCBORTruncated, arg, len(rest))
		}
		n := int(arg)
		if major == 2 {
			out := make([]byte, n)
			copy(out, rest[:n])
			return out, rest[n:], nil
		}
		return string(rest[:n]), rest[n:], nil
	case 4: // array
		return d.array(rest, arg, depth)
	case 5: // map
		return d.hashMap(rest, arg, depth)
	case 6: // tag: the tagged value is all that matters here
		return d.item(rest, depth+1)
	}
	return nil, nil, fmt.Errorf("%w: major type %d", ErrCBORType, major)
}

func (d *decoder) array(rest []byte, arg uint64, depth int) (any, []byte, error) {
	if arg > maxCBORItems {
		return nil, nil, fmt.Errorf("%w: array of %d", ErrCBORItems, arg)
	}
	out := make([]any, 0, int(arg))
	cur := rest
	for i := uint64(0); i < arg; i++ {
		var (
			val any
			err error
		)
		val, cur, err = d.item(cur, depth+1)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, val)
	}
	return out, cur, nil
}

func (d *decoder) hashMap(rest []byte, arg uint64, depth int) (any, []byte, error) {
	if arg > maxCBORItems {
		return nil, nil, fmt.Errorf("%w: map of %d", ErrCBORItems, arg)
	}
	out := make(map[any]any, int(arg))
	cur := rest
	for i := uint64(0); i < arg; i++ {
		var (
			key, val any
			err      error
		)
		key, cur, err = d.item(cur, depth+1)
		if err != nil {
			return nil, nil, err
		}
		if !scalarKey(key) {
			return nil, nil, fmt.Errorf("%w: %T", ErrCBORKey, key)
		}
		if _, dup := out[key]; dup {
			return nil, nil, fmt.Errorf("%w: %v", ErrCBORDuplicateKey, key)
		}
		val, cur, err = d.item(cur, depth+1)
		if err != nil {
			return nil, nil, err
		}
		out[key] = val
	}
	return out, cur, nil
}

// headArgument reads the argument encoded in the additional information byte.
func headArgument(body []byte, info byte) (uint64, []byte, error) {
	switch {
	case info < 24:
		return uint64(info), body, nil
	case info == 24:
		if len(body) < 1 {
			return 0, nil, ErrCBORTruncated
		}
		return uint64(body[0]), body[1:], nil
	case info == 25:
		if len(body) < 2 {
			return 0, nil, ErrCBORTruncated
		}
		return uint64(binary.BigEndian.Uint16(body)), body[2:], nil
	case info == 26:
		if len(body) < 4 {
			return 0, nil, ErrCBORTruncated
		}
		return uint64(binary.BigEndian.Uint32(body)), body[4:], nil
	case info == 27:
		if len(body) < 8 {
			return 0, nil, ErrCBORTruncated
		}
		return binary.BigEndian.Uint64(body), body[8:], nil
	case info == 31:
		return 0, nil, ErrCBORIndefinite
	}
	return 0, nil, fmt.Errorf("%w: reserved additional information %d", ErrCBORType, info)
}

func simpleValue(info byte, body []byte) (any, []byte, error) {
	switch info {
	case 20:
		return false, body, nil
	case 21:
		return true, body, nil
	case 22:
		return nil, body, nil
	case 23:
		return SimpleValue(23), body, nil
	case 24:
		if len(body) < 1 {
			return nil, nil, ErrCBORTruncated
		}
		return SimpleValue(body[0]), body[1:], nil
	case 25, 26, 27:
		return nil, nil, fmt.Errorf("%w: floating point is not used by WebAuthn", ErrCBORType)
	}
	if info < 20 {
		return SimpleValue(info), body, nil
	}
	return nil, nil, fmt.Errorf("%w: reserved simple value %d", ErrCBORType, info)
}

// scalarKey reports whether a decoded value may be used as a Go map key. Byte
// strings, arrays and maps are valid CBOR keys but not comparable in Go, and an
// unchecked insert would panic, so they are rejected.
func scalarKey(v any) bool {
	switch v.(type) {
	case nil, bool, uint64, int64, string, SimpleValue:
		return true
	}
	return false
}
