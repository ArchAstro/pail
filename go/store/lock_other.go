//go:build !unix

package store

import (
	"errors"
	"io/fs"
	"os"
)

var errNoLock = errors.New("file stores need flock, which this platform lacks")

func lockFile(*os.File) error   { return errNoLock }
func unlockFile(*os.File) error { return nil }
func syncDir(string) error      { return nil }
func inode(fs.FileInfo) uint64  { return 0 }
