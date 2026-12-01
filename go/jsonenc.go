package pail

import (
	"fmt"
	"strconv"
	"unicode/utf8"
)

// jsonw writes JSON byte for byte as serde_json's compact serializer does, so an object Go
// writes has the id the Rust pail would give it. encoding/json differs in escapes (it
// escapes U+2028, U+2029 and, by default, <, > and &).
type jsonw struct {
	buf   []byte
	first []bool
	err   error
}

func (j *jsonw) open(c byte) {
	j.buf = append(j.buf, c)
	j.first = append(j.first, true)
}

func (j *jsonw) close(c byte) {
	j.buf = append(j.buf, c)
	j.first = j.first[:len(j.first)-1]
}

func (j *jsonw) sep() {
	if n := len(j.first) - 1; n >= 0 {
		if !j.first[n] {
			j.buf = append(j.buf, ',')
		}
		j.first[n] = false
	}
}

func (j *jsonw) key(k string) {
	j.sep()
	j.str(k)
	j.buf = append(j.buf, ':')
}

// elem starts a value inside an array; object members start with key.
func (j *jsonw) elem() { j.sep() }

func (j *jsonw) str(s string) {
	if !utf8.ValidString(s) {
		if j.err == nil {
			j.err = fmt.Errorf("string is not valid UTF-8: %q", s)
		}
	}
	j.buf = append(j.buf, '"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '"':
			j.buf = append(j.buf, '\\', '"')
		case '\\':
			j.buf = append(j.buf, '\\', '\\')
		case '\b':
			j.buf = append(j.buf, '\\', 'b')
		case '\f':
			j.buf = append(j.buf, '\\', 'f')
		case '\n':
			j.buf = append(j.buf, '\\', 'n')
		case '\r':
			j.buf = append(j.buf, '\\', 'r')
		case '\t':
			j.buf = append(j.buf, '\\', 't')
		default:
			if c < 0x20 {
				const hex = "0123456789abcdef"
				j.buf = append(j.buf, '\\', 'u', '0', '0', hex[c>>4], hex[c&0xf])
			} else {
				j.buf = append(j.buf, c)
			}
		}
	}
	j.buf = append(j.buf, '"')
}

func (j *jsonw) u64(v uint64) { j.buf = strconv.AppendUint(j.buf, v, 10) }

func (j *jsonw) null() { j.buf = append(j.buf, "null"...) }

func (j *jsonw) hash(h Hash) { j.str(h.Hex()) }
