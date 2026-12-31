package iam

import (
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/oauth2"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/oauthprov"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/transport"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
)

const (
	oauthCallbackSuffix = "/callback"
	providerGoogle      = "google"
	providerGitHub      = "github"
	providerApple       = "apple"
	providerOIDC        = "oidc"
)

func buildFederationWiring(
	cfg Config,
	extraProviders []iamspi.IdentityProvider,
	mp metric.MeterProvider,
	tp trace.TracerProvider,
	logger *slog.Logger,
	nowFn func() time.Time,
) (*iamspi.IdentityProviderRegistry, iamspi.IDTokenVerifier, shared.FederationSettings, transport.Options) {
	reg, err := iamspi.NewIdentityProviderRegistry()
	if err != nil {
		panic(fmt.Sprintf("iam: init identity provider registry: %v", err))
	}
	common := oauthprov.CommonOptions{
		HTTP: cfg.OutboundHTTP, MeterProvider: mp, TracerProvider: tp, Logger: logger, Now: nowFn,
	}
	googleVerifier := registerBuiltInProviders(reg, cfg, common)
	registerExtensionProviders(reg, extraProviders)

	var loginMFADelegate string
	if cfg.OAuth.OIDC.Enabled && cfg.OAuth.OIDC.SkipLocalMFA {
		loginMFADelegate = providerOIDC
	}

	fedSettings := shared.FederationSettings{
		StateTTL:                  time.Duration(cfg.OAuthStateTTLMinutes) * time.Minute,
		DefaultClientName:         cfg.DefaultCLIClientName,
		DeviceLifetime:            time.Duration(cfg.DeviceCodeTTLMinutes) * time.Minute,
		DevicePollInterval:        cfg.DevicePollIntervalSeconds,
		DevicePollRateLimitWindow: cfg.DevicePollRateLimitWindow,
		GoogleOneTapEnabled:       cfg.OAuth.Google.Enabled && cfg.OAuth.Google.OneTapEnabled,
		LoginMFADelegate:          loginMFADelegate,
	}
	transportOpts := transport.Options{
		SessionCookieName:        cfg.SessionCookieName,
		OAuthStateTTL:            time.Duration(cfg.OAuthStateTTLMinutes) * time.Minute,
		MFATicketTTL:             time.Duration(cfg.FactorChallengeTTLMinutes) * time.Minute,
		SignupTicketTTL:          time.Duration(cfg.SignupTicketTTLMinutes) * time.Minute,
		OneTapNonceTTL:           time.Duration(cfg.OAuthStateTTLMinutes) * time.Minute,
		PublicBaseURL:            cfg.PublicBaseURL,
		FrontendBaseURL:          cfg.FrontendBaseURL,
		CustomerAuthorizeOrigins: reg.AllowedAuthorizeOrigins(),
		LoginPath:                cfg.Routes.LoginPath,
		MFAPath:                  cfg.Routes.MFAPath,
		SignupCompletePath:       cfg.Routes.SignupCompletePath,
		DeviceVerifyPath:         cfg.Routes.DeviceVerifyPath,
		EmailChangeCancelPath:    cfg.Routes.EmailChangeCancelPath,
		EmailChangeResultPath:    cfg.Routes.EmailChangeResultPath,
		WebAuthnEnabled:          cfg.WebAuthn.Enabled(),
		WebAuthnRelatedOrigins:   cfg.WebAuthn.normalizedRelatedOrigins(),
		LocalPasswordEnabled:     cfg.LocalPassword.Enabled,
	}
	return reg, googleVerifier, fedSettings, transportOpts
}

func registerBuiltInProviders(reg *iamspi.IdentityProviderRegistry, cfg Config, common oauthprov.CommonOptions) iamspi.IDTokenVerifier {
	register := func(p iamspi.IdentityProvider) {
		if err := reg.Register(p); err != nil {
			panic(fmt.Sprintf("iam: register built-in identity provider %q: %v", p.Name(), err))
		}
	}
	var googleVerifier iamspi.IDTokenVerifier
	if g := cfg.OAuth.Google; g.Enabled {
		googleProvider := oauthprov.NewOIDC(oauthprov.OIDCConfig{
			Name: providerGoogle, Issuer: g.IssuerURL,
			ClientID: g.ClientID, ClientSecret: g.ClientSecret,
			RedirectURL:        cfg.PublicBaseURL + transport.CustomerOAuthPath + "/" + providerGoogle + oauthCallbackSuffix,
			AuthoritativeEmail: true, AllowsAutoLink: true,
			AllowedAuthorizeOrigins: g.AllowedAuthorizeOrigins, AllowedSigningAlgs: g.AllowedSigningAlgs,
			CommonOptions: common,
		})
		register(googleProvider)
		googleVerifier = googleProvider
	}
	if gh := cfg.OAuth.GitHub; gh.Enabled {
		register(oauthprov.NewGitHub(oauthprov.GitHubConfig{
			ClientID: gh.ClientID, ClientSecret: gh.ClientSecret,
			RedirectURL: cfg.PublicBaseURL + transport.CustomerOAuthPath + "/" + providerGitHub + oauthCallbackSuffix,
			Endpoint:    oauth2.Endpoint{AuthURL: gh.AuthURL, TokenURL: gh.TokenURL}, APIBaseURL: gh.APIBaseURL,
			AllowedAuthorizeOrigins: gh.AllowedAuthorizeOrigins, CommonOptions: common,
		}))
	}
	if a := cfg.OAuth.Apple; a.Enabled {
		key, err := oauthprov.ParseAppleKey(a.PrivateKeyPEM)
		if err != nil {
			panic(fmt.Sprintf("iam: invalid Apple private key: %v", err))
		}
		register(oauthprov.NewApple(oauthprov.AppleConfig{
			Issuer: a.IssuerURL, ClientID: a.ClientID,
			RedirectURL: cfg.PublicBaseURL + transport.CustomerOAuthPath + "/" + providerApple + oauthCallbackSuffix,
			TeamID:      a.TeamID, KeyID: a.KeyID, PrivateKey: key,
			AllowedAuthorizeOrigins: a.AllowedAuthorizeOrigins, AllowedSigningAlgs: a.AllowedSigningAlgs,
			CommonOptions: common,
		}))
	}
	if co := cfg.OAuth.OIDC; co.Enabled {
		register(oauthprov.NewOIDC(oauthprov.OIDCConfig{
			Name: providerOIDC, DisplayName: co.DisplayName, Issuer: co.IssuerURL,
			ClientID: co.ClientID, ClientSecret: co.ClientSecret,
			RedirectURL: cfg.PublicBaseURL + transport.CustomerOAuthPath + "/" + providerOIDC + oauthCallbackSuffix,
			Scopes:      co.Scopes, AuthoritativeEmail: true, AllowsAutoLink: true,
			AllowedAuthorizeOrigins: co.AllowedAuthorizeOrigins, AllowedSigningAlgs: co.AllowedSigningAlgs,
			CommonOptions: common,
		}))
	}
	return googleVerifier
}

func registerExtensionProviders(reg *iamspi.IdentityProviderRegistry, extra []iamspi.IdentityProvider) {
	for _, extProvider := range extra {
		if extProvider == nil {
			continue
		}
		if err := reg.Register(extProvider); err != nil {
			panic(fmt.Sprintf("iam: register extension identity provider %q: %v", extProvider.Name(), err))
		}
	}
}
