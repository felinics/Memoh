package e2e_test

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"github.com/jackc/pgx/v5/pgconn"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	sitev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1"
	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func TestIAMSignupConsentAndLegalAcceptancesPostgres18(t *testing.T) {
	var provider *testOAuthProvider
	app := harness.StartOSSApp(
		t,
		harness.WithMemoryMailer(),
		harness.WithWorker(),
		harness.WithConfigMutator(func(apiCfg *bootstrap.APIConfig) {
			apiCfg.Env = "prod"
			cfg := &apiCfg.IAM
			cfg.Tenancy.Mode = iampub.TenancyModeMulti
			cfg.Admission.OpenSignup = true
			cfg.Admission.AllowTenantInviteSignup = true
			cfg.LocalPassword.Enabled = true
			cfg.PublicBaseURL = "https://api.example.com"
			cfg.FrontendBaseURL = "https://app.example.com"
			cfg.Signup = iam.SignupConfig{
				RequireSignupConfirmation: true,
				RequiredLegalDocuments: []iam.LegalDocumentConfig{
					{Type: "terms_of_service", Version: "2026-12-01", URL: "https://example.com/legal/terms"},
					{Type: "privacy_policy", Version: "2026-12-01", URL: "https://example.com/legal/privacy"},
				},
			}
			provider = newTestOAuthProvider(t, cfg)
			if err := cfg.Validate(); err != nil {
				t.Fatal(err)
			}
		}),
	)

	ctx := t.Context()
	pg := app.OpenMigrator(t)
	appPool := app.Stack.DB.OpenRolePool(t, dbtest.RoleAppTenant, 2)
	adminRO := app.Stack.DB.OpenRolePool(t, dbtest.RoleAdminRO, 2)
	cfg := app.Stack.API.IAM

	// 1. GetSiteMeta advertises require_signup_confirmation and required_legal_documents.
	anon := harness.NewBrowser(t, app.Public)
	metaResp, err := anon.GetSiteMeta(ctx, &sitev1.GetSiteMetaRequest{})
	meta := harness.Must(t, metaResp, err)
	if !meta.GetCapabilities().GetRequireSignupConfirmation() || len(meta.GetCapabilities().GetRequiredLegalDocuments()) != 2 {
		t.Fatalf("unexpected GetSiteMeta signup capabilities: %+v", meta.GetCapabilities())
	}

	// 2. Email OTP signup pauses before user/tenant creation, enforces validation-before-burn,
	// persists immutable public.iam_legal_acceptances in the same tx, and rejects replay.
	t.Run("otp_validation_before_burn_atomic_legal_log_and_gdpr_retention", func(t *testing.T) {
		ctx := t.Context()
		const email = "consent-otp@example.com"
		b := harness.NewBrowser(t, app.Public)
		ch := harness.ChallengeWithMailer(t, b, app.Mailer, email, "")

		otpCtx, otpInfo := connect.NewClientContext(ctx)
		verifyResp, vErr := b.VerifyEmailOTP(harness.BrowserContext(otpCtx, b), ch)
		verifyOut := harness.Must(t, verifyResp, vErr)
		if verifyOut.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_SIGNUP_REQUIRED {
			t.Fatalf("VerifyEmailOTP outcome = %v, want SIGNUP_REQUIRED", verifyOut.GetOutcome())
		}
		ticketCookies := harness.ResponseCookies(otpInfo)
		if len(ticketCookies) != 1 || ticketCookies[0].Name != iampub.HostSignupTicketCookieName || !ticketCookies[0].HttpOnly || !ticketCookies[0].Secure {
			t.Fatalf("expected __Host-memoh_signup_ticket HttpOnly Secure cookie, got %+v", ticketCookies)
		}
		savedTicketCookie := ticketCookies[0]

		// Zero users created before CompleteSignup.
		harness.AssertCount(t, pg.QueryRow(ctx, `SELECT count(*) FROM public.iam_users WHERE email_normalized = $1`, email), 0)

		// GetPendingSignup succeeds via EdgeMiddleware + Router.RegisterCeremonyCookies.
		pendingResp, pErr := b.GetPendingSignup(harness.BrowserContext(ctx, b), &iamv1.GetPendingSignupRequest{})
		pending := harness.Must(t, pendingResp, pErr).GetPendingSignup()
		if pending.GetEmail() != email ||
			pending.GetAuthMethod() != "EMAIL_OTP" ||
			pending.GetTenantMode() != iamv1.SignupTenantMode_SIGNUP_TENANT_MODE_CREATE_PERSONAL ||
			len(pending.GetRequiredLegalDocuments()) != 2 {
			t.Fatalf("unexpected GetPendingSignup: %+v", pending)
		}

		// Missing and stale legal agreements fail with iam.legal_acceptance_required WITHOUT burning the ticket or clearing cookie.
		_, missingErr := b.CompleteSignup(harness.BrowserContext(ctx, b), &iamv1.CompleteSignupRequest{
			DisplayName: "Consent OTP User",
		})
		harness.AssertCode(t, missingErr, connect.CodeInvalidArgument, iampub.CodeLegalAcceptanceRequired)
		_, staleErr := b.CompleteSignup(harness.BrowserContext(ctx, b), &iamv1.CompleteSignupRequest{
			DisplayName: "Consent OTP User",
			AcceptedAgreements: []*iamv1.AcceptedLegalDocument{
				{Type: "terms_of_service", Version: "2020-01-01"},
				{Type: "privacy_policy", Version: "2026-12-01"},
			},
		})
		harness.AssertCode(t, staleErr, connect.CodeInvalidArgument, iampub.CodeLegalAcceptanceRequired)

		// Ticket is still alive after failed validations; completing with matching agreements succeeds.
		completed := harness.CompletePendingSignup(t, b, "Consent OTP User", "Consent Tenant")
		userID := customerUserUUID(t, completed.GetUser())

		// Verify 2 rows persisted in public.iam_legal_acceptances readable by role_admin_ro.
		harness.AssertCount(t, adminRO.RawPool().QueryRow(
			ctx,
			`SELECT count(*) FROM public.iam_legal_acceptances WHERE user_id = $1 AND signup_method = 'EMAIL_OTP' AND document_url LIKE 'https://example.com/legal/%'`,
			userID,
		), 2)

		// Replaying the consumed ticket fails with iam.signup_ticket_invalid.
		replayBrowser := harness.NewBrowser(t, app.Public)
		replayBrowser.Cookies.SetCookies(replayBrowser.Origin, []*http.Cookie{savedTicketCookie})
		_, replayErr := replayBrowser.CompleteSignup(harness.BrowserContext(ctx, replayBrowser), &iamv1.CompleteSignupRequest{
			AcceptedAgreements: harness.AcceptRequiredAgreements(pending.GetRequiredLegalDocuments()),
		})
		harness.AssertCode(t, replayErr, connect.CodePermissionDenied, iampub.CodeSignupTicketInvalid)

		// 1) Actor-scoped FORCE RLS isolation and 42501 privilege denial on role_app_tenant.
		tenantTx, txErr := appPool.RawPool().Begin(ctx)
		if txErr != nil {
			t.Fatalf("begin role_app_tenant tx: %v", txErr)
		}
		if _, setErr := tenantTx.Exec(ctx, `SELECT set_config('app.actor_id', $1, true)`, userID); setErr != nil {
			_ = tenantTx.Rollback(ctx)
			t.Fatalf("set actor_id: %v", setErr)
		}
		harness.AssertCount(t, tenantTx.QueryRow(ctx, `SELECT count(*) FROM public.iam_legal_acceptances WHERE user_id = $1`, userID), 2)
		if _, setErr := tenantTx.Exec(ctx, `SELECT set_config('app.actor_id', $1, true)`, uuid.NewV7().String()); setErr != nil {
			_ = tenantTx.Rollback(ctx)
			t.Fatalf("set other actor_id: %v", setErr)
		}
		harness.AssertCount(t, tenantTx.QueryRow(ctx, `SELECT count(*) FROM public.iam_legal_acceptances WHERE user_id = $1`, userID), 0)
		_ = tenantTx.Rollback(ctx)

		_, tenantUpdErr := appPool.RawPool().Exec(ctx, `UPDATE public.iam_legal_acceptances SET document_version = 'tampered' WHERE user_id = $1`, userID)
		assertPgCode(t, tenantUpdErr, "42501")
		_, tenantDelErr := appPool.RawPool().Exec(ctx, `DELETE FROM public.iam_legal_acceptances WHERE user_id = $1`, userID)
		assertPgCode(t, tenantDelErr, "42501")
		_, adminDelErr := adminRO.RawPool().Exec(ctx, `DELETE FROM public.iam_legal_acceptances WHERE user_id = $1`, userID)
		assertPgCode(t, adminDelErr, "42501")

		// 2) Append-only trigger rejects UPDATE and DELETE with SQLSTATE 55000 even when a policy exposes the rows to table owner.
		assertTriggerForbidsMutation := func(sqlStmt string) {
			t.Helper()
			tx, bErr := pg.Begin(ctx)
			if bErr != nil {
				t.Fatalf("begin migrator tx: %v", bErr)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, polErr := tx.Exec(ctx, `CREATE POLICY tmp_test_migrator_all ON public.iam_legal_acceptances FOR ALL TO role_migrator USING (true) WITH CHECK (true)`); polErr != nil {
				t.Fatalf("create temporary test policy: %v", polErr)
			}
			_, mutErr := tx.Exec(ctx, sqlStmt, userID)
			assertPgCode(t, mutErr, "55000")
		}
		assertTriggerForbidsMutation(`UPDATE public.iam_legal_acceptances SET document_version = 'tampered' WHERE user_id = $1`)
		assertTriggerForbidsMutation(`DELETE FROM public.iam_legal_acceptances WHERE user_id = $1`)

		// GDPR DeleteMyAccount tombstones user while preserving pseudonymized public.iam_legal_acceptances.
		before := app.Mailer.Count()
		stepResp, sErr := b.BeginStepUp(harness.BrowserContext(ctx, b), &iamv1.BeginStepUpRequest{})
		stepOut := harness.Must(t, stepResp, sErr)
		stepCode := app.Mailer.WaitAuthOTP(t, before, email).Code
		_, vStepErr := b.VerifyStepUp(harness.BrowserContext(ctx, b), &iamv1.VerifyStepUpRequest{
			ChallengeId: stepOut.GetChallengeId(),
			OtpCode:     stepCode,
		})
		if vStepErr != nil {
			t.Fatalf("VerifyStepUp: %v", vStepErr)
		}
		if _, schedErr := b.ScheduleTenantDeletion(harness.TenantContext(harness.BrowserContext(ctx, b), completed.GetActiveTenantId()), &iamv1.ScheduleTenantDeletionRequest{}); schedErr != nil {
			t.Fatalf("ScheduleTenantDeletion: %v", schedErr)
		}
		if _, delAccErr := b.DeleteMyAccount(harness.BrowserContext(ctx, b), &iamv1.DeleteMyAccountRequest{}); delAccErr != nil {
			t.Fatalf("DeleteMyAccount: %v", delAccErr)
		}
		harness.AssertCount(t, pg.QueryRow(ctx, `SELECT count(*) FROM public.iam_users WHERE id = $1 AND status = 'DELETED_TOMBSTONE'`, userID), 1)
		harness.AssertCount(t, adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_legal_acceptances WHERE user_id = $1`, userID), 2)
	})

	// 3. CancelPendingSignup clears ticket cookie and leaves zero provisioned users.
	t.Run("cancel_pending_signup_destroys_ticket_without_creating_user", func(t *testing.T) {
		ctx := t.Context()
		const email = "consent-cancel@example.com"
		b := harness.NewBrowser(t, app.Public)
		ch := harness.ChallengeWithMailer(t, b, app.Mailer, email, "")
		vResp, vErr := b.VerifyEmailOTP(harness.BrowserContext(ctx, b), ch)
		if harness.Must(t, vResp, vErr).GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_SIGNUP_REQUIRED {
			t.Fatal("expected SIGNUP_REQUIRED")
		}
		_, cErr := b.CancelPendingSignup(harness.BrowserContext(ctx, b), &iamv1.CancelPendingSignupRequest{})
		if cErr != nil {
			t.Fatalf("CancelPendingSignup: %v", cErr)
		}
		if len(b.Cookies.Cookies(b.Origin)) != 0 {
			t.Fatalf("expected signup ticket cookie cleared after cancel, got %+v", b.Cookies.Cookies(b.Origin))
		}
		_, pErr := b.GetPendingSignup(harness.BrowserContext(ctx, b), &iamv1.GetPendingSignupRequest{})
		harness.AssertCode(t, pErr, connect.CodePermissionDenied, iampub.CodeSignupTicketInvalid)
		harness.AssertCount(t, pg.QueryRow(ctx, `SELECT count(*) FROM public.iam_users WHERE email_normalized = $1`, email), 0)
	})

	// 4. OAuth/OIDC callback redirects 303 -> /signup/complete with zero query params and HttpOnly ticket cookie;
	// CompleteSignup binds OAuth identity + records OAUTH legal acceptances atomically.
	t.Run("oauth_callback_redirects_to_signup_complete_and_commits_atomically", func(t *testing.T) {
		ctx := t.Context()
		const email = "consent-oauth@example.com"
		ceremony := startOAuthCeremony(
			t, provider, app.Public, "google",
			"/auth/v1/oauth/google/start?return_to=%2Fprojects",
			"/auth/v1/oauth/google/callback",
			cfg.PublicBaseURL,
		)
		res := ceremony.finish(t, testOAuthClaims{
			Subject:  "google-consent-sub-1",
			Email:    email,
			Verified: true,
			Name:     "OAuth Consent User",
		})
		if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != cfg.FrontendBaseURL+"/signup/complete" {
			t.Fatalf("unexpected OAuth signup redirect: status=%d location=%q", res.StatusCode, res.Header.Get("Location"))
		}
		if strings.Contains(res.Header.Get("Location"), "?") {
			t.Fatalf("OAuth signup redirect must contain zero query params: %q", res.Header.Get("Location"))
		}
		ticketCookie := findCookie(res, iampub.HostSignupTicketCookieName)
		if ticketCookie == nil || !ticketCookie.HttpOnly || !ticketCookie.Secure || !iampub.IsSignupTicketShape(ticketCookie.Value) {
			t.Fatalf("missing or invalid __Host-memoh_signup_ticket cookie: %+v", ticketCookie)
		}
		harness.AssertCount(t, pg.QueryRow(ctx, `SELECT count(*) FROM public.iam_users WHERE email_normalized = $1`, email), 0)
		harness.AssertCount(t, pg.QueryRow(ctx, `SELECT count(*) FROM public.iam_oauth_identities WHERE provider_subject = 'google-consent-sub-1'`), 0)

		b := harness.NewBrowser(t, app.Public)
		b.Cookies.SetCookies(b.Origin, []*http.Cookie{ticketCookie})
		pendingResp, pErr := b.GetPendingSignup(harness.BrowserContext(ctx, b), &iamv1.GetPendingSignupRequest{})
		pending := harness.Must(t, pendingResp, pErr).GetPendingSignup()
		if pending.GetEmail() != email || pending.GetOauthProvider() != "google" || pending.GetReturnTo() != "/projects" {
			t.Fatalf("unexpected OAuth PendingSignup: %+v", pending)
		}
		completed := harness.CompletePendingSignup(t, b, "", "OAuth Tenant")
		if completed.GetReturnTo() != "/projects" {
			t.Fatalf("CompleteSignup return_to = %q, want /projects", completed.GetReturnTo())
		}
		userID := customerUserUUID(t, completed.GetUser())
		harness.AssertCount(t, pg.QueryRow(ctx, `SELECT count(*) FROM public.iam_oauth_identities WHERE user_id = $1 AND provider = 'google'`, userID), 1)
		harness.AssertCount(t, adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_legal_acceptances WHERE user_id = $1 AND signup_method = 'OAUTH'`, userID), 2)
	})

	// 5. RegisterWithPassword enforces required_legal_documents fail-closed and writes PASSWORD acceptances atomically.
	t.Run("register_with_password_legal_acceptance_parity", func(t *testing.T) {
		ctx := t.Context()
		const email = "consent-password@example.com"
		b := harness.NewBrowser(t, app.Public)
		_, missingErr := b.RegisterWithPassword(harness.BrowserContext(ctx, b), &iamv1.RegisterWithPasswordRequest{
			Email:    email,
			Password: "StrongConsentPassword!2026",
		})
		harness.AssertCode(t, missingErr, connect.CodeInvalidArgument, iampub.CodeLegalAcceptanceRequired)
		harness.AssertCount(t, pg.QueryRow(ctx, `SELECT count(*) FROM public.iam_users WHERE email_normalized = $1`, email), 0)

		regResp, regErr := b.RegisterWithPassword(harness.BrowserContext(ctx, b), &iamv1.RegisterWithPasswordRequest{
			Email:    email,
			Password: "StrongConsentPassword!2026",
			AcceptedAgreements: []*iamv1.AcceptedLegalDocument{
				{Type: "terms_of_service", Version: "2026-12-01"},
				{Type: "privacy_policy", Version: "2026-12-01"},
			},
		})
		regOut := harness.Must(t, regResp, regErr)
		if regOut.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED {
			t.Fatalf("RegisterWithPassword outcome = %v, want AUTHENTICATED", regOut.GetOutcome())
		}
		userID := customerUserUUID(t, regOut.GetUser())
		harness.AssertCount(t, adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_legal_acceptances WHERE user_id = $1 AND signup_method = 'PASSWORD'`, userID), 2)
	})
}

func assertPgCode(t *testing.T, err error, wantCode string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected PostgreSQL error code %s, got nil", wantCode)
	}
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok || pgErr.Code != wantCode {
		t.Fatalf("expected PostgreSQL error code %s, got %v", wantCode, err)
	}
}
