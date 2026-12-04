package pail

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// File bytes (src/pack.rs): packs for small files, content-defined chunks for large ones.
// Every stored blob is [codec][data], codec 0 raw and 1 zstd, each compressed on its own so
// any range of a pack decodes alone.

const (
	// InlineMax is the largest file stored inside its manifest entry.
	InlineMax = 64
	// ChunkThreshold is the smallest file split into chunks instead of packed.
	ChunkThreshold = 1 << 20
	// PackMax is the size at which a pack is closed.
	PackMax = 64 << 20

	chunkMin = 256 << 10
	chunkAvg = 1 << 20
	chunkMax = 4 << 20

	codecRaw  = 0
	codecZstd = 1
)

var packMagic = []byte("PAILPK1\x00")

var (
	zstdEncoder = mustEncoder()
	// zstdDecoder decodes blobs into a buffer sized to the file, and no further.
	zstdDecoder = mustDecoder(zstd.WithDecodeAllCapLimit(true))
)

// readZstd decompresses a frame whose size is not recorded (a page), refusing more than
// limit bytes of output with ErrLimit.
func readZstd(stored []byte, limit int64) ([]byte, error) {
	// The window is the encoder's choice, bounded as libzstd bounds it by default (2^27,
	// which the Rust pail decodes with); the output is bounded by limit below.
	d, err := zstd.NewReader(bytes.NewReader(stored), zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderMaxWindow(1<<27), zstd.WithDecoderMaxMemory(maxPage))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
	defer d.Close()
	raw, err := io.ReadAll(io.LimitReader(d, limit+1))
	if err != nil {
		if strings.Contains(err.Error(), "exceeds") {
			return nil, fmt.Errorf("%w: larger than %d bytes", ErrLimit, limit)
		}
		return nil, fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("%w: larger than %d bytes", ErrLimit, limit)
	}
	return raw, nil
}

func mustEncoder() *zstd.Encoder {
	e, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		panic(err)
	}
	return e
}

func mustDecoder(opts ...zstd.DOption) *zstd.Decoder {
	// EncodeAll and DecodeAll run concurrently, up to GOMAXPROCS at once.
	d, err := zstd.NewReader(nil, append(opts, zstd.WithDecoderConcurrency(0))...)
	if err != nil {
		panic(err)
	}
	return d
}

// EncodeBlob stores raw: zstd when that saves at least 5%, raw otherwise.
func EncodeBlob(raw []byte) []byte {
	if len(raw) >= 128 {
		z := zstdEncoder.EncodeAll(raw, make([]byte, 1, len(raw)))
		if float64(len(z)-1) < float64(len(raw))*0.95 {
			z[0] = codecZstd
			return z
		}
	}
	out := make([]byte, 0, len(raw)+1)
	out = append(out, codecRaw)
	return append(out, raw...)
}

// DecodeBlob is EncodeBlob's inverse; rawLen is the file's size, which bounds the output.
func DecodeBlob(stored []byte, rawLen uint64) ([]byte, error) {
	if len(stored) == 0 {
		return nil, fmt.Errorf("%w: empty blob", ErrCorrupt)
	}
	switch stored[0] {
	case codecRaw:
		if uint64(len(stored)-1) != rawLen {
			return nil, fmt.Errorf("%w: blob length mismatch", ErrCorrupt)
		}
		return stored[1:], nil
	case codecZstd:
		if rawLen > 1<<40 {
			return nil, fmt.Errorf("%w: implausible blob length", ErrCorrupt)
		}
		var out []byte
		var err error
		if rawLen <= 2*chunkMax {
			out, err = zstdDecoder.DecodeAll(stored[1:], make([]byte, 0, rawLen))
		} else if out, err = readZstd(stored[1:], int64(rawLen)); errors.Is(err, ErrLimit) {
			// pail stores no blob this large, but reads one, into a buffer that grows with what
			// the frame holds instead of what the page claims.
			err = errors.New("longer than its file")
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrCorrupt, err)
		}
		if uint64(len(out)) != rawLen {
			return nil, fmt.Errorf("%w: blob length mismatch", ErrCorrupt)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%w: unknown codec %d", ErrCorrupt, stored[0])
	}
}

// PackBuilder builds one pack: blobs back to back, then a footer index for gc and fsck.
type PackBuilder struct {
	buf   []byte
	index []packIndexEntry
}

type packIndexEntry struct {
	hash                Hash
	off, length, rawLen uint64
}

// Len is the pack's size so far.
func (p *PackBuilder) Len() int { return len(p.buf) }

// Empty reports whether no blob was added.
func (p *PackBuilder) Empty() bool { return len(p.index) == 0 }

// Add appends a file's bytes under their content hash and returns where they are stored.
func (p *PackBuilder) Add(hash Hash, raw []byte) (off, length uint64) {
	return p.AddStored(hash, EncodeBlob(raw), uint64(len(raw)))
}

// AddStored appends a blob already encoded ([codec][data]), copied verbatim.
func (p *PackBuilder) AddStored(hash Hash, stored []byte, rawLen uint64) (off, length uint64) {
	off = uint64(len(p.buf))
	p.buf = append(p.buf, stored...)
	p.index = append(p.index, packIndexEntry{hash, off, uint64(len(stored)), rawLen})
	return off, uint64(len(stored))
}

// Finish appends the footer and returns the pack's hash and bytes.
func (p *PackBuilder) Finish() (Hash, []byte) {
	var w writer
	w.varint(uint64(len(p.index)))
	for _, e := range p.index {
		w.hash(e.hash)
		w.varint(e.off)
		w.varint(e.length)
		w.varint(e.rawLen)
	}
	buf := append(p.buf, w.buf...)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(w.buf)))
	buf = append(buf, packMagic...)
	p.buf, p.index = nil, nil
	return HashOf(buf), buf
}

// PackIndex reads a pack's footer: each blob's content hash and where it is stored.
func PackIndex(pack []byte) ([]PackBlob, error) {
	n := len(pack)
	if n < 12 || string(pack[n-8:]) != string(packMagic) {
		return nil, fmt.Errorf("%w: not a pack", ErrCorrupt)
	}
	footer := uint64(binary.LittleEndian.Uint32(pack[n-12 : n-8]))
	if footer > uint64(n-12) {
		return nil, fmt.Errorf("%w: pack footer too long", ErrCorrupt)
	}
	r := &reader{buf: pack[uint64(n-12)-footer : n-12]}
	out := make([]PackBlob, r.count(35))
	for i := range out {
		out[i] = PackBlob{Hash: r.hash(), Off: r.varint(), Len: r.varint(), RawLen: r.varint()}
	}
	if r.err == nil && r.pos != len(r.buf) {
		r.fail(errors.New("trailing bytes in pack footer"))
	}
	if r.err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCorrupt, r.err)
	}
	return out, nil
}

// PackBlob is one blob in a pack's footer.
type PackBlob struct {
	Hash             Hash
	Off, Len, RawLen uint64
}

// PackKey is a pack's object name.
func PackKey(h Hash) string { return "packs/" + h.Hex() + ".pack" }

// ChunkKey is a chunk's object name.
func ChunkKey(h Hash) string { return "chunks/" + h.Hex() }
