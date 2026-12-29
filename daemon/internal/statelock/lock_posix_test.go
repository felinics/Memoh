//go:build linux || darwin

package statelock

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

func TestReleaseWithDuplicateDescriptor(t *testing.T) {
	dir := t.TempDir()
	lock, err := Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	// A concurrent fork shares the open file description until exec.
	dup, err := unix.FcntlInt(lock.file.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		t.Fatal(errors.Join(err, lock.Release()))
	}
	t.Cleanup(func() {
		if closeErr := unix.Close(dup); closeErr != nil {
			t.Error(closeErr)
		}
	})
	if err = lock.Release(); err != nil {
		t.Fatal(err)
	}
	next, err := Acquire(dir)
	if err != nil {
		t.Fatalf("Acquire while duplicate is open: %v", err)
	}
	if err = next.Release(); err != nil {
		t.Fatal(err)
	}
}
