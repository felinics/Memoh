package domain

import (
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

// ConsumerError wraps an error returned by the caller's Stream onEvent callback
// so service boundaries preserve caller-aborted errors instead of reclassifying them as retryable upstream failures.
type ConsumerError struct {
	Err error
}

// ResolvedCredential encapsulates a validated execution credential without exposing raw secret strings.
// The zero value is invalid and must be constructed via NoCredential or APIKeyCredential.
type ResolvedCredential struct {
	mode llm.AuthMode
	key  crypto.Bearer
}

// ResolvedTarget combines a provider's resolved HTTP endpoint, its scoped state digest,
// derived capabilities, validated credential, and authoritative model catalog for outbound execution.
type ResolvedTarget struct {
	ProviderID     llm.ProviderID
	Endpoint       ResolvedEndpoint
	EndpointDigest string
	Capabilities   llm.ProviderCapabilities
	Credential     ResolvedCredential
	Models         []llm.ModelSpec
	boundModelID   string
}

// NoCredential constructs a credential-free authentication value for keyless custom endpoints or ACP.
func NoCredential() ResolvedCredential {
	return ResolvedCredential{mode: llm.AuthModeNone}
}

// APIKeyCredential validates key and constructs an API-key ResolvedCredential.
func APIKeyCredential(key crypto.Bearer) (ResolvedCredential, error) {
	trimmed, err := ValidateAPIKey(key)
	if err != nil {
		return ResolvedCredential{}, err
	}
	if trimmed == "" {
		return ResolvedCredential{}, apperr.New(
			apperr.KindPrecondition,
			llm.CodeMissingSecret,
			"LLM provider does not have an API key configured",
		)
	}
	return ResolvedCredential{
		mode: llm.AuthModeAPIKey,
		key:  crypto.NewBearer(trimmed),
	}, nil
}

// Mode reports the authentication policy represented by c, or "" for an uninitialized zero value.
func (c ResolvedCredential) Mode() llm.AuthMode {
	return c.mode
}

// APIKey returns the protected bearer credential and true when c represents an API-key credential.
func (c ResolvedCredential) APIKey() (crypto.Bearer, bool) {
	if c.mode != llm.AuthModeAPIKey || c.key.IsEmpty() {
		return crypto.Bearer{}, false
	}
	return c.key, true
}

// BindModel selects the catalog row and pins its validated ID for wire dispatch.
func (t *ResolvedTarget) BindModel(requested string) (llm.ModelSpec, error) {
	spec, err := ResolveEffectiveModel(requested, t.Endpoint.ListModels(t.Models))
	t.boundModelID = spec.ID
	return spec, err
}

// BoundModelID is empty for targets sent directly to an adapter without binding.
func (t *ResolvedTarget) BoundModelID() string {
	return t.boundModelID
}

// Error implements error.
func (e *ConsumerError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

// Unwrap exposes the underlying callback error.
func (e *ConsumerError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}
