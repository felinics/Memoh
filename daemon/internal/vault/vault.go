// Package vault stores a daemon credential under its exact connection target.
// The connector origin must come from local flags, never an API response,
// profile or redirect. Redemption supplies the newly assigned public workspace ID.
package vault

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

const maxSecret = 256

var (
	ErrUnavailable = errors.New("local credential store unavailable")
	ErrNotFound    = errors.New("machine is not paired with this workspace and connector")
	ErrExists      = errors.New("machine is already paired; revoke the old credential and unpair locally before pairing again")
	ErrInvalid     = errors.New("invalid machine credential or target")
)

// Target scopes one entry independently of the selected project and state directory.
type Target struct{ key string }

func NewTarget(origin, workspace string) (Target, error) {
	prefix, _, err := typeid.ParseAny(workspace)
	if err != nil || prefix != "wks" || origin == "" {
		return Target{}, ErrInvalid
	}
	digest := sha256.Sum256([]byte("memoh.workspace.v1\x00" + origin + "\x00" + workspace))
	return Target{key: hex.EncodeToString(digest[:])}, nil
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

// CheckAvailable tests the local store before spending a one-time token.
// The server allocates the workspace ID during redemption, so Store must
// atomically refuse an existing item rather than overwrite a pairing.
func CheckAvailable(ctx context.Context) error {
	return available(ctx)
}

func (t Target) Store(ctx context.Context, token string) error {
	if t.key == "" || !Valid(token) {
		return ErrInvalid
	}
	secret := []byte(token)
	defer clear(secret)
	return put(ctx, t.key, secret)
}

func (t Target) Load(ctx context.Context) (string, error) {
	if t.key == "" {
		return "", ErrInvalid
	}
	secret, err := get(ctx, t.key)
	defer clear(secret)
	if err != nil {
		return "", err
	}
	token := string(secret)
	if !Valid(token) {
		return "", ErrInvalid
	}
	return token, nil
}

// Remove only affects this host. It cannot revoke a server credential.
func (t Target) Remove(ctx context.Context) error {
	if t.key == "" {
		return ErrInvalid
	}
	return remove(ctx, t.key)
}

// Valid rejects setup tokens and other bearer kinds before use or storage.
func Valid(secret string) bool {
	if len(secret) > maxSecret {
		return false
	}
	prefix, ok := crypto.VerifyStructuredTokenCRC32(secret)
	return ok && strings.HasPrefix(prefix, "mc_wk_")
}
