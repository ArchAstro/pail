package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"lukechampine.com/blake3"
)

// ErrRange: a read starts past the object's end.
var ErrRange = errors.New("store: range not satisfiable")

// File is a bucket in a local directory, interchangeable with the Rust pail's file://
// store: the same layout, the same version tokens (the first 16 hex digits of the
// content's BLAKE3) and the same compare-and-swap, under an exclusive lock on <root>/.lock.
type File struct{ root string }

// NewFile opens (creating) the directory root.
func NewFile(root string) (*File, error) {
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("file store path must be absolute: %s", root)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	return &File{root: root}, nil
}

func (f *File) file(key string) (string, error) {
	if key == "" || strings.HasPrefix(key, "/") || strings.Contains(key, "\\") {
		return "", fmt.Errorf("bad key %q", key)
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("bad key %q", key)
		}
	}
	return filepath.Join(f.root, filepath.FromSlash(key)), nil
}

func localVersion(data []byte) Version {
	sum := blake3.Sum256(data)
	return Version{ETag: string(hexOf(sum[:8]))}
}

func notFound(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return ErrNotFound
	}
	return err
}

func (f *File) Get(_ context.Context, key string, max int64) ([]byte, Version, error) {
	p, err := f.file(key)
	if err != nil {
		return nil, Version{}, err
	}
	fh, err := os.Open(p)
	if err != nil {
		return nil, Version{}, notFound(err)
	}
	defer fh.Close()
	data, err := readMax(fh, max)
	if err != nil {
		return nil, Version{}, err
	}
	return data, localVersion(data), nil
}

func (f *File) GetRange(_ context.Context, key string, off, length int64) ([]byte, int64, error) {
	p, err := f.file(key)
	if err != nil {
		return nil, 0, err
	}
	fh, err := os.Open(p)
	if err != nil {
		return nil, 0, notFound(err)
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return nil, 0, err
	}
	size := st.Size()
	if off < 0 || off > size {
		return nil, size, ErrRange
	}
	n := size - off
	if length >= 0 && length < n {
		n = length
	}
	buf := make([]byte, n)
	if _, err := fh.ReadAt(buf, off); err != nil && !errors.Is(err, io.EOF) {
		return nil, size, err
	}
	return buf, size, nil
}

func (f *File) Head(_ context.Context, key string) (ObjInfo, error) {
	p, err := f.file(key)
	if err != nil {
		return ObjInfo{}, err
	}
	st, err := os.Stat(p)
	if err != nil {
		return ObjInfo{}, notFound(err)
	}
	return f.info(key, st), nil
}

func (f *File) info(key string, st fs.FileInfo) ObjInfo {
	ino := inode(st)
	return ObjInfo{
		Key: key, Size: st.Size(), Modified: st.ModTime(),
		Version: fmt.Sprintf("%d-%d-%d", ino, st.ModTime().UnixNano(), st.Size()),
	}
}

// tmpName is a temporary file beside p; a name containing ".tmp" is never listed.
func tmpName(p string) string {
	return p + ".tmp" + strconv.Itoa(os.Getpid()) + "-" + strconv.FormatUint(rand.Uint64(), 36)
}

func writeTmp(p string, data []byte) (string, error) {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	tmp := tmpName(p)
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		os.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

func (f *File) Put(_ context.Context, key string, data []byte, cond Cond) (Version, error) {
	p, err := f.file(key)
	if err != nil {
		return Version{}, err
	}
	if cond.IfMatch != nil {
		return f.swap(p, data, cond.IfMatch)
	}
	if cond.IfAbsent {
		return f.create(p, data)
	}
	tmp, err := writeTmp(p, data)
	if err != nil {
		return Version{}, err
	}
	if err := os.Rename(tmp, p); err != nil {
		os.Remove(tmp)
		return Version{}, err
	}
	return localVersion(data), nil
}

// create writes the object if it does not exist. A hard link never replaces a file, so it
// cannot overwrite one created without the lock (the Rust pail's immutable writes); the lock
// orders it with the Rust pail's create-if-absent swaps, which check and then rename.
func (f *File) create(p string, data []byte) (Version, error) {
	unlock, err := f.lock()
	if err != nil {
		return Version{}, err
	}
	defer unlock()
	tmp, err := writeTmp(p, data)
	if err != nil {
		return Version{}, err
	}
	{
		err := os.Link(tmp, p)
		os.Remove(tmp)
		if errors.Is(err, fs.ErrExist) {
			return Version{}, ErrPrecondition
		}
		if err != nil {
			return Version{}, err
		}
		return localVersion(data), nil
	}
}

func (f *File) lock() (func(), error) {
	lock, err := os.OpenFile(filepath.Join(f.root, ".lock"), os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	if err := lockFile(lock); err != nil {
		lock.Close()
		return nil, err
	}
	return func() { unlockFile(lock); lock.Close() }, nil
}

// swap replaces the object if it is at expected, under the store's lock (store.rs local_cas).
func (f *File) swap(p string, data []byte, expected *Version) (Version, error) {
	unlock, err := f.lock()
	if err != nil {
		return Version{}, err
	}
	defer unlock()
	cur, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return Version{}, ErrPrecondition
	}
	if err != nil {
		return Version{}, err
	}
	if localVersion(cur).ETag != expected.ETag {
		return Version{}, ErrPrecondition
	}
	tmp, err := writeTmp(p, data)
	if err != nil {
		return Version{}, err
	}
	if err := os.Rename(tmp, p); err != nil {
		os.Remove(tmp)
		return Version{}, err
	}
	return localVersion(data), nil
}

// staging reports whether a file name is object_store's staging name for a local write,
// which its listings leave out (local.rs is_valid_file_path).
func staging(name string) bool {
	_, suffix, ok := strings.Cut(name, "#")
	if !ok || suffix == "" {
		return false
	}
	for _, c := range suffix {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func (f *File) Delete(_ context.Context, key string) error {
	p, err := f.file(key)
	if err != nil {
		return err
	}
	return notFound(os.Remove(p))
}

func (f *File) List(_ context.Context, prefix string) ([]ObjInfo, error) {
	// prefix is a directory ("refs/") or empty.
	dir := filepath.Join(f.root, filepath.FromSlash(strings.TrimSuffix(prefix, "/")))
	var out []ObjInfo
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		st, err := d.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil // removed while listing
			}
			return err
		}
		rel, err := filepath.Rel(f.root, p)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		if staging(d.Name()) {
			return nil // a write in progress by object_store (the Rust pail): <name>#<digits>
		}
		out = append(out, f.info(key, st))
		return nil
	})
	return out, err
}
