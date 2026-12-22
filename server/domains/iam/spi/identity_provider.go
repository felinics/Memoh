package spi

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// CallbackHintDisplayName is the canonical callback hint key carrying a provider-supplied display name.
const CallbackHintDisplayName = "display_name"

var (
	// ErrInvalidIdentityProvider indicates a provider registration is nil or lacks a valid name or callback method.
	ErrInvalidIdentityProvider = errors.New("iam spi: invalid identity provider")
	// ErrDuplicateIdentityProvider indicates a provider with the same normalized name is already registered.
	ErrDuplicateIdentityProvider = errors.New("iam spi: identity provider already registered")
)

// ExternalAuthIdentity carries verified identity claims returned by an external OAuth/OIDC provider.
type ExternalAuthIdentity struct {
	// Issuer is the verified upstream issuer identifier (empty for non-OIDC OAuth2 providers).
	Issuer string
	// Subject is the provider-scoped immutable subject identifier.
	Subject string
	// Email is the normalized email address returned by the provider, if available.
	Email string
	// DisplayName is the user display name returned by the provider, if available.
	DisplayName string
	// AvatarURL is an optional external profile picture URL returned by the provider for best-effort signup ingest.
	AvatarURL string
	// EmailVerified reports whether the provider asserts the email address is verified.
	EmailVerified bool
	// AuthoritativeEmail reports whether the verified email claim is authoritative for this identity.
	AuthoritativeEmail bool
	// TokenID is the verified upstream ID token jti claim, when present.
	TokenID string
	// TokenExpiry is the verified upstream ID token expiration timestamp, when present.
	TokenExpiry time.Time
}

// IdentityProvider abstracts an external OAuth2 or OIDC identity provider with explicit capability flags
// so IAM core logic never branches on hardcoded provider names.
type IdentityProvider interface {
	// Name returns the stable lowercase provider identifier (for example google, github, apple, or oidc).
	Name() string
	// DisplayName returns an optional human-readable provider label for client UI, or empty to use the client's default label.
	DisplayName() string
	// CallbackMethod returns the HTTP method expected on the OAuth callback endpoint (GET or POST).
	CallbackMethod() string
	// AllowsCrossSitePost reports whether the provider posts authorization responses cross-site (e.g. form_post).
	AllowsCrossSitePost() bool
	// AuthoritativeEmail reports whether verified email claims from this provider are authoritative.
	AuthoritativeEmail() bool
	// AllowsAutoLink reports whether IAM may automatically link a verified email match to an existing account.
	AllowsAutoLink() bool
	// AllowedAuthorizeOrigins returns the normalized browser redirect origins (scheme://host[:port]) permitted for this provider.
	AllowedAuthorizeOrigins() []string
	// ExtractCallbackHints extracts optional provider-specific metadata hints (such as CallbackHintDisplayName) from callback parameters.
	ExtractCallbackHints(params map[string]string) map[string]string
	// AuthURL builds the upstream authorization redirect URL using PKCE verifier, state, and nonce.
	AuthURL(ctx context.Context, state, verifier, nonce string) (string, error)
	// Exchange verifies the authorization code response and returns normalized ExternalAuthIdentity claims.
	Exchange(ctx context.Context, code, verifier, nonce string) (ExternalAuthIdentity, error)
}

// IDTokenVerifier is an optional capability interface implemented by OIDC IdentityProviders that verify
// client-submitted ID tokens (such as browser FedCM / One Tap credentials) against a server-issued nonce.
type IDTokenVerifier interface {
	// ClientID returns the public OAuth/OIDC client identifier expected as the ID token audience.
	ClientID() string
	// VerifyIDToken validates rawIDToken signature, issuer, audience, expiry, and nonce, returning verified identity claims.
	VerifyIDToken(ctx context.Context, rawIDToken, nonce string) (ExternalAuthIdentity, error)
}

// IdentityProviderRegistry is an open-set, concurrency-safe registry of external identity providers keyed by normalized name.
type IdentityProviderRegistry struct {
	mu        sync.RWMutex
	providers map[string]IdentityProvider
}

// NewIdentityProviderRegistry constructs an IdentityProviderRegistry and registers any initial providers.
func NewIdentityProviderRegistry(providers ...IdentityProvider) (*IdentityProviderRegistry, error) {
	reg := &IdentityProviderRegistry{providers: make(map[string]IdentityProvider, len(providers))}
	for _, p := range providers {
		if err := reg.Register(p); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

// Register validates and stores provider under its normalized Name.
func (r *IdentityProviderRegistry) Register(provider IdentityProvider) error {
	if provider == nil {
		return fmt.Errorf("%w: nil provider", ErrInvalidIdentityProvider)
	}
	name := normalizeProviderName(provider.Name())
	if name == "" {
		return fmt.Errorf("%w: empty provider name", ErrInvalidIdentityProvider)
	}
	if strings.TrimSpace(provider.CallbackMethod()) == "" {
		return fmt.Errorf("%w: empty callback method for %q", ErrInvalidIdentityProvider, name)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.providers[name]; exists {
		return fmt.Errorf("%w: %s", ErrDuplicateIdentityProvider, name)
	}
	r.providers[name] = provider
	return nil
}

// MustRegister registers provider and panics if registration fails.
func (r *IdentityProviderRegistry) MustRegister(provider IdentityProvider) {
	if err := r.Register(provider); err != nil {
		panic(err)
	}
}

// Lookup retrieves the IdentityProvider registered for name.
func (r *IdentityProviderRegistry) Lookup(name string) (IdentityProvider, bool) {
	if r == nil {
		return nil, false
	}
	key := normalizeProviderName(name)
	r.mu.RLock()
	p, ok := r.providers[key]
	r.mu.RUnlock()
	return p, ok
}

// List returns all registered IdentityProviders sorted by normalized provider name.
func (r *IdentityProviderRegistry) List() []IdentityProvider {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	out := make([]IdentityProvider, 0, len(r.providers))
	for _, p := range r.providers {
		out = append(out, p)
	}
	r.mu.RUnlock()

	slices.SortFunc(out, func(a, b IdentityProvider) int {
		return cmp.Compare(normalizeProviderName(a.Name()), normalizeProviderName(b.Name()))
	})
	return out
}

// Names returns the sorted lowercase names of all registered providers.
func (r *IdentityProviderRegistry) Names() []string {
	providers := r.List()
	names := make([]string, 0, len(providers))
	for _, p := range providers {
		names = append(names, normalizeProviderName(p.Name()))
	}
	return names
}

// DisplayNames returns a normalized map of custom display labels declared by registered providers.
// Providers with an empty display name are omitted; returns nil when none declare a custom label.
func (r *IdentityProviderRegistry) DisplayNames() map[string]string {
	providers := r.List()
	var out map[string]string
	for _, p := range providers {
		label := strings.TrimSpace(p.DisplayName())
		if label == "" {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(providers))
		}
		out[normalizeProviderName(p.Name())] = label
	}
	return out
}

// AllowedAuthorizeOrigins returns the deduplicated, sorted union of authorize origins
// declared by all registered providers.
func (r *IdentityProviderRegistry) AllowedAuthorizeOrigins() []string {
	providers := r.List()
	seen := make(map[string]struct{})
	var out []string
	for _, p := range providers {
		for _, raw := range p.AllowedAuthorizeOrigins() {
			origin := strings.ToLower(strings.TrimSpace(raw))
			if origin == "" {
				continue
			}
			if _, dup := seen[origin]; dup {
				continue
			}
			seen[origin] = struct{}{}
			out = append(out, origin)
		}
	}
	slices.Sort(out)
	return out
}

func normalizeProviderName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}
