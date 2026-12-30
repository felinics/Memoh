package oidckit

import (
	"context"
	"crypto/subtle"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/oauth2"
	"golang.org/x/sync/singleflight"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

const (
	// DefaultTimeout bounds outbound OIDC discovery, JWKS, and token exchange calls when no client timeout is set.
	DefaultTimeout = 15 * time.Second
	// DefaultGroupsClaim is the default ID token claim inspected for group memberships.
	DefaultGroupsClaim = "groups"
	// OpDiscover names the OIDC discovery operation reported to Config.OnOperation.
	OpDiscover = "discover"
	// OpExchange names the OAuth2 authorization code exchange operation reported to Config.OnOperation.
	OpExchange = "exchange"
	// OpVerifyIDToken names direct ID token verification reported to Config.OnOperation.
	OpVerifyIDToken = "verify_id_token"

	idTokenExtra   = "id_token"
	maxIDTokenSkew = 5 * time.Minute
)

// Config configures a hardened OpenID Connect protocol client backed by coreos/go-oidc/v3.
type Config struct {
	// Issuer is the OIDC issuer URL supporting /.well-known/openid-configuration discovery.
	Issuer string
	// ClientID is the OAuth2/OIDC client identifier validated against ID token audiences.
	ClientID string
	// ClientSecret is the OAuth2/OIDC client secret submitted during authorization code exchange.
	ClientSecret config.Secret
	// RedirectURL is the registered OAuth2 callback redirect URL.
	RedirectURL string
	// Scopes lists requested OAuth2 scopes; defaults to openid, email, and profile when empty.
	Scopes []string
	// GroupsClaim names the ID token claim carrying string group memberships (defaults to DefaultGroupsClaim).
	GroupsClaim string
	// AllowedAuthorizeOrigins restricts discovered authorization endpoint origins; defaults to the issuer origin.
	AllowedAuthorizeOrigins []string
	// AllowedSigningAlgs restricts asymmetric JWS algorithms; defaults to DefaultAllowedSigningAlgs().
	AllowedSigningAlgs []string
	// HTTP configures the outbound external HTTP client created when HTTPClient is nil.
	HTTP httpclient.Config
	// HTTPClient optionally overrides the outbound HTTP client constructed from HTTP.
	HTTPClient *http.Client
	// MeterProvider optionally supplies an OpenTelemetry meter provider for outbound HTTP instrumentation.
	MeterProvider metric.MeterProvider
	// TracerProvider optionally supplies an OpenTelemetry tracer provider for outbound HTTP instrumentation.
	TracerProvider trace.TracerProvider
	// Now optionally supplies a clock for ID token and JWKS validation (defaults to time.Now().UTC()).
	Now func() time.Time
	// OnOperation is an optional telemetry/logging hook invoked after discovery, exchange, and verification calls.
	OnOperation func(ctx context.Context, operation string, err error, dur time.Duration)
}

// VerifiedClaims holds the cryptographically verified standard and group claims from an OIDC ID token.
type VerifiedClaims struct {
	// Issuer is the verified iss claim.
	Issuer string
	// Subject is the verified non-empty sub claim.
	Subject string
	// Email is the decoded email claim, if present.
	Email string
	// DisplayName is the decoded name claim, if present.
	DisplayName string
	// AvatarURL is the trimmed picture claim, if present.
	AvatarURL string
	// EmailVerified is true only when the email_verified claim is JSON boolean true.
	EmailVerified bool
	// Groups holds string entries decoded from the configured groups claim.
	Groups []string
	// TokenID is the decoded jti claim, if present.
	TokenID string
	// TokenExpiry is the verified exp timestamp.
	TokenExpiry time.Time
}

// Provider performs singleflight-deduplicated OIDC discovery, bounded JWKS caching,
// authorization URL construction with origin validation, and hardened ID token verification.
type Provider struct {
	issuer             string
	clientID           string
	clientSecret       config.Secret
	redirectURL        string
	scopes             []string
	groupsClaim        string
	allowedOrigins     []string
	allowedSigningAlgs []string
	httpClient         *http.Client
	nowFn              func() time.Time
	onOperation        func(ctx context.Context, operation string, err error, dur time.Duration)

	mu         sync.Mutex
	discovered *oidc.Provider
	keySet     oidc.KeySet
	discoverSF singleflight.Group
}

type discoveredOIDC struct {
	provider *oidc.Provider
	keySet   oidc.KeySet
}

// NewProvider constructs an OIDC Provider without performing network I/O.
func NewProvider(cfg Config) *Provider {
	scopes := slices.Clone(cfg.Scopes)
	if len(scopes) == 0 {
		scopes = []string{oidc.ScopeOpenID, oidc.ScopeEmail, oidc.ScopeProfile}
	}
	groupsClaim := strings.TrimSpace(cfg.GroupsClaim)
	if groupsClaim == "" {
		groupsClaim = DefaultGroupsClaim
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = NewHTTPClient(cfg.HTTP, cfg.TracerProvider, cfg.MeterProvider)
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Provider{
		issuer:             strings.TrimSpace(cfg.Issuer),
		clientID:           strings.TrimSpace(cfg.ClientID),
		clientSecret:       cfg.ClientSecret,
		redirectURL:        strings.TrimSpace(cfg.RedirectURL),
		scopes:             scopes,
		groupsClaim:        groupsClaim,
		allowedOrigins:     NormalizeAllowedOrigins(cfg.AllowedAuthorizeOrigins, cfg.Issuer),
		allowedSigningAlgs: ResolveAllowedSigningAlgs(cfg.AllowedSigningAlgs),
		httpClient:         httpClient,
		nowFn:              nowFn,
		onOperation:        cfg.OnOperation,
	}
}

// DefaultAllowedSigningAlgs returns the default PQC/CNSA 2.0-aligned asymmetric OIDC ID token signing algorithms
// supported by go-oidc/v3. ES256 and EdDSA are excluded by default; RS256 is included for interoperability.
func DefaultAllowedSigningAlgs() []string {
	return []string{
		oidc.RS384,
		oidc.RS512,
		oidc.PS384,
		oidc.PS512,
		oidc.ES384,
		oidc.ES512,
		oidc.RS256,
	}
}

// ValidateAllowedSigningAlgs validates an operator-supplied list of asymmetric OIDC JWS signing algorithms.
func ValidateAllowedSigningAlgs(algs []string) error {
	for _, raw := range algs {
		switch strings.TrimSpace(raw) {
		case oidc.RS256, oidc.RS384, oidc.RS512,
			oidc.PS256, oidc.PS384, oidc.PS512,
			oidc.ES256, oidc.ES384, oidc.ES512,
			oidc.EdDSA:
		default:
			return fmt.Errorf("unsupported OIDC signing algorithm %q", raw)
		}
	}
	return nil
}

// ResolveAllowedSigningAlgs trims, deduplicates, and falls back to DefaultAllowedSigningAlgs when empty.
func ResolveAllowedSigningAlgs(configured []string) []string {
	var out []string
	for _, raw := range configured {
		if alg := strings.TrimSpace(raw); alg != "" && !slices.Contains(out, alg) {
			out = append(out, alg)
		}
	}
	if len(out) == 0 {
		return DefaultAllowedSigningAlgs()
	}
	return out
}

// EndpointOrigin normalizes an HTTP/HTTPS URL to lowercase scheme://host[:port] without userinfo.
func EndpointOrigin(endpoint string) string {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != httpkit.SchemeHTTP && u.Scheme != httpkit.SchemeHTTPS) {
		return ""
	}
	return strings.ToLower(u.Scheme + "://" + u.Host)
}

// NormalizeAllowedOrigins normalizes, deduplicates, and sorts permitted origins, falling back to fallbackEndpoint.
func NormalizeAllowedOrigins(configured []string, fallbackEndpoint string) []string {
	var out []string
	for _, raw := range configured {
		if origin := EndpointOrigin(raw); origin != "" && !slices.Contains(out, origin) {
			out = append(out, origin)
		}
	}
	if len(out) == 0 {
		if origin := EndpointOrigin(fallbackEndpoint); origin != "" {
			out = append(out, origin)
		}
	}
	slices.Sort(out)
	return out
}

// OriginAllowed reports whether endpoint's normalized origin is present in allowedOrigins.
func OriginAllowed(endpoint string, allowedOrigins []string) bool {
	origin := EndpointOrigin(endpoint)
	return origin != "" && slices.Contains(allowedOrigins, origin)
}

// NewHTTPClient builds a timeout-enforced external HTTP client with traceparent suppression and redirects disabled
// so authorization codes, client secrets, and tokens are never forwarded across upstream redirects.
// Any zero or non-positive timeout or pool-sizing fields on cfg inherit defaults from httpclient.DefaultTrustedConfig().
func NewHTTPClient(cfg httpclient.Config, tp trace.TracerProvider, mp metric.MeterProvider) *http.Client {
	cfg = mergeDefaultHTTPClientConfig(cfg)
	var otelOpts []otelhttp.Option
	if tp != nil {
		otelOpts = append(otelOpts, otelhttp.WithTracerProvider(tp))
	}
	if mp != nil {
		otelOpts = append(otelOpts, otelhttp.WithMeterProvider(mp))
	}
	client := httpclient.NewExternal(cfg, otelOpts...)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client
}

func mergeDefaultHTTPClientConfig(cfg httpclient.Config) httpclient.Config {
	def := httpclient.DefaultTrustedConfig()
	if cfg.Timeout <= 0 {
		cfg.Timeout = def.Timeout
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = def.DialTimeout
	}
	if cfg.KeepAlive <= 0 {
		cfg.KeepAlive = def.KeepAlive
	}
	if cfg.TLSHandshakeTimeout <= 0 {
		cfg.TLSHandshakeTimeout = def.TLSHandshakeTimeout
	}
	if cfg.ResponseHeaderTimeout <= 0 {
		cfg.ResponseHeaderTimeout = def.ResponseHeaderTimeout
	}
	if cfg.IdleConnTimeout <= 0 {
		cfg.IdleConnTimeout = def.IdleConnTimeout
	}
	if cfg.MaxIdleConns <= 0 {
		cfg.MaxIdleConns = def.MaxIdleConns
	}
	if cfg.MaxIdleConnsPerHost <= 0 {
		cfg.MaxIdleConnsPerHost = def.MaxIdleConnsPerHost
	}
	return cfg
}

// ClientID returns the configured OAuth2/OIDC client identifier.
func (p *Provider) ClientID() string {
	if p == nil {
		return ""
	}
	return p.clientID
}

// AllowedAuthorizeOrigins returns a defensive copy of the permitted authorization endpoint origins.
func (p *Provider) AllowedAuthorizeOrigins() []string {
	if p == nil {
		return nil
	}
	return slices.Clone(p.allowedOrigins)
}

// HTTPClient returns the outbound HTTP client used by this Provider.
func (p *Provider) HTTPClient() *http.Client {
	if p == nil {
		return nil
	}
	return p.httpClient
}

// Timeout returns the effective bounded timeout used for discovery, JWKS, and token exchange operations.
func (p *Provider) Timeout() time.Duration {
	if p != nil && p.httpClient != nil && p.httpClient.Timeout > 0 {
		return p.httpClient.Timeout
	}
	return DefaultTimeout
}

// Discover resolves and caches the issuer discovery document and bounded CachingKeySet using singleflight.
// Discovery runs on a detached timeout-bounded context so one canceled caller does not abort concurrent waiters.
func (p *Provider) Discover(ctx context.Context) (*oidc.Provider, oidc.KeySet, error) {
	if cached, cachedKeys, ok := p.cachedDiscovery(); ok {
		return cached, cachedKeys, nil
	}
	ch := p.discoverSF.DoChan("discover", func() (any, error) {
		// Re-check inside singleflight in case another discovery completed before entering.
		if cached, cachedKeys, ok := p.cachedDiscovery(); ok {
			return discoveredOIDC{provider: cached, keySet: cachedKeys}, nil
		}
		discCtx, cancel := context.WithTimeout(oidc.ClientContext(context.WithoutCancel(ctx), p.httpClient), p.Timeout())
		defer cancel()
		start := time.Now()
		provider, err := oidc.NewProvider(discCtx, p.issuer)
		p.recordOperation(discCtx, OpDiscover, err, time.Since(start))
		if err != nil {
			return nil, err
		}
		var meta struct {
			JWKSURL string `json:"jwks_uri"`
		}
		var ks oidc.KeySet
		if claimErr := provider.Claims(&meta); claimErr == nil && strings.TrimSpace(meta.JWKSURL) != "" {
			ks = NewCachingKeySet(meta.JWKSURL, p.httpClient, p.Timeout(), p.now)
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

// AuthURL builds the authorization redirect URL using PKCE S256, state, nonce, and any additional options
// after verifying the discovered authorization endpoint against AllowedAuthorizeOrigins.
func (p *Provider) AuthURL(ctx context.Context, state, verifier, nonce string, extraOpts ...oauth2.AuthCodeOption) (string, error) {
	ctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, p.httpClient), p.Timeout())
	defer cancel()

	cfg, _, _, err := p.oauth2Config(ctx)
	if err != nil {
		return "", err
	}
	if !OriginAllowed(cfg.Endpoint.AuthURL, p.allowedOrigins) {
		return "", errors.New("invalid provider authorization origin")
	}
	opts := make([]oauth2.AuthCodeOption, 0, 2+len(extraOpts))
	opts = append(opts, oauth2.S256ChallengeOption(verifier), oidc.Nonce(nonce))
	opts = append(opts, extraOpts...)
	return cfg.AuthCodeURL(state, opts...), nil
}

// Exchange exchanges the authorization code with PKCE verifier and verifies the returned ID token.
func (p *Provider) Exchange(ctx context.Context, code, verifier, nonce string) (VerifiedClaims, error) {
	ctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, p.httpClient), p.Timeout())
	defer cancel()

	cfg, provider, keySet, err := p.oauth2Config(ctx)
	if err != nil {
		return VerifiedClaims{}, err
	}
	exchStart := time.Now()
	token, err := cfg.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	p.recordOperation(ctx, OpExchange, err, time.Since(exchStart))
	if err != nil {
		return VerifiedClaims{}, err
	}
	raw, ok := token.Extra(idTokenExtra).(string)
	if !ok {
		return VerifiedClaims{}, errors.New("missing ID token")
	}
	return p.verifyRawIDToken(ctx, provider, keySet, raw, nonce)
}

// VerifyIDToken validates a client-submitted OIDC ID token against issuer discovery keys, audience, expiry, and nonce.
func (p *Provider) VerifyIDToken(ctx context.Context, rawIDToken, nonce string) (VerifiedClaims, error) {
	rawIDToken = strings.TrimSpace(rawIDToken)
	if rawIDToken == "" || nonce == "" {
		return VerifiedClaims{}, errors.New("missing ID token or nonce")
	}
	ctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, p.httpClient), p.Timeout())
	defer cancel()

	provider, keySet, err := p.Discover(ctx)
	if err != nil {
		return VerifiedClaims{}, err
	}
	start := time.Now()
	claims, err := p.verifyRawIDToken(ctx, provider, keySet, rawIDToken, nonce)
	p.recordOperation(ctx, OpVerifyIDToken, err, time.Since(start))
	return claims, err
}

func (p *Provider) cachedDiscovery() (*oidc.Provider, oidc.KeySet, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.discovered == nil {
		return nil, nil, false
	}
	return p.discovered, p.keySet, true
}

func (p *Provider) oauth2Config(ctx context.Context) (oauth2.Config, *oidc.Provider, oidc.KeySet, error) {
	provider, keySet, err := p.Discover(ctx)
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

func (p *Provider) verifyRawIDToken(ctx context.Context, provider *oidc.Provider, keySet oidc.KeySet, raw, nonce string) (VerifiedClaims, error) {
	if raw == "" || nonce == "" {
		return VerifiedClaims{}, errors.New("invalid ID token subject or nonce")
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
		return VerifiedClaims{}, err
	}
	if idToken.Subject == "" || subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(nonce)) != 1 {
		return VerifiedClaims{}, errors.New("invalid ID token subject or nonce")
	}
	if idToken.IssuedAt.IsZero() || idToken.IssuedAt.After(p.now().Add(maxIDTokenSkew)) {
		return VerifiedClaims{}, errors.New("invalid ID token issued-at timestamp")
	}
	var allClaims map[string]jsontext.Value
	if err := idToken.Claims(&allClaims); err != nil {
		return VerifiedClaims{}, err
	}
	if err := p.validateAuthorizedParty(idToken.Audience, allClaims); err != nil {
		return VerifiedClaims{}, err
	}
	return VerifiedClaims{
		Issuer:        idToken.Issuer,
		Subject:       idToken.Subject,
		Email:         decodeJSONString(allClaims["email"]),
		DisplayName:   decodeJSONString(allClaims["name"]),
		AvatarURL:     strings.TrimSpace(decodeJSONString(allClaims["picture"])),
		EmailVerified: decodeJSONBool(allClaims["email_verified"]),
		Groups:        decodeStringSlice(allClaims[p.groupsClaim]),
		TokenID:       decodeJSONString(allClaims["jti"]),
		TokenExpiry:   idToken.Expiry,
	}, nil
}

func (p *Provider) validateAuthorizedParty(audience []string, allClaims map[string]jsontext.Value) error {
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

func (p *Provider) now() time.Time {
	if p.nowFn != nil {
		return p.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (p *Provider) recordOperation(ctx context.Context, operation string, err error, dur time.Duration) {
	if p.onOperation != nil {
		p.onOperation(ctx, operation, err, dur)
	}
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
