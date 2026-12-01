package store

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"lukechampine.com/blake3"
)

// Memory is an in-process bucket with GCS's semantics: strongly consistent, and every write
// takes a fresh generation from a counter that never reuses one.
type Memory struct {
	mu      sync.Mutex
	objects map[string]memObject
	next    int64
}

type memObject struct {
	data     []byte
	gen      int64
	modified time.Time
}

// NewMemory is an empty bucket.
func NewMemory() *Memory { return &Memory{objects: map[string]memObject{}} }

func (m memObject) version() Version {
	sum := blake3.Sum256(m.data)
	return Version{ETag: strconv.Quote(string(hexOf(sum[:8]))), Generation: strconv.FormatInt(m.gen, 10)}
}

func hexOf(b []byte) []byte {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, 2*len(b))
	for _, c := range b {
		out = append(out, digits[c>>4], digits[c&0xf])
	}
	return out
}

func (m *Memory) Get(_ context.Context, key string, max int64) ([]byte, Version, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[key]
	if !ok {
		return nil, Version{}, ErrNotFound
	}
	if max >= 0 && int64(len(o.data)) > max {
		return nil, Version{}, ErrTooLarge
	}
	return append([]byte(nil), o.data...), o.version(), nil
}

func (m *Memory) GetRange(_ context.Context, key string, off, length int64) ([]byte, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[key]
	if !ok {
		return nil, 0, ErrNotFound
	}
	data, err := slice(o.data, off, length)
	return data, int64(len(o.data)), err
}

func (m *Memory) Head(_ context.Context, key string) (ObjInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[key]
	if !ok {
		return ObjInfo{}, ErrNotFound
	}
	return ObjInfo{Key: key, Size: int64(len(o.data)), Modified: o.modified, Version: o.version().Generation}, nil
}

func (m *Memory) Put(_ context.Context, key string, data []byte, cond Cond) (Version, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, exists := m.objects[key]
	if cond.IfAbsent && exists {
		return Version{}, ErrPrecondition
	}
	if cond.IfMatch != nil && (!exists || cur.version().Generation != cond.IfMatch.Generation) {
		return Version{}, ErrPrecondition
	}
	m.next++
	o := memObject{data: append([]byte(nil), data...), gen: m.next, modified: time.Now()}
	m.objects[key] = o
	return o.version(), nil
}

func (m *Memory) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.objects[key]; !ok {
		return ErrNotFound
	}
	delete(m.objects, key)
	return nil
}

func (m *Memory) List(_ context.Context, prefix string) ([]ObjInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []ObjInfo
	for k, o := range m.objects {
		if strings.HasPrefix(k, prefix) {
			out = append(out, ObjInfo{Key: k, Size: int64(len(o.data)), Modified: o.modified, Version: o.version().Generation})
		}
	}
	return out, nil
}

// slice is data[off:off+length] (length < 0: to the end), bounded by data.
func slice(data []byte, off, length int64) ([]byte, error) {
	n := int64(len(data))
	if off < 0 || off > n {
		return nil, ErrRange
	}
	end := n
	if length >= 0 && off+length < n {
		end = off + length
	}
	return append([]byte(nil), data[off:end]...), nil
}
