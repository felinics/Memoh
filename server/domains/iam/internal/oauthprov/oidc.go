package oauthprov

import (
	"context"
	"crypto/subtle"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/config"
)

const (
	idTokenExtra       = "id_token"
	defaultGroupsClaim = "groups"
)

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
	displayName        string
	plane              iamspi.IdentityPlane
	issuer             string
	clientID           string
	clientSecret       config.Secret
	redirectURL        string
	scopes             []string
	groupsClaim        string
	authoritativeEmail bool
	allowsAutoLink     bool
	allowedOrigins     []string
	allowedSigningAlgs []string

	mu         sync.Mutex
	discovered *oidc.Provider
}

// NewOIDC constructs an OIDCProvider without performing network I/O.
func NewOIDC(cfg OIDCConfig) *OIDCProvider {
	scopes := slices.Clone(cfg.Scopes)
	if len(scopes) == 0 {
		scopes = []string{oidc.ScopeOpenID, oidc.ScopeEmail, oidc.ScopeProfile}
	}
	groupsClaim := strings.TrimSpace(cfg.GroupsClaim)
	if groupsClaim == "" {
		groupsClaim = defaultGroupsClaim
	}
	plane := cfg.Plane
	if plane == "" {
		plane = iamspi.IdentityPlaneCustomer
	}
	return &OIDCProvider{
		providerBase:       newProviderBase(cfg.Name, cfg.CommonOptions),
		displayName:        strings.TrimSpace(cfg.DisplayName),
		plane:              plane,
		issuer:             strings.TrimSpace(cfg.Issuer),
		clientID:           strings.TrimSpace(cfg.ClientID),
		clientSecret:       cfg.ClientSecret,
		redirectURL:        strings.TrimSpace(cfg.RedirectURL),
		scopes:             scopes,
		groupsClaim:        groupsClaim,
		authoritativeEmail: cfg.AuthoritativeEmail,
		allowsAutoLink:     cfg.AllowsAutoLink,
		allowedOrigins:     normalizeAllowedOrigins(cfg.AllowedAuthorizeOrigins, cfg.Issuer),
		allowedSigningAlgs: resolveAllowedSigningAlgs(cfg.AllowedSigningAlgs),
	}
}

func (p *OIDCProvider) Name() string                { return p.name }
func (p *OIDCProvider) DisplayName() string         { return p.displayName }
func (p *OIDCProvider) ClientID() string            { return p.clientID }
func (p *OIDCProvider) Plane() iamspi.IdentityPlane { return p.plane }
func (p *OIDCProvider) CallbackMethod() string      { return http.MethodGet }
func (p *OIDCProvider) AllowsCrossSitePost() bool   { return false }
func (p *OIDCProvider) AuthoritativeEmail() bool    { return p.authoritativeEmail }

func (p *OIDCProvider) AllowsAutoLink() bool { return p.allowsAutoLink }

func (p *OIDCProvider) AllowedAuthorizeOrigins() []string                        { return slices.Clone(p.allowedOrigins) }
func (p *OIDCProvider) ExtractCallbackHints(map[string]string) map[string]string { return nil }

// AuthURL builds the authorization redirect URL using PKCE S256, state, and nonce.
func (p *OIDCProvider) AuthURL(ctx context.Context, state, verifier, nonce string) (string, error) {
	cfg, _, err := p.oauth2Config(oidc.ClientContext(ctx, p.httpClient))
	if err != nil {
		return "", err
	}
	if !originAllowed(cfg.Endpoint.AuthURL, p.allowedOrigins) {
		return "", errors.New("invalid provider authorization origin")
	}
	return cfg.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oidc.Nonce(nonce)), nil
}

// Exchange exchanges the authorization code and verifies the ID token signature, audience, nonce, and claims.
func (p *OIDCProvider) Exchange(ctx context.Context, code, verifier, nonce string) (iamspi.ExternalAuthIdentity, error) {
	ctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, p.httpClient), p.exchangeTimeout())
	defer cancel()

	cfg, provider, err := p.oauth2Config(ctx)
	if err != nil {
		return iamspi.ExternalAuthIdentity{}, err
	}
	exchStart := time.Now()
	token, err := cfg.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	p.recordDuration(ctx, oauthOpExchange, err, time.Since(exchStart))
	if err != nil {
		return iamspi.ExternalAuthIdentity{}, err
	}
	return p.verifyIDToken(ctx, provider, token, nonce)
}

// VerifyIDToken validates a client-submitted OIDC ID token against issuer discovery keys, audience, expiry, and nonce.
func (p *OIDCProvider) VerifyIDToken(ctx context.Context, rawIDToken, nonce string) (iamspi.ExternalAuthIdentity, error) {
	rawIDToken = strings.TrimSpace(rawIDToken)
	if rawIDToken == "" || nonce == "" {
		return iamspi.ExternalAuthIdentity{}, errors.New("missing ID token or nonce")
	}
	ctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, p.httpClient), p.exchangeTimeout())
	defer cancel()

	provider, err := p.discover(ctx)
	if err != nil {
		return iamspi.ExternalAuthIdentity{}, err
	}
	start := time.Now()
	ident, err := p.verifyRawIDToken(ctx, provider, rawIDToken, nonce)
	p.recordDuration(ctx, oauthOpVerifyIDToken, err, time.Since(start))
	return ident, err
}

func (p *OIDCProvider) oauth2Config(ctx context.Context) (oauth2.Config, *oidc.Provider, error) {
	provider, err := p.discover(ctx)
	if err != nil {
		return oauth2.Config{}, nil, err
	}
	return oauth2.Config{
		ClientID:     p.clientID,
		ClientSecret: p.clientSecret.ExposeSecret(),
		RedirectURL:  p.redirectURL,
		Endpoint:     provider.Endpoint(),
		Scopes:       slices.Clone(p.scopes),
	}, provider, nil
}

func (p *OIDCProvider) discover(ctx context.Context) (*oidc.Provider, error) {
	p.mu.Lock()
	cached := p.discovered
	p.mu.Unlock()
	if cached != nil {
		return cached, nil
	}
	start := time.Now()
	provider, err := oidc.NewProvider(ctx, p.issuer)
	p.recordDuration(ctx, oauthOpDiscover, err, time.Since(start))
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.discovered == nil {
		p.discovered = provider
	}
	return p.discovered, nil
}

func (p *OIDCProvider) verifyIDToken(ctx context.Context, provider *oidc.Provider, token *oauth2.Token, nonce string) (iamspi.ExternalAuthIdentity, error) {
	raw, ok := token.Extra(idTokenExtra).(string)
	if !ok {
		return iamspi.ExternalAuthIdentity{}, errors.New("missing ID token")
	}
	return p.verifyRawIDToken(ctx, provider, raw, nonce)
}

func (p *OIDCProvider) verifyRawIDToken(ctx context.Context, provider *oidc.Provider, raw, nonce string) (iamspi.ExternalAuthIdentity, error) {
	if raw == "" || nonce == "" {
		return iamspi.ExternalAuthIdentity{}, errors.New("invalid ID token subject or nonce")
	}
	idToken, err := provider.Verifier(&oidc.Config{
		ClientID:             p.clientID,
		SupportedSigningAlgs: slices.Clone(p.allowedSigningAlgs),
		Now:                  p.now,
	}).Verify(ctx, raw)
	if err != nil {
		return iamspi.ExternalAuthIdentity{}, err
	}
	if idToken.Subject == "" || subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(nonce)) != 1 {
		return iamspi.ExternalAuthIdentity{}, errors.New("invalid ID token subject or nonce")
	}
	var allClaims map[string]jsontext.Value
	if err := idToken.Claims(&allClaims); err != nil {
		return iamspi.ExternalAuthIdentity{}, err
	}
	email := decodeJSONString(allClaims["email"])
	displayName := decodeJSONString(allClaims["name"])
	verified := string(allClaims["email_verified"]) == "true"
	groups := decodeStringSlice(allClaims[p.groupsClaim])

	return iamspi.ExternalAuthIdentity{
		Issuer:             idToken.Issuer,
		Subject:            idToken.Subject,
		Email:              email,
		DisplayName:        displayName,
		EmailVerified:      verified,
		AuthoritativeEmail: verified && p.authoritativeEmail,
		Groups:             groups,
	}, nil
}

func decodeJSONString(raw jsontext.Value) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

func decodeStringSlice(raw jsontext.Value) []string {
	if len(raw) == 0 {
		return nil
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}
