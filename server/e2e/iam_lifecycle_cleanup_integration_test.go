package e2e_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"github.com/jackc/pgx/v5"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/server/bootstrap"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

var freezeLinkPattern = regexp.MustCompile(`(/auth/email-change/cancel#mc_ecc_[[:alnum:]]{38})`)

type lifecycleFixture struct {
	server  *httptest.Server
	pg      *pgx.Conn
	deps    bootstrap.InfraDeps
	adminRO *db.Pool
	mailer  *harness.MemoryMailer
}

type rowCounter interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func TestIAMLifecycleCleanupPostgres18(t *testing.T) {
	app := harness.StartOSSApp(
		t,
		harness.WithMemoryMailer(),
		harness.WithWorker(),
		harness.WithEventSubscribers(func(reg *events.SubscriberRegistry) {
			reg.Register(events.Subscriber{
				Name:       "test.oss_lifecycle_audit_capture",
				EventTypes: []string{iampub.EventTenantAuditRecordedV1},
				Handler: events.TxHandler(func(_ context.Context, _ db.Tx, _ events.StoredEvent) error {
					return nil
				}),
			})
		}),
	)
	live := lifecycleFixture{
		server:  app.Public,
		pg:      app.OpenMigrator(t),
		deps:    app.Deps,
		adminRO: app.Stack.DB.OpenRolePool(t, dbtest.RoleAdminRO, 2),
		mailer:  app.Mailer,
	}
	t.Run("strong_email_change_rotates_and_freezes", live.strongEmailChange)
	t.Run("aal1_email_change_and_collision", live.aal1EmailChangeAndCollision)
	t.Run("tenant_grace_restore_and_purge", live.tenantLifecycle)
	t.Run("account_erasure", live.accountErasure)
}

func (f lifecycleFixture) strongEmailChange(t *testing.T) {
	ctx := t.Context()
	const oldEmail = "lifecycle-strong@example.com"
	const newEmail = "lifecycle-new-strong@example.net"
	owner, other := harness.NewBrowser(t, f.server), harness.NewBrowser(t, f.server)
	login := harness.LoginWithMailer(t, owner, f.mailer, oldEmail, "")
	harness.LoginWithMailer(t, other, f.mailer, oldEmail, "")
	userID := customerUserUUID(t, login.GetUser())
	a := newTestAuthenticator(t, true)
	registerTestPasskey(t, owner, a, 0, nil)
	staleLogin := harness.ChallengeWithMailer(t, other, f.mailer, oldEmail, "")
	oldDigest, otherDigest := browserSessionDigest(t, owner), browserSessionDigest(t, other)
	oldCookies := owner.Cookies.Cookies(owner.Origin)
	f.exec(t, `UPDATE iam_sessions SET step_up_verified_at=now()-interval '6 minutes' WHERE token_sha256=$1`, oldDigest)
	_, err := owner.BeginEmailChange(harness.BrowserContext(ctx, owner), &iamv1.BeginEmailChangeRequest{NewEmail: newEmail})
	harness.AssertCode(t, err, connect.CodePermissionDenied, iampub.CodeStepUpRequired)
	step, err := owner.BeginPasskeyStepUp(harness.BrowserContext(ctx, owner), &iamv1.BeginPasskeyStepUpRequest{})
	opt := harness.Must(t, step, err)
	verified, err := owner.FinishPasskeyStepUp(harness.BrowserContext(ctx, owner), &iamv1.FinishPasskeyStepUpRequest{
		ChallengeId: opt.GetChallengeId(), AssertionJson: a.assertion(t, opt.GetOptionsJson(), testWebAuthnOrigin, 0),
	})
	harness.Must(t, verified, err)
	assertBrowserSession(t, f.pg, owner, "AAL2", true)
	me, err := other.GetMe(ctx, &iamv1.GetMeRequest{})
	harness.Must(t, me, err)
	f.assertLocatorAbsent(t, authctx.CredentialSession, oldDigest)
	f.assertLocatorAbsent(t, authctx.CredentialSession, otherDigest)

	change, before := f.beginChange(t, owner, "  LIFECYCLE-New-Strong@EXAMPLE.NET  ")
	changeUUID := mustEmailChangeUUID(t, change.GetRequestId())
	code := f.mailer.WaitEmailChangeConfirm(t, before, newEmail).VerifyCode
	link := extractFreezeLink(t, f.mailer.WaitSecurityAlert(t, before, oldEmail, iampub.SecurityAlertEmailChangeRequested).CancelURL)
	if !strings.HasPrefix(link, iampub.EmailChangeCancelPath+"#mc_ecc_") {
		t.Fatal("security alert did not contain a fragment-bound freeze link")
	}
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_email_change_requests WHERE id=$1 AND status='PENDING'`, changeUUID), 1)
	rotCtx, rotInfo := connect.NewClientContext(ctx)
	rotated, err := owner.ConfirmEmailChange(harness.BrowserContext(rotCtx, owner), &iamv1.ConfirmEmailChangeRequest{RequestId: change.GetRequestId(), NewEmailCode: code})
	harness.Must(t, rotated, err)
	assertBrowserLoginCookie(t, rotInfo)
	currentDigest := browserSessionDigest(t, owner)
	if bytes.Equal(oldDigest, currentDigest) {
		t.Fatal("confirm did not rotate the current session token")
	}
	f.assertLocatorAbsent(t, authctx.CredentialSession, oldDigest)
	f.assertLocatorAbsent(t, authctx.CredentialSession, otherDigest)
	oldBrowser := harness.NewBrowser(t, f.server)
	oldBrowser.Cookies.SetCookies(oldBrowser.Origin, oldCookies)
	_, err = oldBrowser.GetMe(ctx, &iamv1.GetMeRequest{})
	harness.AssertCode(t, err, connect.CodeUnauthenticated, "")
	_, err = other.GetMe(ctx, &iamv1.GetMeRequest{})
	harness.AssertCode(t, err, connect.CodeUnauthenticated, "")
	me, err = owner.GetMe(ctx, &iamv1.GetMeRequest{})
	if harness.Must(t, me, err).GetUser().GetEmail() != newEmail {
		t.Fatal("rotated session did not see the normalized new email")
	}
	_, err = other.VerifyEmailOTP(harness.BrowserContext(ctx, other), staleLogin)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeOTPInvalid)
	changed := f.mailer.WaitSecurityAlert(t, before, oldEmail, iampub.SecurityAlertEmailChanged)
	if changed.NewEmailMasked != "l***@example.net" {
		t.Fatalf("email changed alert masked email = %q, want l***@example.net", changed.NewEmailMasked)
	}
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_auth_security_events WHERE actor_id=$1 AND action='iam.user.email_changed'`, userID), 1)
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_sessions WHERE user_id=$1 AND revoked_at IS NULL`, userID), 1)

	other = harness.NewBrowser(t, f.server)
	loginPasskey(t, f.pg, other, a, 0)
	change, before = f.beginChange(t, owner, "lifecycle-freeze-target@example.net")
	freezeChangeUUID := mustEmailChangeUUID(t, change.GetRequestId())
	link = extractFreezeLink(t, f.mailer.WaitSecurityAlert(t, before, newEmail, iampub.SecurityAlertEmailChangeRequested).CancelURL)
	// A preview hits the public endpoint but redirects cleanly without redeeming the fragment-bound token.
	get, err := http.NewRequestWithContext(ctx, http.MethodGet, f.server.URL+link, nil)
	if err != nil {
		t.Fatal(err)
	}
	noRedirect := &http.Client{
		Transport:     f.server.Client().Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	page, err := noRedirect.Do(get)
	if err != nil {
		t.Fatal(err)
	}
	_ = page.Body.Close()
	if page.StatusCode != http.StatusSeeOther || page.Header.Get("Referrer-Policy") != "no-referrer" || !strings.Contains(page.Header.Get("Location"), "?status=confirm") {
		t.Fatalf("unexpected freeze redirect response: status=%d location=%q", page.StatusCode, page.Header.Get("Location"))
	}
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_email_change_requests WHERE id=$1 AND status='PENDING'`, freezeChangeUUID), 1)
	_, token, _ := strings.Cut(link, "#")
	otherDigest = browserSessionDigest(t, other)
	f.assertLocatorAbsent(t, authctx.CredentialSession, otherDigest)
	anonymous := harness.NewBrowser(t, f.server)
	cancel := &iamv1.CancelEmailChangeRequest{CancelToken: token}
	frozen, err := anonymous.CancelEmailChange(harness.BrowserContext(ctx, anonymous), cancel)
	harness.Must(t, frozen, err)
	f.assertLocatorAbsent(t, authctx.CredentialSession, currentDigest)
	f.assertLocatorAbsent(t, authctx.CredentialSession, otherDigest)
	for _, browser := range []harness.Browser{owner, other} {
		_, getErr := browser.GetMe(ctx, &iamv1.GetMeRequest{})
		harness.AssertCode(t, getErr, connect.CodeUnauthenticated, "")
	}
	frozen, err = anonymous.CancelEmailChange(harness.BrowserContext(ctx, anonymous), cancel)
	harness.Must(t, frozen, err)
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_email_change_requests WHERE id=$1 AND status='CANCELED'`, freezeChangeUUID), 1)
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_auth_security_events WHERE target_id=$1 AND action='iam.user.email_change_canceled'`, login.GetUser().GetId()), 1)
}

func (f lifecycleFixture) aal1EmailChangeAndCollision(t *testing.T) {
	ctx := t.Context()
	const oldEmail = "lifecycle-weak@example.com"
	const newEmail = "lifecycle-new-weak@example.net"
	const takenEmail = "lifecycle-registered@example.net"
	owner := harness.NewBrowser(t, f.server)
	harness.LoginWithMailer(t, owner, f.mailer, oldEmail, "")
	takenUserID := customerUserUUID(t, harness.LoginWithMailer(t, harness.NewBrowser(t, f.server), f.mailer, takenEmail, "").GetUser())
	f.emailStepUp(t, owner, oldEmail)
	assertBrowserSession(t, f.pg, owner, "AAL1", true)
	collision, _ := f.beginChange(t, owner, takenEmail)
	collisionUUID := mustEmailChangeUUID(t, collision.GetRequestId())
	admin := f.adminRO.RawPool()
	harness.AssertCount(t, admin.QueryRow(ctx, `SELECT count(*) FROM public.river_job WHERE kind=$1 AND args->>'event_type'=$2 AND args->>'subject'=$3 AND args->'payload'->>'alert_kind'=$4`, events.OutboxEventJobKind, iampub.EventSecurityAlertV1, takenUserID, string(iampub.SecurityAlertEmailChangeCollision)), 1)
	eventuallyCount(t, admin, `SELECT count(*) FROM notif_inbox_items WHERE recipient_user_id=$1 AND category='SECURITY'`, 1, takenUserID)
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_email_change_requests WHERE id=$1 OR new_email_normalized=$2`, collisionUUID, takenEmail), 0)
	_, err := owner.ConfirmEmailChange(harness.BrowserContext(ctx, owner), &iamv1.ConfirmEmailChangeRequest{RequestId: collision.GetRequestId(), NewEmailCode: "123456"})
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeEmailChangeInvalid)

	change, before := f.beginChange(t, owner, newEmail)
	changeUUID := mustEmailChangeUUID(t, change.GetRequestId())
	newCode := f.mailer.WaitEmailChangeConfirm(t, before, newEmail).VerifyCode
	link := extractFreezeLink(t, f.mailer.WaitSecurityAlert(t, before, oldEmail, iampub.SecurityAlertEmailChangeRequested).CancelURL)
	if !strings.HasPrefix(link, iampub.EmailChangeCancelPath+"#mc_ecc_") {
		t.Fatal("AAL1 email change security alert did not contain a fragment-bound freeze link")
	}
	_, err = owner.ConfirmEmailChange(harness.BrowserContext(ctx, owner), &iamv1.ConfirmEmailChangeRequest{RequestId: change.GetRequestId(), NewEmailCode: "000000"})
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeEmailChangeInvalid)
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_email_change_requests WHERE id=$1 AND status='PENDING' AND attempts=1`, changeUUID), 1)
	confirmed, err := owner.ConfirmEmailChange(harness.BrowserContext(ctx, owner), &iamv1.ConfirmEmailChangeRequest{RequestId: change.GetRequestId(), NewEmailCode: newCode})
	harness.Must(t, confirmed, err)
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_email_change_requests WHERE id=$1 AND status='COMPLETED' AND completed_at IS NOT NULL`, changeUUID), 1)

	const racedEmail = "lifecycle-raced@example.org"
	change, before = f.beginChange(t, owner, racedEmail)
	racedChangeUUID := mustEmailChangeUUID(t, change.GetRequestId())
	newCode = f.mailer.WaitEmailChangeConfirm(t, before, racedEmail).VerifyCode
	_ = f.mailer.WaitSecurityAlert(t, before, newEmail, iampub.SecurityAlertEmailChangeRequested)
	harness.LoginWithMailer(t, harness.NewBrowser(t, f.server), f.mailer, racedEmail, "")
	digest := browserSessionDigest(t, owner)
	_, err = owner.ConfirmEmailChange(harness.BrowserContext(ctx, owner), &iamv1.ConfirmEmailChangeRequest{
		RequestId: change.GetRequestId(), NewEmailCode: newCode,
	})
	harness.AssertCode(t, err, connect.CodeAlreadyExists, iampub.CodeEmailUnavailable)
	if !bytes.Equal(digest, browserSessionDigest(t, owner)) {
		t.Fatal("failed cutover rotated the session")
	}
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_email_change_requests WHERE id=$1 AND status='PENDING'`, racedChangeUUID), 1)
	for range 5 {
		_, confirmErr := owner.ConfirmEmailChange(harness.BrowserContext(ctx, owner), &iamv1.ConfirmEmailChangeRequest{RequestId: change.GetRequestId(), NewEmailCode: "wrong"})
		harness.AssertCode(t, confirmErr, connect.CodeUnauthenticated, iampub.CodeEmailChangeInvalid)
	}
	_, err = owner.ConfirmEmailChange(harness.BrowserContext(ctx, owner), &iamv1.ConfirmEmailChangeRequest{
		RequestId: change.GetRequestId(), NewEmailCode: newCode,
	})
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeEmailChangeInvalid)
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_email_change_requests WHERE id=$1 AND attempts=max_attempts`, racedChangeUUID), 1)
}

func (f lifecycleFixture) tenantLifecycle(t *testing.T) {
	ctx := t.Context()
	const email = "lifecycle-tenant@example.com"
	owner, other := harness.NewBrowser(t, f.server), harness.NewBrowser(t, f.server)
	login := harness.LoginWithMailer(t, owner, f.mailer, email, "")
	tenant := login.GetActiveTenantId()
	tenantID := customerTenantUUID(t, tenant)
	const memberEmail = "lifecycle-tenant-member@example.com"
	_ = harness.LoginWithMailer(t, other, f.mailer, memberEmail, "").GetUser()
	inviteAndAccept(t, owner, other, tenant, memberEmail, "ADMIN", f.mailer)
	_, err := owner.ScheduleTenantDeletion(harness.TenantContext(ctx, tenant), &iamv1.ScheduleTenantDeletionRequest{})
	harness.AssertCode(t, err, connect.CodePermissionDenied, iampub.CodeStepUpRequired)
	f.emailStepUp(t, owner, email)
	keyRequest := &iamv1.CreateTenantAPIKeyRequest{Name: "before grace", Scopes: []string{string(iampub.PermTenantRead)}}
	issued, err := owner.CreateTenantAPIKey(harness.TenantContext(ctx, tenant), keyRequest)
	key := harness.Must(t, issued, err)
	invite, err := owner.CreateTenantInvitation(harness.TenantContext(ctx, tenant), &iamv1.CreateTenantInvitationRequest{Email: "lifecycle-tenant-invite@example.net", Role: "MEMBER"})
	invitation := harness.Must(t, invite, err).GetInvitation()
	machine := harness.NewBrowser(t, f.server)
	accessTenant := func() error {
		_, getErr := machine.GetCurrentTenant(harness.MachineContext(ctx, key.GetRawKey(), tenant), &iamv1.GetCurrentTenantRequest{})
		return getErr
	}
	if accessErr := accessTenant(); accessErr != nil {
		t.Fatal(accessErr)
	}
	schedule := func() {
		t.Helper()
		pending, schedErr := owner.ScheduleTenantDeletion(harness.TenantContext(ctx, tenant), &iamv1.ScheduleTenantDeletionRequest{})
		if got := harness.Must(t, pending, schedErr).GetTenant(); got.GetStatus() != string(iampub.TenantPendingDeletion) || !got.GetDeleteAfter().AsTime().After(time.Now()) {
			t.Fatal("schedule did not start a future grace window")
		}
	}
	schedule()
	harness.AssertCode(t, accessTenant(), connect.CodeUnauthenticated, "")
	_, err = owner.CreateTenantAPIKey(harness.TenantContext(ctx, tenant), keyRequest)
	harness.AssertCode(t, err, connect.CodePermissionDenied, "")
	_, err = owner.CreateTenantInvitation(harness.TenantContext(ctx, tenant), &iamv1.CreateTenantInvitationRequest{Email: "lifecycle-tenant-blocked@example.net", Role: "MEMBER"})
	harness.AssertCode(t, err, connect.CodePermissionDenied, "")
	_, err = other.RestoreTenant(harness.TenantContext(ctx, tenant), &iamv1.RestoreTenantRequest{})
	harness.AssertCode(t, err, connect.CodePermissionDenied, "")
	admin := f.adminRO.RawPool()
	harness.AssertCount(t, admin.QueryRow(ctx, `SELECT count(*) FROM public.river_job WHERE kind=$1 AND args->>'tenant_id'=$2 AND args->>'event_type'='iam.tenant.deleted.v1'`, events.OutboxEventJobKind, tenantID.String()), 0)
	restored, err := owner.RestoreTenant(harness.TenantContext(ctx, tenant), &iamv1.RestoreTenantRequest{})
	if got := harness.Must(t, restored, err).GetTenant(); got.GetStatus() != string(iampub.TenantActive) || got.GetDeleteAfter() != nil {
		t.Fatal("restore did not reactivate the tenant and clear its deadline")
	}
	if accessErr := accessTenant(); accessErr != nil {
		t.Fatalf("restoring a tenant should preserve its key: %v", accessErr)
	}
	f.runPurgeJobNow(t, tenantID)
	harness.Eventually(t, "stale purge job to complete without deleting the restored tenant", func() bool {
		return f.completedPurgeJobs(t, tenantID) == 1
	})
	harness.AssertCount(t, admin.QueryRow(ctx, `SELECT count(*) FROM iam_tenants WHERE id=$1 AND status='ACTIVE'`, tenantID), 1)

	schedule()
	f.execTenant(t, tenantID, `UPDATE iam_tenants SET delete_after=now()-interval '1 second' WHERE id=$1`, tenantID)
	_, err = owner.RestoreTenant(harness.TenantContext(ctx, tenant), &iamv1.RestoreTenantRequest{})
	harness.AssertCode(t, err, connect.CodeFailedPrecondition, iampub.CodeTenantRestoreUnavailable)
	f.runPurgeJobNow(t, tenantID)
	harness.Eventually(t, "River to finalize tenant deletion", func() bool {
		return f.completedPurgeJobs(t, tenantID) == 2
	})
	harness.AssertCount(t, admin.QueryRow(ctx, `SELECT count(*) FROM iam_tenants WHERE id=$1 AND status='DELETED'`, tenantID), 1)
	keyUUID, err := iampub.ParseTenantAPIKeyUUID(key.GetKey().GetId())
	if err != nil {
		t.Fatalf("ParseTenantAPIKeyUUID(%q): %v", key.GetKey().GetId(), err)
	}
	harness.AssertCount(t, admin.QueryRow(ctx, `SELECT count(*) FROM iam_tenant_api_keys WHERE id=$1 AND revoked_at IS NOT NULL`, keyUUID), 1)
	invitationUUID, err := iampub.ParseTenantInvitationUUID(invitation.GetId())
	if err != nil {
		t.Fatalf("ParseTenantInvitationUUID(%q): %v", invitation.GetId(), err)
	}
	harness.AssertCount(t, admin.QueryRow(ctx, `SELECT count(*) FROM iam_tenant_invitations WHERE id=$1 AND status='REVOKED'`, invitationUUID), 1)
	harness.AssertCount(t, admin.QueryRow(ctx, `SELECT count(*) FROM public.river_job WHERE kind=$1 AND args->>'tenant_id'=$2 AND args->>'event_type'='iam.tenant.deleted.v1'`, events.OutboxEventJobKind, tenantID.String()), 1)
	keyHash := crypto.SHA256Sum(key.GetRawKey())
	f.assertLocatorAbsent(t, authctx.CredentialTenantAPIKey, keyHash[:])
}

func (f lifecycleFixture) runPurgeJobNow(t *testing.T, tenantID uuid.UUID) {
	t.Helper()
	f.exec(t, `UPDATE river_job SET scheduled_at=now()-interval '1 second' WHERE kind='iam.tenant.purge' AND args->>'tenant_id'=$1 AND state='scheduled'`, tenantID.String())
}

func (f lifecycleFixture) completedPurgeJobs(t *testing.T, tenantID uuid.UUID) int {
	t.Helper()
	var count int
	if err := f.pg.QueryRow(t.Context(), `SELECT count(*) FROM river_job WHERE kind='iam.tenant.purge' AND args->>'tenant_id'=$1 AND state='completed'`, tenantID.String()).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func (f lifecycleFixture) accountErasure(t *testing.T) {
	ctx := t.Context()
	const email = "lifecycle-erase@example.com"
	const name = "Account Before Erasure"
	owner, other := harness.NewBrowser(t, f.server), harness.NewBrowser(t, f.server)
	challenge := harness.ChallengeWithMailer(t, owner, f.mailer, email, "")
	challenge.UserDisplayName = name
	login := harness.Complete(t, owner, challenge)
	userID := customerUserUUID(t, login.GetUser())
	tenant := login.GetActiveTenantId()
	tenantID := customerTenantUUID(t, tenant)
	const otherEmail = "lifecycle-transferee@example.com"
	otherLogin := harness.LoginWithMailer(t, other, f.mailer, otherEmail, "")
	otherTenant := otherLogin.GetActiveTenantId()
	inviteAndAccept(t, other, owner, otherTenant, email, "MEMBER", f.mailer)
	invite, err := other.CreateTenantInvitation(harness.TenantContext(ctx, otherTenant), &iamv1.CreateTenantInvitationRequest{Email: "pending-second-invite@example.com", Role: "MEMBER"})
	harness.Must(t, invite, err)

	_, err = owner.DeleteMyAccount(harness.BrowserContext(ctx, owner), &iamv1.DeleteMyAccountRequest{})
	harness.AssertCode(t, err, connect.CodePermissionDenied, iampub.CodeStepUpRequired)
	registerTestPasskey(t, owner, newTestAuthenticator(t, true), 0, nil)
	enrollment, err := owner.BeginTOTPEnrollment(harness.BrowserContext(ctx, owner), &iamv1.BeginTOTPEnrollmentRequest{})
	totp := generateTestTOTP(t, harness.Must(t, enrollment, err).GetSecretBase32(), time.Now())
	confirmed, err := owner.ConfirmTOTPEnrollment(harness.BrowserContext(ctx, owner), &iamv1.ConfirmTOTPEnrollmentRequest{Code: totp})
	harness.Must(t, confirmed, err)
	issued, err := owner.CreatePersonalAccessToken(harness.BrowserContext(ctx, owner), &iamv1.CreatePersonalAccessTokenRequest{Name: name, Scopes: []string{string(authctx.SelfRead)}})
	pat := harness.Must(t, issued, err).GetRawToken()
	patReq := &iamv1.GetMeRequest{}
	me, err := harness.NewBrowser(t, f.server).GetMe(harness.MachineContext(ctx, pat, ""), patReq)
	harness.Must(t, me, err)
	patDigest := crypto.SHA256Sum(pat)
	f.assertLocatorAbsent(t, authctx.CredentialPAT, patDigest[:])
	sessionDigest := browserSessionDigest(t, owner)
	f.assertLocatorAbsent(t, authctx.CredentialSession, sessionDigest)
	change, _ := f.beginChange(t, owner, "lifecycle-erase-new@example.net")
	f.seedErasureRecords(t, userID, email, name)

	_, err = owner.DeleteMyAccount(harness.BrowserContext(ctx, owner), &iamv1.DeleteMyAccountRequest{})
	harness.AssertCode(t, err, connect.CodeFailedPrecondition, iampub.CodeSoleOwnerMustTransferOrDeleteTenant)
	detail, _ := rpckit.ExtractErrorDetail(err)
	if detail.GetMetadata()["tenant_id"] != tenant {
		t.Fatalf("sole-owner guard returned the wrong tenant: %v", detail.GetMetadata())
	}
	admin := f.adminRO.RawPool()
	harness.AssertCount(t, admin.QueryRow(ctx, `SELECT count(*) FROM "iam_tenant_members" WHERE user_id=$1`, userID), 2)
	harness.AssertCount(t, admin.QueryRow(ctx, `SELECT count(*) FROM public.river_job WHERE kind=$1 AND args->>'event_type'='iam.tenant.audit.v1' AND args->'payload'->>'action'='iam.member.removed_on_account_delete' AND args->'payload'->>'actor_id'=$2`, events.OutboxEventJobKind, userID), 0)
	inviteAndAccept(t, owner, other, tenant, otherEmail, "MEMBER", f.mailer)
	transfer, err := owner.TransferTenantOwnership(harness.TenantContext(ctx, tenant), &iamv1.TransferTenantOwnershipRequest{UserId: otherLogin.GetUser().GetId()})
	harness.Must(t, transfer, err)
	delCtx, delInfo := connect.NewClientContext(ctx)
	deleted, err := owner.DeleteMyAccount(harness.BrowserContext(delCtx, owner), &iamv1.DeleteMyAccountRequest{})
	harness.Must(t, deleted, err)
	cookies := harness.ResponseCookies(delInfo)
	if len(cookies) != 1 || cookies[0].MaxAge != -1 || len(owner.Cookies.Cookies(owner.Origin)) != 0 {
		t.Fatal("account erasure did not clear the session cookie")
	}
	f.assertLocatorAbsent(t, authctx.CredentialSession, sessionDigest)
	f.assertLocatorAbsent(t, authctx.CredentialPAT, patDigest[:])
	_, err = harness.NewBrowser(t, f.server).GetMe(harness.MachineContext(ctx, pat, ""), patReq)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, "")
	// Replay must also be rejected via in-process negative cache without writing any credential key to Redis.
	_, err = harness.NewBrowser(t, f.server).GetMe(harness.MachineContext(ctx, pat, ""), patReq)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, "")
	f.assertLocatorAbsent(t, authctx.CredentialPAT, patDigest[:])
	f.assertErasedAccount(t, userID, email, name, mustEmailChangeUUID(t, change.GetRequestId()))
	harness.AssertCount(t, admin.QueryRow(ctx, `SELECT count(*) FROM "iam_tenant_members" WHERE user_id=$1`, userID), 0)
	harness.AssertCount(t, admin.QueryRow(ctx, `SELECT count(*) FROM public.river_job WHERE kind=$1 AND args->>'event_type'='iam.tenant.audit.v1' AND args->'payload'->>'action'='iam.member.removed_on_account_delete' AND args->'payload'->>'actor_id'=$2`, events.OutboxEventJobKind, userID), 2)
	eventuallyCount(
		t,
		admin,
		`SELECT count(*) FROM public.river_job j
		 JOIN public.sys_event_inbox i ON i.event_id::text = j.args->>'event_id' AND i.consumer_name = $1
		 WHERE j.kind = $2
		   AND j.state = 'completed'
		   AND j.args->>'event_type' = 'iam.tenant.audit.v1'
		   AND j.args->'payload'->>'action' = 'iam.member.removed_on_account_delete'
		   AND j.args->'payload'->>'actor_id' = $3`,
		2,
		"test.oss_lifecycle_audit_capture", events.OutboxEventJobKind, userID,
	)
	harness.AssertCount(t, admin.QueryRow(ctx, `SELECT count(*) FROM iam_tenants WHERE id=$1 AND created_by=$2 AND status='ACTIVE'`, tenantID, userID), 1)
	harness.AssertCount(t, admin.QueryRow(ctx, `SELECT count(*) FROM iam_tenant_invitations WHERE email_normalized=$1`, email), 0)
	harness.AssertCount(t, admin.QueryRow(ctx, `SELECT count(*) FROM public.river_job WHERE kind=$1 AND args->>'event_type'='iam.user.deleted.v1' AND args->>'subject'=$2 AND args->'payload'->>'user_id'=$2`, events.OutboxEventJobKind, userID), 1)
	reregistered := harness.LoginWithMailer(t, harness.NewBrowser(t, f.server), f.mailer, email, "")
	if customerUserUUID(t, reregistered.GetUser()) == userID {
		t.Fatal("the erased email must be available without resurrecting the tombstone")
	}
}

func (f lifecycleFixture) seedErasureRecords(t *testing.T, userID, email, name string) {
	t.Helper()
	f.exec(t, `INSERT INTO iam_oauth_identities (id, user_id, provider, provider_subject, provider_email) VALUES ($1, $2, 'google', 'example-subject', $3)`, uuid.NewV7(), userID, email)
	f.exec(t, `INSERT INTO iam_device_authorizations (id, approved_by_user_id, device_code_sha256, user_code_normalized, requested_scopes, status, expires_at)
		VALUES ($1, $2, '\x04', 'ABCD1234', ARRAY['iam:self:read'], 'APPROVED', now()+interval '1 hour')`, uuid.NewV7(), userID)
	f.execActor(t, userID, `INSERT INTO notif_inbox_items (id, recipient_user_id, category, title, body) VALUES ($1, $2, 'SECURITY', $3, $4)`, uuid.NewV7(), userID, name, email)
	f.execActor(t, userID, `INSERT INTO notif_preferences (id, user_id, category, channel, enabled) VALUES ($1, $2, 'OPERATIONAL', 'in_app', false)`, uuid.NewV7(), userID)
}

func (f lifecycleFixture) assertErasedAccount(t *testing.T, id, email, name string, changeID uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_users WHERE id=$1 AND status='DELETED_TOMBSTONE' AND email=$2
		AND email_normalized=$2 AND display_name='Deleted User' AND credentials_revoked_at IS NOT NULL`, id, "deleted+"+id+"@tombstone.invalid"), 1)
	for _, query := range []string{
		`SELECT count(*) FROM "iam_sessions" WHERE user_id=$1`,
		`SELECT count(*) FROM "iam_personal_access_tokens" WHERE user_id=$1`,
		`SELECT count(*) FROM "iam_passkey_credentials" WHERE user_id=$1`,
		`SELECT count(*) FROM "iam_totp_factors" WHERE user_id=$1`,
		`SELECT count(*) FROM "iam_recovery_codes" WHERE user_id=$1`,
		`SELECT count(*) FROM "iam_oauth_identities" WHERE user_id=$1`,
	} {
		harness.AssertCount(t, f.pg.QueryRow(ctx, query, id), 0)
	}
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_device_authorizations WHERE approved_by_user_id=$1`, id), 0)
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_email_change_requests WHERE id=$1 OR user_id=$2 OR old_email_normalized=$3 OR new_email_normalized=$3`, changeID, id, email), 0)
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_otp_challenges WHERE email_normalized=$1`, email), 0)
	admin := f.adminRO.RawPool()
	eventuallyCount(t, admin, `SELECT count(*) FROM "notif_preferences" WHERE user_id=$1`, 0, id)
	eventuallyCount(t, admin, `SELECT count(*) FROM notif_inbox_items WHERE recipient_user_id=$1 OR body=$2 OR title=$3`, 0, id, email, name)
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_users WHERE email=$1 OR display_name=$2`, email, name), 0)
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_auth_security_events WHERE action='iam.user.deleted_tombstone' AND actor_type='customer' AND actor_id=$1 AND metadata='{}'`, id), 1)
}

func eventuallyCount(t *testing.T, db rowCounter, query string, want int, args ...any) {
	t.Helper()
	harness.Eventually(t, query, func() bool {
		var got int
		return db.QueryRow(t.Context(), query, args...).Scan(&got) == nil && got == want
	})
}

func (f lifecycleFixture) execTenant(t *testing.T, tenantID uuid.UUID, query string, args ...any) {
	t.Helper()
	f.execScoped(t, `SELECT set_config('app.tenant_id', $1, true)`, tenantID.String(), query, args...)
}

func (f lifecycleFixture) execActor(t *testing.T, actorID, query string, args ...any) {
	t.Helper()
	f.execScoped(t, `SELECT set_config('app.actor_id', $1, true)`, actorID, query, args...)
}

func (f lifecycleFixture) execScoped(t *testing.T, scopeQuery, scopeArg, query string, args ...any) {
	t.Helper()
	ctx := t.Context()
	tx, err := f.pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, scopeQuery, scopeArg); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, query, args...); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func mustEmailChangeUUID(t *testing.T, id string) uuid.UUID {
	t.Helper()
	parsed, err := iampub.ParseEmailChangeUUID(id)
	if err != nil {
		t.Fatalf("ParseEmailChangeUUID(%q): %v", id, err)
	}
	return parsed
}

func customerTenantUUID(t *testing.T, id string) uuid.UUID {
	t.Helper()
	tenant, err := iampub.ParseTenantID(id)
	if err != nil {
		t.Fatal(err)
	}
	return tenant.UUID()
}

func (f lifecycleFixture) beginChange(t *testing.T, browser harness.Browser, email string) (*iamv1.BeginEmailChangeResponse, int) {
	t.Helper()
	before := f.mailer.Count()
	resp, err := browser.BeginEmailChange(harness.BrowserContext(t.Context(), browser), &iamv1.BeginEmailChangeRequest{NewEmail: email})
	out := harness.Must(t, resp, err)
	if _, err := iampub.ParseEmailChangeID(out.GetRequestId()); err != nil {
		t.Fatalf("email change did not return a canonical emc_ request ID: %q (%v)", out.GetRequestId(), err)
	}
	if left := time.Until(out.GetExpiresAt().AsTime()); left < 19*time.Minute || left > 20*time.Minute {
		t.Fatal("unexpected email change expiration")
	}
	return out, before
}

func (f lifecycleFixture) emailStepUp(t *testing.T, b harness.Browser, email string) {
	t.Helper()
	proof := beginEmailStepUp(t, b, f.mailer, email)
	verified, err := b.VerifyStepUp(harness.BrowserContext(t.Context(), b), proof)
	harness.Must(t, verified, err)
}

func extractFreezeLink(t *testing.T, cancelURL string) string {
	t.Helper()
	match := freezeLinkPattern.FindStringSubmatch(cancelURL)
	if len(match) != 2 {
		t.Fatalf("cancel URL %q did not match %s", cancelURL, freezeLinkPattern)
	}
	return match[1]
}

func (f lifecycleFixture) assertLocatorAbsent(t *testing.T, kind authctx.CredentialKind, hash []byte) {
	t.Helper()
	key := f.deps.Redis.Key("iam:credential:v1:" + string(kind) + ":" + hex.EncodeToString(hash))
	rc, err := f.deps.Redis.Raw(t.Context())
	if err != nil {
		t.Fatalf("Redis.Raw: %v", err)
	}
	n, err := rc.Do(t.Context(), rc.B().Exists().Key(key).Build()).AsInt64()
	if err != nil || n != 0 {
		t.Fatalf("Redis locator for %s exists=%d, want 0 (err=%v)", kind, n, err)
	}
}

func (f lifecycleFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.pg.Exec(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}
