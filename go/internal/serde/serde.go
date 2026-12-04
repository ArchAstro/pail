// Package serde decodes JSON as the Rust pail's serde types do, so that both accept the same
// documents and read the same values from them. encoding/json is looser: it matches "Commit"
// to a field named "commit" (and lets the last of the two win), reads null and a missing field
// as a zero value, and replaces invalid UTF-8 and lone surrogates with U+FFFD.
package serde

import (
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"
)

// Unmarshal decodes data into the value into points at.
//
// A struct's fields are named by their json tags, exactly. A field may be missing only if it
// is a pointer (an Option) or its tag says omitempty (#[serde(default)]); only a pointer may
// be null. A field given twice is an error, an unknown one is ignored. Of two equal keys in a
// map the last wins. An array has exactly its elements, as a Rust tuple does. Invalid UTF-8 is
// an error even in what is ignored or kept as written, where serde refuses it in most places.
func Unmarshal(data []byte, into any) error {
	if !utf8.Valid(data) {
		return errors.New("not valid UTF-8")
	}
	if !json.Valid(data) {
		var v json.RawMessage
		if err := json.Unmarshal(data, &v); err != nil {
			return err
		}
		return errors.New("invalid JSON")
	}
	d := decoder{data: data}
	return d.value(reflect.ValueOf(into).Elem())
}

// decoder reads JSON known to be well-formed.
type decoder struct {
	data []byte
	pos  int
}

// peek is the next byte after white space.
func (d *decoder) peek() byte {
	for {
		switch c := d.data[d.pos]; c {
		case ' ', '\t', '\r', '\n':
			d.pos++
		default:
			return c
		}
	}
}

// more steps over the comma or opening bracket before the next member or element, or past
// the closing bracket, when it reports false.
func (d *decoder) more() bool {
	c := d.peek()
	d.pos++
	if c == '}' || c == ']' {
		return false
	}
	if c == ',' {
		return true
	}
	if next := d.peek(); next == '}' || next == ']' {
		d.pos++
		return false
	}
	return true
}

// skip steps over a value and returns it as written.
func (d *decoder) skip() []byte {
	d.peek()
	start, depth := d.pos, 0
	for ; d.pos < len(d.data); d.pos++ {
		switch d.data[d.pos] {
		case '"':
			d.raw()
			d.pos-- // the loop steps over the closing quote
		case '{', '[':
			depth++
			continue
		case '}', ']':
			if depth == 0 {
				return d.data[start:d.pos]
			}
			depth--
		case ',', ' ', '\t', '\r', '\n':
			if depth == 0 {
				return d.data[start:d.pos]
			}
			continue
		default:
			continue
		}
		if depth == 0 { // the end of a string, an object or an array
			d.pos++
			break
		}
	}
	return d.data[start:d.pos]
}

// raw steps over a string and returns what is between its quotes.
func (d *decoder) raw() []byte {
	start := d.pos + 1
	for d.pos = start; d.data[d.pos] != '"'; d.pos++ {
		if d.data[d.pos] == '\\' {
			d.pos++
		}
	}
	d.pos++
	return d.data[start : d.pos-1]
}

func (d *decoder) str() (string, error) {
	if c := d.peek(); c != '"' {
		return "", fmt.Errorf("expected a string at byte %d", d.pos)
	}
	raw := string(d.raw())
	if !strings.Contains(raw, `\`) {
		return raw, nil
	}
	var out strings.Builder
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			out.WriteByte(raw[i])
			continue
		}
		i++
		switch raw[i] {
		case 'b':
			out.WriteByte('\b')
		case 'f':
			out.WriteByte('\f')
		case 'n':
			out.WriteByte('\n')
		case 'r':
			out.WriteByte('\r')
		case 't':
			out.WriteByte('\t')
		case 'u':
			r := hex4(raw[i+1:])
			i += 4
			if utf16.IsSurrogate(r) {
				low := rune(-1)
				if strings.HasPrefix(raw[i+1:], `\u`) {
					low = hex4(raw[i+3:])
				}
				if r = utf16.DecodeRune(r, low); r == utf8.RuneError {
					return "", fmt.Errorf("lone surrogate in %q", raw)
				}
				i += 6
			}
			out.WriteRune(r)
		default: // " \ /
			out.WriteByte(raw[i])
		}
	}
	return out.String(), nil
}

func hex4(s string) rune {
	n, _ := strconv.ParseUint(s[:4], 16, 16)
	return rune(n)
}

var (
	rawMessage      = reflect.TypeFor[json.RawMessage]()
	textUnmarshaler = reflect.TypeFor[encoding.TextUnmarshaler]()
)

func (d *decoder) value(v reflect.Value) error {
	t := v.Type()
	if t == rawMessage {
		v.SetBytes(append([]byte(nil), d.skip()...))
		return nil
	}
	if t.Kind() == reflect.Pointer {
		if d.peek() == 'n' {
			d.pos += len("null")
			v.SetZero()
			return nil
		}
		v.Set(reflect.New(t.Elem()))
		return d.value(v.Elem())
	}
	if t.Kind() == reflect.String || reflect.PointerTo(t).Implements(textUnmarshaler) {
		s, err := d.str()
		if err != nil {
			return err
		}
		return setText(v, s)
	}
	switch t.Kind() {
	case reflect.Uint32, reflect.Uint64:
		raw := string(d.skip())
		n, err := strconv.ParseUint(raw, 10, t.Bits())
		if err != nil {
			return fmt.Errorf("expected an unsigned integer of %d bits, got %.40s", t.Bits(), raw)
		}
		v.SetUint(n)
		return nil
	case reflect.Struct:
		return d.object(v)
	case reflect.Map:
		if err := d.open('{'); err != nil {
			return err
		}
		v.Set(reflect.MakeMap(t))
		for d.more() {
			k, err := d.str()
			if err != nil {
				return err
			}
			key, val := reflect.New(t.Key()).Elem(), reflect.New(t.Elem()).Elem()
			if err := setText(key, k); err != nil {
				return err
			}
			d.colon()
			if err := d.value(val); err != nil {
				return fmt.Errorf("%q: %w", k, err)
			}
			v.SetMapIndex(key, val)
		}
		return nil
	case reflect.Slice, reflect.Array:
		if err := d.open('['); err != nil {
			return err
		}
		n := 0
		if t.Kind() == reflect.Slice {
			v.Set(reflect.MakeSlice(t, 0, 0))
		}
		for ; d.more(); n++ {
			if t.Kind() == reflect.Slice {
				v.Set(reflect.Append(v, reflect.Zero(t.Elem())))
			} else if n == t.Len() {
				return fmt.Errorf("expected %d elements, got more", t.Len())
			}
			if err := d.value(v.Index(n)); err != nil {
				return err
			}
		}
		if t.Kind() == reflect.Array && n != t.Len() {
			return fmt.Errorf("expected %d elements, got %d", t.Len(), n)
		}
		return nil
	}
	return fmt.Errorf("serde: no decoding for %s", t)
}

func setText(v reflect.Value, s string) error {
	if u, ok := v.Addr().Interface().(encoding.TextUnmarshaler); ok {
		return u.UnmarshalText([]byte(s))
	}
	v.SetString(s)
	return nil
}

func (d *decoder) open(c byte) error {
	if d.peek() != c {
		return fmt.Errorf("expected %q at byte %d", c, d.pos)
	}
	return nil
}

func (d *decoder) colon() {
	d.peek()
	d.pos++
}

func (d *decoder) object(v reflect.Value) error {
	if err := d.open('{'); err != nil {
		return err
	}
	fields := fieldsOf(v.Type())
	var seen uint64
members:
	for d.more() {
		name, err := d.str()
		if err != nil {
			return err
		}
		d.colon()
		for i, f := range fields {
			if f.name != name {
				continue
			}
			if seen&(1<<i) != 0 {
				return fmt.Errorf("duplicate field `%s`", name)
			}
			seen |= 1 << i
			if err := d.value(v.FieldByIndex(f.index)); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			continue members
		}
		d.skip()
	}
	for i, f := range fields {
		if !f.optional && seen&(1<<i) == 0 {
			return fmt.Errorf("missing field `%s`", f.name)
		}
	}
	return nil
}

type field struct {
	name     string
	index    []int
	optional bool
}

var fieldCache sync.Map // reflect.Type to []field

// fieldsOf is t's fields, those of embedded structs included (#[serde(flatten)]).
func fieldsOf(t reflect.Type) []field {
	if fs, ok := fieldCache.Load(t); ok {
		return fs.([]field)
	}
	var out []field
	for _, f := range reflect.VisibleFields(t) {
		tag, ok := f.Tag.Lookup("json")
		if !ok {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		out = append(out, field{name, f.Index, f.Type.Kind() == reflect.Pointer || opts == "omitempty"})
	}
	fieldCache.Store(t, out)
	return out
}
