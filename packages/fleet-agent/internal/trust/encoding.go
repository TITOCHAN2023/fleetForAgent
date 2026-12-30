package trust

import (
	"encoding/binary"
	"errors"
)

// Records are a fixed sequence of fields, each a 4-byte big-endian length and
// its bytes; integers are 8 bytes. A signature covers the bytes as received,
// and nothing is ever re-encoded to check one.

type writer []byte

func (w *writer) bytes(b []byte) {
	*w = binary.BigEndian.AppendUint32(*w, uint32(len(b)))
	*w = append(*w, b...)
}
func (w *writer) text(s string) { w.bytes([]byte(s)) }
func (w *writer) int(n int64)   { w.bytes(binary.BigEndian.AppendUint64(nil, uint64(n))) }

var errEncoding = errors.New("trust: malformed record")

// reader remembers the first error, so callers check once, in end.
type reader struct {
	rest []byte
	err  error
}

func (r *reader) bytes() []byte {
	if r.err != nil || len(r.rest) < 4 {
		r.err = errEncoding
		return nil
	}
	n := binary.BigEndian.Uint32(r.rest)
	if uint64(n) > uint64(len(r.rest)-4) {
		r.err = errEncoding
		return nil
	}
	field := r.rest[4 : 4+n]
	r.rest = r.rest[4+n:]
	return field
}

// text reads a name. Printable ASCII only, so that both implementations, and
// people, see the same one.
func (r *reader) text() string {
	s := string(r.bytes())
	if !isText(s) {
		r.err = errEncoding
	}
	return s
}

func isText(s string) bool {
	for i := range len(s) {
		if s[i] <= ' ' || s[i] > '~' {
			return false
		}
	}
	return true
}

func (r *reader) fixed(out []byte) {
	if b := r.bytes(); len(b) == len(out) {
		copy(out, b)
	} else {
		r.err = errEncoding
	}
}

// int reads a non-negative integer that JavaScript can represent exactly.
func (r *reader) int() int64 {
	var b [8]byte
	r.fixed(b[:])
	n := binary.BigEndian.Uint64(b[:])
	if n > 1<<53-1 {
		r.err = errEncoding
		return 0
	}
	return int64(n)
}

func (r *reader) end() error {
	if r.err == nil && len(r.rest) != 0 {
		r.err = errEncoding
	}
	return r.err
}

// signRecord signs body and joins both.
func signRecord(id *Identity, label string, body []byte) ([]byte, error) {
	sig, err := id.sign(label, body)
	if err != nil {
		return nil, err
	}
	var w writer
	w.bytes(body)
	w.bytes(sig)
	return w, nil
}

func splitRecord(raw []byte) (body, sig []byte, err error) {
	r := reader{rest: raw}
	body, sig = r.bytes(), r.bytes()
	return body, sig, r.end()
}
