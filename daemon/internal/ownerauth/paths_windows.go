//go:build windows

package ownerauth

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/felinics/memoh/v2/daemon/internal/statelock"
)

func ensureOwnerDir(serviceDir string) (string, error) {
	if err := os.MkdirAll(serviceDir, 0o700); err != nil {
		return "", fmt.Errorf("ownerauth: create service directory: %w", err)
	}
	ownerDir := filepath.Join(serviceDir, OwnerDirName)
	if _, err := os.Lstat(ownerDir); errors.Is(err, os.ErrNotExist) {
		if mkErr := os.Mkdir(ownerDir, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return "", fmt.Errorf("ownerauth: create owner directory: %w", mkErr)
		}
	} else if err != nil {
		return "", fmt.Errorf("ownerauth: inspect owner directory: %w", err)
	}
	if err := verifyPrivateDir(ownerDir); err != nil {
		return "", err
	}
	return ownerDir, nil
}

func verifyPrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("ownerauth: lstat owner directory: %w", err)
	}
	if !info.IsDir() || !statelock.PrivateToUser(dir, info) {
		return fmt.Errorf("%w: directory must be user-private", ErrPrivatePath)
	}
	return nil
}

func verifyPrivateFile(path string, info os.FileInfo) error {
	if !info.Mode().IsRegular() || !statelock.PrivateToUser(path, info) {
		return fmt.Errorf("%w: state file must be a user-private regular file", ErrPrivatePath)
	}
	return nil
}
