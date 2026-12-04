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
	"regexp"
	"strconv"
	"strings"
	"syscall"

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
	// "a/b" below an object "a" does not exist either.
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return ErrNotFound
	}
	return err
}

// open opens the object at p. A directory, left when the objects below it are gone or not, is
// no object.
func open(p string) (*os.File, fs.FileInfo, error) {
	fh, err := os.Open(p)
	if err != nil {
		return nil, nil, notFound(err)
	}
	st, err := fh.Stat()
	if err == nil && st.IsDir() {
		err = ErrNotFound
	}
	if err != nil {
		fh.Close()
		return nil, nil, err
	}
	return fh, st, nil
}

// clearDirs removes the empty directories at and below p, such as a branch a/b leaves at a.
// What is not empty stays.
func clearDirs(p string) {
	entries, err := os.ReadDir(p)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			clearDirs(filepath.Join(p, e.Name()))
		}
	}
	os.Remove(p)
}

func (f *File) Get(_ context.Context, key string, max int64) ([]byte, Version, error) {
	p, err := f.file(key)
	if err != nil {
		return nil, Version{}, err
	}
	fh, _, err := open(p)
	if err != nil {
		return nil, Version{}, err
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
	fh, st, err := open(p)
	if err != nil {
		return nil, 0, err
	}
	defer fh.Close()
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
	if st.IsDir() {
		return ObjInfo{}, ErrNotFound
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

// tmpName is a temporary file beside p, named as object_store names its own: listings leave it
// out in both languages, and no object's name has a "#" in it.
func tmpName(p string) string { return p + "#" + strconv.FormatUint(rand.Uint64(), 10) }

// writeTmp writes data to a temporary file beside p and flushes it to disk: a power failure
// after it gets its name must not leave an object of the right name and no content, which every
// later write would take as stored already.
func writeTmp(p string, data []byte) (string, error) {
	if err := mkdirs(filepath.Dir(p)); err != nil {
		return "", err
	}
	tmp := tmpName(p)
	fh, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	_, err = fh.Write(data)
	if err == nil {
		err = fh.Sync()
	}
	if cerr := fh.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

// mkdirs is MkdirAll that flushes the entries of the directories it makes.
func mkdirs(dir string) error {
	if _, err := os.Stat(dir); err == nil {
		return nil
	}
	parent := filepath.Dir(dir)
	if parent != dir {
		if err := mkdirs(parent); err != nil {
			return err
		}
	}
	if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return syncDir(parent)
}

// replace gives the temporary file tmp the name p, whatever had it, for good.
func replace(tmp, p string) error {
	if err := os.Rename(tmp, p); err != nil {
		os.Remove(tmp)
		return err
	}
	return syncDir(filepath.Dir(p))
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
	if err := replace(tmp, p); err != nil {
		return Version{}, err
	}
	return localVersion(data), nil
}

// create writes the object if it does not exist. A hard link never replaces a file, so it
// cannot overwrite one created without the lock (the Rust pail's immutable writes); the lock
// orders it with the Rust pail's create-if-absent swaps, which check and then rename.
func (f *File) create(p string, data []byte) (Version, error) {
	tmp, err := writeTmp(p, data) // before the lock: a pack takes a while
	if err != nil {
		return Version{}, err
	}
	defer os.Remove(tmp)
	unlock, err := f.lock()
	if err != nil {
		return Version{}, err
	}
	defer unlock()
	err = os.Link(tmp, p)
	if st, serr := os.Lstat(p); err != nil && serr == nil && st.IsDir() {
		clearDirs(p)
		if err = os.Link(tmp, p); errors.Is(err, fs.ErrExist) {
			return Version{}, fmt.Errorf("%s: a file store cannot hold an object and others below its name", p)
		}
	}
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return Version{}, err
	}
	// One that exists too: whoever made it may not have flushed its name yet.
	if serr := syncDir(filepath.Dir(p)); serr != nil {
		return Version{}, serr
	}
	if err != nil {
		return Version{}, ErrPrecondition
	}
	return localVersion(data), nil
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
	if err := replace(tmp, p); err != nil {
		return Version{}, err
	}
	return localVersion(data), nil
}

// rustTmp matches the temporary file of a compare-and-swap by the Rust pail (store.rs
// local_cas: <name>.tmp<pid>), and by Go before it used staging names (.tmp<pid>-<random>).
var rustTmp = regexp.MustCompile(`\.tmp[0-9]+(-[0-9a-z]+)?$`)

// staging reports whether a file name is that of a write in progress: object_store's (local.rs
// is_valid_file_path) and ours, <name>#<digits>, or rustTmp.
func staging(name string) bool {
	if rustTmp.MatchString(name) {
		return true
	}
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
	// Under the lock: between a swap's read and its rename, the swap would bring the object back.
	unlock, err := f.lock()
	if err != nil {
		return err
	}
	defer unlock()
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
		if key == ".lock" || staging(d.Name()) {
			return nil
		}
		out = append(out, f.info(key, st))
		return nil
	})
	return out, err
}
