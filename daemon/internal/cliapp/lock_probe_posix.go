//go:build linux || darwin

package cliapp

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/felinics/memoh/v2/daemon/internal/statelock"
)

func probeWorkspaceLock(stateDir string) (lockProbeState, uint64, uint64, error) {
	if stateDir == "" || !filepath.IsAbs(stateDir) {
		return lockProbeError, 0, 0, errors.New("invalid state directory")
	}
	lockPath := filepath.Join(stateDir, statelock.FileName)
	info, err := os.Lstat(lockPath)
	if errors.Is(err, os.ErrNotExist) {
		return lockProbeFree, 0, 0, nil
	}
	if err != nil {
		return lockProbeError, 0, 0, err
	}
	if !privateRuntimeFile(lockPath, info) {
		return lockProbeError, 0, 0, errors.New("unsafe workspace lock file")
	}
	dev, ino, ok := fileDevIno(info)
	if !ok {
		return lockProbeError, 0, 0, errors.New("cannot inspect workspace lock identity")
	}
	f, err := os.OpenFile(lockPath, os.O_RDWR|syscall.O_NOFOLLOW, 0) //nolint:gosec // G304: verified private workspace state directory lock file.
	if errors.Is(err, os.ErrNotExist) {
		return lockProbeFree, 0, 0, nil
	}
	if err != nil {
		return lockProbeError, 0, 0, err
	}
	defer func() { _ = f.Close() }()
	openedInfo, statErr := f.Stat()
	if statErr != nil || !os.SameFile(info, openedInfo) {
		return lockProbeError, 0, 0, errors.New("workspace lock file changed during inspection")
	}
	if lockErr := flockNonBlocking(f); errors.Is(lockErr, unix.EWOULDBLOCK) {
		return lockProbeHeld, dev, ino, nil
	} else if lockErr != nil {
		return lockProbeError, 0, 0, lockErr
	}
	_ = flockUnlock(f)
	return lockProbeFree, dev, ino, nil
}

func flockNonBlocking(f *os.File) error {
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

func flockUnlock(f *os.File) error {
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_UN)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

func privateRuntimeFile(path string, info os.FileInfo) bool {
	return info != nil && info.Mode().IsRegular() && info.Mode().Perm() == 0o600 && statelock.PrivateToUser(path, info)
}
