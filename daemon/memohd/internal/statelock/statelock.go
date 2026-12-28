// Package statelock keeps a second daemon from using a state directory that
// already has one. The operating system releases the lock when the process
// ends, however it ends.
package statelock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// FileName names the lock used by both the daemon and offline maintenance.
const FileName = "memohd.lock"

// ErrHeld reports that another process holds the lock.
var ErrHeld = errors.New("statelock: the state directory is in use by another memohd")

// Lock is a held lock.
type Lock struct {
	file    *os.File
	release func() error
}

// Acquire locks dir without waiting. The lock file stays behind after
// Release; its existence means nothing.
func Acquire(dir string) (*Lock, error) {
	return acquire(os.OpenFile(filepath.Join(dir, FileName), os.O_RDWR|os.O_CREATE, 0o600)) //nolint:gosec // G304: the state directory is chosen by the user who runs the daemon.
}

// AcquireAt takes the daemon lock relative to an already opened directory.
func AcquireAt(root *os.Root) (*Lock, error) {
	return acquire(root.OpenFile(FileName, os.O_RDWR|os.O_CREATE, 0o600))
}

func acquire(file *os.File, err error) (*Lock, error) {
	if err != nil {
		return nil, fmt.Errorf("statelock: open lock file: %w", err)
	}
	if err := lockFile(file); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return &Lock{file: file, release: sync.OnceValue(func() error {
		// A child between fork and exec can keep the open file description alive.
		return errors.Join(unlockFile(file), file.Close())
	})}, nil
}

// Release unlocks and closes the file once. All callers get the same result.
func (l *Lock) Release() error { return l.release() }

// Matches reports whether the directory entry still names the locked file.
func (l *Lock) Matches(info os.FileInfo) bool {
	held, err := l.file.Stat()
	return err == nil && os.SameFile(held, info)
}
