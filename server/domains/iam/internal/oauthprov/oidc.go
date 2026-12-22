package oauthprov

import (
	"context"
	"net/http"
	"strings"

	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/oidckit"
)

const idTokenExtra = "id_token"

var (
	_ iamspi.IdentityProvider = (*OIDCProvider)(nil)
	_ iamspi.IDTokenVerifier  = (*OIDCProvider)(nil)
)

// OIDCConfig configures a standard OpenID Connect identity provider driver
// (used for Google, generic customer OIDC, and host-injected OIDC providers).
type OIDCConfig struct {
	Name                    string
	DisplayName             string
	Plane                   iamspi.IdentityPlane
	Issuer                  string
	ClientID                string
	ClientSecret            config.Secret
	RedirectURL             string
	Scopes                  []string
	GroupsClaim             string
	AuthoritativeEmail      bool
	AllowsAutoLink          bool
	AllowedAuthorizeOrigins []string
	AllowedSigningAlgs      []string
	CommonOptions
}

// OIDCProvider implements iamspi.IdentityProvider for any standard OIDC issuer.
type OIDCProvider struct {
	providerBase
	core               *oidckit.Provider
	displayName        string
	plane              iamspi.IdentityPlane
	authoritativeEmail bool
	allowsAutoLink     bool
}

// NewOIDC constructs an OIDCProvider without performing network I/O.
func NewOIDC(cfg OIDCConfig) *OIDCProvider {
	plane := cfg.Plane
	if plane == "" {
		plane = iamspi.IdentityPlaneCustomer
	}
	p := &OIDCProvider{
		providerBase:       newProviderBase(cfg.Name, cfg.CommonOptions),
		displayName:        strings.TrimSpace(cfg.DisplayName),
		plane:              plane,
		authoritativeEmail: cfg.AuthoritativeEmail,
		allowsAutoLink:     cfg.AllowsAutoLink,
	}
	p.core = oidckit.NewProvider(oidckit.Config{
		Issuer:                  cfg.Issuer,
		ClientID:                cfg.ClientID,
		ClientSecret:            cfg.ClientSecret,
		RedirectURL:             cfg.RedirectURL,
		Scopes:                  cfg.Scopes,
		GroupsClaim:             cfg.GroupsClaim,
		AllowedAuthorizeOrigins: cfg.AllowedAuthorizeOrigins,
		AllowedSigningAlgs:      cfg.AllowedSigningAlgs,
		HTTPClient:              p.httpClient,
		Now:                     p.nowFn,
		OnOperation:             p.recordDuration,
	})
	return p
}

func (p *OIDCProvider) Name() string        { return p.name }
func (p *OIDCProvider) DisplayName() string { return p.displayName }

func (p *OIDCProvider) ClientID() string            { return p.core.ClientID() }
func (p *OIDCProvider) Plane() iamspi.IdentityPlane { return p.plane }
func (p *OIDCProvider) CallbackMethod() string      { return http.MethodGet }
func (p *OIDCProvider) AllowsCrossSitePost() bool   { return false }
func (p *OIDCProvider) AuthoritativeEmail() bool    { return p.authoritativeEmail }

func (p *OIDCProvider) AllowsAutoLink() bool { return p.allowsAutoLink }

func (p *OIDCProvider) AllowedAuthorizeOrigins() []string                        { return p.core.AllowedAuthorizeOrigins() }
func (p *OIDCProvider) ExtractCallbackHints(map[string]string) map[string]string { return nil }

// AuthURL builds the authorization redirect URL using PKCE S256, state, and nonce.
func (p *OIDCProvider) AuthURL(ctx context.Context, state, verifier, nonce string) (string, error) {
	return p.core.AuthURL(ctx, state, verifier, nonce)
}

// Exchange exchanges the authorization code and verifies the ID token signature, audience, nonce, and claims.
func (p *OIDCProvider) Exchange(ctx context.Context, code, verifier, nonce string) (iamspi.ExternalAuthIdentity, error) {
	claims, err := p.core.Exchange(ctx, code, verifier, nonce)
	if err != nil {
		return iamspi.ExternalAuthIdentity{}, err
	}
	return p.toIdentity(claims), nil
}

// VerifyIDToken validates a client-submitted OIDC ID token against issuer discovery keys, audience, expiry, and nonce.
func (p *OIDCProvider) VerifyIDToken(ctx context.Context, rawIDToken, nonce string) (iamspi.ExternalAuthIdentity, error) {
	claims, err := p.core.VerifyIDToken(ctx, rawIDToken, nonce)
	if err != nil {
		return iamspi.ExternalAuthIdentity{}, err
	}
	return p.toIdentity(claims), nil
}

func (p *OIDCProvider) toIdentity(claims oidckit.VerifiedClaims) iamspi.ExternalAuthIdentity {
	return iamspi.ExternalAuthIdentity{
		Issuer:             claims.Issuer,
		Subject:            claims.Subject,
		Email:              claims.Email,
		DisplayName:        claims.DisplayName,
		AvatarURL:          claims.AvatarURL,
		EmailVerified:      claims.EmailVerified,
		AuthoritativeEmail: claims.EmailVerified && p.authoritativeEmail,
		Groups:             claims.Groups,
		TokenID:            claims.TokenID,
		TokenExpiry:        claims.TokenExpiry,
	}
}
