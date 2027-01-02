package bootstrap_test

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	sitev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1/sitev1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	sitepub "github.com/felinics/memoh/v2/server/domains/site/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/buildinfo"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

type siteFeatureStub struct {
	features []string
}

type siteIdentityProviderStub struct {
	name        string
	displayName string
}

type waitlistAdmissionProviderStub struct{}

type mockCaptchaVerifier struct {
	primaryHealthy *atomic.Bool
	calls          atomic.Int32
}

func (m *mockCaptchaVerifier) VerifyRequest(_ context.Context, in rpckit.CaptchaVerifyInput) error {
	m.calls.Add(1)
	if in.Token == "" {
		return apperr.New(apperr.KindPermissionDenied, "captcha.challenge_required", "captcha verification is required")
	}
	if in.Action != "register_with_password" {
		return apperr.New(apperr.KindPermissionDenied, "captcha.challenge_invalid", "captcha action mismatch")
	}
	switch in.Provider {
	case "provider_primary":
		if !m.primaryHealthy.Load() {
			return apperr.New(apperr.KindDependency, "captcha.provider_unavailable", "provider unavailable").WithRetryable(true)
		}
		if in.Token == "primary-good-token" {
			return nil
		}
	case "provider_backup":
		if in.Token == "backup-good-token" {
			return nil
		}
	}
	return apperr.New(apperr.KindPermissionDenied, "captcha.challenge_invalid", "captcha verification failed")
}

func (s siteFeatureStub) SiteFeatures() []string {
	return s.features
}

func (p siteIdentityProviderStub) Name() string              { return p.name }
func (p siteIdentityProviderStub) DisplayName() string       { return p.displayName }
func (p siteIdentityProviderStub) CallbackMethod() string    { return http.MethodGet }
func (p siteIdentityProviderStub) AllowsCrossSitePost() bool { return false }
func (p siteIdentityProviderStub) AuthoritativeEmail() bool  { return true }
func (p siteIdentityProviderStub) AllowsAutoLink() bool      { return true }
func (p siteIdentityProviderStub) AllowedAuthorizeOrigins() []string {
	return []string{"https://idp.example"}
}

func (p siteIdentityProviderStub) ExtractCallbackHints(map[string]string) map[string]string {
	return nil
}

func (p siteIdentityProviderStub) AuthURL(context.Context, string, string, string) (string, error) {
	return "https://idp.example/auth", nil
}

func (p siteIdentityProviderStub) Exchange(context.Context, string, string, string) (iamspi.ExternalAuthIdentity, error) {
	return iamspi.ExternalAuthIdentity{}, nil
}

func (waitlistAdmissionProviderStub) EffectivePolicy(_ context.Context, base iampub.AdmissionPolicy) iampub.AdmissionPolicy {
	base.WaitlistEnabled = true
	return base
}

func (waitlistAdmissionProviderStub) EffectivePolicyTx(_ context.Context, _ db.GlobalReader, base iampub.AdmissionPolicy) (iampub.AdmissionPolicy, error) {
	base.WaitlistEnabled = true
	return base, nil
}

func (waitlistAdmissionProviderStub) CheckSignupGrantTx(context.Context, db.WriteTx, iamspi.SignupGrantCheckInput) (iamspi.SignupGrantCheck, error) {
	return iamspi.SignupGrantCheck{}, nil
}

func (waitlistAdmissionProviderStub) DecideRestrictedSignupTx(context.Context, db.WriteTx, iamspi.RestrictedSignupInput) (iamspi.RestrictedSignupDecision, error) {
	return iamspi.RestrictedSignupDecision{Outcome: iampub.AuthOutcomeWaitlistRequired}, nil
}

func (waitlistAdmissionProviderStub) ConsumeSignupAdmissionTx(context.Context, db.WriteTx, iamspi.SignupConsumeInput) (iamspi.SignupAdmissionProfile, error) {
	return iamspi.SignupAdmissionProfile{}, nil
}

func (waitlistAdmissionProviderStub) IssueAdmissionTicket(context.Context, iamspi.AdmissionTicketInput) (iamspi.IssuedAdmissionTicket, error) {
	return iamspi.IssuedAdmissionTicket{}, nil
}

func (waitlistAdmissionProviderStub) EraseCustomerAdmissionTx(context.Context, db.GlobalTx, iampub.UserID, string) error {
	return nil
}

func newTestPublicAuth(cfg bootstrap.APIConfig) httpkit.Authenticator {
	return iam.NewPublicAuthenticator(iam.PublicAuthConfig{
		SessionCookieName: cfg.IAM.SessionCookieName,
		TenantHeader:      cfg.Edge.TenantHeader,
		SingleTenant:      cfg.IAM.Tenancy.Mode == iampub.TenancyModeSingle,
	}, nil)
}

func TestSiteMetaErrorTrackingVisibilityAndFallbacks(t *testing.T) {
	t.Parallel()

	// Private backend SentryDSN, replay rates, and tunnel must NEVER be exposed when ClientSentryDSN is empty.
	privateOnlyCfg := bootstrap.DefaultAPIConfig()
	privateOnlyCfg.Telemetry.SentryDSN = config.NewSecret("https://backendsecret@sentry.example.com/1")
	privateOnlyCfg.Telemetry.ClientSentryTunnel = "/_/t"
	privateOnlyCfg.Telemetry.ClientReplaySessionSampleRate = 0.2
	privateOnlyCfg.Telemetry.ClientReplayOnErrorSampleRate = 1.0
	meta := bootstrap.BuildSiteConfig(privateOnlyCfg)
	if meta.ErrorTracking != nil {
		t.Fatalf("expected ErrorTracking=nil when ClientSentryDSN is empty, got %+v", meta.ErrorTracking)
	}
	if meta.Version != buildinfo.ServiceVersion() {
		t.Fatalf("Version without ErrorTracking = %q, want %q", meta.Version, buildinfo.ServiceVersion())
	}

	// Populated ClientSentryDSN advertises ErrorTrackingConfig (including Replay sample rates and optional tunnel) via SiteService.GetSiteMeta.
	pubCfg := bootstrap.DefaultAPIConfig()
	pubCfg.Env = "staging"
	pubCfg.Telemetry.ClientSentryDSN = "https://clientpub@sentry.example.com/2"
	pubCfg.Telemetry.ClientSentryTunnel = "/_/t"
	pubCfg.Telemetry.SentryRelease = "2.0.0-rc1"
	pubCfg.Telemetry.SentrySampleRate = 0.25
	pubCfg.Telemetry.ClientReplaySessionSampleRate = 0.05
	pubCfg.Telemetry.ClientReplayOnErrorSampleRate = 0.5

	asm, err := bootstrap.BuildOfflineRoutersAndWorkers(pubCfg)
	if err != nil {
		t.Fatalf("BuildOfflineRoutersAndWorkers: %v", err)
	}
	pubSrv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(
		asm.PublicRouter,
		pubCfg.Edge,
		newTestPublicAuth(pubCfg),
		nil,
	))
	pubSrv.Start()

	siteClient := sitev1connect.NewSiteServiceClient(rpckit.NewClient(pubSrv.Client(), pubSrv.URL))
	resp, err := siteClient.GetSiteMeta(t.Context(), &sitev1.GetSiteMetaRequest{})
	if err != nil {
		t.Fatalf("SiteService.GetSiteMeta failed: %v", err)
	}
	et := resp.GetErrorTracking()
	if et == nil {
		t.Fatal("expected non-nil ErrorTracking in GetSiteMetaResponse")
	}
	if et.GetDsn() != "https://clientpub@sentry.example.com/2" ||
		et.GetEnvironment() != "staging" ||
		et.GetRelease() != "2.0.0-rc1" ||
		et.GetSampleRate() != 0.25 ||
		et.GetReplaySessionSampleRate() != 0.05 ||
		et.GetReplayOnErrorSampleRate() != 0.5 ||
		et.GetTunnel() != "/_/t" {
		t.Fatalf("unexpected ErrorTrackingConfig: %+v", et)
	}
}

func TestSiteMetaErrorTrackingReplayEnvOverrides(t *testing.T) {
	t.Setenv("SENTRY_CLIENT_DSN", "https://envpub@sentry.example.com/9")
	t.Setenv("SENTRY_CLIENT_TUNNEL", "https://tunnel.example.com/envelope")
	t.Setenv("SENTRY_CLIENT_REPLAY_SESSION_SAMPLE_RATE", "0.1")
	t.Setenv("SENTRY_CLIENT_REPLAY_ON_ERROR_SAMPLE_RATE", "1.0")

	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "prod"
	meta := bootstrap.BuildSiteConfig(cfg)
	if meta.ErrorTracking == nil {
		t.Fatal("expected non-nil ErrorTracking from SENTRY_CLIENT_DSN")
	}
	if meta.ErrorTracking.DSN != "https://envpub@sentry.example.com/9" ||
		meta.ErrorTracking.Tunnel != "https://tunnel.example.com/envelope" ||
		meta.ErrorTracking.ReplaySessionSampleRate != 0.1 ||
		meta.ErrorTracking.ReplayOnErrorSampleRate != 1.0 {
		t.Fatalf("unexpected env-overridden ErrorTracking: %+v", meta.ErrorTracking)
	}

	// Tunnel env var alone without ClientSentryDSN still keeps ErrorTracking nil.
	t.Setenv("SENTRY_CLIENT_DSN", "")
	if metaNoDSN := bootstrap.BuildSiteConfig(cfg); metaNoDSN.ErrorTracking != nil {
		t.Fatalf("expected ErrorTracking=nil when SENTRY_CLIENT_DSN is empty even with SENTRY_CLIENT_TUNNEL set, got %+v", metaNoDSN.ErrorTracking)
	}
}

func TestBuildSiteConfigReflectsAdmissionAndWebAuthnConfig(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.IAM.Admission = iam.AdmissionConfig{
		OpenSignup:              false,
		AllowTenantInviteSignup: true,
	}
	cfg.IAM.WebAuthn = iam.WebAuthnConfig{
		RPID:          "app.memoh.example",
		RPDisplayName: "Memoh",
		RPOrigins:     []string{"https://app.memoh.example"},
	}
	cfg.IAM.OAuth.OIDC.Enabled = true
	cfg.IAM.OAuth.OIDC.DisplayName = "  Authelia  "
	meta := bootstrap.BuildSiteConfig(cfg)
	if meta.OpenSignup || meta.WaitlistEnabled || !meta.AllowTenantInviteSignup {
		t.Fatalf("unexpected admission switches in BuildSiteConfig: open=%v waitlist=%v tenant_invite=%v",
			meta.OpenSignup, meta.WaitlistEnabled, meta.AllowTenantInviteSignup)
	}
	if meta.TenancyMode != "single_tenant" {
		t.Fatalf("unexpected TenancyMode: %q", meta.TenancyMode)
	}
	for _, want := range []string{"password", "passkey", "oauth_oidc"} {
		if !slices.Contains(meta.AuthMethods, want) {
			t.Fatalf("expected %q in AuthMethods, got %v", want, meta.AuthMethods)
		}
	}
	if wantNames := map[string]string{"oidc": "Authelia"}; !maps.Equal(meta.OAuthProviderDisplayNames, wantNames) {
		t.Fatalf("OAuthProviderDisplayNames = %v, want %v", meta.OAuthProviderDisplayNames, wantNames)
	}

	cfg.IAM.Admission = iam.AdmissionConfig{
		OpenSignup:              false,
		AllowTenantInviteSignup: false,
	}
	cfg.IAM.WebAuthn = iam.WebAuthnConfig{}
	cfg.IAM.LocalPassword.Enabled = false
	cfg.IAM.OAuth.OIDC.Enabled = false
	disabledMeta := bootstrap.BuildSiteConfig(cfg)
	if disabledMeta.OpenSignup || disabledMeta.WaitlistEnabled || disabledMeta.AllowTenantInviteSignup {
		t.Fatalf("expected all admission switches false, got open=%v waitlist=%v tenant_invite=%v",
			disabledMeta.OpenSignup, disabledMeta.WaitlistEnabled, disabledMeta.AllowTenantInviteSignup)
	}
	if len(disabledMeta.AuthMethods) != 0 {
		t.Fatalf("expected empty AuthMethods when all auth methods are disabled, got %v", disabledMeta.AuthMethods)
	}
	if disabledMeta.OAuthProviderDisplayNames != nil {
		t.Fatalf("expected nil OAuthProviderDisplayNames when OIDC is disabled, got %v", disabledMeta.OAuthProviderDisplayNames)
	}
}

func TestSiteMetaAggregatesModuleSiteFeaturesAndDynamicWaitlistHook(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.IAM.TOTPEncryptionKey = config.NewSecret("test-site-meta-totp-key-minimum-32-chars")
	cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
	cfg.IAM.Admission = iam.AdmissionConfig{
		OpenSignup:              false,
		AllowTenantInviteSignup: false,
	}
	asm, err := bootstrap.AssembleWithExtension(cfg, bootstrap.InfraDeps{}, bootstrap.Extension{
		BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
			return bootstrap.Overlay{
				SiteEdition: "cloud",
				IAM: iamspi.Extension{
					SignupAdmission:              waitlistAdmissionProviderStub{},
					RestrictedSignupRedirectPath: "/waitlist",
				},
				Modules: []any{siteFeatureStub{features: []string{"analytics", "deployments"}}},
			}
		},
	})
	if err != nil {
		t.Fatalf("AssembleWithExtension: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })
	pubSrv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(
		asm.PublicRouter,
		cfg.Edge,
		newTestPublicAuth(cfg),
		nil,
	))
	pubSrv.Start()

	siteClient := sitev1connect.NewSiteServiceClient(rpckit.NewClient(pubSrv.Client(), pubSrv.URL))
	resp, err := siteClient.GetSiteMeta(t.Context(), &sitev1.GetSiteMetaRequest{})
	if err != nil {
		t.Fatalf("GetSiteMeta: %v", err)
	}
	if resp.GetEdition() != "cloud" {
		t.Fatalf("edition = %q, want cloud", resp.GetEdition())
	}
	caps := resp.GetCapabilities()
	if caps.GetOpenSignup() ||
		!caps.GetWaitlistEnabled() ||
		caps.GetAllowTenantInviteSignup() ||
		caps.GetTenancyMode() != sitev1.TenancyMode_TENANCY_MODE_MULTI ||
		caps.GetNeedsInitialSetup() {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
	for _, wantFeat := range []string{"analytics", "deployments", "iam.invite_link", "iam.multi_tenant", "iam.totp", "notifications.in_app"} {
		if !slices.Contains(caps.GetFeatures(), wantFeat) {
			t.Fatalf("features = %v, missing %q", caps.GetFeatures(), wantFeat)
		}
	}
	if slices.Contains(caps.GetFeatures(), "iam.waitlist") {
		t.Fatalf("features = %v, must not include removed iam.waitlist feature string", caps.GetFeatures())
	}
}

func TestSiteMetaReflectsCustomSPIIdentityProvidersFromIAMRegistry(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.IAM.LocalPassword.Enabled = false
	cfg.IAM.WebAuthn = iam.WebAuthnConfig{
		RPID:          "localhost",
		RPDisplayName: "Memoh",
		RPOrigins:     []string{"http://localhost:3000"},
	}
	cfg.IAM.OAuth.Google.Enabled = true
	cfg.IAM.OAuth.Google.ClientID = "google-client-id"
	cfg.IAM.OAuth.Google.ClientSecret = config.NewSecret("google-client-secret")

	asm, err := bootstrap.AssembleWithExtension(cfg, bootstrap.InfraDeps{}, bootstrap.Extension{
		BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
			return bootstrap.Overlay{
				IAM: iamspi.Extension{
					IdentityProviders: []iamspi.IdentityProvider{
						siteIdentityProviderStub{name: "corp_sso"},
					},
				},
			}
		},
	})
	if err != nil {
		t.Fatalf("AssembleWithExtension: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	pubSrv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(
		asm.PublicRouter,
		cfg.Edge,
		newTestPublicAuth(cfg),
		nil,
	))
	pubSrv.Start()

	siteClient := sitev1connect.NewSiteServiceClient(rpckit.NewClient(pubSrv.Client(), pubSrv.URL))
	resp, err := siteClient.GetSiteMeta(t.Context(), &sitev1.GetSiteMetaRequest{})
	if err != nil {
		t.Fatalf("GetSiteMeta: %v", err)
	}
	wantMethods := []string{"passkey", "oauth_corp_sso", "oauth_google"}
	if got := resp.GetCapabilities().GetAuthMethods(); !slices.Equal(got, wantMethods) {
		t.Fatalf("GetSiteMeta AuthMethods = %v, want %v", got, wantMethods)
	}
	if slices.Contains(resp.GetCapabilities().GetAuthMethods(), "email_otp") {
		t.Fatal("GetSiteMeta must never fabricate email_otp when no mailer is configured")
	}
	if got := resp.GetCapabilities().GetOauthProviderDisplayNames(); len(got) != 0 {
		t.Fatalf("expected empty OauthProviderDisplayNames when no provider declares one, got %v", got)
	}
}

func TestSiteMetaAdvertisesOIDCAndCustomSPIProviderDisplayNames(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.IAM.LocalPassword.Enabled = false
	cfg.IAM.OAuth.Google.Enabled = true
	cfg.IAM.OAuth.Google.ClientID = "google-client-id"
	cfg.IAM.OAuth.Google.ClientSecret = config.NewSecret("google-client-secret")
	cfg.IAM.OAuth.OIDC = iam.CustomerOIDCConfig{
		Enabled:      true,
		DisplayName:  "  Authelia  ",
		IssuerURL:    "https://auth.example.com",
		ClientID:     "memoh-web",
		ClientSecret: config.NewSecret("oidc-client-secret"),
	}

	asm, err := bootstrap.AssembleWithExtension(cfg, bootstrap.InfraDeps{}, bootstrap.Extension{
		BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
			return bootstrap.Overlay{
				IAM: iamspi.Extension{
					IdentityProviders: []iamspi.IdentityProvider{
						siteIdentityProviderStub{
							name:        "corp_sso",
							displayName: "  Acme SSO  ",
						},
						siteIdentityProviderStub{
							name: "plain_idp",
						},
					},
				},
			}
		},
	})
	if err != nil {
		t.Fatalf("AssembleWithExtension: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	pubSrv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(
		asm.PublicRouter,
		cfg.Edge,
		newTestPublicAuth(cfg),
		nil,
	))
	pubSrv.Start()

	siteClient := sitev1connect.NewSiteServiceClient(rpckit.NewClient(pubSrv.Client(), pubSrv.URL))
	resp, err := siteClient.GetSiteMeta(t.Context(), &sitev1.GetSiteMetaRequest{})
	if err != nil {
		t.Fatalf("GetSiteMeta: %v", err)
	}
	wantMethods := []string{"oauth_corp_sso", "oauth_google", "oauth_oidc", "oauth_plain_idp"}
	if got := resp.GetCapabilities().GetAuthMethods(); !slices.Equal(got, wantMethods) {
		t.Fatalf("GetSiteMeta AuthMethods = %v, want %v", got, wantMethods)
	}
	wantDisplayNames := map[string]string{
		"oidc":     "Authelia",
		"corp_sso": "Acme SSO",
	}
	if got := resp.GetCapabilities().GetOauthProviderDisplayNames(); !maps.Equal(got, wantDisplayNames) {
		t.Fatalf("GetSiteMeta OauthProviderDisplayNames = %v, want %v", got, wantDisplayNames)
	}
}

func TestSiteMetaSignupLegalDocumentsAndCeremonyCookieCapture(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.IAM.Signup.RequireSignupConfirmation = true
	cfg.IAM.Signup.RequiredLegalDocuments = []iam.LegalDocumentConfig{
		{Type: "terms_of_service", Version: "2026-12-01", URL: "https://example.com/terms"},
		{Type: "privacy_policy", Version: "2026-12-01", URL: "/legal/privacy"},
	}

	asm, err := bootstrap.BuildOfflineRoutersAndWorkers(cfg)
	if err != nil {
		t.Fatalf("BuildOfflineRoutersAndWorkers: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	srvs := bootstrap.NewHTTPServers(cfg, asm, nil)
	pubSrv := httptest.NewTestServer(t, srvs.Public.Handler)
	pubSrv.Start()

	siteClient := sitev1connect.NewSiteServiceClient(rpckit.NewClient(pubSrv.Client(), pubSrv.URL))
	resp, err := siteClient.GetSiteMeta(t.Context(), &sitev1.GetSiteMetaRequest{})
	if err != nil {
		t.Fatalf("GetSiteMeta: %v", err)
	}
	caps := resp.GetCapabilities()
	if !caps.GetRequireSignupConfirmation() {
		t.Fatal("expected GetSiteMeta require_signup_confirmation=true")
	}
	docs := caps.GetRequiredLegalDocuments()
	if len(docs) != 2 || docs[0].GetType() != "terms_of_service" || docs[0].GetVersion() != "2026-12-01" || docs[1].GetUrl() != "/legal/privacy" {
		t.Fatalf("unexpected GetSiteMeta required_legal_documents: %+v", docs)
	}
}

func TestSiteMetaAndPublicCaptchaExtensionHooks(t *testing.T) {
	t.Parallel()

	// 1. Standalone OSS without host captcha hooks omits SiteMeta.captcha.
	disabledCfg := bootstrap.DefaultAPIConfig()
	disabledAsm, err := bootstrap.BuildOfflineRoutersAndWorkers(disabledCfg)
	if err != nil {
		t.Fatalf("BuildOfflineRoutersAndWorkers(disabled): %v", err)
	}
	t.Cleanup(func() { _ = disabledAsm.Close() })
	disabledSrv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(
		disabledAsm.PublicRouter,
		disabledCfg.Edge,
		newTestPublicAuth(disabledCfg),
		nil,
	))
	disabledSrv.Start()

	disabledSiteCli := sitev1connect.NewSiteServiceClient(rpckit.NewClient(disabledSrv.Client(), disabledSrv.URL))
	disabledMeta, err := disabledSiteCli.GetSiteMeta(t.Context(), &sitev1.GetSiteMetaRequest{})
	if err != nil {
		t.Fatalf("GetSiteMeta(disabled): %v", err)
	}
	if disabledMeta.GetCaptcha() != nil {
		t.Fatalf("expected nil SiteMeta.captcha when host hooks are absent, got %+v", disabledMeta.GetCaptcha())
	}

	// 2. Host overlay supplying neutral CaptchaExtension via BuildOverlay.
	var primaryHealthy atomic.Bool
	primaryHealthy.Store(true)
	verifier := &mockCaptchaVerifier{primaryHealthy: &primaryHealthy}

	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "test"
	asm, err := bootstrap.AssembleWithExtension(cfg, bootstrap.InfraDeps{}, bootstrap.Extension{
		BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
			return bootstrap.Overlay{
				Captcha: &bootstrap.CaptchaExtension{
					Verifier: verifier,
					Providers: func(context.Context) []sitepub.CaptchaProvider {
						primary := sitepub.CaptchaProvider{Provider: "provider_primary", SiteKey: "primary-site-key"}
						backup := sitepub.CaptchaProvider{
							Provider:     "provider_backup",
							SiteKey:      "backup-site-key",
							ScriptOrigin: "https://captcha.example.com",
						}
						if !primaryHealthy.Load() {
							return []sitepub.CaptchaProvider{backup, primary}
						}
						return []sitepub.CaptchaProvider{primary, backup}
					},
				},
			}
		},
	})
	if err != nil {
		t.Fatalf("AssembleWithExtension(captcha): %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	pubSrv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(
		asm.PublicRouter,
		cfg.Edge,
		newTestPublicAuth(cfg),
		nil,
	))
	pubSrv.Start()
	rpcClient := rpckit.NewClient(pubSrv.Client(), pubSrv.URL)
	siteCli := sitev1connect.NewSiteServiceClient(rpcClient)
	authCli := iamv1connect.NewAuthServiceClient(rpcClient)

	// SiteMeta exposes host-provided priority order and auto-discovered sorted protected actions.
	metaResp, err := siteCli.GetSiteMeta(t.Context(), &sitev1.GetSiteMetaRequest{})
	if err != nil {
		t.Fatalf("GetSiteMeta: %v", err)
	}
	capCfg := metaResp.GetCaptcha()
	if capCfg == nil || len(capCfg.GetProviders()) != 2 {
		t.Fatalf("expected 2 captcha providers in SiteMeta, got %+v", capCfg)
	}
	if capCfg.GetProviders()[0].GetProvider() != "provider_primary" ||
		capCfg.GetProviders()[0].GetSiteKey() != "primary-site-key" ||
		capCfg.GetProviders()[1].GetProvider() != "provider_backup" ||
		capCfg.GetProviders()[1].GetSiteKey() != "backup-site-key" ||
		capCfg.GetProviders()[1].GetScriptOrigin() != "https://captcha.example.com" {
		t.Fatalf("unexpected SiteMeta.captcha.providers: %+v", capCfg.GetProviders())
	}
	wantProcs := map[string]string{
		iamv1connect.AuthServiceSendEmailOTPProcedure:         "send_email_otp",
		iamv1connect.AuthServiceRegisterWithPasswordProcedure: "register_with_password",
	}
	if !maps.Equal(capCfg.GetProtectedProcedures(), wantProcs) {
		t.Fatalf("SiteMeta.captcha.protected_procedures = %v, want %v", capCfg.GetProtectedProcedures(), wantProcs)
	}

	// Missing captcha headers reject RegisterWithPassword via built-in registrar captcha verification.
	_, err = authCli.RegisterWithPassword(t.Context(), &iamv1.RegisterWithPasswordRequest{Email: "user@example.com"})
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("RegisterWithPassword without captcha code = %v, want permission_denied (%v)", connect.CodeOf(err), err)
	}
	if ed, ok := rpckit.ExtractErrorDetail(err); !ok || ed.GetCode() != "captcha.challenge_required" {
		t.Fatalf("RegisterWithPassword without captcha ErrorDetail = (%+v, %v), want captcha.challenge_required", ed, ok)
	}

	// Valid primary token passes the captcha interceptor and reaches IAM.
	ctxPrimary, infoPrimary := connect.NewClientContext(t.Context())
	infoPrimary.RequestHeader().Set(httpkit.HeaderCaptchaProvider, "provider_primary")
	infoPrimary.RequestHeader().Set(httpkit.HeaderCaptchaToken, "primary-good-token")
	_, err = authCli.RegisterWithPassword(ctxPrimary, &iamv1.RegisterWithPasswordRequest{Email: ""})
	if ed, ok := rpckit.ExtractErrorDetail(err); ok && (ed.GetCode() == "captcha.challenge_required" || ed.GetCode() == "captcha.challenge_invalid" || ed.GetCode() == "captcha.provider_unavailable") {
		t.Fatalf("expected valid primary token to pass captcha interceptor, got captcha error %+v", ed)
	}

	// Dynamic provider reordering reflects immediately in SiteMeta and backup token succeeds.
	primaryHealthy.Store(false)
	reordered, err := siteCli.GetSiteMeta(t.Context(), &sitev1.GetSiteMetaRequest{})
	if err != nil {
		t.Fatalf("GetSiteMeta after failover: %v", err)
	}
	if reordered.GetCaptcha().GetProviders()[0].GetProvider() != "provider_backup" {
		t.Fatalf("expected provider_backup promoted first, got %+v", reordered.GetCaptcha().GetProviders())
	}

	ctxBackup, infoBackup := connect.NewClientContext(t.Context())
	infoBackup.RequestHeader().Set(httpkit.HeaderCaptchaProvider, "provider_backup")
	infoBackup.RequestHeader().Set(httpkit.HeaderCaptchaToken, "backup-good-token")
	_, err = authCli.RegisterWithPassword(ctxBackup, &iamv1.RegisterWithPasswordRequest{Email: ""})
	if ed, ok := rpckit.ExtractErrorDetail(err); ok && (ed.GetCode() == "captcha.challenge_required" || ed.GetCode() == "captcha.challenge_invalid" || ed.GetCode() == "captcha.provider_unavailable") {
		t.Fatalf("expected valid backup token to pass captcha interceptor, got captcha error %+v", ed)
	}
	if verifier.calls.Load() != 3 {
		t.Fatalf("verifier.calls = %d, want 3", verifier.calls.Load())
	}

	// 3. Half-configured captcha extensions (only verifier or only providers) must fail assembly.
	if _, halfErr := bootstrap.AssembleWithExtension(cfg, bootstrap.InfraDeps{}, bootstrap.Extension{
		BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
			return bootstrap.Overlay{
				Captcha: &bootstrap.CaptchaExtension{Verifier: verifier},
			}
		},
	}); halfErr == nil || !strings.Contains(halfErr.Error(), "Overlay.Captcha requires both Verifier and Providers") {
		t.Fatalf("AssembleWithExtension(verifier only) = %v, want paired config error", halfErr)
	}
	if _, halfErr := bootstrap.AssembleWithExtension(cfg, bootstrap.InfraDeps{}, bootstrap.Extension{
		BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
			return bootstrap.Overlay{
				Captcha: &bootstrap.CaptchaExtension{
					Providers: func(context.Context) []sitepub.CaptchaProvider {
						return []sitepub.CaptchaProvider{{Provider: "provider_primary", SiteKey: "k"}}
					},
				},
			}
		},
	}); halfErr == nil || !strings.Contains(halfErr.Error(), "Overlay.Captcha requires both Verifier and Providers") {
		t.Fatalf("AssembleWithExtension(providers only) = %v, want paired config error", halfErr)
	}
}

func TestSiteMetaPrimaryAuthMethodDisplayOrderWebAuthnRPIDAndOneTapFeature(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.IAM.LocalPassword.Enabled = true
	cfg.IAM.PrimaryAuthMethod = "oauth_google"
	cfg.IAM.WebAuthn = iam.WebAuthnConfig{
		RPID:          "auth.example.com",
		RPDisplayName: "Memoh",
		RPOrigins:     []string{"https://app.example.com"},
	}
	cfg.IAM.OAuth.DisplayOrder = []string{"google", "github"}
	cfg.IAM.OAuth.Google.Enabled = true
	cfg.IAM.OAuth.Google.OneTapEnabled = true
	cfg.IAM.OAuth.Google.ClientID = "google-cid"
	cfg.IAM.OAuth.Google.ClientSecret = config.NewSecret("google-secret")
	cfg.IAM.OAuth.GitHub.Enabled = true
	cfg.IAM.OAuth.GitHub.ClientID = "gh-cid"
	cfg.IAM.OAuth.GitHub.ClientSecret = config.NewSecret("gh-secret")

	// Static BuildSiteConfig mirrors DisplayOrder, PrimaryAuthMethod, and WebAuthnRPID.
	staticCfg := bootstrap.BuildSiteConfig(cfg)
	wantStaticMethods := []string{"password", "passkey", "oauth_google", "oauth_github"}
	if !slices.Equal(staticCfg.AuthMethods, wantStaticMethods) || staticCfg.PrimaryAuthMethod != "oauth_google" || staticCfg.WebAuthnRPID != "auth.example.com" {
		t.Fatalf("BuildSiteConfig = (methods=%v, primary=%q, rpID=%q)", staticCfg.AuthMethods, staticCfg.PrimaryAuthMethod, staticCfg.WebAuthnRPID)
	}

	asm, err := bootstrap.AssembleWithExtension(cfg, bootstrap.InfraDeps{}, bootstrap.Extension{})
	if err != nil {
		t.Fatalf("AssembleWithExtension: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	pubSrv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(
		asm.PublicRouter,
		cfg.Edge,
		newTestPublicAuth(cfg),
		nil,
	))
	pubSrv.Start()

	siteClient := sitev1connect.NewSiteServiceClient(rpckit.NewClient(pubSrv.Client(), pubSrv.URL))
	resp, err := siteClient.GetSiteMeta(t.Context(), &sitev1.GetSiteMetaRequest{})
	if err != nil {
		t.Fatalf("GetSiteMeta: %v", err)
	}
	caps := resp.GetCapabilities()
	if !slices.Equal(caps.GetAuthMethods(), wantStaticMethods) {
		t.Fatalf("GetSiteMeta AuthMethods = %v, want %v", caps.GetAuthMethods(), wantStaticMethods)
	}
	if caps.GetPrimaryAuthMethod() != "oauth_google" {
		t.Fatalf("GetSiteMeta PrimaryAuthMethod = %q, want oauth_google", caps.GetPrimaryAuthMethod())
	}
	if caps.GetWebauthnRpId() != "auth.example.com" {
		t.Fatalf("GetSiteMeta WebauthnRpId = %q, want auth.example.com", caps.GetWebauthnRpId())
	}
	if !slices.Contains(caps.GetFeatures(), "iam.google_one_tap") {
		t.Fatalf("GetSiteMeta Features = %v, missing iam.google_one_tap", caps.GetFeatures())
	}

	// PrimaryAuthMethod referencing an unavailable method fails fast during Assemble.
	badCfg := cfg
	badCfg.IAM.PrimaryAuthMethod = "email_otp"
	if _, asmErr := bootstrap.AssembleWithExtension(badCfg, bootstrap.InfraDeps{}, bootstrap.Extension{}); asmErr == nil {
		t.Fatal("expected AssembleWithExtension to fail fast when primary_auth_method is not enabled")
	}
}
