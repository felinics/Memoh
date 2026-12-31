package e2e_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"github.com/jackc/pgx/v5/pgconn"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	notificationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	sitev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1"
	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	notifpub "github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const (
	selfHostInitialPassword  = "Correct-Horse-Battery-Staple-2026!"
	selfHostRotatedPassword  = "Rotated-Vault-Passphrase-2026!"
	selfHostRecoveryPassword = "CLI-Recovery-Passphrase-2026!"
	selfHostMemberPassword   = "Teammate-Strong-Passphrase-2026!"
)

func TestOSSSelfHostingAndGuardrailsPG18(t *testing.T) {
	t.Run("novice_default_boot_zero_redis_hkdf_and_site_meta", testSelfHostNoviceDefaultBoot)
	t.Run("single_tenant_first_run_setup_and_concurrency_race", testSelfHostSingleTenantFirstRunRace)
	t.Run("implicit_tenant_header_force_rls_and_write_guards", testSelfHostImplicitTenantHeaderAndWriteGuards)
	t.Run("local_password_lifecycle_step_up_and_cli_reset", testSelfHostLocalPasswordLifecycleAndStepUp)
	t.Run("invite_only_manual_link_invitation_flow", testSelfHostInviteOnlyManualLinkFlow)
	t.Run("open_single_tenant_auto_join", testSelfHostOpenSingleTenantAutoJoin)
	t.Run("generic_customer_oidc_novice_single_tenant", testSelfHostGenericCustomerOIDC)
	t.Run("secret_column_isolation_sqlstate_42501", testSelfHostSecretColumnIsolation42501)
	t.Run("novice_omitted_admin_worker_db_alerts_locale_and_purge", testSelfHostNoviceOmittedAdminWorkerDBAlertsLocaleAndPurge)
}

func testSelfHostNoviceDefaultBoot(t *testing.T) {
	ctx := t.Context()
	app := harness.StartOSSApp(t, harness.WithNoviceOSSDefaults(), harness.WithPlainHTTP())

	if app.Deps.Redis != nil {
		t.Fatal("expected nil Redis client in Zero-Redis novice default mode")
	}
	if app.Assembly.InternalRouter != nil || app.Assembly.InternalRegistrar != nil || app.Servers.InternalRPC != nil {
		t.Fatal("expected internal RPC plane (:19090) not mounted when internal_rpc.enabled=false")
	}

	b := app.NewBrowser(t)
	metaResp, err := b.GetSiteMeta(harness.BrowserContext(ctx, b), &sitev1.GetSiteMetaRequest{})
	caps := harness.Must(t, metaResp, err).GetCapabilities()
	if caps.GetTenancyMode() != sitev1.TenancyMode_TENANCY_MODE_SINGLE {
		t.Fatalf("SiteMeta tenancy_mode = %v, want TENANCY_MODE_SINGLE", caps.GetTenancyMode())
	}
	if caps.GetOpenSignup() || caps.GetWaitlistEnabled() || !caps.GetAllowTenantInviteSignup() {
		t.Fatalf("SiteMeta admission switches = (open=%v waitlist=%v tenant_invite=%v), want (false, false, true)",
			caps.GetOpenSignup(), caps.GetWaitlistEnabled(), caps.GetAllowTenantInviteSignup())
	}
	if !caps.GetNeedsInitialSetup() {
		t.Fatal("expected SiteMeta needs_initial_setup=true on uninitialized single_tenant instance")
	}
	if !slices.Equal(caps.GetAuthMethods(), []string{"password"}) {
		t.Fatalf("SiteMeta auth_methods = %v, want [password] (no email_otp)", caps.GetAuthMethods())
	}
	for _, wantFeature := range []string{"notifications.in_app", "iam.invite_link", "iam.totp"} {
		if !slices.Contains(caps.GetFeatures(), wantFeature) {
			t.Fatalf("SiteMeta features = %v, missing %q", caps.GetFeatures(), wantFeature)
		}
	}
	for _, absentFeature := range []string{"iam.multi_tenant", "iam.invite_email", "iam.email_change", "iam.waitlist", "iam.passkey"} {
		if slices.Contains(caps.GetFeatures(), absentFeature) {
			t.Fatalf("SiteMeta features = %v, must not include %q in novice default mode", caps.GetFeatures(), absentFeature)
		}
	}

	// Mailer-backed endpoints fail closed; email-change cancel route is not mounted.
	_, err = b.SendEmailOTP(harness.BrowserContext(ctx, b), &iamv1.SendEmailOTPRequest{Email: "novice-otp@example.com"})
	harness.AssertCode(t, err, connect.CodeFailedPrecondition, iampub.CodeEmailDeliveryUnavailable)

	for _, unmountedPath := range []string{iampub.EmailChangeCancelPath, "/auth/v1/email-change/cancel"} {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, app.Public.URL+unmountedPath, nil)
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		res, doErr := app.Public.Client().Do(req)
		if doErr != nil {
			t.Fatal(doErr)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s without Mailer: HTTP %d, want 404", unmountedPath, res.StatusCode)
		}
	}
}

func testSelfHostSingleTenantFirstRunRace(t *testing.T) {
	ctx := t.Context()
	app := harness.StartOSSApp(t, harness.WithNoviceOSSDefaults(), harness.WithPlainHTTP())
	adminRO := app.Stack.DB.OpenRolePool(t, dbtest.RoleAdminRO, 2)

	type raceResult struct {
		email   string
		browser harness.Browser
		resp    *iamv1.RegisterWithPasswordResponse
		err     error
	}

	const racers = 6
	results := make([]raceResult, racers)
	startGate := make(chan struct{})
	var wg sync.WaitGroup
	for i := range racers {
		browser := app.NewBrowser(t)
		email := fmt.Sprintf("racer-%d@example.com", i)
		wg.Go(func() {
			<-startGate
			resp, err := browser.RegisterWithPassword(harness.BrowserContext(ctx, browser), &iamv1.RegisterWithPasswordRequest{
				Email:       email,
				Password:    selfHostInitialPassword,
				DisplayName: fmt.Sprintf("Racer %d", i),
				Locale:      "en-US",
			})
			results[i] = raceResult{email: email, browser: browser, resp: resp, err: err}
		})
	}
	close(startGate)
	wg.Wait()

	var (
		winnerCount  int
		loserCount   int
		winnerTenant string
	)
	for _, r := range results {
		if r.err != nil {
			t.Fatalf("concurrent RegisterWithPassword(%s) returned unexpected RPC error: %v", r.email, r.err)
		}
		msg := r.resp
		switch msg.GetOutcome() {
		case iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED:
			winnerCount++
			winnerTenant = msg.GetActiveTenantId()
			if len(msg.GetTenants()) != 1 ||
				msg.GetTenants()[0].GetMember().GetRole() != string(iampub.RoleOwner) ||
				msg.GetTenants()[0].GetTenant().GetSlug() != "default" {
				t.Fatalf("winner %s received unexpected tenants payload: %+v", r.email, msg.GetTenants())
			}
			if len(r.browser.Cookies.Cookies(r.browser.Origin)) != 1 {
				t.Fatalf("winner %s did not receive a session cookie", r.email)
			}
		case iamv1.AuthOutcome_AUTH_OUTCOME_INVITE_REQUIRED:
			loserCount++
			if msg.GetUser() != nil || len(msg.GetTenants()) != 0 || msg.GetActiveTenantId() != "" {
				t.Fatalf("loser %s leaked user/tenant data: %+v", r.email, msg)
			}
			if len(r.browser.Cookies.Cookies(r.browser.Origin)) != 0 {
				t.Fatalf("loser %s unexpectedly received a session cookie", r.email)
			}
		default:
			t.Fatalf("unexpected RegisterWithPassword outcome for %s: %v", r.email, msg.GetOutcome())
		}
	}
	if winnerCount != 1 || loserCount != racers-1 {
		t.Fatalf("first-run race winners=%d losers=%d, want 1 winner and %d losers", winnerCount, loserCount, racers-1)
	}

	winnerTenantID, err := iampub.ParseTenantID(winnerTenant)
	if err != nil {
		t.Fatalf("parse winner active_tenant_id %q: %v", winnerTenant, err)
	}
	harness.AssertCount(t, adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_instance_state WHERE default_tenant_id = $1`, winnerTenantID.UUID()), 1)
	harness.AssertCount(t, adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_tenants`), 1)
	harness.AssertCount(t, adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_users`), 1)
	harness.AssertCount(t, adminRO.RawPool().QueryRow(ctx, `SELECT count(user_id) FROM public.iam_user_passwords`), 1)

	probe := app.NewBrowser(t)
	metaResp, err := probe.GetSiteMeta(harness.BrowserContext(ctx, probe), &sitev1.GetSiteMetaRequest{})
	if harness.Must(t, metaResp, err).GetCapabilities().GetNeedsInitialSetup() {
		t.Fatal("expected SiteMeta needs_initial_setup=false after first-run setup completed")
	}
}

func testSelfHostImplicitTenantHeaderAndWriteGuards(t *testing.T) {
	ctx := t.Context()
	app := harness.StartOSSApp(t, harness.WithNoviceOSSDefaults(), harness.WithPlainHTTP())
	owner := app.NewBrowser(t)
	reg := registerPasswordUser(t, owner, "owner-rls@example.com", selfHostInitialPassword, "Tenant Owner", "")
	defaultTenantID := reg.GetActiveTenantId()

	// Omitting X-Memoh-Tenant-ID resolves default_tenant_id under real PG18 FORCE RLS.
	curResp, err := owner.GetCurrentTenant(harness.BrowserContext(ctx, owner), &iamv1.GetCurrentTenantRequest{})
	cur := harness.Must(t, curResp, err)
	if cur.GetTenant().GetId() != defaultTenantID || cur.GetMyRole() != string(iampub.RoleOwner) {
		t.Fatalf("implicit GetCurrentTenant = (%+v, role=%q), want tenant %s OWNER", cur.GetTenant(), cur.GetMyRole(), defaultTenantID)
	}

	memResp, err := owner.ListTenantMembers(harness.BrowserContext(ctx, owner), &iamv1.ListTenantMembersRequest{PageSize: 10})
	if items := harness.Must(t, memResp, err).GetItems(); len(items) != 1 || items[0].GetEmail() != "owner-rls@example.com" {
		t.Fatalf("implicit ListTenantMembers = %+v, want single owner", items)
	}

	// Explicit matching X-Memoh-Tenant-ID also succeeds.
	explicitResp, err := owner.GetCurrentTenant(harness.BrowserTenantContext(ctx, owner, defaultTenantID), &iamv1.GetCurrentTenantRequest{})
	if harness.Must(t, explicitResp, err).GetTenant().GetId() != defaultTenantID {
		t.Fatal("explicit matching X-Memoh-Tenant-ID did not return default tenant")
	}

	// Passing a different foreign X-Memoh-Tenant-ID MUST return PERMISSION_DENIED (zero RLS bypass).
	foreignTenantID := iampub.NewTenantID().String()
	_, err = owner.GetCurrentTenant(harness.BrowserTenantContext(ctx, owner, foreignTenantID), &iamv1.GetCurrentTenantRequest{})
	harness.AssertCode(t, err, connect.CodePermissionDenied, "")

	// Bare role_app_tenant query without app.tenant_id still sees 0 rows (FORCE RLS intact).
	harness.AssertCount(t, app.Deps.Pool.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_tenants`), 0)

	// Single-tenant write guards reject multi-tenant mutations cleanly with iam.single_tenant_mode.
	_, err = owner.CreateTenant(harness.BrowserContext(ctx, owner), &iamv1.CreateTenantRequest{
		Slug: "second-tenant", DisplayName: "Second Tenant",
	})
	harness.AssertCode(t, err, connect.CodeFailedPrecondition, iampub.CodeSingleTenantMode)

	_, err = owner.ScheduleTenantDeletion(harness.BrowserContext(ctx, owner), &iamv1.ScheduleTenantDeletionRequest{})
	harness.AssertCode(t, err, connect.CodeFailedPrecondition, iampub.CodeSingleTenantMode)

	_, err = owner.RestoreTenant(harness.BrowserContext(ctx, owner), &iamv1.RestoreTenantRequest{})
	harness.AssertCode(t, err, connect.CodeFailedPrecondition, iampub.CodeSingleTenantMode)

	_, err = owner.LeaveTenant(harness.BrowserContext(ctx, owner), &iamv1.LeaveTenantRequest{})
	harness.AssertCode(t, err, connect.CodeFailedPrecondition, iampub.CodeSingleTenantMode)
}

func testSelfHostLocalPasswordLifecycleAndStepUp(t *testing.T) {
	ctx := t.Context()
	app := harness.StartOSSApp(
		t,
		harness.WithNoviceOSSDefaults(),
		harness.WithPlainHTTP(),
		harness.WithConfigMutator(func(cfg *bootstrap.APIConfig) {
			cfg.IAM.PublicRateLimitPerEmail = 10
		}),
	)
	migrator := app.OpenMigrator(t)

	const ownerEmail = "owner-pw@example.com"
	owner := app.NewBrowser(t)

	// Weak password is rejected before creating any user.
	_, err := owner.RegisterWithPassword(harness.BrowserContext(ctx, owner), &iamv1.RegisterWithPasswordRequest{
		Email: ownerEmail, Password: "too-short", DisplayName: "Owner",
	})
	harness.AssertCode(t, err, connect.CodeInvalidArgument, iampub.CodeWeakPassword)

	_ = registerPasswordUser(t, owner, ownerEmail, selfHostInitialPassword, "Owner Password", "")

	// GetMFAStatus reflects has_password=true and explicit login_mfa_enabled=false without strong factors.
	mfaResp, err := owner.GetMFAStatus(harness.BrowserContext(ctx, owner), &iamv1.GetMFAStatusRequest{})
	if mfa := harness.Must(t, mfaResp, err); !mfa.GetHasPassword() || mfa.GetTotpEnabled() || mfa.GetPasskeyCount() != 0 || mfa.LoginMfaEnabled == nil || mfa.GetLoginMfaEnabled() {
		t.Fatalf("unexpected GetMFAStatus: %+v", mfa)
	}

	// Wrong password and unknown email share identical iam.invalid_credentials error with zero session minted.
	badBrowser := app.NewBrowser(t)
	_, err = badBrowser.LoginWithPassword(harness.BrowserContext(ctx, badBrowser), &iamv1.LoginWithPasswordRequest{
		Email: ownerEmail, Password: "Wrong-Password-123456!",
	})
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeInvalidCredentials)
	_, err = badBrowser.LoginWithPassword(harness.BrowserContext(ctx, badBrowser), &iamv1.LoginWithPasswordRequest{
		Email: "unknown-user@example.com", Password: selfHostInitialPassword,
	})
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeInvalidCredentials)
	if len(badBrowser.Cookies.Cookies(badBrowser.Origin)) != 0 {
		t.Fatal("failed LoginWithPassword unexpectedly minted a session cookie")
	}

	// Second login session via LoginWithPassword succeeds.
	secondSession := app.NewBrowser(t)
	loginResp, err := secondSession.LoginWithPassword(harness.BrowserContext(ctx, secondSession), &iamv1.LoginWithPasswordRequest{
		Email: ownerEmail, Password: selfHostInitialPassword,
	})
	if harness.Must(t, loginResp, err).GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED {
		t.Fatalf("LoginWithPassword unexpected outcome: %v", loginResp.GetOutcome())
	}

	// Password Step-Up after first-factor window expiry unlocks HKDF-backed BeginTOTPEnrollment.
	secondDigest := browserSessionDigest(t, secondSession)
	if _, execErr := migrator.Exec(
		ctx,
		`UPDATE public.iam_sessions SET created_at = now() - interval '30 minutes', step_up_verified_at = NULL WHERE token_sha256 = $1`,
		secondDigest,
	); execErr != nil {
		t.Fatalf("backdate second session created_at: %v", execErr)
	}
	_, err = secondSession.BeginTOTPEnrollment(harness.BrowserContext(ctx, secondSession), &iamv1.BeginTOTPEnrollmentRequest{})
	harness.AssertCode(t, err, connect.CodePermissionDenied, iampub.CodeStepUpRequired)

	beginStepResp, err := secondSession.BeginStepUp(harness.BrowserContext(ctx, secondSession), &iamv1.BeginStepUpRequest{})
	if methods := harness.Must(t, beginStepResp, err).GetMethods(); !slices.Contains(methods, "password") {
		t.Fatalf("BeginStepUp methods = %v, want password", methods)
	}
	_, err = secondSession.VerifyStepUp(harness.BrowserContext(ctx, secondSession), &iamv1.VerifyStepUpRequest{
		Password: "Wrong-StepUp-Password!",
	})
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeInvalidCredentials)

	stepOK, err := secondSession.VerifyStepUp(harness.BrowserContext(ctx, secondSession), &iamv1.VerifyStepUpRequest{
		Password: selfHostInitialPassword,
	})
	harness.Must(t, stepOK, err)

	totpBegin, err := secondSession.BeginTOTPEnrollment(harness.BrowserContext(ctx, secondSession), &iamv1.BeginTOTPEnrollmentRequest{})
	if harness.Must(t, totpBegin, err).GetSecretBase32() == "" {
		t.Fatal("BeginTOTPEnrollment after password Step-Up returned empty secret")
	}

	// ChangePassword with revoke_other_sessions=true revokes secondSession and updates password.
	changeResp, err := owner.ChangePassword(harness.BrowserContext(ctx, owner), &iamv1.ChangePasswordRequest{
		CurrentPassword:     new(selfHostInitialPassword),
		NewPassword:         selfHostRotatedPassword,
		RevokeOtherSessions: true,
	})
	harness.Must(t, changeResp, err)

	_, err = secondSession.GetMe(harness.BrowserContext(ctx, secondSession), &iamv1.GetMeRequest{})
	harness.AssertCode(t, err, connect.CodeUnauthenticated, "")

	meOwner, err := owner.GetMe(harness.BrowserContext(ctx, owner), &iamv1.GetMeRequest{})
	if harness.Must(t, meOwner, err).GetUser().GetEmail() != ownerEmail {
		t.Fatal("owner session did not survive ChangePassword")
	}

	_, err = badBrowser.LoginWithPassword(harness.BrowserContext(ctx, badBrowser), &iamv1.LoginWithPasswordRequest{
		Email: ownerEmail, Password: selfHostInitialPassword,
	})
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeInvalidCredentials)

	rotatedSession := app.NewBrowser(t)
	rotLogin, err := rotatedSession.LoginWithPassword(harness.BrowserContext(ctx, rotatedSession), &iamv1.LoginWithPasswordRequest{
		Email: ownerEmail, Password: selfHostRotatedPassword,
	})
	if harness.Must(t, rotLogin, err).GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED {
		t.Fatal("LoginWithPassword with rotated password failed")
	}

	// CLI ResetPasswordByEmail updates the password and revokes ALL active sessions.
	if resetErr := app.Assembly.IAM.ResetPasswordByEmail(ctx, ownerEmail, selfHostRecoveryPassword); resetErr != nil {
		t.Fatalf("ResetPasswordByEmail: %v", resetErr)
	}
	for _, revoked := range []harness.Browser{owner, rotatedSession} {
		_, err = revoked.GetMe(harness.BrowserContext(ctx, revoked), &iamv1.GetMeRequest{})
		harness.AssertCode(t, err, connect.CodeUnauthenticated, "")
	}

	recovered := app.NewBrowser(t)
	_, err = recovered.LoginWithPassword(harness.BrowserContext(ctx, recovered), &iamv1.LoginWithPasswordRequest{
		Email: ownerEmail, Password: selfHostRotatedPassword,
	})
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeInvalidCredentials)

	recLogin, err := recovered.LoginWithPassword(harness.BrowserContext(ctx, recovered), &iamv1.LoginWithPasswordRequest{
		Email: ownerEmail, Password: selfHostRecoveryPassword,
	})
	if harness.Must(t, recLogin, err).GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED {
		t.Fatal("LoginWithPassword with CLI recovery password failed")
	}

	// Verify Zero-Redis MemoryRateLimiter enforces PublicRateLimitPerEmail cleanly.
	const rlEmail = "zero-redis-rl@example.com"
	for range 10 {
		_, rlErr := badBrowser.LoginWithPassword(harness.BrowserContext(ctx, badBrowser), &iamv1.LoginWithPasswordRequest{
			Email: rlEmail, Password: "Wrong-Password-123456!",
		})
		harness.AssertCode(t, rlErr, connect.CodeUnauthenticated, iampub.CodeInvalidCredentials)
	}
	_, rlHit := badBrowser.LoginWithPassword(harness.BrowserContext(ctx, badBrowser), &iamv1.LoginWithPasswordRequest{
		Email: rlEmail, Password: "Wrong-Password-123456!",
	})
	harness.AssertCode(t, rlHit, connect.CodeResourceExhausted, iampub.CodeRateLimited)
}

func testSelfHostInviteOnlyManualLinkFlow(t *testing.T) {
	ctx := t.Context()
	app := harness.StartOSSApp(t, harness.WithNoviceOSSDefaults(), harness.WithPlainHTTP())
	adminRO := app.Stack.DB.OpenRolePool(t, dbtest.RoleAdminRO, 2)

	owner := app.NewBrowser(t)
	reg := registerPasswordUser(t, owner, "owner-invite@example.com", selfHostInitialPassword, "Invite Owner", "")
	defaultTenantID := reg.GetActiveTenantId()

	const inviteeEmail = "teammate-manual@example.com"
	createCtx, createInfo := connect.NewClientContext(ctx)
	createResp, err := owner.CreateTenantInvitation(harness.BrowserContext(createCtx, owner), &iamv1.CreateTenantInvitationRequest{
		Email: inviteeEmail,
		Role:  string(iampub.RoleMember),
	})
	created := harness.Must(t, createResp, err)
	if created.GetDeliveryMode() != iamv1.InvitationDeliveryMode_INVITATION_DELIVERY_MODE_MANUAL_LINK {
		t.Fatalf("CreateTenantInvitation delivery_mode = %v, want MANUAL_LINK", created.GetDeliveryMode())
	}
	if !strings.HasPrefix(created.GetManualInvitePath(), "/teams/invites/") {
		t.Fatalf("CreateTenantInvitation manual_invite_path = %q, want /teams/invites/ prefix", created.GetManualInvitePath())
	}
	if cc := createInfo.ResponseHeader().Get(httpkit.HeaderCacheControl); cc != httpkit.CacheControlNoStore {
		t.Fatalf("CreateTenantInvitation Cache-Control = %q, want %q", cc, httpkit.CacheControlNoStore)
	}
	oldToken := extractInviteToken(t, created.GetManualInvitePath())

	// ResendTenantInvitation rotates the one-time manual link and invalidates the old token.
	resendResp, err := owner.ResendTenantInvitation(harness.BrowserContext(ctx, owner), &iamv1.ResendTenantInvitationRequest{
		InvitationId: created.GetInvitation().GetId(),
	})
	resent := harness.Must(t, resendResp, err)
	if resent.GetDeliveryMode() != iamv1.InvitationDeliveryMode_INVITATION_DELIVERY_MODE_MANUAL_LINK {
		t.Fatalf("ResendTenantInvitation delivery_mode = %v, want MANUAL_LINK", resent.GetDeliveryMode())
	}
	newToken := extractInviteToken(t, resent.GetManualInvitePath())
	if newToken == oldToken {
		t.Fatal("ResendTenantInvitation did not rotate manual invite token")
	}

	outsider := app.NewBrowser(t)
	_, err = outsider.InspectTenantInvitation(harness.BrowserContext(ctx, outsider), &iamv1.InspectTenantInvitationRequest{Token: oldToken})
	harness.AssertCode(t, err, connect.CodeNotFound, iampub.CodeTenantInvitationNotFound)

	inspected, err := outsider.InspectTenantInvitation(harness.BrowserContext(ctx, outsider), &iamv1.InspectTenantInvitationRequest{Token: newToken})
	if harness.Must(t, inspected, err).GetStatus() != string(iampub.TenantInvitationPending) {
		t.Fatalf("InspectTenantInvitation(newToken) status = %q, want PENDING", inspected.GetStatus())
	}

	// Uninvited signup is blocked in INVITE_ONLY mode.
	blockedResp, err := outsider.RegisterWithPassword(harness.BrowserContext(ctx, outsider), &iamv1.RegisterWithPasswordRequest{
		Email: "uninvited@example.com", Password: selfHostMemberPassword, DisplayName: "Uninvited",
	})
	if harness.Must(t, blockedResp, err).GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_INVITE_REQUIRED {
		t.Fatalf("uninvited RegisterWithPassword outcome = %v, want INVITE_REQUIRED", blockedResp.GetOutcome())
	}

	// Invitee registers with the manual link token and joins default_tenant_id as MEMBER.
	teammate := app.NewBrowser(t)
	joined := registerPasswordUser(t, teammate, inviteeEmail, selfHostMemberPassword, "Manual Invitee", newToken)
	if joined.GetActiveTenantId() != defaultTenantID ||
		len(joined.GetTenants()) != 1 ||
		joined.GetTenants()[0].GetMember().GetRole() != string(iampub.RoleMember) {
		t.Fatalf("invited registration unexpected tenant membership: active=%q tenants=%+v", joined.GetActiveTenantId(), joined.GetTenants())
	}

	harness.AssertCount(t, adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_tenants`), 1)
	harness.AssertCount(t, adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_tenant_members`), 2)

	// Teammate resolves default_tenant_id implicitly without X-Memoh-Tenant-ID as MEMBER.
	curResp, err := teammate.GetCurrentTenant(harness.BrowserContext(ctx, teammate), &iamv1.GetCurrentTenantRequest{})
	if cur := harness.Must(t, curResp, err); cur.GetTenant().GetId() != defaultTenantID || cur.GetMyRole() != string(iampub.RoleMember) {
		t.Fatalf("teammate implicit GetCurrentTenant = (%+v, role=%q), want tenant %s MEMBER", cur.GetTenant(), cur.GetMyRole(), defaultTenantID)
	}
}

func testSelfHostOpenSingleTenantAutoJoin(t *testing.T) {
	ctx := t.Context()
	app := harness.StartOSSApp(
		t,
		harness.WithNoviceOSSDefaults(),
		harness.WithPlainHTTP(),
		harness.WithConfigMutator(func(cfg *bootstrap.APIConfig) {
			cfg.IAM.Admission.OpenSignup = true
		}),
	)
	adminRO := app.Stack.DB.OpenRolePool(t, dbtest.RoleAdminRO, 2)

	owner := app.NewBrowser(t)
	metaBefore, err := owner.GetSiteMeta(harness.BrowserContext(ctx, owner), &sitev1.GetSiteMetaRequest{})
	capsBefore := harness.Must(t, metaBefore, err).GetCapabilities()
	if !capsBefore.GetOpenSignup() || capsBefore.GetWaitlistEnabled() || !capsBefore.GetAllowTenantInviteSignup() || !capsBefore.GetNeedsInitialSetup() {
		t.Fatalf("unexpected pre-init open single_tenant capabilities: %+v", capsBefore)
	}

	first := registerPasswordUser(t, owner, "open-owner@example.com", selfHostInitialPassword, "Open Owner", "")
	defaultTenantID := first.GetActiveTenantId()

	// Second user registers WITHOUT an invite token and automatically joins default_tenant_id as MEMBER.
	secondBrowser := app.NewBrowser(t)
	second := registerPasswordUser(t, secondBrowser, "open-member@example.com", selfHostMemberPassword, "Open Member", "")
	if second.GetActiveTenantId() != defaultTenantID ||
		len(second.GetTenants()) != 1 ||
		second.GetTenants()[0].GetMember().GetRole() != string(iampub.RoleMember) {
		t.Fatalf("OPEN single_tenant second user did not auto-join default tenant as MEMBER: active=%q tenants=%+v", second.GetActiveTenantId(), second.GetTenants())
	}

	harness.AssertCount(t, adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_tenants`), 1)
	harness.AssertCount(t, adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_tenant_members`), 2)
	harness.AssertCount(t, adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_instance_state`), 1)

	curResp, err := secondBrowser.GetCurrentTenant(harness.BrowserContext(ctx, secondBrowser), &iamv1.GetCurrentTenantRequest{})
	if cur := harness.Must(t, curResp, err); cur.GetTenant().GetId() != defaultTenantID || cur.GetMyRole() != string(iampub.RoleMember) {
		t.Fatalf("auto-joined member implicit GetCurrentTenant = (%+v, role=%q), want tenant %s MEMBER", cur.GetTenant(), cur.GetMyRole(), defaultTenantID)
	}
}

func testSelfHostGenericCustomerOIDC(t *testing.T) {
	ctx := t.Context()
	var provider *testOAuthProvider

	app := harness.StartOSSApp(
		t,
		harness.WithNoviceOSSDefaults(),
		harness.WithConfigMutator(func(cfg *bootstrap.APIConfig) {
			cfg.Edge.AllowLocalPlainHTTP = false
			cfg.IAM.PublicBaseURL = "https://api.example.com"
			cfg.IAM.FrontendBaseURL = "https://app.example.com"
			cfg.IAM.LocalPassword.Enabled = false
			provider = newCustomerOIDCOnlyProvider(t, &cfg.IAM)
		}),
	)
	adminRO := app.Stack.DB.OpenRolePool(t, dbtest.RoleAdminRO, 2)

	probe := app.NewBrowser(t)
	metaResp, err := probe.GetSiteMeta(harness.BrowserContext(ctx, probe), &sitev1.GetSiteMetaRequest{})
	caps := harness.Must(t, metaResp, err).GetCapabilities()
	if !slices.Equal(caps.GetAuthMethods(), []string{"oauth_oidc"}) {
		t.Fatalf("OIDC-only SiteMeta auth_methods = %v, want [oauth_oidc]", caps.GetAuthMethods())
	}
	if !caps.GetNeedsInitialSetup() {
		t.Fatal("expected needs_initial_setup=true before first OIDC login")
	}

	// Local password RPCs fail cleanly when local_password.enabled=false.
	_, err = probe.RegisterWithPassword(harness.BrowserContext(ctx, probe), &iamv1.RegisterWithPasswordRequest{
		Email: "pw-disabled@example.com", Password: selfHostInitialPassword, DisplayName: "Disabled",
	})
	harness.AssertCode(t, err, connect.CodeFailedPrecondition, iampub.CodeAuthMethodDisabled)

	// Complete full PKCE + State + Nonce generic customer OIDC login flow.
	ceremony := startOAuthCeremony(
		t,
		provider,
		app.Public,
		"oidc",
		"/auth/v1/oauth/oidc/start?return_to=%2Fworkspace",
		"/auth/v1/oauth/oidc/callback",
		app.Stack.API.IAM.PublicBaseURL,
	)
	res := ceremony.finish(t, testOAuthClaims{
		Subject:  "oidc-founder-sub-1",
		Email:    "oidc-owner@example.com",
		Verified: true,
		Name:     "OIDC Founder",
	})
	sessionCookie := assertOAuthLogin(t, res, app.Stack.API.IAM.FrontendBaseURL+"/workspace")

	oidcBrowser := app.NewBrowser(t)
	oidcBrowser.Cookies.SetCookies(oidcBrowser.Origin, []*http.Cookie{sessionCookie})

	meResp, err := oidcBrowser.GetMe(harness.BrowserContext(ctx, oidcBrowser), &iamv1.GetMeRequest{})
	if me := harness.Must(t, meResp, err).GetUser(); me.GetEmail() != "oidc-owner@example.com" || me.GetDisplayName() != "OIDC Founder" {
		t.Fatalf("unexpected OIDC GetMe user: %+v", me)
	}

	tenantResp, err := oidcBrowser.GetCurrentTenant(harness.BrowserContext(ctx, oidcBrowser), &iamv1.GetCurrentTenantRequest{})
	if cur := harness.Must(t, tenantResp, err); cur.GetMyRole() != string(iampub.RoleOwner) || cur.GetTenant().GetSlug() != "default" {
		t.Fatalf("OIDC first-run implicit GetCurrentTenant = (%+v, role=%q), want default tenant OWNER", cur.GetTenant(), cur.GetMyRole())
	}

	metaAfter, err := probe.GetSiteMeta(harness.BrowserContext(ctx, probe), &sitev1.GetSiteMetaRequest{})
	if harness.Must(t, metaAfter, err).GetCapabilities().GetNeedsInitialSetup() {
		t.Fatal("expected needs_initial_setup=false after first OIDC owner bootstrap")
	}
	harness.AssertCount(t, adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_instance_state`), 1)
	harness.AssertCount(t, app.OpenMigrator(t).QueryRow(ctx, `SELECT count(*) FROM public.iam_oauth_identities WHERE provider = 'oidc'`), 1)
}

func testSelfHostSecretColumnIsolation42501(t *testing.T) {
	ctx := t.Context()
	app := harness.StartOSSApp(
		t,
		harness.WithNoviceOSSDefaults(),
		harness.WithPlainHTTP(),
		harness.WithConfigMutator(func(cfg *bootstrap.APIConfig) {
			cfg.IAM.Admission.OpenSignup = true
		}),
	)

	user1Browser := app.NewBrowser(t)
	u1 := registerPasswordUser(t, user1Browser, "iso-u1@example.com", selfHostInitialPassword, "Isolation User 1", "")
	u1UUID := customerUserUUID(t, u1.GetUser())

	user2Browser := app.NewBrowser(t)
	u2 := registerPasswordUser(t, user2Browser, "iso-u2@example.com", selfHostMemberPassword, "Isolation User 2", "")
	u2UUID := customerUserUUID(t, u2.GetUser())

	pools := app.Stack.DB.OpenRolePools(t)

	// 1. role_admin_ro: allowed (user_id, updated_at), DENIED (SQLSTATE 42501) on password_hash and SELECT *.
	harness.AssertCount(t, pools.AdminRO.RawPool().QueryRow(ctx, `SELECT count(user_id) FROM public.iam_user_passwords WHERE updated_at IS NOT NULL`), 2)
	assertSQLState42501(t, "role_admin_ro SELECT password_hash", func() error {
		var h string
		return pools.AdminRO.RawPool().QueryRow(ctx, `SELECT password_hash FROM public.iam_user_passwords LIMIT 1`).Scan(&h)
	})
	assertSQLState42501(t, "role_admin_ro SELECT user_id, password_hash, updated_at", func() error {
		var (
			id uuid.UUID
			h  string
			ts any
		)
		return pools.AdminRO.RawPool().QueryRow(ctx, `SELECT user_id, password_hash, updated_at FROM public.iam_user_passwords LIMIT 1`).Scan(&id, &h, &ts)
	})

	// 2. role_system_ro (via role_worker SET LOCAL ROLE role_system_ro): allowed (user_id, updated_at), DENIED on password_hash.
	var sysCount int
	if err := runAsSystemRO(ctx, pools.Worker, func(q func(sql string, dest ...any) error) error {
		return q(`SELECT count(user_id) FROM public.iam_user_passwords WHERE updated_at IS NOT NULL`, &sysCount)
	}); err != nil || sysCount != 2 {
		t.Fatalf("role_system_ro metadata read = (%d, %v), want (2, nil)", sysCount, err)
	}
	assertSQLState42501(t, "role_system_ro SELECT password_hash", func() error {
		return runAsSystemRO(ctx, pools.Worker, func(q func(sql string, dest ...any) error) error {
			var h string
			return q(`SELECT password_hash FROM public.iam_user_passwords LIMIT 1`, &h)
		})
	})

	// 3. role_worker: allowed (user_id, updated_at), DENIED (SQLSTATE 42501) on password_hash.
	harness.AssertCount(t, pools.Worker.RawPool().QueryRow(ctx, `SELECT count(user_id) FROM public.iam_user_passwords WHERE updated_at IS NOT NULL`), 2)
	assertSQLState42501(t, "role_worker SELECT password_hash", func() error {
		var h string
		return pools.Worker.RawPool().QueryRow(ctx, `SELECT password_hash FROM public.iam_user_passwords LIMIT 1`).Scan(&h)
	})

	// 4. role_admin_rw: zero grants on public.iam_user_passwords.
	assertSQLState42501(t, "role_admin_rw SELECT user_id", func() error {
		var id uuid.UUID
		return pools.AdminRW.RawPool().QueryRow(ctx, `SELECT user_id FROM public.iam_user_passwords LIMIT 1`).Scan(&id)
	})

	// 5. role_app_tenant on public.iam_instance_state: SELECT allowed, UPDATE/DELETE DENIED (42501),
	// and FORCE RLS rejects INSERT outside app.global_tx='on' or with a non-empty app.tenant_id.
	harness.AssertCount(t, pools.App.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_instance_state`), 1)
	assertSQLState42501(t, "role_app_tenant UPDATE iam_instance_state", func() error {
		_, err := pools.App.RawPool().Exec(ctx, `UPDATE public.iam_instance_state SET initialized_at = now()`)
		return err
	})
	assertSQLState42501(t, "role_app_tenant DELETE iam_instance_state", func() error {
		_, err := pools.App.RawPool().Exec(ctx, `DELETE FROM public.iam_instance_state`)
		return err
	})
	assertIAMInstanceStateForceRLS(t, pools.App)

	// 6. role_app_tenant FORCE RLS on public.iam_user_passwords:
	// bare queries AND WithinGlobalTx (app.global_tx='on') MUST NOT leak or allow cross-user writes.
	assertPasswordTableGlobalAndActorRLS(t, pools.App, u1UUID, u2UUID)
}

func assertIAMInstanceStateForceRLS(t *testing.T, appPool *db.Pool) {
	t.Helper()
	ctx := t.Context()

	assertSQLState42501(t, "role_app_tenant INSERT iam_instance_state without global_tx", func() error {
		_, err := appPool.RawPool().Exec(ctx, `INSERT INTO public.iam_instance_state (singleton, default_tenant_id) VALUES (TRUE, $1)`, uuid.NewV7())
		return err
	})
	assertSQLState42501(t, "role_app_tenant INSERT iam_instance_state with non-empty tenant_id", func() error {
		tx, err := appPool.RawPool().Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		if _, gucErr := tx.Exec(ctx, `SELECT set_config('app.global_tx', 'on', true), set_config('app.tenant_id', $1, true)`, uuid.NewV7().String()); gucErr != nil {
			return gucErr
		}
		_, err = tx.Exec(ctx, `INSERT INTO public.iam_instance_state (singleton, default_tenant_id) VALUES (TRUE, $1)`, uuid.NewV7())
		return err
	})
}

func assertPasswordTableGlobalAndActorRLS(t *testing.T, appPool *db.Pool, u1UUID, u2UUID string) {
	t.Helper()
	ctx := t.Context()

	// Bare query without app.actor_id sees 0 rows.
	harness.AssertCount(t, appPool.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_user_passwords`), 0)

	// WithinGlobalTx semantics (app.global_tx='on', app.tenant_id='', app.actor_id unset) must see 0 rows and block writes.
	globalTx, err := appPool.RawPool().Begin(ctx)
	if err != nil {
		t.Fatalf("begin global_tx probe: %v", err)
	}
	t.Cleanup(func() { _ = globalTx.Rollback(context.WithoutCancel(ctx)) })
	if _, execErr := globalTx.Exec(ctx, `SELECT set_config('app.global_tx', 'on', true), set_config('app.tenant_id', '', true)`); execErr != nil {
		t.Fatalf("set global_tx scope: %v", execErr)
	}
	harness.AssertCount(t, globalTx.QueryRow(ctx, `SELECT count(*) FROM public.iam_user_passwords`), 0)
	if tag, updErr := globalTx.Exec(ctx, `UPDATE public.iam_user_passwords SET updated_at = now()`); updErr != nil || tag.RowsAffected() != 0 {
		t.Fatalf("global_tx UPDATE without actor_id = (%d rows, %v), want 0 rows", tag.RowsAffected(), updErr)
	}
	if tag, delErr := globalTx.Exec(ctx, `DELETE FROM public.iam_user_passwords`); delErr != nil || tag.RowsAffected() != 0 {
		t.Fatalf("global_tx DELETE without actor_id = (%d rows, %v), want 0 rows", tag.RowsAffected(), delErr)
	}

	// Actor-scoped inside app.global_tx='on': sees ONLY u1, cannot UPDATE/DELETE u2, cannot INSERT for u3.
	u3 := insertTestUser(t, appPool, "iso-u3@example.com", "Isolation User 3")
	if _, execErr := globalTx.Exec(ctx, `SELECT set_config('app.actor_id', $1, true)`, u1UUID); execErr != nil {
		t.Fatalf("set app.actor_id in global_tx: %v", execErr)
	}
	harness.AssertCount(t, globalTx.QueryRow(ctx, `SELECT count(*) FROM public.iam_user_passwords`), 1)
	var seenUserID uuid.UUID
	if scanErr := globalTx.QueryRow(ctx, `SELECT user_id FROM public.iam_user_passwords`).Scan(&seenUserID); scanErr != nil || seenUserID.String() != u1UUID {
		t.Fatalf("actor-scoped iam_user_passwords row = (%s, %v), want %s", seenUserID, scanErr, u1UUID)
	}
	if tag, updErr := globalTx.Exec(ctx, `UPDATE public.iam_user_passwords SET updated_at = now() WHERE user_id = $1`, u2UUID); updErr != nil || tag.RowsAffected() != 0 {
		t.Fatalf("cross-user UPDATE under global_tx+actor_id = (%d rows, %v), want 0 rows", tag.RowsAffected(), updErr)
	}
	if tag, delErr := globalTx.Exec(ctx, `DELETE FROM public.iam_user_passwords WHERE user_id = $1`, u2UUID); delErr != nil || tag.RowsAffected() != 0 {
		t.Fatalf("cross-user DELETE under global_tx+actor_id = (%d rows, %v), want 0 rows", tag.RowsAffected(), delErr)
	}
	assertSQLState42501(t, "cross-user INSERT iam_user_passwords under global_tx+actor_id", func() error {
		_, insErr := globalTx.Exec(
			ctx,
			`INSERT INTO public.iam_user_passwords (user_id, password_hash) VALUES ($1, $2)`,
			u3.ID.UUID(), "$argon2id$v=19$m=65536,t=3,p=1$c2FsdHNhbHRzYWx0c2FsdA$ZmFrZWhhc2g",
		)
		return insErr
	})
}

func testSelfHostNoviceOmittedAdminWorkerDBAlertsLocaleAndPurge(t *testing.T) {
	ctx := t.Context()
	app := harness.StartOSSApp(t, harness.WithNoviceOSSDefaults(), harness.WithPlainHTTP())
	if app.Deps.WorkerPool != nil || app.Deps.SystemReader != nil {
		t.Fatal("expected omitted worker/system DB handles in novice OSS runtime")
	}

	// Start embedded River worker strictly on app.Deps.Pool (nil AdminROPool, nil WorkerPool, nil SystemReader),
	// mirroring single-DSN novice compose.yaml / omitted worker_db deployments.
	workerCfg := jobs.DefaultWorkerConfig()
	workerCfg.FetchPollInterval = 50 * time.Millisecond
	workerCfg.FetchCooldown = 25 * time.Millisecond
	workerCfg.DrainTimeout = 5 * time.Second
	workerAsm, err := bootstrap.AssembleWorkers(bootstrap.InfraDeps{
		Pool:          app.Deps.Pool,
		Enqueuer:      app.Deps.Enqueuer,
		Env:           app.Stack.API.Env,
		Worker:        &workerCfg,
		I18N:          &app.Stack.API.I18N,
		IAM:           &app.Stack.API.IAM,
		Notifications: &app.Stack.API.Notifications,
	})
	if err != nil {
		t.Fatalf("AssembleWorkers(omitted worker_db/admin_db): %v", err)
	}
	t.Cleanup(func() { _ = workerAsm.Close() })

	workerClient, err := jobs.NewWorkerClient(app.Deps.Pool, workerAsm.Registry, workerCfg)
	if err != nil {
		t.Fatalf("NewWorkerClient(app.Deps.Pool): %v", err)
	}
	if startErr := workerClient.Start(ctx); startErr != nil {
		t.Fatalf("workerClient.Start: %v", startErr)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if stopErr := workerClient.Stop(stopCtx); stopErr != nil {
			t.Errorf("workerClient.Stop: %v", stopErr)
		}
	})

	// Register owner, switch profile locale to zh-CN, and confirm TOTP to emit a real SecurityAlertV1 event.
	owner := app.NewBrowser(t)
	_ = registerPasswordUser(t, owner, "novice-alert@example.com", selfHostInitialPassword, "Novice Alert Owner", "")
	updResp, err := owner.UpdateMyProfile(harness.BrowserContext(ctx, owner), &iamv1.UpdateMyProfileRequest{
		Locale: new(notifpub.LocaleZhCN),
	})
	harness.Must(t, updResp, err)

	beginTOTP, err := owner.BeginTOTPEnrollment(harness.BrowserContext(ctx, owner), &iamv1.BeginTOTPEnrollmentRequest{})
	secret := harness.Must(t, beginTOTP, err).GetSecretBase32()
	confirmTOTP, err := owner.ConfirmTOTPEnrollment(harness.BrowserContext(ctx, owner), &iamv1.ConfirmTOTPEnrollmentRequest{
		Code: generateTestTOTP(t, secret, time.Now()),
	})
	harness.Must(t, confirmTOTP, err)

	// Verify HandleSecurityAlert delivers to personal inbox AND ListInboxItems without Accept-Language
	// resolves the persisted zh-CN profile locale cleanly when crossRead == nil.
	notifClient := notificationsv1connect.NewNotificationServiceClient(rpckit.NewClient(owner.Client, app.Public.URL))
	var delivered *notificationsv1.InboxItem
	harness.Eventually(t, "novice SecurityAlertV1 inbox delivery", func() bool {
		resp, listErr := notifClient.ListInboxItems(ctx, &notificationsv1.ListInboxItemsRequest{PageSize: 10})
		if listErr != nil {
			return false
		}
		for _, item := range resp.GetItems() {
			if item.GetCategory() == string(notifpub.CategorySecurity) {
				delivered = item
				return true
			}
		}
		return false
	})
	if delivered == nil || delivered.GetLocale() != notifpub.LocaleZhCN || delivered.GetTitle() == "" {
		t.Fatalf("expected SecurityAlertV1 inbox item rendered in persisted zh-CN locale, got %+v", delivered)
	}

	// Verify single-tenant purge sweeper succeeds cleanly without crossRead/SystemReader.
	var purgeID string
	for _, id := range workerAsm.Registry.PeriodicIDs() {
		if strings.Contains(id, "purge") {
			purgeID = id
			break
		}
	}
	if purgeID == "" {
		t.Fatalf("expected tenant purge periodic sweeper registered, got %v", workerAsm.Registry.PeriodicIDs())
	}
	if runErr := workerAsm.Registry.RunPeriodic(ctx, purgeID); runErr != nil {
		t.Fatalf("RunPeriodic(%q) failed on novice single_tenant runtime without crossRead: %v", purgeID, runErr)
	}
}

func runAsSystemRO(
	ctx context.Context,
	workerPool *db.Pool,
	fn func(queryRow func(sql string, dest ...any) error) error,
) error {
	tx, err := workerPool.RawPool().Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE role_system_ro`); err != nil {
		return err
	}
	return fn(func(sql string, dest ...any) error {
		return tx.QueryRow(ctx, sql).Scan(dest...)
	})
}

func registerPasswordUser(
	t *testing.T,
	b harness.Browser,
	email, password, displayName, inviteToken string,
) *iamv1.RegisterWithPasswordResponse {
	t.Helper()
	resp, err := b.RegisterWithPassword(harness.BrowserContext(t.Context(), b), &iamv1.RegisterWithPasswordRequest{
		Email:                 email,
		Password:              password,
		DisplayName:           displayName,
		TenantInvitationToken: inviteToken,
		Locale:                "en-US",
	})
	out := harness.Must(t, resp, err)
	if out.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED || out.GetUser().GetId() == "" || out.GetActiveTenantId() == "" {
		t.Fatalf("RegisterWithPassword(%s) unexpected outcome=%v user=%+v tenant=%q", email, out.GetOutcome(), out.GetUser(), out.GetActiveTenantId())
	}
	if len(b.Cookies.Cookies(b.Origin)) != 1 {
		t.Fatalf("RegisterWithPassword(%s) did not store session cookie", email)
	}
	return out
}

func newCustomerOIDCOnlyProvider(t *testing.T, cfg *iam.Config) *testOAuthProvider {
	t.Helper()
	tmp := iam.DefaultConfig()
	p := newTestOAuthProvider(t, &tmp)
	cfg.OAuth.OIDC = iam.CustomerOIDCConfig{
		Enabled:      true,
		IssuerURL:    p.url + "/oidc",
		ClientID:     testOAuthClientID,
		ClientSecret: config.NewSecret(testOAuthClientSecret),
	}
	return p
}

func assertSQLState42501(t *testing.T, label string, run func() error) {
	t.Helper()
	err := run()
	if err == nil {
		t.Fatalf("%s unexpectedly succeeded; expected SQLSTATE 42501 permission denied", label)
	}
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok || pgErr.Code != "42501" {
		t.Fatalf("%s returned %v, want SQLSTATE 42501 permission denied", label, err)
	}
}
