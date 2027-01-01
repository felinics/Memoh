package iam_test

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/server/domains/iam"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
	"github.com/felinics/memoh/v2/server/kernel/storage"
)

type expectedRule struct {
	auth       commonv1.AuthRequirement
	permission authctx.Permission
}

func TestModuleRegistersConnectProceduresFlagsWorkersGUCsAndExtractsErrors(t *testing.T) {
	t.Parallel()

	killSwitchFlags := flags.NewStore([]flags.KillSwitchRule{
		{Key: public.FlagTenantCreationPaused, Active: true},
	}, nil)
	cfg := iam.DefaultConfig()
	cfg.Tenancy.Mode = public.TenancyModeMulti
	mod := iam.New(cfg, iam.Dependencies{Flags: killSwitchFlags})

	// RegisterFlags registers only IAM operational kill switches.
	flagReg := flags.NewRegistry()
	if err := mod.RegisterFlags(flagReg); err != nil {
		t.Fatalf("RegisterFlags failed: %v", err)
	}
	if _, ok := flagReg.LookupKillSwitch(public.FlagTenantCreationPaused); !ok {
		t.Fatal("expected FlagTenantCreationPaused to be registered")
	}
	if _, ok := flagReg.LookupKillSwitch("iam.registration.mode"); ok {
		t.Fatal("iam.registration.mode must not be registered in global flags registry")
	}
	if got := mod.ResolveAdmissionPolicy(t.Context()); got.OpenSignup || got.WaitlistEnabled || !got.AllowTenantInviteSignup {
		t.Fatalf("ResolveAdmissionPolicy() = %+v, want {OpenSignup:false WaitlistEnabled:false AllowTenantInviteSignup:true}", got)
	}

	// RegisterWorkers registers Type 1 purge task + Type 2 periodic cleanup on maintenance queue.
	workerReg := jobs.NewRegistry()
	mod.RegisterWorkers(workerReg)
	if err := workerReg.Validate(5 * time.Minute); err != nil {
		t.Fatalf("workerReg.Validate failed: %v", err)
	}

	// Mount all 5 symmetric ConnectRPC services across public and internal planes.
	pubSrv := rpckittest.NewEdgeServer(
		t,
		mod.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithHeaderAuth("Authorization", map[string]authctx.AuthContext{
			"Bearer member-only": authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermissionsForRole(public.RoleMember)...),
		}),
	)
	pubReg := pubSrv.Registrar
	internalReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL)
	mod.RegisterInternal(internalReg, httpkit.NewRouter())
	if err := internalReg.ValidateAllAnnotated(); err != nil {
		t.Fatalf("internalReg.ValidateAllAnnotated() failed: %v", err)
	}

	pubRule := expectedRule{auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC}
	reqRule := func(perm authctx.Permission) expectedRule {
		return expectedRule{auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED, permission: perm}
	}

	authRules := map[string]expectedRule{
		"SendEmailOTP": pubRule, "VerifyEmailOTP": pubRule, "VerifyEmailMagicLink": pubRule,
		"BeginGoogleOneTap": pubRule, "CompleteGoogleOneTap": pubRule,
		"RegisterWithPassword": pubRule, "LoginWithPassword": pubRule,
		"BeginPasskeyLogin": pubRule, "FinishPasskeyLogin": pubRule,
		"VerifyMFAChallenge": pubRule, "BeginPasskeyMFAChallenge": pubRule, "FinishPasskeyMFAChallenge": pubRule,
		"Logout":                   reqRule(""),
		"StartDeviceAuthorization": pubRule, "InspectDeviceAuthorization": reqRule(""),
		"ApproveDeviceAuthorization": reqRule(""), "DenyDeviceAuthorization": reqRule(""),
		"PollDeviceToken":  pubRule,
		"GetPendingSignup": pubRule, "CompleteSignup": pubRule, "CancelPendingSignup": pubRule,
	}
	accountRules := map[string]expectedRule{
		"GetMe": reqRule(authctx.SelfRead), "UpdateMyProfile": reqRule(""), "DeleteMyAccount": reqRule(""),
		"UploadMyAvatar": reqRule(""), "DeleteMyAvatar": reqRule(""),
		"ListSessions": reqRule(""), "RevokeSession": reqRule(""), "RevokeOtherSessions": reqRule(""),
		"BeginPasskeyRegistration": reqRule(""), "FinishPasskeyRegistration": reqRule(""),
		"ListPasskeys": reqRule(""), "RenamePasskey": reqRule(""), "DeletePasskey": reqRule(""),
		"GetMFAStatus": reqRule(""), "SetLoginMFA": reqRule(""), "CompleteLoginMFAWithRecoveryCode": reqRule(""),
		"BeginTOTPEnrollment": reqRule(""), "ConfirmTOTPEnrollment": reqRule(""),
		"DisableTOTP": reqRule(""), "RegenerateRecoveryCodes": reqRule(""),
		"BeginStepUp": reqRule(""), "VerifyStepUp": reqRule(""), "ChangePassword": reqRule(""),
		"BeginPasskeyStepUp": reqRule(""), "FinishPasskeyStepUp": reqRule(""),
		"BeginOAuthLink": reqRule(""), "ListOAuthIdentities": reqRule(""), "UnlinkOAuthIdentity": reqRule(""),
		"BeginEmailChange": reqRule(""), "GetPendingEmailChange": reqRule(""),
		"ConfirmEmailChange": reqRule(""), "AbortPendingEmailChange": reqRule(""), "CancelEmailChange": pubRule,
	}
	tenantRules := map[string]expectedRule{
		"GetCurrentTenant": reqRule(public.PermTenantRead), "ListMyTenants": reqRule(authctx.SelfRead), "CreateTenant": reqRule(""),
		"UpdateTenant": reqRule(public.PermTenantWrite), "UploadTenantAvatar": reqRule(public.PermTenantWrite), "DeleteTenantAvatar": reqRule(public.PermTenantWrite),
		"ScheduleTenantDeletion": reqRule(public.PermTenantDelete), "RestoreTenant": reqRule(public.PermTenantDelete),
		"LeaveTenant": reqRule(public.PermTenantRead), "TransferTenantOwnership": reqRule(public.PermTenantTransfer),
		"ListTenantMembers": reqRule(public.PermMemberRead), "UpdateTenantMemberRole": reqRule(public.PermMemberManage), "RemoveTenantMember": reqRule(public.PermMemberManage),
		"CreateTenantInvitation": reqRule(public.PermInvitationManage), "ListTenantInvitations": reqRule(public.PermMemberRead),
		"ResendTenantInvitation": reqRule(public.PermInvitationManage), "RevokeTenantInvitation": reqRule(public.PermInvitationManage),
		"InspectTenantInvitation": pubRule, "AcceptTenantInvitation": reqRule(""), "DeclineTenantInvitation": reqRule(""),
	}
	credentialRules := map[string]expectedRule{
		"GetGrantableScopes": reqRule(authctx.SelfRead),
		"CreateTenantAPIKey": reqRule(public.PermTenantKeyManage), "ListTenantAPIKeys": reqRule(public.PermTenantRead),
		"RotateTenantAPIKey": reqRule(public.PermTenantKeyManage), "RevokeTenantAPIKey": reqRule(public.PermTenantKeyManage),
		"CreatePersonalAccessToken": reqRule(public.PermPATManage), "ListPersonalAccessTokens": reqRule(authctx.SelfRead),
		"RotatePersonalAccessToken": reqRule(public.PermPATManage), "RevokePersonalAccessToken": reqRule(authctx.SelfRead),
	}
	nativeSessionRules := map[string]expectedRule{
		"ClaimWorkspaceEnrollment":      pubRule,
		"ClaimWorkspaceEnrollmentReuse": reqRule(public.PermNativeSessionManage),
		"CompleteWorkspaceEnrollment":   reqRule(public.PermNativeSessionManage),
		"StartNativeLogin":              pubRule,
		"InspectNativeLogin":            reqRule(""),
		"ApproveNativeLogin":            reqRule(""),
		"DenyNativeLogin":               reqRule(""),
		"PollNativeLogin":               pubRule,
		"IssueNativeTicket":             reqRule(public.PermNativeSessionManage),
		"SwitchNativeTeam":              reqRule(public.PermNativeSessionManage),
		"RevokeNativeSession":           reqRule(public.PermNativeSessionManage),
	}
	internalRules := map[string]expectedRule{
		"ResolveAccess":           reqRule(""),
		"GetTenantLifecycleState": reqRule(""),
		"GetUserLifecycleState":   reqRule(""),
	}

	wantPublicTotal := len(authRules) + len(accountRules) + len(tenantRules) + len(credentialRules) + len(nativeSessionRules)
	if total := len(pubReg.Procedures()); total != wantPublicTotal {
		t.Fatalf("public registrar: got %d procedures, want %d", total, wantPublicTotal)
	}
	if total := len(internalReg.Procedures()); total != len(internalRules) {
		t.Fatalf("internal registrar: got %d procedures, want %d", total, len(internalRules))
	}

	for _, legacy := range []string{
		"/iam.v1.TenantService/AddTenantMember",
		"/iam.v1.IAMService/GetCurrentTenant",
		"/iam.v1.InternalIAMService/ResolveAccess",
		"/iam.v1.InternalCredentialService/ResolveAccess",
		"/memoh.iam.v1.TenantService/AddTenantMember",
		"/memoh.iam.v1.AuthService/SubmitWaitlist",
	} {
		if _, exists := pubReg.RuleForProcedure(legacy); exists {
			t.Fatalf("legacy procedure %s must not be registered on public registrar", legacy)
		}
		if _, exists := internalReg.RuleForProcedure(legacy); exists {
			t.Fatalf("legacy procedure %s must not be registered on internal registrar", legacy)
		}
	}

	for _, svc := range []struct {
		service string
		reg     *rpckit.ServiceRegistrar
		want    map[string]expectedRule
		plane   commonv1.Plane
	}{
		{"memoh.iam.v1.AuthService", pubReg, authRules, commonv1.Plane_PLANE_CUSTOMER},
		{"memoh.iam.v1.AccountService", pubReg, accountRules, commonv1.Plane_PLANE_CUSTOMER},
		{"memoh.iam.v1.TenantService", pubReg, tenantRules, commonv1.Plane_PLANE_CUSTOMER},
		{"memoh.iam.v1.CredentialService", pubReg, credentialRules, commonv1.Plane_PLANE_CUSTOMER},
		{"memoh.iam.v1.NativeSessionService", pubReg, nativeSessionRules, commonv1.Plane_PLANE_CUSTOMER},
		{"memoh.iam.authz.v1.AuthzService", internalReg, internalRules, commonv1.Plane_PLANE_INTERNAL},
	} {
		for method, rule := range svc.want {
			procedure := "/" + svc.service + "/" + method
			got, exists := svc.reg.RuleForProcedure(procedure)
			if !exists || got.Plane != svc.plane || got.Auth != rule.auth || got.Permission != rule.permission {
				t.Errorf("%s auth rule: got %+v (exists=%v), want plane=%s auth=%s perm=%q", procedure, got, exists, svc.plane, rule.auth, rule.permission)
			}
		}
	}

	authClient := iamv1connect.NewAuthServiceClient(pubSrv.ConnectClient())
	tenantClient := iamv1connect.NewTenantServiceClient(pubSrv.ConnectClient())

	// Invalid email on public RegisterWithPassword -> CodeInvalidArgument + ErrorDetail iam.invalid_input.
	_, err := authClient.RegisterWithPassword(t.Context(), &iamv1.RegisterWithPasswordRequest{
		Email:       "not-an-email",
		Password:    "correct horse battery staple",
		DisplayName: "Ada",
	})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)

	// Valid CreateTenant when kill-switch flag is active -> CodePermissionDenied + ErrorDetail iam.registration_disabled.
	createCtx, createInfo := connect.NewClientContext(t.Context())
	createInfo.RequestHeader().Set("Authorization", "Bearer member-only")
	_, err = tenantClient.CreateTenant(createCtx, &iamv1.CreateTenantRequest{Slug: "ada-tenant", DisplayName: "Ada Tenant"})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, public.CodeRegistrationDisabled)

	// Unauthenticated GetCurrentTenant -> CodeUnauthenticated.
	_, err = tenantClient.GetCurrentTenant(t.Context(), &iamv1.GetCurrentTenantRequest{})
	rpckittest.RequireCode(t, err, connect.CodeUnauthenticated, "")

	// MEMBER role calling CreateTenantInvitation -> CodePermissionDenied + required_permission=iam:invitation:manage.
	inviteCtx, inviteInfo := connect.NewClientContext(t.Context())
	inviteInfo.RequestHeader().Set("Authorization", "Bearer member-only")
	_, err = tenantClient.CreateTenantInvitation(inviteCtx, &iamv1.CreateTenantInvitationRequest{Email: "colleague@example.com", Role: "MEMBER"})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	if ed, ok := rpckit.ExtractErrorDetail(err); !ok || ed.GetMetadata()["required_permission"] != string(public.PermInvitationManage) {
		t.Fatalf("expected required_permission=%s in ErrorDetail, got %+v", public.PermInvitationManage, ed)
	}

	// MEMBER role calling UpdateTenant -> CodePermissionDenied + required_permission=iam:tenant:write.
	newName := "Renamed"
	updateCtx, updateInfo := connect.NewClientContext(t.Context())
	updateInfo.RequestHeader().Set("Authorization", "Bearer member-only")
	_, err = tenantClient.UpdateTenant(updateCtx, &iamv1.UpdateTenantRequest{DisplayName: &newName})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	if ed, ok := rpckit.ExtractErrorDetail(err); !ok || ed.GetMetadata()["required_permission"] != string(public.PermTenantWrite) {
		t.Fatalf("expected required_permission=%s in ErrorDetail, got %+v", public.PermTenantWrite, ed)
	}

	// MEMBER role calling UploadTenantAvatar / DeleteTenantAvatar -> CodePermissionDenied + required_permission=iam:tenant:write.
	uploadCtx, uploadInfo := connect.NewClientContext(t.Context())
	uploadInfo.RequestHeader().Set("Authorization", "Bearer member-only")
	_, err = tenantClient.UploadTenantAvatar(uploadCtx, &iamv1.UploadTenantAvatarRequest{ImageData: []byte("not-a-png")})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	if ed, ok := rpckit.ExtractErrorDetail(err); !ok || ed.GetMetadata()["required_permission"] != string(public.PermTenantWrite) {
		t.Fatalf("expected required_permission=%s on UploadTenantAvatar, got %+v", public.PermTenantWrite, ed)
	}
	delAvatarCtx, delAvatarInfo := connect.NewClientContext(t.Context())
	delAvatarInfo.RequestHeader().Set("Authorization", "Bearer member-only")
	_, err = tenantClient.DeleteTenantAvatar(delAvatarCtx, &iamv1.DeleteTenantAvatarRequest{})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	if ed, ok := rpckit.ExtractErrorDetail(err); !ok || ed.GetMetadata()["required_permission"] != string(public.PermTenantWrite) {
		t.Fatalf("expected required_permission=%s on DeleteTenantAvatar, got %+v", public.PermTenantWrite, ed)
	}

	if mod.NativeSessionLinkCoordinator() == nil {
		t.Fatal("expected NativeSessionLinkCoordinator to be exported")
	}
	if mod.NativeLinkTicketResolver() == nil {
		t.Fatal("expected NativeLinkTicketResolver to be exported")
	}
}

func TestModuleExposesRegisteredAuthMethodsAndSiteFeatures(t *testing.T) {
	t.Parallel()

	// RegisteredOAuthProviders, CustomerAuthMethods, ValidatePrimaryAuth, and SiteFeatures reflect
	// configured tenancy, mailer, password, webauthn, and open-set SPI/OIDC customer providers.
	cfg := iam.DefaultConfig()
	cfg.LocalPassword.Enabled = false
	cfg.TOTPEncryptionKey = config.NewSecret("test-totp-encryption-key-minimum-32-chars")
	cfg.WebAuthn = iam.WebAuthnConfig{
		RPID:          "localhost",
		RPDisplayName: "Memoh",
		RPOrigins:     []string{"http://localhost:3000"},
	}
	cfg.OAuth.Google.Enabled = true
	cfg.OAuth.Google.ClientID = "google-cid"
	cfg.OAuth.Google.ClientSecret = config.NewSecret("google-secret")
	cfg.OAuth.OIDC = iam.CustomerOIDCConfig{
		Enabled:      true,
		IssuerURL:    "https://idp.example.com/realms/main",
		ClientID:     "memoh-web",
		ClientSecret: config.NewSecret("oidc-secret"),
	}
	extMod := iam.New(cfg, iam.Dependencies{
		Extension: iamspi.Extension{
			IdentityProviders: []iamspi.IdentityProvider{
				&iamtest.StubIdentityProvider{ProviderName: "corp_sso", AuthEmail: true, AutoLink: true},
			},
		},
	})

	wantProviders := []string{"corp_sso", "google", "oidc"}
	if got := extMod.RegisteredOAuthProviders(); !slices.Equal(got, wantProviders) {
		t.Fatalf("RegisteredOAuthProviders() = %v, want %v", got, wantProviders)
	}
	wantMethodsNoMailer := []string{"passkey", "oauth_corp_sso", "oauth_google", "oauth_oidc"}
	if got := extMod.CustomerAuthMethods(); !slices.Equal(got, wantMethodsNoMailer) {
		t.Fatalf("CustomerAuthMethods() without Mailer = %v, want %v", got, wantMethodsNoMailer)
	}
	if err := extMod.ValidatePrimaryAuth(); err != nil {
		t.Fatalf("ValidatePrimaryAuth() with OAuth/OIDC failed: %v", err)
	}
	wantFeaturesNoMailer := []string{"iam.invite_link", "iam.passkey", "iam.totp"}
	if got := extMod.SiteFeatures(); !slices.Equal(got, wantFeaturesNoMailer) {
		t.Fatalf("SiteFeatures() single-tenant without Mailer = %v, want %v", got, wantFeaturesNoMailer)
	}

	// Partial email OTP wiring (Mailer without Jobs, or Mailer+Jobs without OTPPepper) MUST NOT advertise email_otp.
	partialNoJobsCfg := cfg
	partialNoJobsCfg.OTPPepper = config.NewSecret("test-otp-pepper-minimum-16-chars")
	partialNoJobsMod := iam.New(partialNoJobsCfg, iam.Dependencies{
		Extension: iamspi.Extension{Mailer: &iamtest.FakeOutboundMailer{}},
	})
	if slices.Contains(partialNoJobsMod.CustomerAuthMethods(), "email_otp") {
		t.Fatalf("Mailer without Jobs must not advertise email_otp, got %v", partialNoJobsMod.CustomerAuthMethods())
	}
	if slices.Contains(partialNoJobsMod.SiteFeatures(), "iam.email_change") || slices.Contains(partialNoJobsMod.SiteFeatures(), "iam.invite_email") {
		t.Fatalf("Mailer without Jobs must not advertise email features, got %v", partialNoJobsMod.SiteFeatures())
	}

	partialNoPepperMod := iam.New(cfg, iam.Dependencies{
		Jobs:      jobstest.NewFakeEnqueuer(jobs.NewRegistry()),
		Extension: iamspi.Extension{Mailer: &iamtest.FakeOutboundMailer{}},
	})
	if slices.Contains(partialNoPepperMod.CustomerAuthMethods(), "email_otp") {
		t.Fatalf("Mailer+Jobs without OTPPepper must not advertise email_otp, got %v", partialNoPepperMod.CustomerAuthMethods())
	}

	// Wiring Extension.Mailer + Jobs + OTPPepper + multi_tenant + SignupAdmissionProvider + password enables email_otp,
	// password, and matching features.
	fullCfg := cfg
	fullCfg.Tenancy.Mode = public.TenancyModeMulti
	fullCfg.Admission.OpenSignup = false
	fullCfg.Admission.AllowTenantInviteSignup = false
	fullCfg.LocalPassword.Enabled = true
	fullCfg.OTPPepper = config.NewSecret("test-otp-pepper-minimum-16-chars")
	provider := iamtest.NewFakeSignupAdmissionProvider()
	provider.SetPolicyOverride(&public.AdmissionPolicy{OpenSignup: false, WaitlistEnabled: true, AllowTenantInviteSignup: false})
	withMailerMod := iam.New(fullCfg, iam.Dependencies{
		Jobs: jobstest.NewFakeEnqueuer(jobs.NewRegistry()),
		Extension: iamspi.Extension{
			Mailer:          &iamtest.FakeOutboundMailer{},
			SignupAdmission: provider,
			IdentityProviders: []iamspi.IdentityProvider{
				&iamtest.StubIdentityProvider{ProviderName: "corp_sso", AuthEmail: true, AutoLink: true},
			},
		},
	})
	wantWithMailer := []string{"email_otp", "password", "passkey", "oauth_corp_sso", "oauth_google", "oauth_oidc"}
	if got := withMailerMod.CustomerAuthMethods(); !slices.Equal(got, wantWithMailer) {
		t.Fatalf("CustomerAuthMethods() with Mailer+Jobs+OTPPepper+Password = %v, want %v", got, wantWithMailer)
	}
	wantFullFeatures := []string{"iam.email_change", "iam.invite_email", "iam.multi_tenant", "iam.passkey", "iam.totp"}
	if got := withMailerMod.SiteFeatures(); !slices.Equal(got, wantFullFeatures) {
		t.Fatalf("SiteFeatures() multi-tenant with Mailer = %v, want %v", got, wantFullFeatures)
	}
	wantStaticPolicy := public.AdmissionPolicy{OpenSignup: false, AllowTenantInviteSignup: false}
	wantEffectivePolicy := public.AdmissionPolicy{OpenSignup: false, WaitlistEnabled: true, AllowTenantInviteSignup: false}
	if withMailerMod.TenancyMode() != public.TenancyModeMulti ||
		withMailerMod.AdmissionPolicy() != wantStaticPolicy ||
		withMailerMod.ResolveAdmissionPolicy(t.Context()) != wantEffectivePolicy {
		t.Fatalf("unexpected TenancyMode/AdmissionPolicy/ResolveAdmissionPolicy = (%q, %+v, %+v)",
			withMailerMod.TenancyMode(), withMailerMod.AdmissionPolicy(), withMailerMod.ResolveAdmissionPolicy(t.Context()))
	}

	// Default OSS config without TOTPEncryptionKey (single_tenant, local_password=true, no Mailer, no WebAuthn)
	// advertises ["password"] and omits "iam.totp" until a TOTP encryption key is configured.
	defaultMod := iam.New(iam.DefaultConfig(), iam.Dependencies{})
	if got := defaultMod.CustomerAuthMethods(); !slices.Equal(got, []string{"password"}) {
		t.Fatalf("default OSS CustomerAuthMethods() = %v, want [password]", got)
	}
	if got := defaultMod.SiteFeatures(); !slices.Equal(got, []string{"iam.invite_link"}) {
		t.Fatalf("default OSS SiteFeatures() without TOTP key = %v, want [iam.invite_link]", got)
	}
	avatarStore, closeAvatarStore, err := storage.NewStore(storage.StoreConfig{
		Driver: storage.DriverLocal,
		Local:  storage.LocalConfig{Dir: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("storage.NewStore: %v", err)
	}
	t.Cleanup(func() { _ = closeAvatarStore() })
	withAvatarMod := iam.New(iam.DefaultConfig(), iam.Dependencies{AvatarStorage: avatarStore})
	if got := withAvatarMod.SiteFeatures(); !slices.Equal(got, []string{"iam.avatar_upload", "iam.invite_link"}) {
		t.Fatalf("SiteFeatures() with AvatarStorage = %v, want [iam.avatar_upload iam.invite_link]", got)
	}
	if err := defaultMod.ValidatePrimaryAuth(); err != nil {
		t.Fatalf("default OSS ValidatePrimaryAuth() failed: %v", err)
	}

	// Passkey-only module (no Mailer, no LocalPassword, no OAuth) MUST fail fast in ValidatePrimaryAuth.
	passkeyOnlyCfg := iam.DefaultConfig()
	passkeyOnlyCfg.LocalPassword.Enabled = false
	passkeyOnlyCfg.WebAuthn = iam.WebAuthnConfig{
		RPID:          "localhost",
		RPDisplayName: "Memoh",
		RPOrigins:     []string{"http://localhost:3000"},
	}
	passkeyOnlyMod := iam.New(passkeyOnlyCfg, iam.Dependencies{})
	if err := passkeyOnlyMod.ValidatePrimaryAuth(); err == nil {
		t.Fatal("expected passkey-only module to fail ValidatePrimaryAuth()")
	}

	// Nil Module must never advertise email_otp or features.
	var nilMod *iam.Module
	if got := nilMod.CustomerAuthMethods(); len(got) != 0 {
		t.Fatalf("(*Module)(nil).CustomerAuthMethods() = %v, want empty", got)
	}
	if got := nilMod.CustomerOAuthProviderDisplayNames(); got != nil {
		t.Fatalf("(*Module)(nil).CustomerOAuthProviderDisplayNames() = %v, want nil", got)
	}
	if got := nilMod.SiteFeatures(); len(got) != 0 {
		t.Fatalf("(*Module)(nil).SiteFeatures() = %v, want empty", got)
	}
	if got := nilMod.PrimaryAuthMethod(); got != "" {
		t.Fatalf("(*Module)(nil).PrimaryAuthMethod() = %q, want empty", got)
	}
	if got := nilMod.WebAuthnRPID(); got != "" {
		t.Fatalf("(*Module)(nil).WebAuthnRPID() = %q, want empty", got)
	}
}

func TestModulePrimaryAuthMethodDisplayOrderWebAuthnRPIDAndOneTapFeature(t *testing.T) {
	t.Parallel()

	cfg := iam.DefaultConfig()
	cfg.LocalPassword.Enabled = true
	cfg.PrimaryAuthMethod = "oauth_google"
	cfg.WebAuthn = iam.WebAuthnConfig{
		RPID:           "auth.example.com",
		RPDisplayName:  "Memoh",
		RPOrigins:      []string{"https://app.example.com"},
		RelatedOrigins: []string{"https://portal.example.org"},
	}
	cfg.OAuth.DisplayOrder = []string{"google", "unregistered_provider", "oidc"}
	cfg.OAuth.Google.Enabled = true
	cfg.OAuth.Google.OneTapEnabled = true
	cfg.OAuth.Google.ClientID = "google-cid"
	cfg.OAuth.Google.ClientSecret = config.NewSecret("google-secret")
	cfg.OAuth.GitHub.Enabled = true
	cfg.OAuth.GitHub.ClientID = "gh-cid"
	cfg.OAuth.GitHub.ClientSecret = config.NewSecret("gh-secret")
	cfg.OAuth.OIDC = iam.CustomerOIDCConfig{
		Enabled:      true,
		IssuerURL:    "https://idp.example.com",
		ClientID:     "oidc-cid",
		ClientSecret: config.NewSecret("oidc-secret"),
	}

	mod := iam.New(cfg, iam.Dependencies{
		Extension: iamspi.Extension{
			IdentityProviders: []iamspi.IdentityProvider{
				&iamtest.StubIdentityProvider{ProviderName: "acme_sso"},
			},
		},
	})

	wantMethods := []string{"password", "passkey", "oauth_google", "oauth_oidc", "oauth_acme_sso", "oauth_github"}
	if got := mod.CustomerAuthMethods(); !slices.Equal(got, wantMethods) {
		t.Fatalf("CustomerAuthMethods() = %v, want %v", got, wantMethods)
	}
	if mod.PrimaryAuthMethod() != "oauth_google" {
		t.Fatalf("PrimaryAuthMethod() = %q, want oauth_google", mod.PrimaryAuthMethod())
	}
	if mod.WebAuthnRPID() != "auth.example.com" {
		t.Fatalf("WebAuthnRPID() = %q, want auth.example.com", mod.WebAuthnRPID())
	}
	if !slices.Contains(mod.SiteFeatures(), "iam.google_one_tap") {
		t.Fatalf("SiteFeatures() = %v, missing iam.google_one_tap", mod.SiteFeatures())
	}
	if err := mod.ValidatePrimaryAuth(); err != nil {
		t.Fatalf("ValidatePrimaryAuth() failed: %v", err)
	}

	// PrimaryAuthMethod pointing to a disabled method fails fast.
	badCfg := cfg
	badCfg.PrimaryAuthMethod = "email_otp"
	badMod := iam.New(badCfg, iam.Dependencies{})
	if err := badMod.ValidatePrimaryAuth(); err == nil {
		t.Fatal("expected ValidatePrimaryAuth() to reject primary_auth_method not in CustomerAuthMethods")
	}

	// WebAuthn disabled reports empty WebAuthnRPID.
	noWACfg := iam.DefaultConfig()
	noWAMod := iam.New(noWACfg, iam.Dependencies{})
	if got := noWAMod.WebAuthnRPID(); got != "" {
		t.Fatalf("disabled WebAuthnRPID() = %q, want empty", got)
	}
}

func TestModuleCustomerOAuthProviderDisplayNames(t *testing.T) {
	t.Parallel()

	// Default module without custom display names returns nil.
	defaultMod := iam.New(iam.DefaultConfig(), iam.Dependencies{})
	if got := defaultMod.CustomerOAuthProviderDisplayNames(); got != nil {
		t.Fatalf("default CustomerOAuthProviderDisplayNames() = %v, want nil", got)
	}

	// Disabled OIDC with a configured display_name is not registered and must not be advertised.
	disabledCfg := iam.DefaultConfig()
	disabledCfg.OAuth.OIDC.Enabled = false
	disabledCfg.OAuth.OIDC.DisplayName = "Authelia"
	disabledMod := iam.New(disabledCfg, iam.Dependencies{})
	if got := disabledMod.CustomerOAuthProviderDisplayNames(); got != nil {
		t.Fatalf("disabled OIDC CustomerOAuthProviderDisplayNames() = %v, want nil", got)
	}

	// Enabled OIDC with trimmed DisplayName combines with SPI extension provider display names.
	cfg := iam.DefaultConfig()
	cfg.OAuth.Google.Enabled = true
	cfg.OAuth.Google.ClientID = "google-cid"
	cfg.OAuth.Google.ClientSecret = config.NewSecret("google-secret")
	cfg.OAuth.OIDC = iam.CustomerOIDCConfig{
		Enabled:      true,
		DisplayName:  "  Authelia  ",
		IssuerURL:    "https://idp.example.com/realms/main",
		ClientID:     "memoh-web",
		ClientSecret: config.NewSecret("oidc-secret"),
	}
	mod := iam.New(cfg, iam.Dependencies{
		Extension: iamspi.Extension{
			IdentityProviders: []iamspi.IdentityProvider{
				&iamtest.StubIdentityProvider{
					ProviderName:        "corp_sso",
					ProviderDisplayName: "  Acme SSO  ",
				},
				&iamtest.StubIdentityProvider{
					ProviderName:        "partner_idp",
					ProviderDisplayName: "   ",
				},
			},
		},
	})
	want := map[string]string{
		"oidc":     "Authelia",
		"corp_sso": "Acme SSO",
	}
	if got := mod.CustomerOAuthProviderDisplayNames(); !maps.Equal(got, want) {
		t.Fatalf("CustomerOAuthProviderDisplayNames() = %v, want %v", got, want)
	}

	// Enabled OIDC with blank DisplayName and no extension display names returns nil.
	blankOIDCCfg := cfg
	blankOIDCCfg.OAuth.OIDC.DisplayName = "   "
	blankMod := iam.New(blankOIDCCfg, iam.Dependencies{})
	if got := blankMod.CustomerOAuthProviderDisplayNames(); got != nil {
		t.Fatalf("blank OIDC display_name CustomerOAuthProviderDisplayNames() = %v, want nil", got)
	}
}

func TestModuleDoesNotPromoteTenantPoolToSystemReader(t *testing.T) {
	t.Parallel()

	mod := iam.New(iam.DefaultConfig(), iam.Dependencies{
		Pool: &db.Pool{},
	})

	// Pool (role_app_tenant) must NEVER be promoted to SystemReader/GlobalReader for cross-tenant reads.
	if _, err := mod.ListTenantsBySlugsGlobal(t.Context(), []string{"acme"}); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("expected cross-tenant slug lookup not configured when SystemReader/GlobalReader absent, got err=%v", err)
	}
}

func TestModuleFailsFastOnMalformedApplePEM(t *testing.T) {
	t.Parallel()

	defer func() {
		if r := recover(); r == nil {
			t.Fatal("malformed Apple PEM: expected panic, got nil")
		}
	}()
	cfg := iam.DefaultConfig()
	cfg.OAuth.Apple = iam.AppleOAuthConfig{
		Enabled:       true,
		ClientID:      "com.memoh.web",
		TeamID:        "TEAM123456",
		KeyID:         "KEY1234567",
		PrivateKeyPEM: config.NewSecret("not-a-valid-pem"),
	}
	_ = iam.New(cfg, iam.Dependencies{})
}
