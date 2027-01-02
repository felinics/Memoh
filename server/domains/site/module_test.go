package site_test

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	sitev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1/sitev1connect"
	"github.com/felinics/memoh/v2/server/domains/site"
	sitepub "github.com/felinics/memoh/v2/server/domains/site/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

func TestSiteModuleAnnotationsCapabilitiesFeaturesAndNoBillingEnabledField(t *testing.T) {
	t.Parallel()

	// Verify SiteCapabilities proto schema exposes features and has ZERO billing_enabled field.
	capDesc := (&sitev1.SiteCapabilities{}).ProtoReflect().Descriptor()
	if capDesc.Fields().ByName("features") == nil {
		t.Fatal("expected memoh.site.v1.SiteCapabilities.features field")
	}
	if capDesc.Fields().ByName("oauth_provider_display_names") == nil {
		t.Fatal("expected memoh.site.v1.SiteCapabilities.oauth_provider_display_names field")
	}
	if capDesc.Fields().ByName("billing_enabled") != nil {
		t.Fatal("memoh.site.v1.SiteCapabilities must not define legacy billing_enabled field")
	}
	if capDesc.Fields().ByName("admission_mode") != nil {
		t.Fatal("memoh.site.v1.SiteCapabilities must not define removed admission_mode field")
	}

	prov := telemetrytest.NewProviders(t)

	dynamicAdmission := site.AdmissionState{
		OpenSignup:              false,
		WaitlistEnabled:         true,
		AllowTenantInviteSignup: true,
	}
	cfg := site.DefaultConfig()
	cfg.Version = "v0.1.1-rc.1"
	cfg.AuthMethods = []string{"email_otp", "passkey", "email_otp"}
	cfg.Features = []string{"audit", "self_hosted"}
	cfg.ErrorTracking = &sitepub.ErrorTrackingConfig{
		DSN:                     "https://public@err.example.com/1",
		Environment:             "prod",
		Release:                 "v2.1.0",
		SampleRate:              0.5,
		ReplaySessionSampleRate: 0.1,
		ReplayOnErrorSampleRate: 0.75,
		Tunnel:                  "  /_/t  ",
	}

	mod := site.New(cfg, site.Dependencies{
		Features:      []string{"support", "audit"},
		Admission:     func(context.Context) site.AdmissionState { return dynamicAdmission },
		MeterProvider: prov.MeterProvider,
	})
	t.Cleanup(func() { _ = mod.Close() })

	// Mounting onto PLANE_CUSTOMER registrar passes ValidateAllAnnotated with exact 4-axis policy.
	srv := rpckittest.NewEdgeServer(t, mod.RegisterPublic, rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER))
	procs := srv.Registrar.Procedures()
	if len(procs) != 2 {
		t.Fatalf("mounted procedures = %d, want 2", len(procs))
	}
	procsByName := make(map[string]rpckit.ProcedureMeta, len(procs))
	for _, proc := range procs {
		procsByName[proc.Procedure] = proc
	}
	metaProc := procsByName[sitev1connect.SiteServiceGetSiteMetaProcedure]
	if sitev1connect.SiteServiceGetSiteMetaProcedure != "/memoh.site.v1.SiteService/GetSiteMeta" {
		t.Fatalf("SiteServiceGetSiteMetaProcedure = %q, want %q", sitev1connect.SiteServiceGetSiteMetaProcedure, "/memoh.site.v1.SiteService/GetSiteMeta")
	}
	if metaProc.Procedure != sitev1connect.SiteServiceGetSiteMetaProcedure ||
		metaProc.Plane != commonv1.Plane_PLANE_CUSTOMER ||
		metaProc.Auth != commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC ||
		metaProc.Scope != commonv1.AuthScope_AUTH_SCOPE_UNSPECIFIED ||
		metaProc.AllowMachine ||
		metaProc.Permission != "" ||
		!metaProc.Annotated {
		t.Fatalf("unexpected GetSiteMeta procedure metadata: %+v", metaProc)
	}
	catalogProc := procsByName[sitev1connect.SiteServiceGetCliCatalogProcedure]
	if sitev1connect.SiteServiceGetCliCatalogProcedure != "/memoh.site.v1.SiteService/GetCliCatalog" {
		t.Fatalf("SiteServiceGetCliCatalogProcedure = %q, want %q", sitev1connect.SiteServiceGetCliCatalogProcedure, "/memoh.site.v1.SiteService/GetCliCatalog")
	}
	if catalogProc.Procedure != sitev1connect.SiteServiceGetCliCatalogProcedure ||
		catalogProc.Plane != commonv1.Plane_PLANE_CUSTOMER ||
		catalogProc.Auth != commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED ||
		catalogProc.Scope != commonv1.AuthScope_AUTH_SCOPE_TENANT ||
		!catalogProc.AllowMachine ||
		catalogProc.Permission != authctx.Permission("iam:tenant:read") ||
		!catalogProc.SkipSessionRenewal ||
		!catalogProc.Annotated {
		t.Fatalf("unexpected GetCliCatalog procedure metadata: %+v", catalogProc)
	}

	// Mounting SiteService (PLANE_CUSTOMER) onto a PLANE_STAFF registrar must fail ValidateAllAnnotated.
	staffReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_STAFF)
	mod.RegisterPublic(staffReg, nil)
	if err := staffReg.ValidateAllAnnotated(); err == nil {
		t.Fatal("expected mounting PLANE_CUSTOMER SiteService on PLANE_STAFF registrar to fail validation")
	}

	// Anonymous ConnectRPC call succeeds and returns normalized capabilities and features.
	cli := sitev1connect.NewSiteServiceClient(srv.ConnectClient())
	resp, err := cli.GetSiteMeta(t.Context(), &sitev1.GetSiteMetaRequest{})
	msg := rpckittest.Must(t, resp, err)
	if msg.GetEdition() != site.DefaultEdition {
		t.Fatalf("Edition = %q, want %q", msg.GetEdition(), site.DefaultEdition)
	}
	if msg.GetVersion() != "v0.1.1-rc.1" {
		t.Fatalf("Version = %q, want v0.1.1-rc.1", msg.GetVersion())
	}
	if msg.GetCellId() != "" {
		t.Fatalf("CellId = %q, want empty in standalone OSS mode", msg.GetCellId())
	}
	if msg.GetCapabilities().GetOpenSignup() || !msg.GetCapabilities().GetWaitlistEnabled() || !msg.GetCapabilities().GetAllowTenantInviteSignup() {
		t.Fatalf("unexpected dynamic admission switches: %+v", msg.GetCapabilities())
	}
	wantAuth := []string{"email_otp", "passkey"}
	if !slices.Equal(msg.GetCapabilities().GetAuthMethods(), wantAuth) {
		t.Fatalf("AuthMethods = %v, want %v", msg.GetCapabilities().GetAuthMethods(), wantAuth)
	}
	wantFeatures := []string{"audit", "self_hosted", "support"}
	if !slices.Equal(msg.GetCapabilities().GetFeatures(), wantFeatures) {
		t.Fatalf("Features = %v, want %v", msg.GetCapabilities().GetFeatures(), wantFeatures)
	}
	if msg.GetErrorTracking().GetDsn() != "https://public@err.example.com/1" ||
		msg.GetErrorTracking().GetSampleRate() != 0.5 ||
		msg.GetErrorTracking().GetReplaySessionSampleRate() != 0.1 ||
		msg.GetErrorTracking().GetReplayOnErrorSampleRate() != 0.75 ||
		msg.GetErrorTracking().GetTunnel() != "/_/t" {
		t.Fatalf("unexpected ErrorTracking: %+v", msg.GetErrorTracking())
	}

	// Dynamic admission change reflects immediately on subsequent calls.
	dynamicAdmission = site.AdmissionState{
		OpenSignup:              true,
		WaitlistEnabled:         false,
		AllowTenantInviteSignup: false,
	}
	directMeta, err := mod.GetSiteMeta(t.Context())
	if err != nil {
		t.Fatalf("Module.GetSiteMeta failed: %v", err)
	}
	if !directMeta.Capabilities.OpenSignup || directMeta.Capabilities.WaitlistEnabled || directMeta.Capabilities.AllowTenantInviteSignup {
		t.Fatalf("unexpected updated dynamic admission switches: %+v", directMeta.Capabilities)
	}

	// Verify site.meta.requests counter recorded 2 calls.
	if got := prov.CounterInt64(t, "site.meta.requests"); got != 2 {
		t.Fatalf("site.meta.requests = %d, want 2", got)
	}
}

func TestSiteModulePreservesEmptyAuthMethodsAndExposesTenancyAdmissionSetup(t *testing.T) {
	t.Parallel()

	// Empty AuthMethods MUST stay empty — never fabricate "email_otp".
	cfg := site.DefaultConfig()
	cfg.AuthMethods = nil
	cfg.TenancyMode = sitepub.TenancyModeSingle
	cfg.OpenSignup = false
	cfg.WaitlistEnabled = false
	cfg.AllowTenantInviteSignup = true

	needsSetup := true
	var setupErr error
	dynamicAdmission := site.AdmissionState{
		OpenSignup:              false,
		WaitlistEnabled:         false,
		AllowTenantInviteSignup: true,
	}

	mod := site.New(cfg, site.Dependencies{
		Admission: func(context.Context) site.AdmissionState { return dynamicAdmission },
		NeedsInitialSetup: func(context.Context) (bool, error) {
			return needsSetup, setupErr
		},
	})
	t.Cleanup(func() { _ = mod.Close() })

	srv := rpckittest.NewEdgeServer(t, mod.RegisterPublic, rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER))
	cli := sitev1connect.NewSiteServiceClient(srv.ConnectClient())

	resp, err := cli.GetSiteMeta(t.Context(), &sitev1.GetSiteMetaRequest{})
	msg := rpckittest.Must(t, resp, err)
	caps := msg.GetCapabilities()
	if len(caps.GetAuthMethods()) != 0 {
		t.Fatalf("AuthMethods = %v, want empty (must never fabricate email_otp)", caps.GetAuthMethods())
	}
	if caps.GetTenancyMode() != sitev1.TenancyMode_TENANCY_MODE_SINGLE {
		t.Fatalf("TenancyMode = %v, want TENANCY_MODE_SINGLE", caps.GetTenancyMode())
	}
	if caps.GetOpenSignup() || caps.GetWaitlistEnabled() || !caps.GetAllowTenantInviteSignup() {
		t.Fatalf("unexpected initial admission switches: open=%v waitlist=%v tenant_invite=%v",
			caps.GetOpenSignup(), caps.GetWaitlistEnabled(), caps.GetAllowTenantInviteSignup())
	}
	if !caps.GetNeedsInitialSetup() {
		t.Fatal("expected NeedsInitialSetup=true before initialization")
	}

	// Flip dynamic resolvers to verify live orthogonal updates.
	needsSetup = false
	dynamicAdmission = site.AdmissionState{
		OpenSignup:              false,
		WaitlistEnabled:         true,
		AllowTenantInviteSignup: false,
	}
	resp2, err := cli.GetSiteMeta(t.Context(), &sitev1.GetSiteMetaRequest{})
	msg2 := rpckittest.Must(t, resp2, err)
	caps2 := msg2.GetCapabilities()
	if caps2.GetNeedsInitialSetup() {
		t.Fatal("expected NeedsInitialSetup=false after initialization")
	}
	if caps2.GetOpenSignup() || !caps2.GetWaitlistEnabled() || caps2.GetAllowTenantInviteSignup() {
		t.Fatalf("expected dynamic waitlist=true tenant_invite=false, got open=%v waitlist=%v tenant_invite=%v",
			caps2.GetOpenSignup(), caps2.GetWaitlistEnabled(), caps2.GetAllowTenantInviteSignup())
	}

	// Error from NeedsInitialSetup propagates fail-closed.
	setupErr = errors.New("db unavailable")
	if _, callErr := mod.GetSiteMeta(t.Context()); !errors.Is(callErr, setupErr) {
		t.Fatalf("GetSiteMeta error = %v, want %v", callErr, setupErr)
	}
}

func TestSiteModuleOAuthProviderDisplayNamesNormalizationCloningAndRPC(t *testing.T) {
	t.Parallel()

	inputNames := map[string]string{
		"  OIDC  ": "  Authelia  ",
		"Corp_SSO": "Acme SSO",
		"google":   "   ",
		"   ":      "Ignored Empty Key",
	}
	cfg := site.DefaultConfig()
	cfg.AuthMethods = []string{"oauth_corp_sso", "oauth_google", "oauth_oidc"}
	cfg.OAuthProviderDisplayNames = inputNames
	cfg.PrimaryAuthMethod = "  oauth_google  "
	cfg.WebAuthnRPID = "  auth.example.com  "

	mod := site.New(cfg, site.Dependencies{})
	t.Cleanup(func() { _ = mod.Close() })

	// Mutating the caller's map after site.New must not affect stored module metadata.
	inputNames["  OIDC  "] = "Mutated"
	inputNames["extra"] = "Injected"

	want := map[string]string{
		"oidc":     "Authelia",
		"corp_sso": "Acme SSO",
	}
	direct1, err := mod.GetSiteMeta(t.Context())
	if err != nil {
		t.Fatalf("GetSiteMeta failed: %v", err)
	}
	if !maps.Equal(direct1.Capabilities.OAuthProviderDisplayNames, want) {
		t.Fatalf("direct OAuthProviderDisplayNames = %v, want %v", direct1.Capabilities.OAuthProviderDisplayNames, want)
	}
	if direct1.Capabilities.PrimaryAuthMethod != "oauth_google" || direct1.Capabilities.WebAuthnRPID != "auth.example.com" {
		t.Fatalf("direct PrimaryAuthMethod/WebAuthnRPID = (%q, %q), want (oauth_google, auth.example.com)", direct1.Capabilities.PrimaryAuthMethod, direct1.Capabilities.WebAuthnRPID)
	}

	// Mutating a returned snapshot must not leak into subsequent calls (deep clone).
	direct1.Capabilities.OAuthProviderDisplayNames["oidc"] = "Tampered"
	direct2, err := mod.GetSiteMeta(t.Context())
	if err != nil {
		t.Fatalf("second GetSiteMeta failed: %v", err)
	}
	if !maps.Equal(direct2.Capabilities.OAuthProviderDisplayNames, want) {
		t.Fatalf("second direct OAuthProviderDisplayNames = %v, want %v", direct2.Capabilities.OAuthProviderDisplayNames, want)
	}

	// ConnectRPC response exposes the normalized map.
	srv := rpckittest.NewEdgeServer(t, mod.RegisterPublic, rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER))
	cli := sitev1connect.NewSiteServiceClient(srv.ConnectClient())
	resp, err := cli.GetSiteMeta(t.Context(), &sitev1.GetSiteMetaRequest{})
	msg := rpckittest.Must(t, resp, err)
	if !maps.Equal(msg.GetCapabilities().GetOauthProviderDisplayNames(), want) {
		t.Fatalf("RPC OauthProviderDisplayNames = %v, want %v", msg.GetCapabilities().GetOauthProviderDisplayNames(), want)
	}
	if msg.GetCapabilities().GetPrimaryAuthMethod() != "oauth_google" || msg.GetCapabilities().GetWebauthnRpId() != "auth.example.com" {
		t.Fatalf("RPC PrimaryAuthMethod/WebauthnRpId = (%q, %q), want (oauth_google, auth.example.com)", msg.GetCapabilities().GetPrimaryAuthMethod(), msg.GetCapabilities().GetWebauthnRpId())
	}

	// Blank-only map normalizes to nil/empty.
	emptyCfg := site.DefaultConfig()
	emptyCfg.OAuthProviderDisplayNames = map[string]string{"oidc": "   "}
	emptyMod := site.New(emptyCfg, site.Dependencies{})
	t.Cleanup(func() { _ = emptyMod.Close() })
	emptyMeta, err := emptyMod.GetSiteMeta(t.Context())
	if err != nil {
		t.Fatalf("emptyMod.GetSiteMeta failed: %v", err)
	}
	if emptyMeta.Capabilities.OAuthProviderDisplayNames != nil {
		t.Fatalf("expected nil OAuthProviderDisplayNames when all entries are blank, got %v", emptyMeta.Capabilities.OAuthProviderDisplayNames)
	}
}

func TestSiteModuleDynamicCaptchaResolverAndDefensiveCloning(t *testing.T) {
	t.Parallel()

	inputProcs := map[string]string{
		" /memoh.iam.v1.AuthService/SendEmailOTP ":       " send_email_otp ",
		"/memoh.iam.v1.AuthService/RegisterWithPassword": "register_with_password",
		"   ": "ignored_empty_proc",
		"/memoh.iam.v1.AuthService/IgnoredBlankActionValue": "   ",
	}
	currentCaptcha := &sitepub.CaptchaConfig{
		Providers: []sitepub.CaptchaProvider{
			{Provider: "  provider_primary  ", SiteKey: "  primary-site-key  "},
			{Provider: "provider_backup", SiteKey: "backup-site-key", ScriptOrigin: " https://captcha.example.com "},
			{Provider: "provider_primary", SiteKey: "duplicate-ignored"},
			{Provider: "blank_site_key", SiteKey: "   "},
		},
		ProtectedProcedures: inputProcs,
	}

	mod := site.New(site.DefaultConfig(), site.Dependencies{
		Captcha: func(context.Context) *sitepub.CaptchaConfig {
			return currentCaptcha
		},
	})
	t.Cleanup(func() { _ = mod.Close() })

	srv := rpckittest.NewEdgeServer(t, mod.RegisterPublic, rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER))
	cli := sitev1connect.NewSiteServiceClient(srv.ConnectClient())

	resp, err := cli.GetSiteMeta(t.Context(), &sitev1.GetSiteMetaRequest{})
	msg := rpckittest.Must(t, resp, err)
	capCfg := msg.GetCaptcha()
	if capCfg == nil {
		t.Fatal("expected non-nil CaptchaConfig in GetSiteMetaResponse")
	}
	if len(capCfg.GetProviders()) != 2 ||
		capCfg.GetProviders()[0].GetProvider() != "provider_primary" ||
		capCfg.GetProviders()[0].GetSiteKey() != "primary-site-key" ||
		capCfg.GetProviders()[0].GetScriptOrigin() != "" ||
		capCfg.GetProviders()[1].GetProvider() != "provider_backup" ||
		capCfg.GetProviders()[1].GetSiteKey() != "backup-site-key" ||
		capCfg.GetProviders()[1].GetScriptOrigin() != "https://captcha.example.com" {
		t.Fatalf("unexpected Captcha.Providers: %+v", capCfg.GetProviders())
	}
	wantProcs := map[string]string{
		"/memoh.iam.v1.AuthService/SendEmailOTP":         "send_email_otp",
		"/memoh.iam.v1.AuthService/RegisterWithPassword": "register_with_password",
	}
	if !maps.Equal(capCfg.GetProtectedProcedures(), wantProcs) {
		t.Fatalf("Captcha.ProtectedProcedures = %v, want %v", capCfg.GetProtectedProcedures(), wantProcs)
	}

	// Mutating a returned snapshot map must not affect subsequent calls.
	direct1, err := mod.GetSiteMeta(t.Context())
	if err != nil {
		t.Fatalf("GetSiteMeta direct failed: %v", err)
	}
	direct1.Captcha.ProtectedProcedures["/tampered"] = "bad"
	direct2, err := mod.GetSiteMeta(t.Context())
	if err != nil {
		t.Fatalf("second GetSiteMeta direct failed: %v", err)
	}
	if !maps.Equal(direct2.Captcha.ProtectedProcedures, wantProcs) {
		t.Fatalf("second direct ProtectedProcedures = %v, want %v", direct2.Captcha.ProtectedProcedures, wantProcs)
	}

	// Dynamic reordering (e.g. primary breaker tripped) reflects immediately without restarting SiteModule.
	currentCaptcha = &sitepub.CaptchaConfig{
		Providers: []sitepub.CaptchaProvider{
			{Provider: "provider_backup", SiteKey: "backup-site-key", ScriptOrigin: "https://captcha.example.com"},
			{Provider: "provider_primary", SiteKey: "primary-site-key"},
		},
		ProtectedProcedures: wantProcs,
	}
	resp2, err := cli.GetSiteMeta(t.Context(), &sitev1.GetSiteMetaRequest{})
	msg2 := rpckittest.Must(t, resp2, err)
	if len(msg2.GetCaptcha().GetProviders()) != 2 || msg2.GetCaptcha().GetProviders()[0].GetProvider() != "provider_backup" {
		t.Fatalf("expected provider_backup promoted first, got %+v", msg2.GetCaptcha().GetProviders())
	}

	// Disabled / nil resolver output omits CaptchaConfig cleanly.
	currentCaptcha = nil
	resp3, err := cli.GetSiteMeta(t.Context(), &sitev1.GetSiteMetaRequest{})
	msg3 := rpckittest.Must(t, resp3, err)
	if msg3.GetCaptcha() != nil {
		t.Fatalf("expected nil CaptchaConfig when disabled, got %+v", msg3.GetCaptcha())
	}
}

func TestSiteModuleGetCliCatalogAuthUnavailableValidationAndRPC(t *testing.T) {
	t.Parallel()

	memberAuth := authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), authctx.Permission("iam:tenant:read"))

	// 1. Anonymous caller is rejected by complete mediation on GetCliCatalog.
	anonMod := site.New(site.DefaultConfig(), site.Dependencies{})
	t.Cleanup(func() { _ = anonMod.Close() })
	anonSrv := rpckittest.NewEdgeServer(t, anonMod.RegisterPublic, rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER))
	anonCli := sitev1connect.NewSiteServiceClient(anonSrv.ConnectClient())
	if _, err := anonCli.GetCliCatalog(t.Context(), &sitev1.GetCliCatalogRequest{}); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("anonymous GetCliCatalog code = %v (%v), want CodeUnauthenticated", connect.CodeOf(err), err)
	}

	// 2. Authenticated caller with uninjected provider receives CodeUnavailable (never fabricated static catalog).
	unavailSrv := rpckittest.NewEdgeServer(
		t,
		anonMod.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithStaticAuth(memberAuth),
	)
	unavailCli := sitev1connect.NewSiteServiceClient(unavailSrv.ConnectClient())
	if _, err := unavailCli.GetCliCatalog(t.Context(), &sitev1.GetCliCatalogRequest{}); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("uninjected GetCliCatalog code = %v (%v), want CodeUnavailable", connect.CodeOf(err), err)
	}

	// 3. Invalid request fails with CodeInvalidArgument before hitting provider.
	var gotReq sitepub.CliCatalogRequest
	mod := site.New(site.DefaultConfig(), site.Dependencies{
		CliCatalog: func(_ context.Context, req sitepub.CliCatalogRequest) (sitepub.CliCatalogResponse, error) {
			gotReq = req
			return sitepub.CliCatalogResponse{
				Entries: []sitepub.CliCatalogEntry{
					{
						Path:    []string{"agent", "read"},
						Group:   "agent",
						Kind:    sitepub.CliCommandKindLeaf,
						Summary: "Read agent history",
						Forms:   []string{"memoh agent read [--agent UUID]"},
						Detail:  "Read persisted events for an agent.",
					},
					{
						Path:    []string{"github"},
						Group:   "mcp",
						Kind:    sitepub.CliCommandKindMCPServer,
						Summary: "GitHub MCP server",
						Forms:   []string{"memoh github <tool>"},
					},
					{
						Path:    []string{"github", "list_issues"},
						Group:   "github",
						Kind:    sitepub.CliCommandKindMCPTool,
						Summary: "List repository issues",
						Forms:   []string{"memoh github list_issues --args JSON"},
						Detail:  "Input schema: {\"type\":\"object\"}",
					},
				},
			}, nil
		},
	})
	t.Cleanup(func() { _ = mod.Close() })

	srv := rpckittest.NewEdgeServer(
		t,
		mod.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithStaticAuth(memberAuth),
	)
	cli := sitev1connect.NewSiteServiceClient(srv.ConnectClient())

	if _, err := cli.GetCliCatalog(t.Context(), &sitev1.GetCliCatalogRequest{
		Path: []string{"bad segment"},
	}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid path GetCliCatalog code = %v (%v), want CodeInvalidArgument", connect.CodeOf(err), err)
	}

	// 4. Valid call forwards request and maps all CliCommandKind variants to proto entries.
	resp, err := cli.GetCliCatalog(t.Context(), &sitev1.GetCliCatalogRequest{
		Path:           []string{"agent"},
		ClientSurfaces: []string{"daemon", "profile", "daemon"},
	})
	msg := rpckittest.Must(t, resp, err)
	if !slices.Equal(gotReq.Path, []string{"agent"}) || !slices.Equal(gotReq.ClientSurfaces, []string{"daemon", "profile"}) {
		t.Fatalf("unexpected forwarded CliCatalogRequest: %+v", gotReq)
	}
	if len(msg.GetEntries()) != 3 ||
		msg.GetEntries()[0].GetKind() != sitev1.CliCommandKind_CLI_COMMAND_KIND_LEAF ||
		msg.GetEntries()[1].GetKind() != sitev1.CliCommandKind_CLI_COMMAND_KIND_MCP_SERVER ||
		msg.GetEntries()[2].GetKind() != sitev1.CliCommandKind_CLI_COMMAND_KIND_MCP_TOOL ||
		!slices.Equal(msg.GetEntries()[0].GetForms(), []string{"memoh agent read [--agent UUID]"}) ||
		msg.GetEntries()[2].GetDetail() != `Input schema: {"type":"object"}` {
		t.Fatalf("unexpected GetCliCatalogResponse entries: %+v", msg.GetEntries())
	}
}
