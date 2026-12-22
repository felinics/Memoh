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
	"golang.org/x/sync/singleflight"

	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/config"
)

const (
	idTokenExtra       = "id_token"
	defaultGroupsClaim = "groups"
	maxIDTokenSkew     = 5 * time.Minute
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
	keySet     oidc.KeySet
	discoverSF singleflight.Group
}

type discoveredOIDC struct {
	provider *oidc.Provider
	keySet   oidc.KeySet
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
	cfg, _, _, err := p.oauth2Config(oidc.ClientContext(ctx, p.httpClient))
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

	cfg, provider, keySet, err := p.oauth2Config(ctx)
	if err != nil {
		return iamspi.ExternalAuthIdentity{}, err
	}
	exchStart := time.Now()
	token, err := cfg.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	p.recordDuration(ctx, oauthOpExchange, err, time.Since(exchStart))
	if err != nil {
		return iamspi.ExternalAuthIdentity{}, err
	}
	return p.verifyIDToken(ctx, provider, keySet, token, nonce)
}

// VerifyIDToken validates a client-submitted OIDC ID token against issuer discovery keys, audience, expiry, and nonce.
func (p *OIDCProvider) VerifyIDToken(ctx context.Context, rawIDToken, nonce string) (iamspi.ExternalAuthIdentity, error) {
	rawIDToken = strings.TrimSpace(rawIDToken)
	if rawIDToken == "" || nonce == "" {
		return iamspi.ExternalAuthIdentity{}, errors.New("missing ID token or nonce")
	}
	ctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, p.httpClient), p.exchangeTimeout())
	defer cancel()

	provider, keySet, err := p.discover(ctx)
	if err != nil {
		return iamspi.ExternalAuthIdentity{}, err
	}
	start := time.Now()
	ident, err := p.verifyRawIDToken(ctx, provider, keySet, rawIDToken, nonce)
	p.recordDuration(ctx, oauthOpVerifyIDToken, err, time.Since(start))
	return ident, err
}

func (p *OIDCProvider) oauth2Config(ctx context.Context) (oauth2.Config, *oidc.Provider, oidc.KeySet, error) {
	provider, keySet, err := p.discover(ctx)
	if err != nil {
		return oauth2.Config{}, nil, nil, err
	}
	return oauth2.Config{
		ClientID:     p.clientID,
		ClientSecret: p.clientSecret.ExposeSecret(),
		RedirectURL:  p.redirectURL,
		Endpoint:     provider.Endpoint(),
		Scopes:       slices.Clone(p.scopes),
	}, provider, keySet, nil
}

func (p *OIDCProvider) discover(ctx context.Context) (*oidc.Provider, oidc.KeySet, error) {
	p.mu.Lock()
	cached, cachedKeys := p.discovered, p.keySet
	p.mu.Unlock()
	if cached != nil {
		return cached, cachedKeys, nil
	}
	ch := p.discoverSF.DoChan("discover", func() (any, error) {
		discCtx, cancel := context.WithTimeout(oidc.ClientContext(context.WithoutCancel(ctx), p.httpClient), p.exchangeTimeout())
		defer cancel()
		start := time.Now()
		provider, err := oidc.NewProvider(discCtx, p.issuer)
		p.recordDuration(discCtx, oauthOpDiscover, err, time.Since(start))
		if err != nil {
			return nil, err
		}
		var meta struct {
			JWKSURL string `json:"jwks_uri"`
		}
		var ks oidc.KeySet
		if claimErr := provider.Claims(&meta); claimErr == nil && strings.TrimSpace(meta.JWKSURL) != "" {
			ks = newCachingKeySet(meta.JWKSURL, p.httpClient, p.exchangeTimeout(), p.now)
		}
		p.mu.Lock()
		if p.discovered == nil {
			p.discovered = provider
			p.keySet = ks
		}
		res := discoveredOIDC{provider: p.discovered, keySet: p.keySet}
		p.mu.Unlock()
		return res, nil
	})
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, nil, res.Err
		}
		out, _ := res.Val.(discoveredOIDC)
		return out.provider, out.keySet, nil
	}
}

func (p *OIDCProvider) verifyIDToken(ctx context.Context, provider *oidc.Provider, keySet oidc.KeySet, token *oauth2.Token, nonce string) (iamspi.ExternalAuthIdentity, error) {
	raw, ok := token.Extra(idTokenExtra).(string)
	if !ok {
		return iamspi.ExternalAuthIdentity{}, errors.New("missing ID token")
	}
	return p.verifyRawIDToken(ctx, provider, keySet, raw, nonce)
}

func (p *OIDCProvider) verifyRawIDToken(ctx context.Context, provider *oidc.Provider, keySet oidc.KeySet, raw, nonce string) (iamspi.ExternalAuthIdentity, error) {
	if raw == "" || nonce == "" {
		return iamspi.ExternalAuthIdentity{}, errors.New("invalid ID token subject or nonce")
	}
	verifierCfg := &oidc.Config{
		ClientID:             p.clientID,
		SupportedSigningAlgs: slices.Clone(p.allowedSigningAlgs),
		Now:                  p.now,
	}
	var verifier *oidc.IDTokenVerifier
	if keySet != nil {
		verifier = oidc.NewVerifier(p.issuer, keySet, verifierCfg)
	} else {
		verifier = provider.Verifier(verifierCfg)
	}
	idToken, err := verifier.Verify(ctx, raw)
	if err != nil {
		return iamspi.ExternalAuthIdentity{}, err
	}
	if idToken.Subject == "" || subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(nonce)) != 1 {
		return iamspi.ExternalAuthIdentity{}, errors.New("invalid ID token subject or nonce")
	}
	if idToken.IssuedAt.IsZero() || idToken.IssuedAt.After(p.now().Add(maxIDTokenSkew)) {
		return iamspi.ExternalAuthIdentity{}, errors.New("invalid ID token issued-at timestamp")
	}
	var allClaims map[string]jsontext.Value
	if err := idToken.Claims(&allClaims); err != nil {
		return iamspi.ExternalAuthIdentity{}, err
	}
	if err := p.validateAuthorizedParty(idToken.Audience, allClaims); err != nil {
		return iamspi.ExternalAuthIdentity{}, err
	}
	email := decodeJSONString(allClaims["email"])
	displayName := decodeJSONString(allClaims["name"])
	avatarURL := strings.TrimSpace(decodeJSONString(allClaims["picture"]))
	verified := decodeJSONBool(allClaims["email_verified"])
	groups := decodeStringSlice(allClaims[p.groupsClaim])

	return iamspi.ExternalAuthIdentity{
		Issuer:             idToken.Issuer,
		Subject:            idToken.Subject,
		Email:              email,
		DisplayName:        displayName,
		AvatarURL:          avatarURL,
		EmailVerified:      verified,
		AuthoritativeEmail: verified && p.authoritativeEmail,
		Groups:             groups,
		TokenID:            decodeJSONString(allClaims["jti"]),
		TokenExpiry:        idToken.Expiry,
	}, nil
}

func (p *OIDCProvider) validateAuthorizedParty(audience []string, allClaims map[string]jsontext.Value) error {
	rawAzp, hasAzp := allClaims["azp"]
	if hasAzp {
		azp, ok := decodeStrictJSONString(rawAzp)
		if !ok || azp == "" || azp != p.clientID {
			return errors.New("ID token authorized party does not match client ID")
		}
		return nil
	}
	if len(audience) > 1 {
		return errors.New("missing ID token authorized party")
	}
	return nil
}

func decodeJSONBool(raw jsontext.Value) bool {
	if len(raw) == 0 {
		return false
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		return false
	}
	return b
}

func decodeJSONString(raw jsontext.Value) string {
	s, _ := decodeStrictJSONString(raw)
	return s
}

func decodeStrictJSONString(raw jsontext.Value) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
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
