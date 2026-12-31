package ownerauth

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// OwnerInstanceLock holds a non-blocking OS-level exclusive lock on
// <serviceDir>/owner/daemon.lock to ensure only one owner daemon manages the
// persisted state directory at a time.
type OwnerInstanceLock struct {
	path    string
	root    *os.Root
	file    *os.File
	release func() error
}

// AcquireOwnerInstanceLock acquires the exclusive daemon lock at
// <serviceDir>/owner/daemon.lock without waiting.
func AcquireOwnerInstanceLock(serviceDir string) (*OwnerInstanceLock, error) {
	root, ownerDir, err := openOwnerRoot(serviceDir)
	if err != nil {
		return nil, err
	}
	file, err := root.OpenFile(LockFileName, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("ownerauth: open lock file: %w", err), root.Close())
	}
	if lockErr := lockFile(file); lockErr != nil {
		return nil, errors.Join(lockErr, file.Close(), root.Close())
	}
	return &OwnerInstanceLock{
		path: filepath.Join(ownerDir, LockFileName),
		root: root,
		file: file,
		release: sync.OnceValue(func() error {
			return errors.Join(unlockFile(file), file.Close(), root.Close())
		}),
	}, nil
}

// Release unlocks and closes the lock file and its pinned directory handle once.
func (l *OwnerInstanceLock) Release() error {
	if l == nil || l.release == nil {
		return nil
	}
	return l.release()
}

// Path returns the full filesystem path to the locked daemon.lock file.
func (l *OwnerInstanceLock) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Matches reports whether info refers to the exact file currently locked.
func (l *OwnerInstanceLock) Matches(info os.FileInfo) bool {
	if l == nil || l.file == nil || info == nil {
		return false
	}
	held, err := l.file.Stat()
	return err == nil && os.SameFile(held, info)
}
