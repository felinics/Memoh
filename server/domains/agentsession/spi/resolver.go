package spi

import (
	"context"
	"strings"
	"unicode"
	"uuid"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

const maxResolvedAPIKeyLen = 4096

// TargetResolver resolves an active, tenant-authorized execution target for a provider ID.
// Only unclaimed targets fall back to the tenant database.
type TargetResolver interface {
	// ResolveTarget returns the active execution target when owned by this resolver,
	// handled=false and err=nil when not owned, or a non-nil error when owned resolution fails.
	ResolveTarget(ctx context.Context, tenantID uuid.UUID, providerID llm.ProviderID) (target ResolvedTarget, handled bool, err error)
}

// ResolvedTarget bundles the canonical provider configuration, optional model catalog,
// and validated credential resolved for a single execution attempt.
type ResolvedTarget struct {
	// TenantID identifies the tenant authorized to invoke this target.
	TenantID uuid.UUID
	// ProviderID identifies the provider being invoked.
	ProviderID llm.ProviderID
	// Config selects the protocol and holds its non-secret settings.
	Config llm.ProtocolConfig
	// Models is authoritative when supplied, even if empty. Nil allows custom IDs.
	Models []llm.ModelSpec
	// Credential holds the validated authentication mechanism for outbound execution.
	Credential ResolvedCredential
}

// ResolvedCredential encapsulates a validated execution credential without exposing raw secret strings.
// The zero value is invalid and must be constructed via NoCredential or APIKeyCredential.
type ResolvedCredential struct {
	mode llm.AuthMode
	key  crypto.Bearer
}

// NoCredential constructs a credential-free authentication value for keyless custom endpoints or ACP.
func NoCredential() ResolvedCredential {
	return ResolvedCredential{mode: llm.AuthModeNone}
}

// APIKeyCredential validates key and constructs an API-key ResolvedCredential.
func APIKeyCredential(key crypto.Bearer) (ResolvedCredential, error) {
	plain := key.Reveal()
	if strings.ContainsFunc(plain, unicode.IsControl) {
		return ResolvedCredential{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"invalid api_key",
			"api_key",
			apperr.ViolationInvalidFormat,
			"api_key contains control characters or exceeds maximum length",
		)
	}
	trimmed := strings.TrimSpace(plain)
	if trimmed == "" {
		return ResolvedCredential{}, apperr.New(
			apperr.KindPrecondition,
			llm.CodeMissingSecret,
			"LLM provider does not have an API key configured",
		)
	}
	if len(trimmed) > maxResolvedAPIKeyLen {
		return ResolvedCredential{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"invalid api_key",
			"api_key",
			apperr.ViolationInvalidFormat,
			"api_key contains control characters or exceeds maximum length",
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
