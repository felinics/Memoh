//go:build linux || darwin

package ownerauth

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func lockFile(file *os.File) error {
	err := flock(file, unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return ErrLockHeld
	}
	if err != nil {
		return fmt.Errorf("ownerauth: acquire file lock: %w", err)
	}
	return nil
}

func unlockFile(file *os.File) error {
	if err := flock(file, unix.LOCK_UN); err != nil {
		return fmt.Errorf("ownerauth: release file lock: %w", err)
	}
	return nil
}

func flock(file *os.File, op int) error {
	for {
		err := unix.Flock(int(file.Fd()), op)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
