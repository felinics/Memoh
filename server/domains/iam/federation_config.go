package iam

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/oauthprov"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

const (
	defaultGoogleIssuerURL   = "https://accounts.google.com"
	defaultGitHubAuthURL     = "https://github.com/login/oauth/authorize"
	maxOAuthDisplayNameRunes = 64
	//nolint:gosec // G101: public GitHub OAuth endpoint URL, not a credential.
	defaultGitHubTokenURL   = "https://github.com/login/oauth/access_token"
	defaultGitHubAPIBaseURL = "https://api.github.com"
)

// CustomerOAuthConfig configures the independently enabled customer sign-in providers.
type CustomerOAuthConfig struct {
	DisplayOrder []string           `json:"display_order,omitzero" doc:"Optional ordered list of lowercase customer OAuth provider slugs controlling display order on sign-in pages (unlisted registered providers follow alphabetically)"`
	Google       GoogleOAuthConfig  `json:"google,omitzero"`
	GitHub       GitHubOAuthConfig  `json:"github,omitzero"`
	Apple        AppleOAuthConfig   `json:"apple,omitzero"`
	OIDC         CustomerOIDCConfig `json:"oidc,omitzero" doc:"Optional generic OpenID Connect provider for customer sign-in"`
}

// GoogleOAuthConfig configures Google OIDC sign-in and optional Google One Tap (FedCM).
type GoogleOAuthConfig struct {
	Enabled                 bool          `json:"enabled" doc:"Whether Google customer sign-in is enabled"`
	IssuerURL               string        `json:"issuer_url" doc:"Google OpenID Connect issuer URL (defaults to https://accounts.google.com)"`
	ClientID                string        `json:"client_id" doc:"Google OAuth 2.0 client identifier"`
	ClientSecret            config.Secret `json:"client_secret" doc:"Google OAuth 2.0 client secret used during authorization code exchange"`
	GroupsClaim             string        `json:"groups_claim,omitzero" doc:"Optional ID token claim name carrying group memberships"`
	AllowedAuthorizeOrigins []string      `json:"allowed_authorize_origins,omitzero" doc:"Optional extra allowed authorization endpoint origins beyond the issuer origin"`
	AllowedSigningAlgs      []string      `json:"allowed_signing_algs,omitzero" doc:"Allowed Google ID token JWS signing algorithms (defaults to RS384, RS512, PS384, PS512, ES384, ES512, RS256; excludes ES256 and EdDSA by default)"`
	OneTapEnabled           bool          `json:"one_tap_enabled,omitzero" doc:"Whether Google One Tap (FedCM) ID token sign-in is enabled on the login page (requires google.enabled)"`
}

// CustomerOIDCConfig configures a generic OpenID Connect identity provider for customer sign-in.
type CustomerOIDCConfig struct {
	Enabled                 bool          `json:"enabled" doc:"Whether generic customer OIDC sign-in is enabled"`
	DisplayName             string        `json:"display_name,omitzero" doc:"Optional display label shown for the generic customer OIDC provider on sign-in and account views (defaults to OIDC)"`
	IssuerURL               string        `json:"issuer_url,omitzero" doc:"OpenID Connect issuer base URL supporting /.well-known/openid-configuration discovery"`
	ClientID                string        `json:"client_id,omitzero" doc:"OIDC client identifier registered with the external identity provider"`
	ClientSecret            config.Secret `json:"client_secret,omitzero" doc:"OIDC client secret used during authorization code exchange"`
	Scopes                  []string      `json:"scopes,omitzero" doc:"Optional OAuth2/OIDC scopes requested during login (defaults to openid, email, profile)"`
	AllowedAuthorizeOrigins []string      `json:"allowed_authorize_origins,omitzero" doc:"Optional extra allowed authorization endpoint origins beyond the issuer origin"`
	AllowedSigningAlgs      []string      `json:"allowed_signing_algs,omitzero" doc:"Allowed customer OIDC ID token JWS signing algorithms (defaults to RS384, RS512, PS384, PS512, ES384, ES512, RS256; excludes ES256 and EdDSA by default)"`
}

// OIDCProviderConfig configures a customer OIDC client using a shared secret.
type OIDCProviderConfig struct {
	Enabled                 bool          `json:"enabled"`
	IssuerURL               string        `json:"issuer_url"`
	ClientID                string        `json:"client_id"`
	ClientSecret            config.Secret `json:"client_secret"`
	GroupsClaim             string        `json:"groups_claim,omitzero"`
	AllowedAuthorizeOrigins []string      `json:"allowed_authorize_origins,omitzero"`
	AllowedSigningAlgs      []string      `json:"allowed_signing_algs,omitzero" doc:"Allowed OIDC ID token JWS signing algorithms (defaults to RS384, RS512, PS384, PS512, ES384, ES512, RS256; excludes ES256 and EdDSA by default)"`
}

// GitHubOAuthConfig configures GitHub's OAuth endpoints and API.
type GitHubOAuthConfig struct {
	Enabled                 bool          `json:"enabled"`
	AuthURL                 string        `json:"auth_url"`
	TokenURL                string        `json:"token_url"`
	APIBaseURL              string        `json:"api_base_url"`
	ClientID                string        `json:"client_id"`
	ClientSecret            config.Secret `json:"client_secret"`
	AllowedAuthorizeOrigins []string      `json:"allowed_authorize_origins,omitzero"`
}

// AppleOAuthConfig configures Apple Sign-In and the key used for client authentication.
type AppleOAuthConfig struct {
	Enabled                 bool          `json:"enabled"`
	IssuerURL               string        `json:"issuer_url"`
	ClientID                string        `json:"client_id"`
	TeamID                  string        `json:"team_id"`
	KeyID                   string        `json:"key_id"`
	PrivateKeyPEM           config.Secret `json:"private_key_pem"`
	AllowedAuthorizeOrigins []string      `json:"allowed_authorize_origins,omitzero"`
	AllowedSigningAlgs      []string      `json:"allowed_signing_algs,omitzero" doc:"Allowed Apple ID token JWS signing algorithms (defaults to RS384, RS512, PS384, PS512, ES384, ES512, RS256; excludes ES256 and EdDSA by default)"`
}

func defaultCustomerOAuth() CustomerOAuthConfig {
	return CustomerOAuthConfig{
		Google: GoogleOAuthConfig{IssuerURL: defaultGoogleIssuerURL},
		GitHub: GitHubOAuthConfig{
			AuthURL: defaultGitHubAuthURL, TokenURL: defaultGitHubTokenURL, APIBaseURL: defaultGitHubAPIBaseURL,
		},
		Apple: AppleOAuthConfig{IssuerURL: oauthprov.AppleIssuer},
	}
}

// OrderOAuthProviders orders registered customer OAuth provider names by displayOrder first
// (skipping unregistered entries), followed by remaining registered providers in alphabetical order.
func OrderOAuthProviders(registered, displayOrder []string) []string {
	if len(registered) == 0 {
		return nil
	}
	registeredSet := make(map[string]struct{}, len(registered))
	for _, name := range registered {
		registeredSet[name] = struct{}{}
	}
	out := make([]string, 0, len(registered))
	seen := make(map[string]struct{}, len(registered))
	for _, raw := range displayOrder {
		name := strings.TrimSpace(raw)
		if _, ok := registeredSet[name]; !ok {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	for _, name := range registered {
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out
}

func normalizedOAuthDisplayOrder(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func (c Config) withFederationDefaults() Config {
	d := DefaultConfig()
	defaultString(&c.PublicBaseURL, d.PublicBaseURL)
	defaultString(&c.FrontendBaseURL, d.FrontendBaseURL)
	defaultString(&c.OAuth.Google.IssuerURL, d.OAuth.Google.IssuerURL)
	defaultString(&c.OAuth.Apple.IssuerURL, d.OAuth.Apple.IssuerURL)
	defaultString(&c.OAuth.GitHub.AuthURL, d.OAuth.GitHub.AuthURL)
	defaultString(&c.OAuth.GitHub.TokenURL, d.OAuth.GitHub.TokenURL)
	defaultString(&c.OAuth.GitHub.APIBaseURL, d.OAuth.GitHub.APIBaseURL)
	c.PublicBaseURL = strings.TrimSuffix(c.PublicBaseURL, "/")
	c.FrontendBaseURL = strings.TrimSuffix(c.FrontendBaseURL, "/")
	c.OAuth.GitHub.APIBaseURL = strings.TrimSuffix(c.OAuth.GitHub.APIBaseURL, "/")
	c.OAuth.OIDC.DisplayName = strings.TrimSpace(c.OAuth.OIDC.DisplayName)
	return c
}

func validateAuthURL(name, value string, allowPath, allowPrivateHTTP bool) error {
	if err := httpclient.ValidateExternalURL(value, true); err != nil {
		return fmt.Errorf("iam: invalid %s URL: %w", name, err)
	}
	u, err := url.Parse(strings.TrimSpace(value))
	if err != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (!allowPath && u.Path != "" && u.Path != "/") {
		return fmt.Errorf("iam: invalid %s URL", name)
	}
	if u.Scheme == httpkit.SchemeHTTPS {
		return nil
	}
	if u.Scheme == httpkit.SchemeHTTP && (allowPrivateHTTP || httpclient.IsLoopbackHost(u.Hostname())) {
		return nil
	}
	return fmt.Errorf("iam: %s requires HTTPS outside loopback", name)
}

func validateOriginList(name string, origins []string, allowPrivateHTTP bool) error {
	for _, raw := range origins {
		origin := strings.TrimSpace(raw)
		if origin == "" {
			continue
		}
		if err := validateAuthURL(name, origin, false, allowPrivateHTTP); err != nil {
			return err
		}
	}
	return nil
}

func (c Config) validateFederation(opts ValidateOptions) error {
	for _, base := range []struct{ name, value string }{
		{"public_base_url", c.PublicBaseURL},
		{"frontend_base_url", c.FrontendBaseURL},
	} {
		if err := validateAuthURL(base.name, base.value, false, opts.AllowPrivateHTTP); err != nil {
			return err
		}
	}
	return c.validateOAuthProviders(opts)
}

func (c Config) validateOAuthProviders(opts ValidateOptions) error {
	if err := validateOAuthDisplayOrder(c.OAuth.DisplayOrder); err != nil {
		return err
	}
	g, gh, a, co := c.OAuth.Google, c.OAuth.GitHub, c.OAuth.Apple, c.OAuth.OIDC
	if g.OneTapEnabled && !g.Enabled {
		return errors.New("iam: oauth.google.one_tap_enabled requires oauth.google.enabled")
	}
	providers := []struct {
		enabled                  bool
		name, endpoint, clientID string
		secret                   config.Secret
		origins, signingAlgs     []string
	}{
		{g.Enabled, "Google issuer", g.IssuerURL, g.ClientID, g.ClientSecret, g.AllowedAuthorizeOrigins, g.AllowedSigningAlgs},
		{gh.Enabled, "GitHub authorization", gh.AuthURL, gh.ClientID, gh.ClientSecret, gh.AllowedAuthorizeOrigins, nil},
		{co.Enabled, "customer OIDC issuer", co.IssuerURL, co.ClientID, co.ClientSecret, co.AllowedAuthorizeOrigins, co.AllowedSigningAlgs},
	}
	for _, p := range providers {
		if err := validateSharedSecretProvider(p.enabled, p.name, p.endpoint, p.clientID, p.secret, p.origins, p.signingAlgs, opts.AllowPrivateHTTP); err != nil {
			return err
		}
	}
	if err := validateCustomerOIDCDisplayName(co.DisplayName); err != nil {
		return err
	}
	if err := validateCustomerOIDCScopes(co); err != nil {
		return err
	}
	if err := validateGitHubEndpoints(gh, opts.AllowPrivateHTTP); err != nil {
		return err
	}
	return validateAppleConfig(a, opts.AllowPrivateHTTP)
}

func validateOAuthDisplayOrder(order []string) error {
	if len(order) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(order))
	for i, raw := range order {
		slug := strings.TrimSpace(raw)
		if !authMethodSlugPattern.MatchString(slug) {
			return fmt.Errorf("iam: oauth.display_order[%d] must be a lowercase provider slug matching ^[a-z][a-z0-9_-]{0,63}$", i)
		}
		if _, dup := seen[slug]; dup {
			return fmt.Errorf("iam: oauth.display_order contains duplicate provider %q", slug)
		}
		seen[slug] = struct{}{}
	}
	return nil
}

func validateCustomerOIDCDisplayName(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if utf8.RuneCountInString(trimmed) > maxOAuthDisplayNameRunes {
		return fmt.Errorf("iam: customer OIDC display_name must be at most %d characters", maxOAuthDisplayNameRunes)
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return errors.New("iam: customer OIDC display_name must not contain control characters")
		}
	}
	return nil
}

func validateCustomerOIDCScopes(co CustomerOIDCConfig) error {
	if !co.Enabled || len(co.Scopes) == 0 {
		return nil
	}
	hasOpenID := false
	for _, raw := range co.Scopes {
		s := strings.TrimSpace(raw)
		if s == "" || strings.IndexFunc(s, unicode.IsSpace) >= 0 {
			return errors.New("iam: customer OIDC scopes must be non-empty tokens without whitespace")
		}
		if s == "openid" {
			hasOpenID = true
		}
	}
	if !hasOpenID {
		return errors.New("iam: customer OIDC scopes must include \"openid\"")
	}
	return nil
}

func validateSharedSecretProvider(enabled bool, name, endpoint, clientID string, secret config.Secret, origins, signingAlgs []string, allowPrivateHTTP bool) error {
	if err := oauthprov.ValidateAllowedSigningAlgs(signingAlgs); err != nil {
		return fmt.Errorf("iam: %s allowed_signing_algs: %w", name, err)
	}
	if !enabled {
		return nil
	}
	if err := validateAuthURL(name, endpoint, true, allowPrivateHTTP); err != nil {
		return err
	}
	if strings.TrimSpace(clientID) == "" || secret.IsEmpty() {
		return fmt.Errorf("iam: %s requires a client ID and secret", name)
	}
	return validateOriginList(name+" allowed_authorize_origins", origins, allowPrivateHTTP)
}

func validateGitHubEndpoints(gh GitHubOAuthConfig, allowPrivateHTTP bool) error {
	if !gh.Enabled {
		return nil
	}
	if err := validateAuthURL("GitHub token", gh.TokenURL, true, allowPrivateHTTP); err != nil {
		return err
	}
	return validateAuthURL("GitHub API", gh.APIBaseURL, true, allowPrivateHTTP)
}

func validateAppleConfig(a AppleOAuthConfig, allowPrivateHTTP bool) error {
	if err := oauthprov.ValidateAllowedSigningAlgs(a.AllowedSigningAlgs); err != nil {
		return fmt.Errorf("iam: Apple allowed_signing_algs: %w", err)
	}
	if !a.Enabled {
		return nil
	}
	if err := validateAuthURL("Apple issuer", a.IssuerURL, true, allowPrivateHTTP); err != nil {
		return err
	}
	if strings.TrimSpace(a.ClientID) == "" || strings.TrimSpace(a.TeamID) == "" || strings.TrimSpace(a.KeyID) == "" {
		return errors.New("iam: Apple client_id, team_id and key_id are required")
	}
	if _, err := oauthprov.ParseAppleKey(a.PrivateKeyPEM); err != nil {
		return fmt.Errorf("iam: invalid Apple private key: %w", err)
	}
	return validateOriginList("Apple allowed_authorize_origins", a.AllowedAuthorizeOrigins, allowPrivateHTTP)
}
