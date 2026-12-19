package bootstrap_test

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	sitev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1/sitev1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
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
	plane       iamspi.IdentityPlane
}

type waitlistAdmissionHookStub struct{}

func (s siteFeatureStub) SiteFeatures() []string {
	return s.features
}

func (p siteIdentityProviderStub) Name() string                { return p.name }
func (p siteIdentityProviderStub) DisplayName() string         { return p.displayName }
func (p siteIdentityProviderStub) Plane() iamspi.IdentityPlane { return p.plane }
func (p siteIdentityProviderStub) CallbackMethod() string      { return http.MethodGet }
func (p siteIdentityProviderStub) AllowsCrossSitePost() bool   { return false }
func (p siteIdentityProviderStub) AuthoritativeEmail() bool    { return true }
func (p siteIdentityProviderStub) AllowsAutoLink() bool        { return true }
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

func (waitlistAdmissionHookStub) EffectivePolicy(_ context.Context, base iampub.AdmissionPolicy) iampub.AdmissionPolicy {
	base.WaitlistEnabled = true
	return base
}

func (waitlistAdmissionHookStub) RestrictedSignupRedirectPath(_ string) string { return "/waitlist" }

func (waitlistAdmissionHookStub) EffectivePolicyTx(_ context.Context, _ db.GlobalReader, base iampub.AdmissionPolicy) (iampub.AdmissionPolicy, error) {
	base.WaitlistEnabled = true
	return base, nil
}

func (waitlistAdmissionHookStub) HasRestrictedSignupGrantTx(context.Context, db.GlobalTx, string, string, time.Time) (bool, error) {
	return false, nil
}

func (waitlistAdmissionHookStub) ValidateSignupInviteForKnownEmailTx(context.Context, db.GlobalTx, string, string, time.Time) (bool, error) {
	return true, nil
}

func (waitlistAdmissionHookStub) DecideRestrictedSignupTx(context.Context, db.GlobalTx, iamspi.RestrictedSignupInput) (iamspi.RestrictedSignupDecision, error) {
	return iamspi.RestrictedSignupDecision{Outcome: iampub.AuthOutcomeWaitlistRequired}, nil
}

func (waitlistAdmissionHookStub) PrepareSignupInTeamTx(context.Context, db.Tx, iamspi.TeamSignupPrepareInput) (iamspi.TeamSignupPrepared, error) {
	return iamspi.TeamSignupPrepared{}, nil
}

func (waitlistAdmissionHookStub) FinalizeSignupInTeamTx(context.Context, db.Tx, string, time.Time) error {
	return nil
}

func (waitlistAdmissionHookStub) EraseCustomerAdmissionTx(context.Context, db.GlobalTx, iampub.UserID, string) error {
	return nil
}

func TestSiteMetaErrorTrackingVisibilityAndFallbacks(t *testing.T) {
	t.Parallel()

	// Private backend SentryDSN, replay rates, and tunnel must NEVER be exposed when ClientSentryDSN is empty.
	privateOnlyCfg := bootstrap.DefaultAPIConfig()
	privateOnlyCfg.Telemetry.SentryDSN = config.NewSecret("https://backendsecret@sentry.example.com/1")
	privateOnlyCfg.Telemetry.ClientSentryTunnel = "/_/t"
	privateOnlyCfg.Telemetry.ClientReplaySessionSampleRate = 0.2
	privateOnlyCfg.Telemetry.ClientReplayOnErrorSampleRate = 1.0
	if meta := bootstrap.BuildSiteConfig(privateOnlyCfg); meta.ErrorTracking != nil {
		t.Fatalf("expected ErrorTracking=nil when ClientSentryDSN is empty, got %+v", meta.ErrorTracking)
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
		bootstrap.NewPublicAuthenticator(pubCfg, nil),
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
		OpenSignup:            false,
		AllowTeamInviteSignup: true,
	}
	cfg.IAM.WebAuthn = iam.WebAuthnConfig{
		RPID:          "app.memoh.example",
		RPDisplayName: "Memoh",
		RPOrigins:     []string{"https://app.memoh.example"},
	}
	cfg.IAM.OAuth.OIDC.Enabled = true
	cfg.IAM.OAuth.OIDC.DisplayName = "  Authelia  "
	meta := bootstrap.BuildSiteConfig(cfg)
	if meta.OpenSignup || meta.WaitlistEnabled || !meta.AllowTeamInviteSignup {
		t.Fatalf("unexpected admission switches in BuildSiteConfig: open=%v waitlist=%v team_invite=%v",
			meta.OpenSignup, meta.WaitlistEnabled, meta.AllowTeamInviteSignup)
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
		OpenSignup:            false,
		AllowTeamInviteSignup: false,
	}
	cfg.IAM.WebAuthn = iam.WebAuthnConfig{}
	cfg.IAM.LocalPassword.Enabled = false
	cfg.IAM.OAuth.OIDC.Enabled = false
	disabledMeta := bootstrap.BuildSiteConfig(cfg)
	if disabledMeta.OpenSignup || disabledMeta.WaitlistEnabled || disabledMeta.AllowTeamInviteSignup {
		t.Fatalf("expected all admission switches false, got open=%v waitlist=%v team_invite=%v",
			disabledMeta.OpenSignup, disabledMeta.WaitlistEnabled, disabledMeta.AllowTeamInviteSignup)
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
		OpenSignup:            false,
		AllowTeamInviteSignup: false,
	}
	asm, err := bootstrap.AssembleWithExtension(cfg, bootstrap.InfraDeps{}, bootstrap.Extension{
		SiteEdition: "cloud",
		IAM: iamspi.Extension{
			SignupAdmission: waitlistAdmissionHookStub{},
		},
		Modules: []any{siteFeatureStub{features: []string{"billing", "deployments"}}},
	})
	if err != nil {
		t.Fatalf("AssembleWithExtension: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })
	pubSrv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(
		asm.PublicRouter,
		cfg.Edge,
		bootstrap.NewPublicAuthenticator(cfg, nil),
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
		caps.GetAllowTeamInviteSignup() ||
		caps.GetTenancyMode() != sitev1.TenancyMode_TENANCY_MODE_MULTI ||
		caps.GetNeedsInitialSetup() {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
	for _, wantFeat := range []string{"billing", "deployments", "iam.invite_link", "iam.multi_team", "iam.totp", "notifications.in_app"} {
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
		IAM: iamspi.Extension{
			IdentityProviders: []iamspi.IdentityProvider{
				siteIdentityProviderStub{name: "corp_sso", plane: iamspi.IdentityPlaneCustomer},
			},
		},
	})
	if err != nil {
		t.Fatalf("AssembleWithExtension: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	pubSrv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(
		asm.PublicRouter,
		cfg.Edge,
		bootstrap.NewPublicAuthenticator(cfg, nil),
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
		IAM: iamspi.Extension{
			IdentityProviders: []iamspi.IdentityProvider{
				siteIdentityProviderStub{
					name:        "corp_sso",
					displayName: "  Acme SSO  ",
					plane:       iamspi.IdentityPlaneCustomer,
				},
				siteIdentityProviderStub{
					name:  "plain_idp",
					plane: iamspi.IdentityPlaneCustomer,
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("AssembleWithExtension: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	pubSrv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(
		asm.PublicRouter,
		cfg.Edge,
		bootstrap.NewPublicAuthenticator(cfg, nil),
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
