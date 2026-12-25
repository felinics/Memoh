package bootstrap

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/iam"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

const (
	// TransportModeStrictTLS enforces HTTPS URLs, TLS-required PostgreSQL and Redis connections,
	// and Secure cookies outside development environments.
	TransportModeStrictTLS = "strict_tls"
	// TransportModePrivateNetwork permits plain HTTP URLs and non-TLS private/container PostgreSQL
	// and Redis connections even in non-dev environments while still enforcing strong secrets and
	// disabling public gRPC reflection outside development environments.
	TransportModePrivateNetwork = "private_network"

	minSecuritySecretKeyLen          = 32
	defaultWorkspaceKeyID            = "v1"
	maxWorkspaceKeyIDLen             = 32
	hkdfDomainIAMTOTPKey             = "bootstrap.iam.totp_encryption_key.v1"
	hkdfDomainIAMOTPPepper           = "bootstrap.iam.otp_pepper.v1"
	hkdfDomainPaginationCursorKey    = "bootstrap.pagination.cursor_encryption_key.v1"
	hkdfDomainLLMRequestsProviderKey = "bootstrap.llmrequests.provider_key.v1"
	hkdfDomainWorkspaceProcessRefKey = "bootstrap.workspace.process_ref_key.v1"
)

// WorkspaceKeyConfig configures the dedicated versioned AES-256-GCM keyring used to seal
// opaque workspace process references independently of pagination cursors.
type WorkspaceKeyConfig struct {
	// KeyID identifies the active encryption key used for newly sealed process references (defaults to "v1").
	KeyID string `json:"key_id,omitzero" doc:"Active key identifier (kid) for workspace process reference AEAD encryption (defaults to v1)"`
	// EncryptionKey is the 32+ character secret used to derive the workspace process reference AEAD subkey.
	EncryptionKey config.Secret `json:"encryption_key,omitzero" doc:"32+ char secret key used to derive AES-256-GCM subkeys for workspace process references (derived from security.secret_key when omitted)"`
	// PreviousKeys holds prior encryption secrets keyed by key_id retained for zero-downtime key rotation.
	PreviousKeys map[string]config.Secret `json:"previous_keys,omitzero" doc:"Optional prior workspace process reference encryption secrets keyed by key_id for zero-downtime key rotation"`
}

// SecurityConfig decouples master-secret HKDF sub-key derivation and transport TLS policy from Env labels.
type SecurityConfig struct {
	// SecretKey is an optional 32+ character master secret from which omitted domain sub-keys
	// (iam.totp_encryption_key, iam.otp_pepper, security.pagination_cursor.encryption_key,
	// security.workspace_process_ref.encryption_key, and llm_requests.secret_encryption_key)
	// are deterministically derived via HKDF-SHA256.
	SecretKey config.Secret `json:"secret_key,omitzero" doc:"Optional 32+ char master secret used to derive omitted domain sub-keys via HKDF-SHA256 (explicit sub-keys take precedence)"`
	// TransportMode controls whether TLS/HTTPS transport checks are strictly enforced (strict_tls)
	// or relaxed for trusted private/LAN/container networks (private_network).
	TransportMode string `json:"transport_mode,omitzero" schema:"enum=strict_tls|private_network" doc:"Transport TLS policy: strict_tls (enforce HTTPS/TLS outside dev) or private_network (permit plain HTTP/LAN/container transport while still enforcing strong secrets)"`
	// PaginationCursor configures the AEAD keyring used to seal and open opaque keyset pagination tokens.
	// When omitted, a dedicated sub-key is derived via HKDF-SHA256 from SecretKey.
	PaginationCursor pagination.CursorKeyConfig `json:"pagination_cursor,omitzero" doc:"Dedicated AEAD keyring for keyset pagination cursor tokens (derived from security.secret_key when omitted)"`
	// WorkspaceProcessRef configures the dedicated AEAD keyring used to seal opaque workspace process references.
	// When omitted, a dedicated sub-key is derived via HKDF-SHA256 from SecretKey.
	WorkspaceProcessRef WorkspaceKeyConfig `json:"workspace_process_ref,omitzero" doc:"Dedicated AEAD keyring for workspace process references (derived from security.secret_key when omitted)"`
}

// DefaultWorkspaceKeyConfig returns fail-closed workspace keyring defaults with zero embedded secrets.
func DefaultWorkspaceKeyConfig() WorkspaceKeyConfig {
	return WorkspaceKeyConfig{KeyID: defaultWorkspaceKeyID}
}

// EffectiveKeyID returns the normalized active key identifier, defaulting to "v1".
func (c WorkspaceKeyConfig) EffectiveKeyID() string {
	trimmed := strings.TrimSpace(c.KeyID)
	if trimmed == "" {
		return defaultWorkspaceKeyID
	}
	return trimmed
}

// IsConfigured reports whether an active workspace encryption key is present.
func (c WorkspaceKeyConfig) IsConfigured() bool {
	return !c.EncryptionKey.IsEmpty()
}

// Validate enforces structural, key-ID, and minimum-length invariants for workspace keyring settings.
func (c WorkspaceKeyConfig) Validate() error {
	return c.ValidateEnv("", true)
}

// ValidateEnv enforces environment-aware secret hygiene when workspace process reference keys are configured.
func (c WorkspaceKeyConfig) ValidateEnv(env string, isDev bool) error {
	if c.EncryptionKey.IsEmpty() {
		if len(c.PreviousKeys) > 0 {
			return errors.New("security.workspace_process_ref: encryption_key is required when previous_keys is configured")
		}
		return nil
	}
	activeKID := c.EffectiveKeyID()
	if len(activeKID) > maxWorkspaceKeyIDLen {
		return fmt.Errorf("security.workspace_process_ref: key_id exceeds maximum length of %d bytes", maxWorkspaceKeyIDLen)
	}
	secret := strings.TrimSpace(c.EncryptionKey.ExposeSecret())
	if len(secret) < minSecuritySecretKeyLen {
		return fmt.Errorf("security.workspace_process_ref: encryption_key must be at least %d characters", minSecuritySecretKeyLen)
	}
	if !isDev && config.IsWeakDevSecret(secret) {
		return fmt.Errorf("security.workspace_process_ref: encryption_key must not use a dev or placeholder value in %q environment", env)
	}
	prev, err := c.validatePreviousKeys(env, isDev, activeKID)
	if err != nil {
		return err
	}
	if _, err := crypto.NewKeyringFromSecret(activeKID, secret, prev); err != nil {
		return fmt.Errorf("security.workspace_process_ref: invalid keyring configuration: %w", err)
	}
	return nil
}

// BuildKeyring constructs a versioned *crypto.Keyring from c, returning (nil, nil) when unconfigured.
func (c WorkspaceKeyConfig) BuildKeyring() (*crypto.Keyring, error) {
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
	return crypto.NewKeyringFromSecret(activeKID, secret, prev)
}

func (c WorkspaceKeyConfig) validatePreviousKeys(env string, isDev bool, activeKID string) (map[string]string, error) {
	if len(c.PreviousKeys) == 0 {
		return map[string]string{}, nil
	}
	prev := make(map[string]string, len(c.PreviousKeys))
	for _, rawKID := range slices.Sorted(maps.Keys(c.PreviousKeys)) {
		kid := strings.TrimSpace(rawKID)
		if kid == "" {
			return nil, errors.New("security.workspace_process_ref: previous_keys key id must not be empty")
		}
		if len(kid) > maxWorkspaceKeyIDLen {
			return nil, fmt.Errorf("security.workspace_process_ref: previous_keys[%q] key id exceeds maximum length of %d bytes", kid, maxWorkspaceKeyIDLen)
		}
		if kid == activeKID {
			return nil, fmt.Errorf("security.workspace_process_ref: previous_keys must not reuse active key_id %q", activeKID)
		}
		if _, dup := prev[kid]; dup {
			return nil, fmt.Errorf("security.workspace_process_ref: previous_keys contains duplicate key id %q", kid)
		}
		secret := strings.TrimSpace(c.PreviousKeys[rawKID].ExposeSecret())
		if len(secret) < minSecuritySecretKeyLen {
			return nil, fmt.Errorf("security.workspace_process_ref: previous_keys[%q] must be at least %d characters", kid, minSecuritySecretKeyLen)
		}
		if !isDev && config.IsWeakDevSecret(secret) {
			return nil, fmt.Errorf("security.workspace_process_ref: previous_keys[%q] must not use a dev or placeholder value in %q environment", kid, env)
		}
		prev[kid] = secret
	}
	return prev, nil
}

// DefaultSecurityConfig returns fail-closed transport security defaults (strict_tls, no embedded secret).
func DefaultSecurityConfig() SecurityConfig {
	return SecurityConfig{
		TransportMode:       TransportModeStrictTLS,
		PaginationCursor:    pagination.DefaultCursorKeyConfig(),
		WorkspaceProcessRef: DefaultWorkspaceKeyConfig(),
	}
}

// EffectiveTransportMode returns the normalized transport mode, defaulting to TransportModeStrictTLS when unset.
func (c SecurityConfig) EffectiveTransportMode() string {
	trimmed := strings.ToLower(strings.TrimSpace(c.TransportMode))
	if trimmed == "" {
		return TransportModeStrictTLS
	}
	return trimmed
}

// IsPrivateNetwork reports whether c explicitly selects private_network transport mode.
func (c SecurityConfig) IsPrivateNetwork() bool {
	return c.EffectiveTransportMode() == TransportModePrivateNetwork
}

// ValidateEnv enforces transport_mode enum validity and master secret entropy/hygiene rules.
// Weak or placeholder secret_key values are always rejected when !isDev (never relaxed by private_network).
func (c SecurityConfig) ValidateEnv(env string, isDev bool) error {
	var errs []error
	mode := c.EffectiveTransportMode()
	if mode != TransportModeStrictTLS && mode != TransportModePrivateNetwork {
		errs = append(errs, fmt.Errorf("security.transport_mode %q must be %q or %q", c.TransportMode, TransportModeStrictTLS, TransportModePrivateNetwork))
	}
	if !c.SecretKey.IsEmpty() {
		raw := strings.TrimSpace(c.SecretKey.ExposeSecret())
		if len(raw) < minSecuritySecretKeyLen {
			errs = append(errs, fmt.Errorf("security.secret_key must be at least %d characters", minSecuritySecretKeyLen))
		}
		if !isDev && config.IsWeakDevSecret(raw) {
			errs = append(errs, fmt.Errorf("security.secret_key must not use a dev or placeholder value in %q environment", env))
		}
	}
	return errors.Join(errs...)
}

func deriveBaseSecuritySubkeys(
	sec SecurityConfig,
	iamCfg iam.Config,
) (SecurityConfig, iam.Config, []string, error) {
	if sec.SecretKey.IsEmpty() {
		return sec, iamCfg, nil, nil
	}
	master := strings.TrimSpace(sec.SecretKey.ExposeSecret())
	if len(master) < minSecuritySecretKeyLen {
		// Short keys are rejected by SecurityConfig.ValidateEnv instead of deriving sub-keys.
		return sec, iamCfg, nil, nil
	}
	derivedNames := make([]string, 0, 3)
	if iamCfg.TOTPEncryptionKey.IsEmpty() && len(iamCfg.PreviousTOTPKeys) == 0 {
		if err := deriveSubkeyInto(master, hkdfDomainIAMTOTPKey, "iam.totp_encryption_key", &iamCfg.TOTPEncryptionKey, &derivedNames); err != nil {
			return sec, iamCfg, nil, err
		}
	}
	if iamCfg.OTPPepper.IsEmpty() {
		if err := deriveSubkeyInto(master, hkdfDomainIAMOTPPepper, "iam.otp_pepper", &iamCfg.OTPPepper, &derivedNames); err != nil {
			return sec, iamCfg, nil, err
		}
	}
	if !sec.PaginationCursor.IsConfigured() && len(sec.PaginationCursor.PreviousKeys) == 0 {
		sec.PaginationCursor.KeyID = sec.PaginationCursor.EffectiveKeyID()
		if err := deriveSubkeyInto(master, hkdfDomainPaginationCursorKey, "security.pagination_cursor.encryption_key", &sec.PaginationCursor.EncryptionKey, &derivedNames); err != nil {
			return sec, iamCfg, nil, err
		}
	}
	return sec, iamCfg, derivedNames, nil
}

func deriveSecuritySubkeys(
	sec SecurityConfig,
	iamCfg iam.Config,
	llmCfg agentsession.Config,
) (SecurityConfig, iam.Config, agentsession.Config, []string, error) {
	sec, iamCfg, derivedNames, err := deriveBaseSecuritySubkeys(sec, iamCfg)
	if err != nil {
		return sec, iamCfg, llmCfg, nil, err
	}
	sec, wsDerived, err := deriveWorkspaceProcessRefKey(sec)
	if err != nil {
		return sec, iamCfg, llmCfg, nil, err
	}
	derivedNames = append(derivedNames, wsDerived...)
	llmCfg, llmDerived, err := deriveLLMRequestsSecretKey(sec, llmCfg)
	if err != nil {
		return sec, iamCfg, llmCfg, nil, err
	}
	derivedNames = append(derivedNames, llmDerived...)
	return sec, iamCfg, llmCfg, derivedNames, nil
}

func deriveWorkspaceProcessRefKey(sec SecurityConfig) (SecurityConfig, []string, error) {
	if sec.SecretKey.IsEmpty() {
		return sec, nil, nil
	}
	master := strings.TrimSpace(sec.SecretKey.ExposeSecret())
	if len(master) < minSecuritySecretKeyLen {
		return sec, nil, nil
	}
	derivedNames := make([]string, 0, 1)
	if !sec.WorkspaceProcessRef.IsConfigured() && len(sec.WorkspaceProcessRef.PreviousKeys) == 0 {
		sec.WorkspaceProcessRef.KeyID = sec.WorkspaceProcessRef.EffectiveKeyID()
		if err := deriveSubkeyInto(master, hkdfDomainWorkspaceProcessRefKey, "security.workspace_process_ref.encryption_key", &sec.WorkspaceProcessRef.EncryptionKey, &derivedNames); err != nil {
			return sec, nil, err
		}
	}
	return sec, derivedNames, nil
}

func deriveLLMRequestsSecretKey(sec SecurityConfig, llmCfg agentsession.Config) (agentsession.Config, []string, error) {
	if sec.SecretKey.IsEmpty() {
		return llmCfg, nil, nil
	}
	master := strings.TrimSpace(sec.SecretKey.ExposeSecret())
	if len(master) < minSecuritySecretKeyLen {
		// Short keys are rejected by SecurityConfig.ValidateEnv instead of deriving sub-keys.
		return llmCfg, nil, nil
	}
	derivedNames := make([]string, 0, 1)
	if llmCfg.SecretEncryptionKey.IsEmpty() && len(llmCfg.PreviousSecretEncryptionKeys) == 0 {
		if err := deriveSubkeyInto(master, hkdfDomainLLMRequestsProviderKey, "llm_requests.secret_encryption_key", &llmCfg.SecretEncryptionKey, &derivedNames); err != nil {
			return llmCfg, nil, err
		}
	}
	return llmCfg, derivedNames, nil
}

func deriveSubkeyInto(master, hkdfDomain, fieldName string, dst *config.Secret, derivedNames *[]string) error {
	derived, err := crypto.DeriveSubkeyString(master, hkdfDomain)
	if err != nil {
		return fmt.Errorf("bootstrap: derive %s: %w", fieldName, err)
	}
	*dst = config.NewSecret(derived)
	*derivedNames = append(*derivedNames, fieldName)
	return nil
}

func logDerivedSecurityKeys(logger *slog.Logger, component string, derivedKeys []string) {
	if logger == nil || len(derivedKeys) == 0 {
		return
	}
	logger.Info("bootstrap_security_subkeys_derived",
		slog.String("component", component),
		slog.String("derivation_algorithm", "hkdf_sha256"),
		slog.String("derived_key_names", strings.Join(derivedKeys, ",")),
	)
}
