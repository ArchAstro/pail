package pail

import "errors"

// The binary encoding pages use (src/enc.rs): LEB128 varints, length-prefixed bytes and
// raw 32-byte hashes.

type writer struct{ buf []byte }

func (w *writer) u8(v byte) { w.buf = append(w.buf, v) }

func (w *writer) varint(v uint64) {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v == 0 {
			w.buf = append(w.buf, b)
			return
		}
		w.buf = append(w.buf, b|0x80)
	}
}

func (w *writer) bytes(b []byte) {
	w.varint(uint64(len(b)))
	w.buf = append(w.buf, b...)
}

func (w *writer) hash(h Hash) { w.buf = append(w.buf, h[:]...) }

var errShort = errors.New("unexpected end of data")

// reader decodes what writer encodes. The first error sticks: later reads return zero
// values, so a decoder checks err once per item.
type reader struct {
	buf []byte
	pos int
	err error
}

func (r *reader) fail(err error) {
	if r.err == nil {
		r.err = err
	}
}

func (r *reader) u8() byte {
	if r.err != nil || r.pos >= len(r.buf) {
		r.fail(errShort)
		return 0
	}
	b := r.buf[r.pos]
	r.pos++
	return b
}

func (r *reader) varint() uint64 {
	var v uint64
	for shift := uint(0); ; shift += 7 {
		b := r.u8()
		if r.err != nil {
			return 0
		}
		if shift >= 64 || (shift == 63 && b > 1) {
			r.fail(errors.New("varint overflow"))
			return 0
		}
		v |= uint64(b&0x7f) << shift
		if b&0x80 == 0 {
			return v
		}
	}
}

func (r *reader) take(n uint64) []byte {
	if r.err != nil || n > uint64(len(r.buf)-r.pos) {
		r.fail(errShort)
		return nil
	}
	out := r.buf[r.pos : r.pos+int(n)]
	r.pos += int(n)
	return out
}

func (r *reader) bytes() []byte { return r.take(r.varint()) }

func (r *reader) hash() Hash {
	var h Hash
	copy(h[:], r.take(32))
	return h
}

// count reads an item count no larger than the bytes left allow, each item taking at
// least minSize bytes: a corrupt count cannot make the decoder allocate past its input.
func (r *reader) count(minSize uint64) int {
	n := r.varint()
	if r.err == nil && n > uint64(len(r.buf)-r.pos)/minSize {
		r.fail(errors.New("implausible item count"))
		return 0
	}
	return int(n)
}
