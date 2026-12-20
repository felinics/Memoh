package e2e_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"sync"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	sitev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1"
	"github.com/felinics/memoh/v2/server/bootstrap"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

var inviteTokenPattern = regexp.MustCompile(`/teams/invites/([[:alnum:]_]+)`)

func TestIAMPostgres18RedisRiverIntegration(t *testing.T) {
	app := harness.StartOSSApp(
		t,
		harness.WithMemoryMailer(),
		harness.WithWorker(),
		harness.WithConfigMutator(func(cfg *bootstrap.APIConfig) {
			cfg.IAM.OTPMaxAttempts = 3
			cfg.IAM.MaxTenantsPerUser = 4
			cfg.IAM.CredentialEnvironment = iampub.EnvTest
		}),
	)
	if !slices.Contains(app.Assembly.IAM.CustomerAuthMethods(), "email_otp") {
		t.Fatalf("expected CustomerAuthMethods() to include email_otp when MemoryMailer is wired, got %v", app.Assembly.IAM.CustomerAuthMethods())
	}
	migrator := app.OpenMigrator(t)

	t.Run("static_closed_admission_and_tenant_invite_bypass", assertStaticAdmissionAndInviteBypass)
	t.Run("otp_expiry_attempts_and_replay", func(t *testing.T) {
		assertOTPFailures(t, app.Public, app.Mailer, migrator, int(app.Stack.API.IAM.OTPMaxAttempts))
	})
	t.Run("session_RLS_and_unrestricted_OSS_tenants", func(t *testing.T) {
		assertIAMSessionAndRLS(t, app.Public, app.Mailer, app.Deps.Pool, migrator)
	})
	t.Run("concurrent_tenant_limit_advisory_lock", func(t *testing.T) {
		assertConcurrentTenantCreationLimit(t, app.Public, app.Mailer, app.Stack.API.IAM.MaxTenantsPerUser)
	})
	t.Run("tenant_key_and_PAT_authority", func(t *testing.T) {
		assertIAMMachineCredentials(t, app.Public, app.Mailer)
	})
}

func assertStaticAdmissionAndInviteBypass(t *testing.T) {
	ctx := t.Context()
	closedApp := harness.StartOSSApp(
		t,
		harness.WithMemoryMailer(),
		harness.WithWorker(),
		harness.WithConfigMutator(func(cfg *bootstrap.APIConfig) {
			cfg.IAM.Admission.OpenSignup = false
			cfg.IAM.Admission.AllowTenantInviteSignup = true
		}),
	)
	adminRO := closedApp.Stack.DB.OpenRolePool(t, dbtest.RoleAdminRO, 2)

	outsider := closedApp.NewBrowser(t)
	metaResp, metaErr := outsider.GetSiteMeta(ctx, &sitev1.GetSiteMetaRequest{})
	metaCaps := harness.Must(t, metaResp, metaErr).GetCapabilities()
	if metaCaps.GetOpenSignup() || metaCaps.GetWaitlistEnabled() || !metaCaps.GetAllowTenantInviteSignup() || slices.Contains(metaCaps.GetFeatures(), "iam.waitlist") {
		t.Fatalf("GetSiteMeta did not reflect static closed admission with tenant-invite signup: %+v", metaCaps)
	}

	// Uninvited OTP commands when open_signup=false are opaque and deliver no usable challenge.
	const blocked = "not-invited@example.com"
	beforeBlocked := closedApp.Mailer.Count()
	sent, err := outsider.SendEmailOTP(ctx, &iamv1.SendEmailOTPRequest{Email: blocked})
	suppressed := harness.Must(t, sent, err)
	if closedApp.Mailer.Count() != beforeBlocked {
		t.Fatal("expected uninvited OTP delivery to be suppressed when open_signup=false")
	}
	_, err = outsider.VerifyEmailOTP(ctx, &iamv1.VerifyEmailOTPRequest{
		Email:       blocked,
		ChallengeId: suppressed.GetChallengeId(),
		Code:        "000000",
	})
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeOTPInvalid)
	harness.AssertCount(t, adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM iam_users`), 0)

	// Provision a founding tenant and invite a new user via tenant invitation token.
	pubClients := harness.NewPublicClients(closedApp.Public.Client(), closedApp.Public.URL)
	founder := provisionTenantViaConnectRPC(
		t,
		closedApp.Deps.Pool,
		closedApp.Public.URL,
		pubClients,
		"founder@example.com",
		"Founder",
		"founder-tenant",
		"Founder Tenant",
	)
	ownerTenant := founder.Tenant.ID.String()

	const invitedEmail = "invited@example.com"
	beforeInv := closedApp.Mailer.Count()
	invite, err := pubClients.CreateTenantInvitation(
		customerContext(ctx, founder.SessionCookie, closedApp.Public.URL, ownerTenant),
		&iamv1.CreateTenantInvitationRequest{Email: invitedEmail, Role: string(iampub.RoleMember)},
	)
	invitationID := harness.Must(t, invite, err).GetInvitation().GetId()
	token := extractInviteToken(t, closedApp.Mailer.WaitTenantInvitation(t, beforeInv, invitedEmail).ActionPath)

	joined := harness.LoginWithMailer(t, closedApp.NewBrowser(t), closedApp.Mailer, invitedEmail, token)
	if len(joined.GetTenants()) != 1 || joined.GetActiveTenantId() != ownerTenant || joined.GetTenants()[0].GetMember().GetRole() != string(iampub.RoleMember) {
		t.Fatal("invite bypass did not place the new user in only the invited tenant as MEMBER")
	}
	invitationUUID, invParseErr := iampub.ParseTenantInvitationUUID(invitationID)
	if invParseErr != nil {
		t.Fatalf("ParseTenantInvitationUUID(%q): %v", invitationID, invParseErr)
	}
	harness.AssertCount(t, adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM iam_tenant_invitations WHERE id = $1 AND status = 'ACCEPTED'`, invitationUUID), 1)

	// Closed admission does not lock out existing users on subsequent logins.
	existing := harness.LoginWithMailer(t, closedApp.NewBrowser(t), closedApp.Mailer, invitedEmail, "")
	if existing.GetUser().GetId() != joined.GetUser().GetId() || existing.GetActiveTenantId() != ownerTenant {
		t.Fatal("existing account could not sign in under closed admission")
	}
}

func assertOTPFailures(t *testing.T, srv *httptest.Server, mailer *harness.MemoryMailer, owner *pgx.Conn, maxAttempts int) {
	t.Helper()
	ctx := t.Context()
	browser := harness.NewBrowser(t, srv)
	expired := harness.ChallengeWithMailer(t, browser, mailer, "expired@example.com", "")
	expiredUUID, err := iampub.ParseChallengeUUID(expired.GetChallengeId())
	if err != nil {
		t.Fatalf("ParseChallengeUUID(%q): %v", expired.GetChallengeId(), err)
	}
	// Backdate the challenge while preserving the constraint that it expires after creation.
	tag, err := owner.Exec(ctx, `UPDATE iam_otp_challenges SET expires_at = clock_timestamp() - interval '1 second', created_at = clock_timestamp() - interval '2 seconds' WHERE id = $1`, expiredUUID)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("set the fixture challenge's expiry: %v (%d rows)", err, tag.RowsAffected())
	}
	_, err = browser.VerifyEmailOTP(ctx, expired)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeOTPInvalid)

	locked := harness.ChallengeWithMailer(t, browser, mailer, "locked@example.com", "")
	wrong := proto.CloneOf(locked)
	if wrong.GetCode() == "000000" {
		wrong.Code = "111111"
	} else {
		wrong.Code = "000000"
	}
	for range maxAttempts {
		_, verifyErr := browser.VerifyEmailOTP(ctx, wrong)
		harness.AssertCode(t, verifyErr, connect.CodeUnauthenticated, iampub.CodeOTPInvalid)
	}
	_, err = browser.VerifyEmailOTP(ctx, locked)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeOTPInvalid)
	lockedUUID, err := iampub.ParseChallengeUUID(locked.GetChallengeId())
	if err != nil {
		t.Fatalf("ParseChallengeUUID(%q): %v", locked.GetChallengeId(), err)
	}
	harness.AssertCount(t, owner.QueryRow(ctx, `SELECT attempts FROM iam_otp_challenges WHERE id = $1`, lockedUUID), maxAttempts)
	harness.AssertCount(t, owner.QueryRow(ctx, `SELECT count(*) FROM iam_users WHERE email IN ($1, $2)`, expired.GetEmail(), locked.GetEmail()), 0)

	used := harness.ChallengeWithMailer(t, browser, mailer, "replay@example.com", "")
	_ = harness.Complete(t, browser, used)
	replay := harness.NewBrowser(t, srv)
	_, err = replay.VerifyEmailOTP(ctx, used)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeOTPInvalid)
	if len(replay.Cookies.Cookies(replay.Origin)) != 0 {
		t.Fatal("replayed OTP minted a session")
	}
}

func assertIAMSessionAndRLS(t *testing.T, srv *httptest.Server, mailer *harness.MemoryMailer, pool *db.Pool, owner *pgx.Conn) {
	t.Helper()
	ctx := t.Context()
	browser := harness.NewBrowser(t, srv)
	alice := harness.LoginWithMailer(t, browser, mailer, "alice@example.com", "")
	bob := harness.LoginWithMailer(t, harness.NewBrowser(t, srv), mailer, "bob@example.com", "")
	tenant := alice.GetActiveTenantId()
	me, err := browser.GetMe(ctx, &iamv1.GetMeRequest{})
	if got := harness.Must(t, me, err).GetUser(); got.GetId() != alice.GetUser().GetId() || got.GetEmail() != "alice@example.com" {
		t.Fatal("GetMe returned a different customer")
	}
	list, err := browser.ListMyTenants(ctx, &iamv1.ListMyTenantsRequest{})
	items := harness.Must(t, list, err).GetItems()
	if len(items) != 1 || items[0].GetTenant().GetId() != tenant || items[0].GetMember().GetRole() != string(iampub.RoleOwner) {
		t.Fatal("ListMyTenants must return only Alice's initial OWNER membership")
	}
	current, err := browser.GetCurrentTenant(harness.TenantContext(ctx, tenant), &iamv1.GetCurrentTenantRequest{})
	if harness.Must(t, current, err).GetTenant().GetId() != tenant {
		t.Fatal("GetCurrentTenant returned the wrong tenant")
	}
	for _, requested := range []string{"", bob.GetActiveTenantId()} {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+iamv1connect.TenantServiceGetCurrentTenantProcedure, bytes.NewBufferString(`{}`))
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Connect-Protocol-Version", "1")
		if requested != "" {
			req.Header.Set("X-Memoh-Tenant-Id", requested)
		}
		for _, cookie := range browser.Cookies.Cookies(browser.Origin) {
			req.AddCookie(cookie)
		}
		denied, doErr := srv.Client().Do(req)
		if doErr != nil {
			t.Fatal(doErr)
		}
		_ = denied.Body.Close()
		if denied.StatusCode != http.StatusForbidden {
			t.Fatalf("tenant context %q: HTTP %d, want 403", requested, denied.StatusCode)
		}
	}
	const scopedCount = `SELECT count(*) FROM iam_tenants WHERE id = $1`
	id, err := iampub.ParseTenantID(tenant)
	if err != nil {
		t.Fatal(err)
	}
	other, err := iampub.ParseTenantID(bob.GetActiveTenantId())
	if err != nil {
		t.Fatal(err)
	}
	harness.AssertCount(t, pool.RawPool().QueryRow(ctx, scopedCount, id.UUID()), 0)
	harness.AssertCount(t, owner.QueryRow(ctx, scopedCount, id.UUID()), 0) // Even the schema owner is subject to FORCE RLS.
	for _, scope := range []uuid.UUID{id.UUID(), other.UUID()} {
		tx, txErr := pool.RawPool().Begin(ctx)
		if txErr != nil {
			t.Fatal(txErr)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
		if _, execErr := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, scope.String()); execErr != nil {
			t.Fatal(execErr)
		}
		want := 0
		if scope == id.UUID() {
			want = 1
		}
		harness.AssertCount(t, tx.QueryRow(ctx, scopedCount, id.UUID()), want)
		if rbErr := tx.Rollback(ctx); rbErr != nil {
			t.Fatal(rbErr)
		}
	}
	expected := map[string]bool{tenant: true}
	for _, slug := range []string{"alice-second", "alice-third", "alice-fourth"} {
		got, createErr := browser.CreateTenant(ctx, &iamv1.CreateTenantRequest{Slug: slug, DisplayName: slug})
		fresh := harness.Must(t, got, createErr).GetMembership()
		if fresh.GetTenant().GetSlug() != slug || fresh.GetMember().GetRole() != string(iampub.RoleOwner) || expected[fresh.GetTenant().GetId()] {
			t.Fatal("OSS tenant creation did not return a new owned tenant")
		}
		expected[fresh.GetTenant().GetId()] = true
	}
	if _, limitErr := browser.CreateTenant(ctx, &iamv1.CreateTenantRequest{Slug: "alice-fifth", DisplayName: "alice-fifth"}); limitErr == nil {
		t.Fatal("expected fifth tenant to be rejected by MaxTenantsPerUser")
	} else {
		harness.AssertCode(t, limitErr, connect.CodePermissionDenied, iampub.CodeTenantForbidden)
	}
	list, err = browser.ListMyTenants(ctx, &iamv1.ListMyTenantsRequest{})
	items = harness.Must(t, list, err).GetItems()
	if len(items) != len(expected) {
		t.Fatalf("OSS ListMyTenants count = %d, want %d", len(items), len(expected))
	}
	for _, item := range items {
		if !expected[item.GetTenant().GetId()] || item.GetMember().GetRole() != string(iampub.RoleOwner) {
			t.Fatal("OSS ListMyTenants returned an unexpected tenant")
		}
		delete(expected, item.GetTenant().GetId())
	}
	logout, err := browser.Logout(ctx, &iamv1.LogoutRequest{})
	_ = harness.Must(t, logout, err)
	if len(browser.Cookies.Cookies(browser.Origin)) != 0 {
		t.Fatal("Logout did not clear session cookie")
	}
}

func assertConcurrentTenantCreationLimit(t *testing.T, srv *httptest.Server, mailer *harness.MemoryMailer, maxTenants int) {
	t.Helper()
	ctx := t.Context()
	browser := harness.NewBrowser(t, srv)
	_ = harness.LoginWithMailer(t, browser, mailer, "race-owner@example.com", "")

	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Go(func() {
			slug := fmt.Sprintf("race-tenant-%d", i)
			_, err := browser.CreateTenant(ctx, &iamv1.CreateTenantRequest{
				Slug: slug, DisplayName: slug,
			})
			errs <- err
		})
	}
	wg.Wait()
	close(errs)

	var succeeded, limited int
	for err := range errs {
		if err == nil {
			succeeded++
			continue
		}
		harness.AssertCode(t, err, connect.CodePermissionDenied, iampub.CodeTenantForbidden)
		limited++
	}
	wantSucceeded := maxTenants - 1
	if succeeded != wantSucceeded || limited != workers-wantSucceeded {
		t.Fatalf("concurrent CreateTenant: succeeded=%d (want %d), limited=%d (want %d)", succeeded, wantSucceeded, limited, workers-wantSucceeded)
	}
	list, err := browser.ListMyTenants(ctx, &iamv1.ListMyTenantsRequest{})
	items := harness.Must(t, list, err).GetItems()
	if len(items) != maxTenants {
		t.Fatalf("expected exactly %d owned tenants after concurrent race, got %d", maxTenants, len(items))
	}
}

func assertIAMMachineCredentials(t *testing.T, srv *httptest.Server, mailer *harness.MemoryMailer) {
	t.Helper()
	ctx := t.Context()
	owner := harness.NewBrowser(t, srv)
	manager := harness.NewBrowser(t, srv)
	tenant := harness.LoginWithMailer(t, owner, mailer, "key-owner@example.com", "").GetActiveTenantId()
	const managerEmail = "pat-admin@example.com"
	managerID := harness.LoginWithMailer(t, manager, mailer, managerEmail, "").GetUser().GetId()
	inviteAndAccept(t, owner, manager, tenant, managerEmail, string(iampub.RoleAdmin), mailer)

	rawKey, err := owner.CreateTenantAPIKey(harness.TenantContext(ctx, tenant), &iamv1.CreateTenantAPIKeyRequest{Name: "test key", Scopes: []string{string(iampub.PermTenantRead), string(iampub.PermInvitationManage)}})
	key := harness.Must(t, rawKey, err)
	if key.GetKey().GetEnvironment() != iampub.EnvTest {
		t.Fatalf("CreateTenantAPIKey stamped environment %q, want %q", key.GetKey().GetEnvironment(), iampub.EnvTest)
	}
	rawPAT, err := manager.CreatePersonalAccessToken(ctx, &iamv1.CreatePersonalAccessTokenRequest{Name: "test PAT", ScopedTenantId: tenant, Scopes: []string{string(iampub.PermTenantRead), string(iampub.PermInvitationManage)}})
	pat := harness.Must(t, rawPAT, err)
	if pat.GetToken().GetEnvironment() != iampub.EnvTest {
		t.Fatalf("CreatePersonalAccessToken stamped environment %q, want %q", pat.GetToken().GetEnvironment(), iampub.EnvTest)
	}
	machine := harness.NewPublicClients(srv.Client(), srv.URL)
	read := func(token, tenant string) error {
		got, callErr := machine.GetCurrentTenant(harness.MachineContext(ctx, token, tenant), &iamv1.GetCurrentTenantRequest{})
		if callErr == nil && got.GetTenant().GetId() != tenant {
			t.Fatal("authenticated credential returned the wrong tenant")
		}
		return callErr
	}
	for _, cred := range []struct {
		token string
		kind  authctx.CredentialKind
	}{{key.GetRawKey(), authctx.CredentialTenantAPIKey}, {pat.GetRawToken(), authctx.CredentialPAT}} {
		if iampub.MachineCredentialKind(cred.token) != cred.kind {
			t.Fatal("issuer did not return a valid structured credential")
		}
		bad := corruptCredentialCRC(cred.token)
		if iampub.MachineCredentialKind(bad) != "" {
			t.Fatal("corrupted checksum still valid")
		}
		harness.AssertCode(t, read(bad, tenant), connect.CodeUnauthenticated, "auth.invalid_token")
		if readErr := read(cred.token, tenant); readErr != nil {
			t.Fatalf("fresh %s authentication failed: %v", cred.kind, readErr)
		}
	}
	// The manager can list members with a session, but the PAT was not given that scope.
	memberList, err := manager.ListTenantMembers(harness.TenantContext(ctx, tenant), &iamv1.ListTenantMembersRequest{})
	_ = harness.Must(t, memberList, err)
	_, err = machine.ListTenantMembers(harness.MachineContext(ctx, pat.GetRawToken(), tenant), &iamv1.ListTenantMembersRequest{})
	harness.AssertCode(t, err, connect.CodePermissionDenied, "")
	inviteReq := &iamv1.CreateTenantInvitationRequest{Email: "pat-invited@example.com", Role: string(iampub.RoleMember)}
	_, err = machine.CreateTenantInvitation(harness.MachineContext(ctx, key.GetRawKey(), tenant), inviteReq)
	harness.AssertCode(t, err, connect.CodePermissionDenied, iampub.CodeTenantForbidden)
	ownerInvite := &iamv1.CreateTenantInvitationRequest{Email: "pat-invited-owner@example.com", Role: string(iampub.RoleOwner)}
	_, err = machine.CreateTenantInvitation(harness.MachineContext(ctx, pat.GetRawToken(), tenant), ownerInvite)
	harness.AssertCode(t, err, connect.CodeInvalidArgument, iampub.CodeInvalidInput)
	invited, err := machine.CreateTenantInvitation(harness.MachineContext(ctx, pat.GetRawToken(), tenant), inviteReq)
	if harness.Must(t, invited, err).GetInvitation().GetEmail() != "pat-invited@example.com" {
		t.Fatal("PAT with both invitation manage scope and ADMIN role did not create invitation")
	}

	const grace = 8 * time.Second
	rotatedKey, err := owner.RotateTenantAPIKey(harness.TenantContext(ctx, tenant), &iamv1.RotateTenantAPIKeyRequest{KeyId: key.GetKey().GetId(), GraceSeconds: new(int32(grace / time.Second))})
	keyNext := harness.Must(t, rotatedKey, err)
	rotatedPAT, err := manager.RotatePersonalAccessToken(ctx, &iamv1.RotatePersonalAccessTokenRequest{TokenId: pat.GetToken().GetId(), GraceSeconds: new(int32(grace / time.Second))})
	patNext := harness.Must(t, rotatedPAT, err)
	expires := time.Now().Add(grace)
	for _, token := range []string{key.GetRawKey(), keyNext.GetRawKey(), pat.GetRawToken(), patNext.GetRawToken()} {
		if readErr := read(token, tenant); readErr != nil {
			t.Fatalf("credential failed within rotation overlap: %v", readErr)
		}
	}
	demoted, err := owner.UpdateTenantMemberRole(harness.TenantContext(ctx, tenant), &iamv1.UpdateTenantMemberRoleRequest{UserId: managerID, Role: string(iampub.RoleMember)})
	if harness.Must(t, demoted, err).GetMember().GetRole() != string(iampub.RoleMember) {
		t.Fatal("manager was not demoted to MEMBER")
	}
	for _, token := range []string{pat.GetRawToken(), patNext.GetRawToken()} {
		_, err = machine.CreateTenantInvitation(harness.MachineContext(ctx, token, tenant), &iamv1.CreateTenantInvitationRequest{Email: "demoted-invite@example.com", Role: string(iampub.RoleMember)})
		harness.AssertCode(t, err, connect.CodePermissionDenied, "auth.forbidden")
		if readErr := read(token, tenant); readErr != nil {
			t.Fatalf("demotion should retain PAT tenant read: %v", readErr)
		}
	}
	memberPAT, err := manager.CreatePersonalAccessToken(ctx, &iamv1.CreatePersonalAccessTokenRequest{
		Name: "member PAT", ScopedTenantId: tenant, Scopes: []string{string(iampub.PermTenantRead)},
	})
	_, err = machine.CreateTenantInvitation(harness.MachineContext(ctx, harness.Must(t, memberPAT, err).GetRawToken(), tenant), &iamv1.CreateTenantInvitationRequest{Email: "member-pat-invite@example.com", Role: string(iampub.RoleMember)})
	harness.AssertCode(t, err, connect.CodePermissionDenied, "auth.forbidden")

	harness.Eventually(t, "both credential rotation deadlines", func() bool { return !time.Now().Before(expires) })
	harness.AssertCode(t, read(key.GetRawKey(), tenant), connect.CodeUnauthenticated, "auth.invalid_token")
	harness.AssertCode(t, read(pat.GetRawToken(), tenant), connect.CodeUnauthenticated, "auth.invalid_token")
	for _, token := range []string{keyNext.GetRawKey(), patNext.GetRawToken()} {
		if readErr := read(token, tenant); readErr != nil {
			t.Fatalf("successor unexpectedly expired with predecessor: %v", readErr)
		}
	}
	revokedKey, err := owner.RevokeTenantAPIKey(harness.TenantContext(ctx, tenant), &iamv1.RevokeTenantAPIKeyRequest{KeyId: keyNext.GetKey().GetId()})
	_ = harness.Must(t, revokedKey, err)
	harness.AssertCode(t, read(keyNext.GetRawKey(), tenant), connect.CodeUnauthenticated, "auth.invalid_token")
	revokedPAT, err := manager.RevokePersonalAccessToken(ctx, &iamv1.RevokePersonalAccessTokenRequest{TokenId: patNext.GetToken().GetId()})
	_ = harness.Must(t, revokedPAT, err)
	harness.AssertCode(t, read(patNext.GetRawToken(), tenant), connect.CodeUnauthenticated, "auth.invalid_token")
}

func inviteAndAccept(t *testing.T, inviter, invitee harness.Browser, tenantID, inviteeEmail, role string, mailer *harness.MemoryMailer) {
	t.Helper()
	ctx := t.Context()
	before := mailer.Count()
	invResp, err := inviter.CreateTenantInvitation(harness.BrowserTenantContext(ctx, inviter, tenantID), &iamv1.CreateTenantInvitationRequest{Email: inviteeEmail, Role: role})
	_ = harness.Must(t, invResp, err)
	token := extractInviteToken(t, mailer.WaitTenantInvitation(t, before, inviteeEmail).ActionPath)
	accResp, err := invitee.AcceptTenantInvitation(harness.BrowserContext(ctx, invitee), &iamv1.AcceptTenantInvitationRequest{Token: token})
	_ = harness.Must(t, accResp, err)
}

func extractInviteToken(t *testing.T, actionPath string) string {
	t.Helper()
	match := inviteTokenPattern.FindStringSubmatch(actionPath)
	if len(match) != 2 {
		t.Fatalf("invitation action path %q did not match %s", actionPath, inviteTokenPattern)
	}
	return match[1]
}

func corruptCredentialCRC(token string) string {
	last := "0"
	if token[len(token)-1] == '0' {
		last = "1"
	}
	return token[:len(token)-1] + last
}
