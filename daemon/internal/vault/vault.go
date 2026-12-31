// Package vault defines the legacy local credential directory boundary for
// filesystem exclusion and provides zero-read cleanup of legacy machine
// credential entries. It does not store, load, validate, or enumerate static
// machine credentials.
package vault

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

const (
	// PrivateDirMode is the required permission mode for the legacy private credential directory on POSIX.
	PrivateDirMode fs.FileMode = 0o700
	// PrivateFileMode is the required permission mode for legacy credential files on POSIX.
	PrivateFileMode fs.FileMode = 0o600

	keySize = sha256.Size * 2
)

var (
	ErrUnavailable = errors.New("local legacy credential storage unavailable")
	ErrInvalid     = errors.New("invalid legacy credential target")
)

// PurgeResult reports the outcome of a legacy credential purge without reading
// or returning any secret bytes.
type PurgeResult struct {
	Removed bool
}

// FileDirectory identifies the private directory that must remain inaccessible
// through workspace file operations. Linux and macOS store credentials in local
// private files; platforms using an OS-managed store have no such directory.
func FileDirectory() (string, error) {
	switch runtime.GOOS {
	case "linux":
		base := os.Getenv("XDG_STATE_HOME")
		if base == "" {
			home, err := os.UserHomeDir()
			if err != nil || !validBase(home) {
				return "", ErrUnavailable
			}
			base = filepath.Join(home, ".local", "state")
		}
		if !validBase(base) {
			return "", ErrUnavailable
		}
		return filepath.Join(base, "memoh", "credentials"), nil
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil || !validBase(home) {
			return "", ErrUnavailable
		}
		configDir, err := os.UserConfigDir()
		if err != nil || !validBase(configDir) {
			return "", ErrUnavailable
		}
		return filepath.Join(configDir, "memoh", "credentials"), nil
	default:
		return "", nil
	}
}

func validBase(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && path != "/"
}

// PurgeLegacyTarget deletes the exact legacy machine credential slot for the
// given connector origin and workspace ID without opening, reading, or parsing
// any secret bytes. Missing directories or targets return Removed=false, nil.
// Unsafe paths, symlinks, ownership, or permissions fail closed without
// modifying or recursively deleting any files.
func PurgeLegacyTarget(ctx context.Context, origin, workspaceID string) (PurgeResult, error) {
	key, err := legacyTargetKey(origin, workspaceID)
	if err != nil {
		return PurgeResult{}, err
	}
	if ctx == nil || ctx.Err() != nil {
		return PurgeResult{}, ErrUnavailable
	}
	return purgeLegacyKey(ctx, key)
}

func legacyTargetKey(origin, workspaceID string) (string, error) {
	prefix, _, err := typeid.ParseAny(workspaceID)
	if err != nil || prefix != "wks" || !validOrigin(origin) {
		return "", ErrInvalid
	}
	digest := sha256.Sum256([]byte("memoh.workspace.v1\x00" + origin + "\x00" + workspaceID))
	return hex.EncodeToString(digest[:]), nil
}

func validOrigin(origin string) bool {
	if origin == "" || strings.TrimSpace(origin) != origin {
		return false
	}
	for i := range len(origin) {
		if b := origin[i]; b < 0x20 || b == 0x7f {
			return false
		}
	}
	return true
}

func isHex64(s string) bool {
	if len(s) != keySize {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
