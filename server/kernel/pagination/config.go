package pagination

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/kernel/config"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
)

const minCursorEncryptionKeyLen = 32

// CursorKeyConfig configures the dedicated versioned AES-256-GCM keyring used to seal
// opaque pagination cursors across all domains.
type CursorKeyConfig struct {
	// KeyID identifies the active encryption key used for newly sealed cursors (defaults to "v1").
	KeyID string `json:"key_id,omitzero" doc:"Active key identifier (kid) for pagination cursor AEAD encryption (defaults to v1)"`
	// EncryptionKey is the 32+ character secret used to derive the pagination cursor AEAD subkey.
	EncryptionKey config.Secret `json:"encryption_key,omitzero" doc:"32+ char secret key used to derive AES-256-GCM subkeys for opaque pagination cursors (derived from security.secret_key when omitted)"`
	// PreviousKeys holds prior encryption secrets keyed by key_id retained for zero-downtime key rotation.
	PreviousKeys map[string]config.Secret `json:"previous_keys,omitzero" doc:"Optional prior pagination cursor encryption secrets keyed by key_id for zero-downtime key rotation"`
}

// DefaultCursorKeyConfig returns fail-closed pagination cursor keyring defaults with zero embedded secrets.
func DefaultCursorKeyConfig() CursorKeyConfig {
	return CursorKeyConfig{
		KeyID: DefaultCursorKeyID,
	}
}

// EffectiveKeyID returns the normalized active key identifier, defaulting to DefaultCursorKeyID ("v1").
func (c CursorKeyConfig) EffectiveKeyID() string {
	trimmed := strings.TrimSpace(c.KeyID)
	if trimmed == "" {
		return DefaultCursorKeyID
	}
	return trimmed
}

// IsConfigured reports whether an active pagination cursor encryption key is present.
func (c CursorKeyConfig) IsConfigured() bool {
	return !c.EncryptionKey.IsEmpty()
}

// Validate enforces structural, key-ID, and minimum-length invariants for pagination cursor keyring settings.
func (c CursorKeyConfig) Validate() error {
	return c.ValidateEnv("", true, false)
}

// ValidateEnv enforces environment-aware secret hygiene on top of structural validation.
// Outside dev environments, weak/placeholder secrets are rejected; when requireKey is true,
// an empty encryption_key is also rejected outside dev.
func (c CursorKeyConfig) ValidateEnv(env string, isDev, requireKey bool) error {
	if c.EncryptionKey.IsEmpty() {
		if len(c.PreviousKeys) > 0 {
			return errors.New("pagination: encryption_key is required when previous_keys is configured")
		}
		if !isDev && requireKey {
			return fmt.Errorf("pagination: cursor encryption_key (or security.secret_key) is required in %q environment", env)
		}
		return nil
	}

	activeKID := c.EffectiveKeyID()
	if len(activeKID) > maxCursorKeyIDLen {
		return fmt.Errorf("pagination: key_id exceeds maximum length of %d bytes", maxCursorKeyIDLen)
	}
	secret := strings.TrimSpace(c.EncryptionKey.ExposeSecret())
	if len(secret) < minCursorEncryptionKeyLen {
		return fmt.Errorf("pagination: encryption_key must be at least %d characters", minCursorEncryptionKeyLen)
	}
	if !isDev && config.IsWeakDevSecret(secret) {
		return fmt.Errorf("pagination: encryption_key must not use a dev or placeholder value in %q environment", env)
	}

	prev, err := c.validatePreviousKeys(env, isDev, activeKID)
	if err != nil {
		return err
	}
	if _, err := kcrypto.NewKeyringFromSecret(activeKID, secret, prev); err != nil {
		return fmt.Errorf("pagination: invalid cursor keyring configuration: %w", err)
	}
	return nil
}

// BuildKeyring constructs a versioned *crypto.Keyring from c.
// Returns (nil, nil) when neither EncryptionKey nor PreviousKeys is configured.
func (c CursorKeyConfig) BuildKeyring() (*kcrypto.Keyring, error) {
	if c.EncryptionKey.IsEmpty() && len(c.PreviousKeys) == 0 {
		return nil, nil //nolint:nilnil // Unconfigured optional keyring intentionally resolves to nil.
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	activeKID := c.EffectiveKeyID()
	secret := strings.TrimSpace(c.EncryptionKey.ExposeSecret())
	var prev map[string]string
	if len(c.PreviousKeys) > 0 {
		prev = make(map[string]string, len(c.PreviousKeys))
		for _, rawKID := range slices.Sorted(maps.Keys(c.PreviousKeys)) {
			prev[strings.TrimSpace(rawKID)] = strings.TrimSpace(c.PreviousKeys[rawKID].ExposeSecret())
		}
	}
	return kcrypto.NewKeyringFromSecret(activeKID, secret, prev)
}

// BuildSealer constructs a *Sealer backed by c.BuildKeyring().
// Returns (nil, nil) when neither EncryptionKey nor PreviousKeys is configured.
func (c CursorKeyConfig) BuildSealer() (*Sealer, error) {
	kr, err := c.BuildKeyring()
	if err != nil {
		return nil, err
	}
	if kr == nil {
		return nil, nil //nolint:nilnil // Unconfigured optional keyring intentionally resolves to a nil sealer.
	}
	return NewSealer(kr)
}

func (c CursorKeyConfig) validatePreviousKeys(env string, isDev bool, activeKID string) (map[string]string, error) {
	if len(c.PreviousKeys) == 0 {
		return map[string]string{}, nil
	}
	prev := make(map[string]string, len(c.PreviousKeys))
	for _, rawKID := range slices.Sorted(maps.Keys(c.PreviousKeys)) {
		kid := strings.TrimSpace(rawKID)
		if kid == "" {
			return nil, errors.New("pagination: previous_keys key id must not be empty")
		}
		if len(kid) > maxCursorKeyIDLen {
			return nil, fmt.Errorf("pagination: previous_keys[%q] key id exceeds maximum length of %d bytes", kid, maxCursorKeyIDLen)
		}
		if kid == activeKID {
			return nil, fmt.Errorf("pagination: previous_keys must not reuse active key_id %q", activeKID)
		}
		if _, dup := prev[kid]; dup {
			return nil, fmt.Errorf("pagination: previous_keys contains duplicate key id %q", kid)
		}
		secret := strings.TrimSpace(c.PreviousKeys[rawKID].ExposeSecret())
		if len(secret) < minCursorEncryptionKeyLen {
			return nil, fmt.Errorf("pagination: previous_keys[%q] must be at least %d characters", kid, minCursorEncryptionKeyLen)
		}
		if !isDev && config.IsWeakDevSecret(secret) {
			return nil, fmt.Errorf("pagination: previous_keys[%q] must not use a dev or placeholder value in %q environment", kid, env)
		}
		prev[kid] = secret
	}
	return prev, nil
}
