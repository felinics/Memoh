package oauthprov

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/oauth2"

	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

const (
	githubProviderName     = "github"
	githubUserPath         = "/user"
	githubUserEmailsPath   = "/user/emails"
	githubScopeReadUser    = "read:user"
	githubScopeUserEmail   = "user:email"
	githubAcceptMediaType  = "application/vnd.github+json"
	maxGitHubResponseBytes = 1 << 20
)

var _ iamspi.IdentityProvider = (*GitHubProvider)(nil)

// GitHubConfig configures the GitHub OAuth2 identity provider driver.
type GitHubConfig struct {
	ClientID                string
	ClientSecret            config.Secret
	RedirectURL             string
	Endpoint                oauth2.Endpoint
	APIBaseURL              string
	AllowedAuthorizeOrigins []string
	CommonOptions
}

// GitHubProvider implements iamspi.IdentityProvider for GitHub OAuth2 sign-in.
// GitHub email addresses are never treated as authoritative for automatic account linking.
type GitHubProvider struct {
	providerBase
	clientID       string
	clientSecret   config.Secret
	redirectURL    string
	endpoint       oauth2.Endpoint
	apiBaseURL     string
	allowedOrigins []string
}

// NewGitHub constructs a GitHubProvider without performing network I/O.
func NewGitHub(cfg GitHubConfig) *GitHubProvider {
	endpoint := cfg.Endpoint
	endpoint.AuthStyle = oauth2.AuthStyleInParams
	return &GitHubProvider{
		providerBase:   newProviderBase(githubProviderName, cfg.CommonOptions),
		clientID:       strings.TrimSpace(cfg.ClientID),
		clientSecret:   cfg.ClientSecret,
		redirectURL:    strings.TrimSpace(cfg.RedirectURL),
		endpoint:       endpoint,
		apiBaseURL:     strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/"),
		allowedOrigins: normalizeAllowedOrigins(cfg.AllowedAuthorizeOrigins, endpoint.AuthURL),
	}
}

func (p *GitHubProvider) Name() string        { return githubProviderName }
func (p *GitHubProvider) DisplayName() string { return "" }

func (p *GitHubProvider) Plane() iamspi.IdentityPlane { return iamspi.IdentityPlaneCustomer }

func (p *GitHubProvider) CallbackMethod() string                                   { return http.MethodGet }
func (p *GitHubProvider) AllowsCrossSitePost() bool                                { return false }
func (p *GitHubProvider) AuthoritativeEmail() bool                                 { return false }
func (p *GitHubProvider) AllowsAutoLink() bool                                     { return false }
func (p *GitHubProvider) AllowedAuthorizeOrigins() []string                        { return slices.Clone(p.allowedOrigins) }
func (p *GitHubProvider) ExtractCallbackHints(map[string]string) map[string]string { return nil }

// AuthURL builds the GitHub OAuth2 authorization URL with PKCE S256 and state.
func (p *GitHubProvider) AuthURL(_ context.Context, state, verifier, _ string) (string, error) {
	if !originAllowed(p.endpoint.AuthURL, p.allowedOrigins) {
		return "", errors.New("invalid provider authorization origin")
	}
	cfg := p.oauth2Config()
	return cfg.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier)), nil
}

// Exchange exchanges the authorization code and fetches the GitHub user profile and verified primary email.
func (p *GitHubProvider) Exchange(ctx context.Context, code, verifier, _ string) (iamspi.ExternalAuthIdentity, error) {
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, oauth2.HTTPClient, p.httpClient), p.exchangeTimeout())
	defer cancel()

	cfg := p.oauth2Config()
	exchStart := time.Now()
	token, err := cfg.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	p.recordDuration(ctx, oauthOpExchange, err, time.Since(exchStart))
	if err != nil {
		return iamspi.ExternalAuthIdentity{}, err
	}

	infoStart := time.Now()
	identity, infoErr := p.fetchIdentity(ctx, token)
	p.recordDuration(ctx, oauthOpUserinfo, infoErr, time.Since(infoStart))
	return identity, infoErr
}

func (p *GitHubProvider) oauth2Config() oauth2.Config {
	return oauth2.Config{
		ClientID:     p.clientID,
		ClientSecret: p.clientSecret.ExposeSecret(),
		RedirectURL:  p.redirectURL,
		Endpoint:     p.endpoint,
		Scopes:       []string{githubScopeReadUser, githubScopeUserEmail},
	}
}

func (p *GitHubProvider) fetchIdentity(ctx context.Context, token *oauth2.Token) (iamspi.ExternalAuthIdentity, error) {
	var user struct {
		ID        int64  `json:"id"`
		Login     string `json:"login"`
		Name      string `json:"name"`
		AvatarURL string `json:"avatar_url"`
	}
	if err := p.githubGet(ctx, token, githubUserPath, &user); err != nil {
		return iamspi.ExternalAuthIdentity{}, err
	}
	if user.ID <= 0 {
		return iamspi.ExternalAuthIdentity{}, errors.New("invalid GitHub user ID")
	}
	var emails []struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified bool   `json:"verified"`
	}
	if err := p.githubGet(ctx, token, githubUserEmailsPath, &emails); err != nil {
		return iamspi.ExternalAuthIdentity{}, err
	}
	result := iamspi.ExternalAuthIdentity{
		Subject:     strconv.FormatInt(user.ID, 10),
		DisplayName: user.Name,
		AvatarURL:   strings.TrimSpace(user.AvatarURL),
	}
	if result.DisplayName == "" {
		result.DisplayName = user.Login
	}
	for _, email := range emails {
		if email.Primary && email.Verified {
			result.Email = email.Email
			result.EmailVerified = true
			break
		}
	}
	// GitHub is never authoritative for email-based automatic account linking.
	return result, nil
}

func (p *GitHubProvider) githubGet(ctx context.Context, token *oauth2.Token, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.apiBaseURL+path, nil)
	if err != nil {
		return err
	}
	token.SetAuthHeader(req)
	req.Header.Set(httpkit.HeaderAccept, githubAcceptMediaType)
	res, err := p.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return errors.New("request to GitHub API failed")
	}
	return json.UnmarshalRead(io.LimitReader(res.Body, maxGitHubResponseBytes), out)
}
