//go:build windows

package cliapp

import (
	"errors"
	"os"
	"path/filepath"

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
	lock, err := statelock.Acquire(stateDir)
	if errors.Is(err, statelock.ErrHeld) {
		return lockProbeHeld, 0, 0, nil
	}
	if err != nil {
		return lockProbeError, 0, 0, err
	}
	_ = lock.Release()
	return lockProbeFree, 0, 0, nil
}

func privateRuntimeFile(path string, info os.FileInfo) bool {
	return info != nil && info.Mode().IsRegular() && statelock.PrivateToUser(path, info)
}

func fileDevIno(_ os.FileInfo) (uint64, uint64, bool) {
	return 0, 0, false
}
