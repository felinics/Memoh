//go:build linux || darwin

package ownerauth

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/felinics/memoh/v2/daemon/internal/statelock"
)

func ensureOwnerDir(serviceDir string) (string, error) {
	if err := ensureDirExists(serviceDir); err != nil {
		return "", err
	}
	ownerDir := filepath.Join(serviceDir, OwnerDirName)
	if _, err := os.Lstat(ownerDir); errors.Is(err, os.ErrNotExist) {
		if mkErr := os.Mkdir(ownerDir, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return "", fmt.Errorf("ownerauth: create owner directory: %w", mkErr)
		}
		if chmodErr := os.Chmod(ownerDir, 0o700); chmodErr != nil { //nolint:gosec // G302: private directory requires owner execute bit 0700.
			return "", fmt.Errorf("ownerauth: chmod owner directory: %w", chmodErr)
		}
	} else if err != nil {
		return "", fmt.Errorf("ownerauth: inspect owner directory: %w", err)
	}
	if err := verifyPrivateDir(ownerDir); err != nil {
		return "", err
	}
	return ownerDir, nil
}

func ensureDirExists(dir string) error {
	if _, err := os.Stat(dir); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("ownerauth: inspect service directory: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("ownerauth: create service directory: %w", err)
	}
	return nil
}

func verifyPrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("ownerauth: lstat owner directory: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 || !statelock.PrivateToUser(dir, info) {
		return fmt.Errorf("%w: directory must be user-private 0700", ErrPrivatePath)
	}
	return nil
}

func verifyPrivateFile(path string, info os.FileInfo) error {
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !statelock.PrivateToUser(path, info) {
		return fmt.Errorf("%w: state file must be user-private 0600 regular file", ErrPrivatePath)
	}
	return nil
}
