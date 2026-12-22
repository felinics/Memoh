package oauthprov

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/oidckit"
)

// AppleIssuer is the production Apple issuer and required client-secret audience.
const AppleIssuer = "https://appleid.apple.com"

const (
	appleProviderName          = "apple"
	appleResponseModeParam     = "response_mode"
	appleFormPost              = "form_post"
	appleClientSecretAlgorithm = oidc.ES256
	appleScopeName             = "name"
	pemTypePrivateKey          = "PRIVATE KEY"
	appleClientSecretTTL       = 5 * time.Minute
	ecdsaP256CoordBytes        = 32
	appleUserFormParam         = "user"
)

var _ iamspi.IdentityProvider = (*AppleProvider)(nil)

// Keep fields in the order used by the signed JWT's canonical JSON.
type appleClientSecretHeader struct {
	Algorithm string `json:"alg"`
	KeyID     string `json:"kid"`
}

type appleClientSecretClaims struct {
	Audience  string `json:"aud"`
	ExpiresAt int64  `json:"exp"`
	IssuedAt  int64  `json:"iat"`
	Issuer    string `json:"iss"`
	Subject   string `json:"sub"`
}

// AppleConfig configures the Sign in with Apple OIDC identity provider driver.
type AppleConfig struct {
	Issuer                  string
	ClientID                string
	RedirectURL             string
	TeamID                  string
	KeyID                   string
	PrivateKey              *ecdsa.PrivateKey
	AllowedAuthorizeOrigins []string
	AllowedSigningAlgs      []string
	CommonOptions
}

// AppleProvider implements iamspi.IdentityProvider for Sign in with Apple (form_post + ES256 client secret).
type AppleProvider struct {
	providerBase
	core               *oidckit.Provider
	issuer             string
	clientID           string
	redirectURL        string
	teamID             string
	keyID              string
	privateKey         *ecdsa.PrivateKey
	allowedSigningAlgs []string
}

// NewApple constructs an AppleProvider without performing network I/O.
func NewApple(cfg AppleConfig) *AppleProvider {
	issuer := strings.TrimSpace(cfg.Issuer)
	if issuer == "" {
		issuer = AppleIssuer
	}
	p := &AppleProvider{
		providerBase:       newProviderBase(appleProviderName, cfg.CommonOptions),
		issuer:             issuer,
		clientID:           strings.TrimSpace(cfg.ClientID),
		redirectURL:        strings.TrimSpace(cfg.RedirectURL),
		teamID:             strings.TrimSpace(cfg.TeamID),
		keyID:              strings.TrimSpace(cfg.KeyID),
		privateKey:         cfg.PrivateKey,
		allowedSigningAlgs: resolveAllowedSigningAlgs(cfg.AllowedSigningAlgs),
	}
	p.core = oidckit.NewProvider(oidckit.Config{
		Issuer:                  issuer,
		ClientID:                p.clientID,
		RedirectURL:             p.redirectURL,
		Scopes:                  []string{oidc.ScopeOpenID, oidc.ScopeEmail, appleScopeName},
		AllowedAuthorizeOrigins: cfg.AllowedAuthorizeOrigins,
		AllowedSigningAlgs:      p.allowedSigningAlgs,
		HTTPClient:              p.httpClient,
		Now:                     p.nowFn,
		OnOperation:             p.recordDuration,
	})
	return p
}

// ParseAppleKey accepts only a PKCS#8 ECDSA P-256 private key.
func ParseAppleKey(secret config.Secret) (*ecdsa.PrivateKey, error) {
	block, rest := pem.Decode([]byte(secret.ExposeSecret()))
	if block == nil || block.Type != pemTypePrivateKey || len(rest) != 0 {
		return nil, errors.New("expected PKCS#8 PEM private key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("invalid PKCS#8 private key")
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("expected ECDSA P-256 private key")
	}
	return key, nil
}

func (p *AppleProvider) Name() string                      { return appleProviderName }
func (p *AppleProvider) DisplayName() string               { return "" }
func (p *AppleProvider) Plane() iamspi.IdentityPlane       { return iamspi.IdentityPlaneCustomer }
func (p *AppleProvider) CallbackMethod() string            { return http.MethodPost }
func (p *AppleProvider) AllowsCrossSitePost() bool         { return true }
func (p *AppleProvider) AuthoritativeEmail() bool          { return true }
func (p *AppleProvider) AllowsAutoLink() bool              { return true }
func (p *AppleProvider) AllowedAuthorizeOrigins() []string { return p.core.AllowedAuthorizeOrigins() }

// ExtractCallbackHints parses Apple's first-login `user` JSON form field into canonical display_name hints.
func (p *AppleProvider) ExtractCallbackHints(params map[string]string) map[string]string {
	raw := strings.TrimSpace(params[appleUserFormParam])
	if raw == "" {
		return nil
	}
	var payload struct {
		Name struct {
			First string `json:"firstName"`
			Last  string `json:"lastName"`
		} `json:"name"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil
	}
	name := strings.TrimSpace(strings.TrimSpace(payload.Name.First) + " " + strings.TrimSpace(payload.Name.Last))
	if name == "" {
		return nil
	}
	return map[string]string{iamspi.CallbackHintDisplayName: name}
}

// AuthURL builds the Apple authorization URL using response_mode=form_post, PKCE S256, state, and nonce.
func (p *AppleProvider) AuthURL(ctx context.Context, state, verifier, nonce string) (string, error) {
	return p.core.AuthURL(
		ctx,
		state,
		verifier,
		nonce,
		oauth2.SetAuthURLParam(appleResponseModeParam, appleFormPost),
	)
}

// Exchange mints a short-lived ES256 client secret, exchanges the code, and verifies the Apple ID token.
func (p *AppleProvider) Exchange(ctx context.Context, code, verifier, nonce string) (iamspi.ExternalAuthIdentity, error) {
	ctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, p.httpClient), p.exchangeTimeout())
	defer cancel()

	cfg, provider, keySet, err := p.oauth2Config(ctx)
	if err != nil {
		return iamspi.ExternalAuthIdentity{}, err
	}
	cfg.ClientSecret, err = p.clientSecret(p.now())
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

func (p *AppleProvider) oauth2Config(ctx context.Context) (oauth2.Config, *oidc.Provider, oidc.KeySet, error) {
	provider, keySet, err := p.core.Discover(ctx)
	if err != nil {
		return oauth2.Config{}, nil, nil, err
	}
	ep := provider.Endpoint()
	ep.AuthStyle = oauth2.AuthStyleInParams
	return oauth2.Config{
		ClientID:    p.clientID,
		RedirectURL: p.redirectURL,
		Endpoint:    ep,
		Scopes:      []string{oidc.ScopeOpenID, oidc.ScopeEmail, appleScopeName},
	}, provider, keySet, nil
}

func (p *AppleProvider) verifyIDToken(ctx context.Context, provider *oidc.Provider, keySet oidc.KeySet, token *oauth2.Token, nonce string) (iamspi.ExternalAuthIdentity, error) {
	raw, ok := token.Extra(idTokenExtra).(string)
	if !ok {
		return iamspi.ExternalAuthIdentity{}, errors.New("missing ID token")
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
	if nonce == "" || subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(nonce)) != 1 || idToken.Subject == "" {
		return iamspi.ExternalAuthIdentity{}, errors.New("invalid ID token subject or nonce")
	}
	var claims struct {
		Email         string         `json:"email"`
		EmailVerified jsontext.Value `json:"email_verified"`
		Name          string         `json:"name"`
	}
	if err := idToken.Claims(&claims); err != nil {
		return iamspi.ExternalAuthIdentity{}, err
	}
	verified := string(claims.EmailVerified) == "true" || string(claims.EmailVerified) == `"true"`
	return iamspi.ExternalAuthIdentity{
		Issuer:             idToken.Issuer,
		Subject:            idToken.Subject,
		Email:              claims.Email,
		DisplayName:        claims.Name,
		EmailVerified:      verified,
		AuthoritativeEmail: verified,
	}, nil
}

func (p *AppleProvider) clientSecret(now time.Time) (string, error) {
	if p.privateKey == nil {
		return "", errors.New("signing key for Apple is unavailable")
	}
	header, err := json.Marshal(appleClientSecretHeader{Algorithm: appleClientSecretAlgorithm, KeyID: p.keyID})
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(appleClientSecretClaims{
		Audience:  AppleIssuer,
		ExpiresAt: now.Add(appleClientSecretTTL).Unix(),
		IssuedAt:  now.Unix(),
		Issuer:    p.teamID,
		Subject:   p.clientID,
	})
	if err != nil {
		return "", err
	}
	encode := base64.RawURLEncoding.EncodeToString
	input := encode(header) + "." + encode(claims)
	digest := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, p.privateKey, digest[:])
	if err != nil {
		return "", err
	}
	var sig [2 * ecdsaP256CoordBytes]byte
	r.FillBytes(sig[:ecdsaP256CoordBytes])
	s.FillBytes(sig[ecdsaP256CoordBytes:])
	return input + "." + encode(sig[:]), nil
}
