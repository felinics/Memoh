package bootstrap

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"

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

	minSecuritySecretKeyLen       = 32
	hkdfDomainIAMTOTPKey          = "bootstrap.iam.totp_encryption_key.v1"
	hkdfDomainIAMOTPPepper        = "bootstrap.iam.otp_pepper.v1"
	hkdfDomainPaginationCursorKey = "bootstrap.pagination.cursor_encryption_key.v1"
)

// SecurityConfig decouples master-secret HKDF sub-key derivation and transport TLS policy from Env labels.
type SecurityConfig struct {
	// SecretKey is an optional 32+ character master secret from which omitted domain sub-keys
	// (such as iam.totp_encryption_key, iam.otp_pepper, and security.pagination_cursor.encryption_key)
	// are deterministically derived via HKDF-SHA256.
	SecretKey config.Secret `json:"secret_key,omitzero" doc:"Optional 32+ char master secret used to derive omitted domain sub-keys via HKDF-SHA256 (explicit sub-keys take precedence)"`
	// TransportMode controls whether TLS/HTTPS transport checks are strictly enforced (strict_tls)
	// or relaxed for trusted private/LAN/container networks (private_network).
	TransportMode string `json:"transport_mode,omitzero" schema:"enum=strict_tls|private_network" doc:"Transport TLS policy: strict_tls (enforce HTTPS/TLS outside dev) or private_network (permit plain HTTP/LAN/container transport while still enforcing strong secrets)"`
	// PaginationCursor configures the AEAD keyring used to seal and open opaque keyset pagination tokens.
	// When omitted, a dedicated sub-key is derived via HKDF-SHA256 from SecretKey.
	PaginationCursor pagination.CursorKeyConfig `json:"pagination_cursor,omitzero" doc:"Dedicated AEAD keyring for keyset pagination cursor tokens (derived from security.secret_key when omitted)"`
}

// DefaultSecurityConfig returns fail-closed transport security defaults (strict_tls, no embedded secret).
func DefaultSecurityConfig() SecurityConfig {
	return SecurityConfig{
		TransportMode:    TransportModeStrictTLS,
		PaginationCursor: pagination.DefaultCursorKeyConfig(),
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

func deriveSecuritySubkeys(sec SecurityConfig, iamCfg iam.Config) (SecurityConfig, iam.Config, []string, error) {
	if sec.SecretKey.IsEmpty() {
		return sec, iamCfg, nil, nil
	}
	master := strings.TrimSpace(sec.SecretKey.ExposeSecret())
	if len(master) < minSecuritySecretKeyLen {
		// Short keys are rejected by SecurityConfig.ValidateEnv instead of deriving sub-keys.
		return sec, iamCfg, nil, nil
	}
	var derivedNames []string
	if iamCfg.TOTPEncryptionKey.IsEmpty() && len(iamCfg.PreviousTOTPKeys) == 0 {
		derived, err := crypto.DeriveSubkeyString(master, hkdfDomainIAMTOTPKey)
		if err != nil {
			return sec, iamCfg, nil, fmt.Errorf("bootstrap: derive iam.totp_encryption_key: %w", err)
		}
		iamCfg.TOTPEncryptionKey = config.NewSecret(derived)
		derivedNames = append(derivedNames, "iam.totp_encryption_key")
	}
	if iamCfg.OTPPepper.IsEmpty() {
		derived, err := crypto.DeriveSubkeyString(master, hkdfDomainIAMOTPPepper)
		if err != nil {
			return sec, iamCfg, nil, fmt.Errorf("bootstrap: derive iam.otp_pepper: %w", err)
		}
		iamCfg.OTPPepper = config.NewSecret(derived)
		derivedNames = append(derivedNames, "iam.otp_pepper")
	}
	if !sec.PaginationCursor.IsConfigured() && len(sec.PaginationCursor.PreviousKeys) == 0 {
		derived, err := crypto.DeriveSubkeyString(master, hkdfDomainPaginationCursorKey)
		if err != nil {
			return sec, iamCfg, nil, fmt.Errorf("bootstrap: derive security.pagination_cursor.encryption_key: %w", err)
		}
		sec.PaginationCursor.KeyID = sec.PaginationCursor.EffectiveKeyID()
		sec.PaginationCursor.EncryptionKey = config.NewSecret(derived)
		derivedNames = append(derivedNames, "security.pagination_cursor.encryption_key")
	}
	return sec, iamCfg, derivedNames, nil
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
