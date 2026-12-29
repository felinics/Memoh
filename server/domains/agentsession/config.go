// Package agentsession owns session history, turn execution, isolated wakeups and tenant LLM providers.
package agentsession

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

const (
	defaultRequestTimeout        = 60 * time.Second
	defaultResponseHeaderTimeout = 60 * time.Second
	defaultStreamIdleTimeout     = 120 * time.Second
	defaultSecretKeyID           = "v1"
	minSecretEncryptionKeyLen    = 32
)

// ValidateOptions parameterizes environment-aware startup validation for Config.
type ValidateOptions struct {
	// IsDev indicates a local development or test environment (relaxes weak-secret checks only).
	IsDev bool
	// AllowPrivateHTTP permits non-HTTPS or private-network custom base URLs when explicitly opted in.
	AllowPrivateHTTP bool
}

// Config defines provider settings loaded from the "llm_requests" configuration section.
type Config struct {
	// DefaultPageSize bounds default page size for ListProviders queries (0 uses default 50).
	DefaultPageSize int32 `json:"default_page_size,omitzero" doc:"Default page size for tenant LLM provider list queries (0 uses default 50)"`
	// MaxPageSize bounds maximum page size for ListProviders queries (0 uses default 200; must be < math.MaxInt32 to reserve one pagination lookahead row).
	MaxPageSize int32 `json:"max_page_size,omitzero" doc:"Maximum page size for tenant LLM provider list queries (0 uses default 200)"`
	// SecretEncryptionKey is a 32+ char key used to derive AES-256-GCM subkeys encrypting provider API keys at rest.
	// Derived automatically via HKDF-SHA256 from security.secret_key when omitted.
	SecretEncryptionKey config.Secret `json:"secret_encryption_key,omitzero" doc:"32+ char secret key used to encrypt LLM provider API keys at rest (derived from security.secret_key when omitted)"`
	// SecretEncryptionKeyID identifies the active key version (kid) used when sealing new provider secrets (empty uses default v1).
	SecretEncryptionKeyID string `json:"secret_encryption_key_id,omitzero" doc:"Active key identifier (kid) for LLM provider secret AEAD encryption (empty uses default v1)"`
	// PreviousSecretEncryptionKeys maps prior key IDs to previous secrets for zero-downtime key rotation.
	PreviousSecretEncryptionKeys map[string]config.Secret `json:"previous_secret_encryption_keys,omitzero" doc:"Optional prior LLM provider secret encryption keys keyed by kid for zero-downtime key rotation"`
	// RequestTimeout bounds probes and catalog requests. Error bodies use the smaller of this and StreamIdleTimeout.
	RequestTimeout time.Duration `json:"request_timeout,omitzero" doc:"Total timeout for probes and catalog requests; each inference error body has a total budget of the smaller of this and stream_idle_timeout (0 uses default 60s)"`
	// ResponseHeaderTimeout covers upload through final response headers, not the first SSE event or stream duration.
	ResponseHeaderTimeout time.Duration `json:"response_header_timeout,omitzero" doc:"Shared upload and response header timeout from first connection acquisition to final response headers, excluding the SSE stream (0 uses default 60s)"`
	// StreamIdleTimeout bounds maximum silence between consecutive body chunks on streaming SSE LLM requests (0 uses default 120s).
	StreamIdleTimeout time.Duration `json:"stream_idle_timeout,omitzero" doc:"Maximum idle timeout between consecutive streaming SSE body reads (0 uses default 120s)"`
	// AllowInsecureCustomBaseURL permits HTTP and loopback/private custom provider base URLs for local dev proxies.
	// Must remain false in strict_tls non-dev deployments.
	AllowInsecureCustomBaseURL bool `json:"allow_insecure_custom_base_url,omitzero" doc:"Allow HTTP or loopback/private custom LLM base_url values for local development proxies (must be false in strict_tls non-dev environments)"`
	// WakeupMaxAttempts sets the total attempt budget for new session wakeup jobs.
	WakeupMaxAttempts int `json:"wakeup_max_attempts,omitzero" schema:"range=0..8" doc:"Total attempts per new wakeup job including the first (1..8; 0 leaves this unset). Defaults to 5 if neither setting is supplied. A positive value must match any explicit agent_worker.wakeup_max_attempts when the worker is enabled or standalone."`
}

// DefaultConfig returns fail-closed defaults for provider management and model requests.
func DefaultConfig() Config {
	return Config{
		DefaultPageSize:            pagination.DefaultPageSize,
		MaxPageSize:                pagination.MaxPageSize,
		SecretEncryptionKeyID:      defaultSecretKeyID,
		RequestTimeout:             defaultRequestTimeout,
		ResponseHeaderTimeout:      defaultResponseHeaderTimeout,
		StreamIdleTimeout:          defaultStreamIdleTimeout,
		AllowInsecureCustomBaseURL: false,
	}
}

// Resolve fills unset operational defaults without mutating explicit overrides.
func (c Config) Resolve() Config {
	d := DefaultConfig()
	if c.DefaultPageSize == 0 {
		c.DefaultPageSize = d.DefaultPageSize
	}
	if c.MaxPageSize == 0 {
		c.MaxPageSize = d.MaxPageSize
	}
	if strings.TrimSpace(c.SecretEncryptionKeyID) == "" {
		c.SecretEncryptionKeyID = d.SecretEncryptionKeyID
	}
	if c.RequestTimeout == 0 {
		c.RequestTimeout = d.RequestTimeout
	}
	if c.ResponseHeaderTimeout == 0 {
		c.ResponseHeaderTimeout = d.ResponseHeaderTimeout
	}
	if c.StreamIdleTimeout == 0 {
		c.StreamIdleTimeout = d.StreamIdleTimeout
	}
	return c
}

// Validate checks provider settings using permissive dev secret hygiene.
func (c Config) Validate() error {
	return c.ValidateWithOptions(ValidateOptions{IsDev: true, AllowPrivateHTTP: true})
}

// ValidateWithOptions enforces startup invariants including key rotation hygiene and SSRF/TLS policy.
func (c Config) ValidateWithOptions(opts ValidateOptions) error {
	r := c.Resolve()
	var errs []error
	if r.DefaultPageSize <= 0 || r.MaxPageSize <= 0 || r.DefaultPageSize > r.MaxPageSize {
		errs = append(errs, errors.New("llm_requests: default_page_size and max_page_size must be positive with default_page_size <= max_page_size"))
	}
	if r.MaxPageSize == math.MaxInt32 {
		errs = append(errs, fmt.Errorf("llm_requests: max_page_size must be less than %d to reserve one pagination lookahead row", math.MaxInt32))
	}
	if r.RequestTimeout <= 0 || r.ResponseHeaderTimeout <= 0 || r.StreamIdleTimeout <= 0 {
		errs = append(errs, errors.New("llm_requests: request_timeout, response_header_timeout, and stream_idle_timeout must be positive"))
	}
	if r.AllowInsecureCustomBaseURL && !opts.IsDev && !opts.AllowPrivateHTTP {
		errs = append(errs, errors.New("llm_requests: allow_insecure_custom_base_url must be false when strict TLS is enabled outside dev environments"))
	}
	errs = append(errs, r.ValidateWakeupMaxAttempts())
	if err := r.validateSecretKeys(opts.IsDev); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// ValidateWakeupMaxAttempts checks the optional producer budget before assembly.
func (c Config) ValidateWakeupMaxAttempts() error {
	if c.WakeupMaxAttempts < 0 || c.WakeupMaxAttempts > maxWakeupAttempts {
		return errors.New("llm_requests.wakeup_max_attempts must be 0 (unset) or 1..8 including the initial attempt")
	}
	return nil
}

// BuildKeyring constructs an immutable AEAD Keyring from c, returning (nil, false, nil) when no encryption key is configured.
func (c Config) BuildKeyring() (*crypto.Keyring, bool, error) {
	r := c.Resolve()
	if r.SecretEncryptionKey.IsEmpty() {
		return nil, false, nil
	}
	var prev map[string]string
	if len(r.PreviousSecretEncryptionKeys) > 0 {
		prev = make(map[string]string, len(r.PreviousSecretEncryptionKeys))
		for kid, sec := range r.PreviousSecretEncryptionKeys {
			prev[strings.TrimSpace(kid)] = strings.TrimSpace(sec.ExposeSecret())
		}
	}
	kr, err := crypto.NewKeyringFromSecret(strings.TrimSpace(r.SecretEncryptionKeyID), strings.TrimSpace(r.SecretEncryptionKey.ExposeSecret()), prev)
	if err != nil {
		return nil, false, err
	}
	return kr, true, nil
}

func (c Config) validateSecretKeys(isDev bool) error {
	var errs []error
	if !c.SecretEncryptionKey.IsEmpty() {
		raw := strings.TrimSpace(c.SecretEncryptionKey.ExposeSecret())
		if len(raw) < minSecretEncryptionKeyLen {
			errs = append(errs, fmt.Errorf("llm_requests: secret_encryption_key must be at least %d characters", minSecretEncryptionKeyLen))
		}
		if !isDev && config.IsWeakDevSecret(raw) {
			errs = append(errs, errors.New("llm_requests: secret_encryption_key must not use a dev or placeholder secret outside dev environments"))
		}
	}
	if len(c.PreviousSecretEncryptionKeys) == 0 {
		return errors.Join(errs...)
	}
	if c.SecretEncryptionKey.IsEmpty() {
		errs = append(errs, errors.New("llm_requests: secret_encryption_key is required when previous_secret_encryption_keys is configured"))
	}
	activeKID := strings.TrimSpace(c.SecretEncryptionKeyID)
	seen := make(map[string]struct{}, len(c.PreviousSecretEncryptionKeys))
	for kid, prevSec := range c.PreviousSecretEncryptionKeys {
		trimmedKID := strings.TrimSpace(kid)
		if trimmedKID == "" {
			errs = append(errs, errors.New("llm_requests: previous_secret_encryption_keys key id must not be empty"))
			continue
		}
		if trimmedKID == activeKID {
			errs = append(errs, fmt.Errorf("llm_requests: previous_secret_encryption_keys must not reuse active secret_encryption_key_id %q", activeKID))
		}
		if _, dup := seen[trimmedKID]; dup {
			errs = append(errs, fmt.Errorf("llm_requests: previous_secret_encryption_keys contains duplicate key id %q", trimmedKID))
		}
		seen[trimmedKID] = struct{}{}
		rawPrev := strings.TrimSpace(prevSec.ExposeSecret())
		if len(rawPrev) < minSecretEncryptionKeyLen {
			errs = append(errs, fmt.Errorf("llm_requests: previous_secret_encryption_keys[%q] must be at least %d characters", kid, minSecretEncryptionKeyLen))
		}
		if !isDev && config.IsWeakDevSecret(rawPrev) {
			errs = append(errs, fmt.Errorf("llm_requests: previous_secret_encryption_keys[%q] must not use a dev or placeholder secret outside dev environments", kid))
		}
	}
	return errors.Join(errs...)
}
