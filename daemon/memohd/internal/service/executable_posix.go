//go:build linux || darwin

package service

import (
	"os"
	"path/filepath"
	"syscall"

	"github.com/felinics/memoh/v2/daemon/internal/release"
)

// PinLauncher accepts only a launcher in the running client's private layout.
func PinLauncher(path string) *Executable {
	if filepath.Base(path) != "memoh-client" {
		return nil
	}
	return pinExecutable(path, true)
}

func pinExecutable(path string, launcher bool) *Executable {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // G304: explicit executable, no symlink or PATH resolution.
	if err != nil {
		return nil
	}
	info, err := f.Stat()
	if err != nil || !trustedExecutable(path, info) || (launcher && !release.TrustedLauncher(path)) {
		_ = f.Close()
		return nil
	}
	sum := digest(f, info)
	if sum == "" {
		_ = f.Close()
		return nil
	}
	return &Executable{file: f, digest: sum}
}
