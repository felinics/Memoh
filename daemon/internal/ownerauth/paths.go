package ownerauth

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// OwnerDirName is the private owner auth subdirectory under the daemon service directory.
	OwnerDirName = "owner"
	// StateFileName is the durable JSON state and logout tombstone filename inside OwnerDirName.
	StateFileName = "state.json"
	// LockFileName is the cross-platform exclusive daemon lock filename inside OwnerDirName.
	LockFileName = "daemon.lock"
)

// OwnerDir returns <serviceDir>/owner.
func OwnerDir(serviceDir string) string {
	return filepath.Join(serviceDir, OwnerDirName)
}

// StateFilePath returns <serviceDir>/owner/state.json.
func StateFilePath(serviceDir string) string {
	return filepath.Join(serviceDir, OwnerDirName, StateFileName)
}

// LockFilePath returns <serviceDir>/owner/daemon.lock.
func LockFilePath(serviceDir string) string {
	return filepath.Join(serviceDir, OwnerDirName, LockFileName)
}

func openOwnerRoot(serviceDir string) (*os.Root, string, error) {
	if strings.TrimSpace(serviceDir) == "" {
		return nil, "", fmt.Errorf("%w: empty service directory", ErrPrivatePath)
	}
	absServiceDir, err := filepath.Abs(serviceDir)
	if err != nil {
		return nil, "", fmt.Errorf("ownerauth: resolve service directory: %w", err)
	}
	ownerDir, err := ensureOwnerDir(absServiceDir)
	if err != nil {
		return nil, "", err
	}
	root, err := os.OpenRoot(ownerDir)
	if err != nil {
		return nil, "", fmt.Errorf("ownerauth: open owner directory: %w", err)
	}
	return root, ownerDir, nil
}
