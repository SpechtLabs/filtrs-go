package filtrs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"reflect"
	"time"
	"unicode/utf8"
)

// ErrUnsupportedValue is returned (wrapped) by Filter.Matches when a
// Filterable or a Function produces a Go value the filter language has no
// type for, such as a map or a struct.
var ErrUnsupportedValue = errors.New("unsupported value type")

// Secret is a string that filters compare like any other string, but that
// never prints: formatting it with any verb gives "[REDACTED]". It maps to
// filt-rs's secret values (the secrecy feature), and functions receive secret
// arguments as Secret.
//
// As in filt-rs, comparisons of secrets are not constant-time.
type Secret string

const redacted = "[REDACTED]"

// String returns "[REDACTED]".
func (Secret) String() string { return redacted }

// GoString returns "[REDACTED]".
func (Secret) GoString() string { return redacted }

// Format writes "[REDACTED]" for every verb.
func (Secret) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(redacted)) }

// MarshalText returns "[REDACTED]", so encoders don't leak it either.
func (Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// Valuer is implemented by types that convert themselves to a filter value.
// FilterValue must return one of the types Filterable documents.
type Valuer interface {
	FilterValue() any
}

// The tags of the value encoding shared with the shim (shim/src/lib.rs).
const (
	tagNull     byte = 0
	tagBool     byte = 1
	tagNumber   byte = 2
	tagString   byte = 3
	tagTuple    byte = 4
	tagSecret   byte = 5
	tagDateTime byte = 6
	tagDuration byte = 7
)

// maxDepth bounds how deeply nested slices (or self-referential Valuers) may
// be, so a cycle fails rather than recursing forever.
const maxDepth = 64

func appendString(buf []byte, s string) []byte {
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(s))) //nolint:gosec // bounded by wasm memory.
	return append(buf, s...)
}

func appendTagged(buf []byte, tag byte, s string) []byte {
	if !utf8.ValidString(s) {
		s = string([]rune(s)) // replaces invalid bytes with U+FFFD
	}
	return appendString(append(buf, tag), s)
}

func appendValue(buf []byte, v any) ([]byte, error) {
	return appendValueDepth(buf, v, 0)
}

func appendValueDepth(buf []byte, v any, depth int) ([]byte, error) {
	if depth > maxDepth {
		return nil, fmt.Errorf("%w: nested more than %d levels deep", ErrUnsupportedValue, maxDepth)
	}

	switch x := v.(type) {
	case nil:
		return append(buf, tagNull), nil
	case Valuer:
		return appendValueDepth(buf, x.FilterValue(), depth+1)
	case bool:
		b := byte(0)
		if x {
			b = 1
		}
		return append(buf, tagBool, b), nil
	case float64:
		return appendNumber(buf, x), nil
	case int:
		return appendNumber(buf, float64(x)), nil
	case int64:
		return appendNumber(buf, float64(x)), nil
	case string:
		return appendTagged(buf, tagString, x), nil
	case Secret:
		return appendTagged(buf, tagSecret, string(x)), nil
	case time.Time:
		buf = append(buf, tagDateTime)
		buf = binary.LittleEndian.AppendUint64(buf, uint64(x.Unix()))             //nolint:gosec // two's complement round-trips.
		return binary.LittleEndian.AppendUint32(buf, uint32(x.Nanosecond())), nil //nolint:gosec // 0..999999999.
	case *time.Time:
		if x == nil {
			return append(buf, tagNull), nil
		}
		return appendValueDepth(buf, *x, depth+1)
	case time.Duration:
		buf = append(buf, tagDuration)
		return binary.LittleEndian.AppendUint64(buf, uint64(x)), nil //nolint:gosec // two's complement round-trips.
	case []string:
		buf = appendCount(buf, len(x))
		for _, s := range x {
			buf = appendTagged(buf, tagString, s)
		}
		return buf, nil
	case []any:
		buf = appendCount(buf, len(x))
		for _, item := range x {
			var err error
			if buf, err = appendValueDepth(buf, item, depth+1); err != nil {
				return nil, err
			}
		}
		return buf, nil
	}

	return appendReflect(buf, reflect.ValueOf(v), depth)
}

// appendReflect covers the remaining numeric types, named types (type Status
// string), pointers, and slices and arrays of anything supported.
func appendReflect(buf []byte, rv reflect.Value, depth int) ([]byte, error) {
	switch rv.Kind() {
	case reflect.Bool:
		return appendValueDepth(buf, rv.Bool(), depth)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return appendNumber(buf, float64(rv.Int())), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return appendNumber(buf, float64(rv.Uint())), nil
	case reflect.Float32, reflect.Float64:
		return appendNumber(buf, rv.Float()), nil
	case reflect.String:
		return appendTagged(buf, tagString, rv.String()), nil
	case reflect.Pointer, reflect.Interface:
		if rv.IsNil() {
			return append(buf, tagNull), nil
		}
		return appendValueDepth(buf, rv.Elem().Interface(), depth+1)
	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			return appendCount(buf, 0), nil
		}
		buf = appendCount(buf, rv.Len())
		for i := range rv.Len() {
			var err error
			if buf, err = appendValueDepth(buf, rv.Index(i).Interface(), depth+1); err != nil {
				return nil, err
			}
		}
		return buf, nil
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedValue, rv.Type())
	}
}

func appendNumber(buf []byte, f float64) []byte {
	buf = append(buf, tagNumber)
	return binary.LittleEndian.AppendUint64(buf, math.Float64bits(f))
}

func appendCount(buf []byte, n int) []byte {
	buf = append(buf, tagTuple)
	return binary.LittleEndian.AppendUint32(buf, uint32(n)) //nolint:gosec // bounded by memory.
}

var errMalformed = errors.New("malformed value from filt-rs")

type reader struct{ buf []byte }

func (r *reader) bytes(n int) ([]byte, error) {
	if n < 0 || len(r.buf) < n {
		return nil, errMalformed
	}
	b := r.buf[:n]
	r.buf = r.buf[n:]
	return b, nil
}

func (r *reader) u32() (uint32, error) {
	b, err := r.bytes(4)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(b), nil
}

func (r *reader) u64() (uint64, error) {
	b, err := r.bytes(8)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b), nil
}

func (r *reader) string() (string, error) {
	n, err := r.u32()
	if err != nil {
		return "", err
	}
	b, err := r.bytes(int(n))
	return string(b), err
}

// value decodes one value into the Go types Function.Call receives.
func (r *reader) value() (any, error) {
	tag, err := r.bytes(1)
	if err != nil {
		return nil, err
	}

	switch tag[0] {
	case tagNull:
		return nil, nil
	case tagBool:
		b, err := r.bytes(1)
		if err != nil {
			return nil, err
		}
		return b[0] != 0, nil
	case tagNumber:
		bits, err := r.u64()
		return math.Float64frombits(bits), err
	case tagString:
		return r.string()
	case tagSecret:
		s, err := r.string()
		return Secret(s), err
	case tagTuple:
		n, err := r.u32()
		if err != nil {
			return nil, err
		}
		items := make([]any, 0, min(int(n), len(r.buf)))
		for range n {
			item, err := r.value()
			if err != nil {
				return nil, err
			}
			items = append(items, item)
		}
		return items, nil
	case tagDateTime:
		secs, err := r.u64()
		if err != nil {
			return nil, err
		}
		nanos, err := r.u32()
		return time.Unix(int64(secs), int64(nanos)).UTC(), err //nolint:gosec // two's complement round-trips.
	case tagDuration:
		nanos, err := r.u64()
		return time.Duration(nanos), err //nolint:gosec // two's complement round-trips.
	default:
		return nil, fmt.Errorf("%w: unknown tag %d", errMalformed, tag[0])
	}
}

// decodeArgs reads a function's arguments: a u32 count, then the values.
func decodeArgs(buf []byte) ([]any, error) {
	r := &reader{buf: buf}
	n, err := r.u32()
	if err != nil {
		return nil, err
	}
	args := make([]any, 0, min(int(n), len(r.buf)))
	for range n {
		v, err := r.value()
		if err != nil {
			return nil, err
		}
		args = append(args, v)
	}
	return args, nil
}
