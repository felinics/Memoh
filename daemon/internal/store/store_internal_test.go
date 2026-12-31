package store

import (
	"fmt"
	"syscall"
	"testing"
)

func TestIgnorableDirSyncError(t *testing.T) {
	t.Parallel()
	for _, err := range []error{
		syscall.EINVAL,
		syscall.EROFS,
		syscall.EBADF,
		fmt.Errorf("wrapped: %w", syscall.EINVAL),
		fmt.Errorf("wrapped: %w", syscall.EROFS),
		fmt.Errorf("wrapped: %w", syscall.EBADF),
	} {
		if !ignorableDirSyncError(err) {
			t.Fatalf("ignorableDirSyncError(%v) = false; want true", err)
		}
	}
	for _, err := range []error{
		nil,
		syscall.EIO,
		syscall.ENOSPC,
		syscall.EACCES,
		fmt.Errorf("wrapped: %w", syscall.EIO),
	} {
		if ignorableDirSyncError(err) {
			t.Fatalf("ignorableDirSyncError(%v) = true; want false", err)
		}
	}
}
