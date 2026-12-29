package service

import (
	"os"

	"github.com/felinics/memoh/v2/daemon/internal/release"
)

// PinLauncher keeps a non-write-shared, non-delete-shared handle until handoff.
func PinLauncher(path string) *Executable {
	f, err := release.OpenLauncher(path)
	if err != nil {
		return nil
	}
	info, err := f.Stat()
	if err == nil {
		if sum := digest(f, info); sum != "" {
			return &Executable{file: f, digest: sum}
		}
	}
	_ = f.Close()
	return nil
}

func (e *Executable) Valid() bool {
	info, err := e.file.Stat()
	return err == nil && digest(e.file, info) == e.digest && release.TrustedLauncher(e.file.Name())
}

// StartLauncher uses CreateProcess only while the checked file is pinned.
func (e *Executable) StartLauncher(argv, env []string, stdin *os.File) (*os.Process, error) {
	if !e.Valid() {
		return nil, os.ErrInvalid
	}
	return release.StartPinned(e.file, argv, env, stdin)
}
