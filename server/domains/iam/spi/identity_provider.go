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

// Supported identity provider planes and canonical callback hint keys.
const (
	// IdentityPlaneCustomer binds an external identity provider to customer-plane sign-in and account linking.
	IdentityPlaneCustomer IdentityPlane = "CUSTOMER"

	// CallbackHintDisplayName is the canonical callback hint key carrying a provider-supplied display name.
	CallbackHintDisplayName = "display_name"
)

var (
	// ErrInvalidIdentityProvider indicates a provider registration is nil or lacks a valid name, plane, or callback method.
	ErrInvalidIdentityProvider = errors.New("iam spi: invalid identity provider")
	// ErrDuplicateIdentityProvider indicates a provider with the same plane and name is already registered.
	ErrDuplicateIdentityProvider = errors.New("iam spi: identity provider already registered")
)

// IdentityPlane identifies which physical authentication plane an IdentityProvider serves.
type IdentityPlane string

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
	// Groups lists upstream directory group memberships returned by the provider.
	Groups []string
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
	// Plane returns the authentication plane served by this provider.
	Plane() IdentityPlane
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

// IdentityProviderRegistry is an open-set, concurrency-safe registry of external identity providers keyed by plane and name.
type IdentityProviderRegistry struct {
	mu        sync.RWMutex
	providers map[providerKey]IdentityProvider
}

type providerKey struct {
	plane IdentityPlane
	name  string
}

// NewIdentityProviderRegistry constructs an IdentityProviderRegistry and registers any initial providers.
func NewIdentityProviderRegistry(providers ...IdentityProvider) (*IdentityProviderRegistry, error) {
	reg := &IdentityProviderRegistry{providers: make(map[providerKey]IdentityProvider, len(providers))}
	for _, p := range providers {
		if err := reg.Register(p); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

// Valid reports whether p is a supported IdentityPlane.
func (p IdentityPlane) Valid() bool {
	return p == IdentityPlaneCustomer
}

// Register validates and stores provider under its (Plane, Name) key.
func (r *IdentityProviderRegistry) Register(provider IdentityProvider) error {
	if provider == nil {
		return fmt.Errorf("%w: nil provider", ErrInvalidIdentityProvider)
	}
	name := normalizeProviderName(provider.Name())
	if name == "" {
		return fmt.Errorf("%w: empty provider name", ErrInvalidIdentityProvider)
	}
	plane := provider.Plane()
	if !plane.Valid() {
		return fmt.Errorf("%w: unsupported plane %q", ErrInvalidIdentityProvider, plane)
	}
	if strings.TrimSpace(provider.CallbackMethod()) == "" {
		return fmt.Errorf("%w: empty callback method for %q", ErrInvalidIdentityProvider, name)
	}

	key := providerKey{plane: plane, name: name}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.providers[key]; exists {
		return fmt.Errorf("%w: %s/%s", ErrDuplicateIdentityProvider, plane, name)
	}
	r.providers[key] = provider
	return nil
}

// MustRegister registers provider and panics if registration fails.
func (r *IdentityProviderRegistry) MustRegister(provider IdentityProvider) {
	if err := r.Register(provider); err != nil {
		panic(err)
	}
}

// Lookup retrieves the IdentityProvider registered for plane and name.
func (r *IdentityProviderRegistry) Lookup(plane IdentityPlane, name string) (IdentityProvider, bool) {
	if r == nil {
		return nil, false
	}
	key := providerKey{plane: plane, name: normalizeProviderName(name)}
	r.mu.RLock()
	p, ok := r.providers[key]
	r.mu.RUnlock()
	return p, ok
}

// List returns all IdentityProviders registered on plane, sorted by provider name.
func (r *IdentityProviderRegistry) List(plane IdentityPlane) []IdentityProvider {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	var out []IdentityProvider
	for k, p := range r.providers {
		if k.plane == plane {
			out = append(out, p)
		}
	}
	r.mu.RUnlock()

	slices.SortFunc(out, func(a, b IdentityProvider) int {
		return cmp.Compare(normalizeProviderName(a.Name()), normalizeProviderName(b.Name()))
	})
	return out
}

// Names returns the sorted lowercase names of all providers registered on plane.
func (r *IdentityProviderRegistry) Names(plane IdentityPlane) []string {
	providers := r.List(plane)
	names := make([]string, 0, len(providers))
	for _, p := range providers {
		names = append(names, normalizeProviderName(p.Name()))
	}
	return names
}

// DisplayNames returns a normalized map of custom display labels declared by providers on plane.
// Providers with an empty display name are omitted; returns nil when none declare a custom label.
func (r *IdentityProviderRegistry) DisplayNames(plane IdentityPlane) map[string]string {
	providers := r.List(plane)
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
// declared by all providers on plane.
func (r *IdentityProviderRegistry) AllowedAuthorizeOrigins(plane IdentityPlane) []string {
	providers := r.List(plane)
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
