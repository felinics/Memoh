package e2e_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	notificationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	notifpub "github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const (
	secRateLimitPerIP     = 200
	secRateLimitPerEmail  = 5
	secUnregisteredRPCURL = "/memoh.nonexistent.v1.FakeService/Nope"
)

type securityE2EFixture struct {
	cfg      iam.Config
	provider *testOAuthProvider
	pg       *pgx.Conn
	adminRW  *db.Pool
	iam      bootstrap.IAMPort
	public   *httptest.Server
	mailer   *harness.MemoryMailer
}

func TestOSSSecurityAndIAMBlindspotsPostgres18(t *testing.T) {
	f := newSecurityE2EFixture(t)

	t.Run("webauthn_passkey_ceremony_and_clone_replay_defense", f.testPasskeyCeremonyAndCloneDefense)
	t.Run("oauth_takeover_prevention_invite_hygiene_and_email_change", f.testOAuthInviteAndEmailChange)
	t.Run("credentials_ratelimit_csrf_hygiene_and_notifications", f.testCredentialsCSRFHygieneAndNotifications)
}

func newSecurityE2EFixture(t *testing.T) securityE2EFixture {
	t.Helper()
	var provider *testOAuthProvider
	app := harness.StartOSSApp(
		t,
		harness.WithMemoryMailer(),
		harness.WithWorker(),
		harness.WithConfigMutator(func(apiCfg *bootstrap.APIConfig) {
			cfg := &apiCfg.IAM
			cfg.MaxTeamsPerUser = 4
			cfg.PublicRateLimitPerIP = secRateLimitPerIP
			cfg.PublicRateLimitPerEmail = secRateLimitPerEmail
			cfg.PublicBaseURL = "https://api.example.com"
			cfg.FrontendBaseURL = "https://app.example.com"
			provider = newTestOAuthProvider(t, cfg)
			if err := cfg.Validate(); err != nil {
				t.Fatalf("validate IAM config: %v", err)
			}
		}),
	)

	return securityE2EFixture{
		cfg:      app.Stack.API.IAM,
		provider: provider,
		pg:       app.OpenMigrator(t),
		adminRW:  app.Stack.DB.OpenRolePool(t, dbtest.RoleAdminRW, 2),
		iam:      app.Assembly.IAM,
		public:   app.Public,
		mailer:   app.Mailer,
	}
}

func (f securityE2EFixture) testPasskeyCeremonyAndCloneDefense(t *testing.T) {
	ctx := t.Context()
	const email = "sec-passkey@example.com"

	owner := harness.NewBrowser(t, f.public)
	signed := harness.LoginWithMailer(t, owner, f.mailer, email, "")
	userID := signed.GetUser().GetId()

	// 1. Register a real software ECDSA P-256 non-backup-eligible passkey (signCount=5).
	hwAuth := newTestAuthenticator(t, false)
	beginReg, err := owner.BeginPasskeyRegistration(harness.BrowserContext(ctx, owner), &iamv1.BeginPasskeyRegistrationRequest{})
	creation := harness.Must(t, beginReg, err)
	finishReg, err := owner.FinishPasskeyRegistration(harness.BrowserContext(ctx, owner), &iamv1.FinishPasskeyRegistrationRequest{
		ChallengeId:                    creation.GetChallengeId(),
		Nickname:                       "Security Key P256",
		CredentialCreationResponseJson: hwAuth.registration(t, creation.GetOptionsJson(), testWebAuthnOrigin, 5),
	})
	finishOut := harness.Must(t, finishReg, err)
	key := finishOut.GetPasskey()
	if key.GetId() == "" || key.GetNickname() != "Security Key P256" || key.GetBackupEligible() {
		t.Fatalf("unexpected registered passkey metadata: %+v", key)
	}
	if len(finishOut.GetRecoveryCodes()) != 10 {
		t.Fatalf("first passkey registration returned %d recovery codes, want 10", len(finishOut.GetRecoveryCodes()))
	}
	listed, err := owner.ListPasskeys(harness.BrowserContext(ctx, owner), &iamv1.ListPasskeysRequest{})
	if items := harness.Must(t, listed, err).GetItems(); len(items) != 1 || items[0].GetId() != key.GetId() {
		t.Fatalf("ListPasskeys = %+v, want single key %s", items, key.GetId())
	}

	// 2. Passwordless Passkey login (signCount=6) and verify session via GetMe.
	passkeyBrowser := harness.NewBrowser(t, f.public)
	loginProof := discoverableProof(t, passkeyBrowser, hwAuth, testWebAuthnOrigin, 6)
	loginCtx, loginInfo := connect.NewClientContext(ctx)
	loginResp, err := passkeyBrowser.FinishPasskeyLogin(harness.BrowserContext(loginCtx, passkeyBrowser), loginProof)
	loginOut := harness.Must(t, loginResp, err)
	if loginOut.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED || loginOut.GetUser().GetId() != userID {
		t.Fatalf("passwordless passkey login unexpected result: %+v", loginOut)
	}
	assertBrowserLoginCookie(t, loginInfo)
	assertBrowserSession(t, f.pg, passkeyBrowser, "AAL2", true)
	meResp, err := passkeyBrowser.GetMe(harness.BrowserContext(ctx, passkeyBrowser), &iamv1.GetMeRequest{})
	if me := harness.Must(t, meResp, err).GetUser(); me.GetId() != userID || me.GetEmail() != email {
		t.Fatalf("GetMe after passkey login = %+v, want user %s (%s)", me, userID, email)
	}

	// 3. Passkey MFA challenge (Email OTP -> MFA_REQUIRED -> Begin/FinishPasskeyMFAChallenge with signCount=7).
	mfaBrowser := harness.NewBrowser(t, f.public)
	ticket := beginMFALogin(t, mfaBrowser, f.mailer, email, []string{"passkey", "recovery_code"})
	beginMFA, err := mfaBrowser.BeginPasskeyMFAChallenge(harness.BrowserContext(ctx, mfaBrowser), &iamv1.BeginPasskeyMFAChallengeRequest{
		MfaTicket: ticket,
	})
	mfaOpts := harness.Must(t, beginMFA, err)
	mfaCtx, mfaInfo := connect.NewClientContext(ctx)
	finishMFA, err := mfaBrowser.FinishPasskeyMFAChallenge(harness.BrowserContext(mfaCtx, mfaBrowser), &iamv1.FinishPasskeyMFAChallengeRequest{
		MfaTicket:     ticket,
		ChallengeId:   mfaOpts.GetChallengeId(),
		AssertionJson: hwAuth.assertion(t, mfaOpts.GetOptionsJson(), testWebAuthnOrigin, 7),
	})
	if harness.Must(t, finishMFA, err).GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED {
		t.Fatal("passkey MFA challenge did not complete login")
	}
	assertBrowserLoginCookie(t, mfaInfo)
	assertBrowserSession(t, f.pg, mfaBrowser, "AAL2", true)
	mfaMe, err := mfaBrowser.GetMe(harness.BrowserContext(ctx, mfaBrowser), &iamv1.GetMeRequest{})
	if harness.Must(t, mfaMe, err).GetUser().GetId() != userID {
		t.Fatal("GetMe after passkey MFA failed to identify user")
	}

	// 4. Passkey Step-Up (expire step_up_verified_at -> Begin/FinishPasskeyStepUp with signCount=8).
	if _, execErr := f.pg.Exec(ctx, `UPDATE iam_sessions SET step_up_verified_at = now() - interval '10 minutes' WHERE token_sha256 = $1`, browserSessionDigest(t, passkeyBrowser)); execErr != nil {
		t.Fatalf("backdate step_up_verified_at: %v", execErr)
	}
	_, err = passkeyBrowser.BeginPasskeyRegistration(harness.BrowserContext(ctx, passkeyBrowser), &iamv1.BeginPasskeyRegistrationRequest{})
	harness.AssertCode(t, err, connect.CodePermissionDenied, iampub.CodeStepUpRequired)
	beginStepUp, err := passkeyBrowser.BeginPasskeyStepUp(harness.BrowserContext(ctx, passkeyBrowser), &iamv1.BeginPasskeyStepUpRequest{})
	stepUpOpts := harness.Must(t, beginStepUp, err)
	finishStepUp, err := passkeyBrowser.FinishPasskeyStepUp(harness.BrowserContext(ctx, passkeyBrowser), &iamv1.FinishPasskeyStepUpRequest{
		ChallengeId:   stepUpOpts.GetChallengeId(),
		AssertionJson: hwAuth.assertion(t, stepUpOpts.GetOptionsJson(), testWebAuthnOrigin, 8),
	})
	harness.Must(t, finishStepUp, err)
	assertBrowserSession(t, f.pg, passkeyBrowser, "AAL2", true)
	afterStepUp, err := passkeyBrowser.GetMe(harness.BrowserContext(ctx, passkeyBrowser), &iamv1.GetMeRequest{})
	if exp := harness.Must(t, afterStepUp, err).GetStepUpExpiresAt(); exp == nil || !exp.AsTime().After(time.Now()) {
		t.Fatalf("GetMe after Passkey Step-Up missing future step_up_expires_at: %v", exp)
	}

	// 5. SignCount clone/replay attack: both equal (8) and rolled-back (4) signCounts MUST be rejected with ZERO session minted!
	for _, replayCount := range []uint32{8, 4} {
		cloneBrowser := harness.NewBrowser(t, f.public)
		replayProof := discoverableProof(t, cloneBrowser, hwAuth, testWebAuthnOrigin, replayCount)
		repCtx, repInfo := connect.NewClientContext(ctx)
		_, replayErr := cloneBrowser.FinishPasskeyLogin(harness.BrowserContext(repCtx, cloneBrowser), replayProof)
		harness.AssertCode(t, replayErr, connect.CodePermissionDenied, iampub.CodePasskeyCloned)
		if len(repInfo.ResponseHeader().Values("Set-Cookie")) != 0 {
			t.Fatalf("clone replay (count=%d) unexpectedly emitted Set-Cookie header", replayCount)
		}
		if len(cloneBrowser.Cookies.Cookies(cloneBrowser.Origin)) != 0 {
			t.Fatalf("clone replay (count=%d) unexpectedly stored session cookie", replayCount)
		}
		_, unauthErr := cloneBrowser.GetMe(harness.BrowserContext(ctx, cloneBrowser), &iamv1.GetMeRequest{})
		harness.AssertCode(t, unauthErr, connect.CodeUnauthenticated, "")
	}
	keyUUID, err := iampub.ParsePasskeyUUID(key.GetId())
	if err != nil {
		t.Fatalf("ParsePasskeyUUID(%q): %v", key.GetId(), err)
	}
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_passkey_credentials WHERE id = $1 AND sign_count = 8`, keyUUID), 1)
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_auth_security_events WHERE action = 'iam.passkey.clone_detected' AND target_id = $1 AND outcome = 'failure'`, key.GetId()), 2)
}

func (f securityE2EFixture) testOAuthInviteAndEmailChange(t *testing.T) {
	ctx := t.Context()
	const victimEmail = "sec-victim@example.com"
	const victimName = "Victim Owner"

	owner := harness.NewBrowser(t, f.public)
	ch := harness.ChallengeWithMailer(t, owner, f.mailer, victimEmail, "")
	ch.UserDisplayName = victimName
	signed := harness.Complete(t, owner, ch)
	victimUUID := customerUserUUID(t, signed.GetUser())
	teamID := signed.GetActiveTeamId()

	// 1. Unverified-email OAuth identity CANNOT silently link/take over existing account; tampered state rejected.
	startGoogle := func() oauthCeremony {
		return startOAuthCeremony(t, f.provider, f.public, "google", "/auth/v1/oauth/google/start?return_to=%2F", "/auth/v1/oauth/google/callback", f.cfg.PublicBaseURL)
	}
	unverifiedGoogle := startGoogle().finish(t, testOAuthClaims{
		Subject: "attacker-google-unverified", Email: victimEmail, Verified: false, Name: "Attacker",
	})
	assertOAuthErrorRedirect(t, unverifiedGoogle, f.cfg.FrontendBaseURL+"/login", iampub.CodeOAuthEmailUnverified, true)
	if findCookie(unverifiedGoogle, customerSessionCookie) != nil {
		t.Fatal("unverified Google OAuth minted a session cookie")
	}
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_oauth_identities WHERE user_id = $1`, victimUUID), 0)

	startGitHub := func() oauthCeremony {
		return startOAuthCeremony(t, f.provider, f.public, "github", "/auth/v1/oauth/github/start?return_to=%2F", "/auth/v1/oauth/github/callback", f.cfg.PublicBaseURL)
	}
	unverifiedGitHub := startGitHub().finish(t, testOAuthClaims{
		Subject: "7777666655", Email: victimEmail, Verified: false, Name: "Attacker GH",
	})
	assertOAuthErrorRedirect(t, unverifiedGitHub, f.cfg.FrontendBaseURL+"/login", iampub.CodeOAuthEmailUnverified, true)
	if findCookie(unverifiedGitHub, customerSessionCookie) != nil {
		t.Fatal("unverified GitHub OAuth minted a session cookie")
	}

	tamperedCeremony := startGoogle()
	_, code := tamperedCeremony.grant(t, testOAuthClaims{
		Subject: "attacker-tampered-state", Email: victimEmail, Verified: true,
	})
	callsBefore := f.provider.calls.Load()
	tamperedRes := tamperedCeremony.callback(t, strings.Repeat("X", 32), code, tamperedCeremony.cookie, "")
	assertOAuthErrorRedirect(t, tamperedRes, f.cfg.FrontendBaseURL+"/login", iampub.CodeOAuthInvalidState, false)
	if f.provider.calls.Load() != callsBefore || findCookie(tamperedRes, customerSessionCookie) != nil {
		t.Fatal("tampered OAuth state reached token exchange or minted a session")
	}

	// 2. AbortPendingEmailChange cancels caller's pending email change WITHOUT revoking active browser session.
	stepProof := beginEmailStepUp(t, owner, f.mailer, victimEmail)
	stepResp, err := owner.VerifyStepUp(harness.BrowserContext(ctx, owner), stepProof)
	harness.Must(t, stepResp, err)
	beginChangeResp, err := owner.BeginEmailChange(harness.BrowserContext(ctx, owner), &iamv1.BeginEmailChangeRequest{
		NewEmail: "sec-victim-next@example.net",
	})
	changeID := harness.Must(t, beginChangeResp, err).GetRequestId()
	pendingBefore, err := owner.GetPendingEmailChange(harness.BrowserContext(ctx, owner), &iamv1.GetPendingEmailChangeRequest{})
	if p := harness.Must(t, pendingBefore, err).GetPending(); p == nil || p.GetRequestId() != changeID {
		t.Fatalf("GetPendingEmailChange before abort = %+v, want request_id %s", p, changeID)
	}
	abortResp, err := owner.AbortPendingEmailChange(harness.BrowserContext(ctx, owner), &iamv1.AbortPendingEmailChangeRequest{})
	harness.Must(t, abortResp, err)
	pendingAfter, err := owner.GetPendingEmailChange(harness.BrowserContext(ctx, owner), &iamv1.GetPendingEmailChangeRequest{})
	if p := harness.Must(t, pendingAfter, err).GetPending(); p != nil {
		t.Fatalf("expected nil pending email change after abort, got %+v", p)
	}
	changeUUID, err := iampub.ParseEmailChangeUUID(changeID)
	if err != nil {
		t.Fatalf("ParseEmailChangeUUID(%q): %v", changeID, err)
	}
	harness.AssertCount(t, f.pg.QueryRow(ctx, `SELECT count(*) FROM iam_email_change_requests WHERE id = $1 AND status = 'CANCELED'`, changeUUID), 1)
	meAfterAbort, err := owner.GetMe(harness.BrowserContext(ctx, owner), &iamv1.GetMeRequest{})
	if harness.Must(t, meAfterAbort, err).GetUser().GetEmail() != victimEmail {
		t.Fatal("AbortPendingEmailChange unexpectedly invalidated active session or altered email")
	}

	// 3. Duplicate PENDING invitation -> CodeAlreadyExists; ResendTeamInvitation rotates token & invalidates old token.
	const inviteeEmail = "sec-invitee@example.com"
	const inviteeName = "Invited Teammate"
	beforeFirst := f.mailer.Count()
	invResp, err := owner.CreateTeamInvitation(harness.BrowserTeamContext(ctx, owner, teamID), &iamv1.CreateTeamInvitationRequest{
		Email: inviteeEmail, Role: string(iampub.RoleMember), Locale: "en-US",
	})
	invID := harness.Must(t, invResp, err).GetInvitation().GetId()
	oldToken := extractInviteToken(t, f.mailer.WaitTeamInvitation(t, beforeFirst, inviteeEmail).ActionPath)

	_, err = owner.CreateTeamInvitation(harness.BrowserTeamContext(ctx, owner, teamID), &iamv1.CreateTeamInvitationRequest{
		Email: strings.ToUpper(inviteeEmail), Role: string(iampub.RoleAdmin), Locale: "en-US",
	})
	harness.AssertCode(t, err, connect.CodeAlreadyExists, iampub.CodeTeamInvitationAlreadyPending)

	beforeResend := f.mailer.Count()
	resendResp, err := owner.ResendTeamInvitation(harness.BrowserTeamContext(ctx, owner, teamID), &iamv1.ResendTeamInvitationRequest{
		InvitationId: invID, Locale: "en-US",
	})
	harness.Must(t, resendResp, err)
	newToken := extractInviteToken(t, f.mailer.WaitTeamInvitation(t, beforeResend, inviteeEmail).ActionPath)
	if newToken == "" || newToken == oldToken {
		t.Fatalf("ResendTeamInvitation did not rotate invitation token (old=%q new=%q)", oldToken, newToken)
	}

	_, err = owner.InspectTeamInvitation(harness.BrowserContext(ctx, owner), &iamv1.InspectTeamInvitationRequest{Token: oldToken})
	harness.AssertCode(t, err, connect.CodeNotFound, iampub.CodeTeamInvitationNotFound)
	inspectNew, err := owner.InspectTeamInvitation(harness.BrowserContext(ctx, owner), &iamv1.InspectTeamInvitationRequest{Token: newToken})
	if st := harness.Must(t, inspectNew, err).GetStatus(); st != string(iampub.TeamInvitationPending) {
		t.Fatalf("InspectTeamInvitation(newToken) status = %q, want PENDING", st)
	}

	invitee := harness.NewBrowser(t, f.public)
	invCh := harness.ChallengeWithMailer(t, invitee, f.mailer, inviteeEmail, "")
	invCh.UserDisplayName = inviteeName
	harness.Complete(t, invitee, invCh)
	_, err = invitee.AcceptTeamInvitation(harness.BrowserContext(ctx, invitee), &iamv1.AcceptTeamInvitationRequest{Token: oldToken})
	harness.AssertCode(t, err, connect.CodeNotFound, iampub.CodeTeamInvitationNotFound)
	acceptedResp, err := invitee.AcceptTeamInvitation(harness.BrowserContext(ctx, invitee), &iamv1.AcceptTeamInvitationRequest{Token: newToken})
	harness.Must(t, acceptedResp, err)

	// 4. TeamMember hydration & GetCurrentTeam (my_role + permissions[]).
	membersResp, err := owner.ListTeamMembers(harness.BrowserTeamContext(ctx, owner, teamID), &iamv1.ListTeamMembersRequest{PageSize: 20})
	members := harness.Must(t, membersResp, err).GetItems()
	if len(members) != 2 {
		t.Fatalf("ListTeamMembers count = %d, want 2", len(members))
	}
	hydratedByEmail := make(map[string]*iamv1.TeamMember, len(members))
	for _, m := range members {
		hydratedByEmail[m.GetEmail()] = m
	}
	for wantEmail, wantName := range map[string]string{victimEmail: victimName, inviteeEmail: inviteeName} {
		m, ok := hydratedByEmail[wantEmail]
		if !ok || m.GetDisplayName() != wantName || m.GetUserStatus() != string(iampub.UserActive) {
			t.Fatalf("TeamMember hydration mismatch for %s: got %+v", wantEmail, m)
		}
	}

	ownerTeamResp, err := owner.GetCurrentTeam(harness.BrowserTeamContext(ctx, owner, teamID), &iamv1.GetCurrentTeamRequest{})
	ownerTeam := harness.Must(t, ownerTeamResp, err)
	if !strings.HasPrefix(ownerTeam.GetTeam().GetId(), "tm_") || ownerTeam.GetMyRole() != string(iampub.RoleOwner) ||
		!slices.Contains(ownerTeam.GetPermissions(), string(iampub.PermTeamRead)) ||
		!slices.Contains(ownerTeam.GetPermissions(), string(iampub.PermInvitationManage)) ||
		!slices.Contains(ownerTeam.GetPermissions(), string(iampub.PermTeamDelete)) {
		t.Fatalf("unexpected OWNER GetCurrentTeam response: team=%s role=%q perms=%v", ownerTeam.GetTeam().GetId(), ownerTeam.GetMyRole(), ownerTeam.GetPermissions())
	}

	memberTeamResp, err := invitee.GetCurrentTeam(harness.BrowserTeamContext(ctx, invitee, teamID), &iamv1.GetCurrentTeamRequest{})
	memberTeam := harness.Must(t, memberTeamResp, err)
	if memberTeam.GetMyRole() != string(iampub.RoleMember) ||
		!slices.Contains(memberTeam.GetPermissions(), string(iampub.PermTeamRead)) ||
		slices.Contains(memberTeam.GetPermissions(), string(iampub.PermInvitationManage)) {
		t.Fatalf("unexpected MEMBER GetCurrentTeam response: role=%q perms=%v", memberTeam.GetMyRole(), memberTeam.GetPermissions())
	}
}

func (f securityE2EFixture) testCredentialsCSRFHygieneAndNotifications(t *testing.T) {
	ctx := t.Context()

	userA := harness.NewBrowser(t, f.public)
	signedA := harness.LoginWithMailer(t, userA, f.mailer, "sec-pat-a@example.com", "")
	userAID, teamA := signedA.GetUser().GetId(), signedA.GetActiveTeamId()
	parsedUserAID, err := iampub.ParseUserID(userAID)
	if err != nil {
		t.Fatalf("ParseUserID(%q): %v", userAID, err)
	}
	parsedTeamA, err := iampub.ParseTeamID(teamA)
	if err != nil {
		t.Fatalf("ParseTeamID(%q): %v", teamA, err)
	}

	userB := harness.NewBrowser(t, f.public)
	signedB := harness.LoginWithMailer(t, userB, f.mailer, "sec-pat-b@example.com", "")
	teamB := signedB.GetActiveTeamId()

	// 1. Narrow-scope PAT (iam:team:read only) & cross-team denial.
	readPATResp, err := userA.CreatePersonalAccessToken(harness.BrowserContext(ctx, userA), &iamv1.CreatePersonalAccessTokenRequest{
		Name: "narrow-team-read", ScopedTeamId: teamA, Scopes: []string{string(iampub.PermTeamRead)},
	})
	readPAT := harness.Must(t, readPATResp, err).GetRawToken()
	selfPATResp, err := userA.CreatePersonalAccessToken(harness.BrowserContext(ctx, userA), &iamv1.CreatePersonalAccessTokenRequest{
		Name: "self-and-team-read", ScopedTeamId: teamA, Scopes: []string{string(iampub.PermSelfRead), string(iampub.PermTeamRead)},
	})
	selfPAT := harness.Must(t, selfPATResp, err).GetRawToken()

	machine := harness.NewPublicClients(f.public.Client(), f.public.URL)
	gotTeamA, err := machine.GetCurrentTeam(harness.MachineContext(ctx, readPAT, teamA), &iamv1.GetCurrentTeamRequest{})
	if harness.Must(t, gotTeamA, err).GetTeam().GetId() != teamA {
		t.Fatal("narrow-scope PAT failed to read its own scoped team")
	}
	_, err = machine.UpdateTeam(harness.MachineContext(ctx, readPAT, teamA), &iamv1.UpdateTeamRequest{DisplayName: new("Should Fail")})
	harness.AssertCode(t, err, connect.CodePermissionDenied, "")
	_, err = machine.CreateTeamInvitation(harness.MachineContext(ctx, readPAT, teamA), &iamv1.CreateTeamInvitationRequest{Email: "pat-denied@example.com", Role: string(iampub.RoleMember)})
	harness.AssertCode(t, err, connect.CodePermissionDenied, "")
	_, err = machine.GetCurrentTeam(harness.MachineContext(ctx, readPAT, teamB), &iamv1.GetCurrentTeamRequest{})
	harness.AssertCode(t, err, connect.CodePermissionDenied, "")

	// 2. Suspending team (orthogonal flag) or user via HostAdminAdapter IMMEDIATELY invalidates existing PATs.
	hostAdmin := f.iam.HostAdminAdapter()
	now := time.Now().UTC()
	var suspTeam iampub.Team
	if txErr := f.adminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var sErr error
		suspTeam, _, sErr = hostAdmin.SuspendTeamTx(txCtx, tx, parsedTeamA, now)
		return sErr
	}); txErr != nil || suspTeam.Status != iampub.TeamActive || !suspTeam.IsSuspended() {
		t.Fatalf("SuspendTeamTx did not set orthogonal suspension on active team: %+v err=%v", suspTeam, txErr)
	}
	_, err = machine.GetCurrentTeam(harness.MachineContext(ctx, readPAT, teamA), &iamv1.GetCurrentTeamRequest{})
	harness.AssertCode(t, err, connect.CodePermissionDenied, "")

	var unsuspTeam iampub.Team
	if txErr := f.adminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var uErr error
		unsuspTeam, uErr = hostAdmin.UnsuspendTeamTx(txCtx, tx, parsedTeamA, now)
		return uErr
	}); txErr != nil || unsuspTeam.Status != iampub.TeamActive || unsuspTeam.IsSuspended() {
		t.Fatalf("UnsuspendTeamTx did not clear orthogonal suspension: %+v err=%v", unsuspTeam, txErr)
	}
	restoredTeamResp, err := machine.GetCurrentTeam(harness.MachineContext(ctx, readPAT, teamA), &iamv1.GetCurrentTeamRequest{})
	harness.Must(t, restoredTeamResp, err)

	var suspUser iampub.User
	if txErr := f.adminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var sErr error
		suspUser, _, sErr = hostAdmin.SuspendUserTx(txCtx, tx, parsedUserAID, now)
		return sErr
	}); txErr != nil || suspUser.Status != iampub.UserSuspended {
		t.Fatalf("SuspendUserTx did not transition user to SUSPENDED: %+v err=%v", suspUser, txErr)
	}
	_, err = machine.GetCurrentTeam(harness.MachineContext(ctx, readPAT, teamA), &iamv1.GetCurrentTeamRequest{})
	harness.AssertCode(t, err, connect.CodeUnauthenticated, "")
	_, err = machine.GetMe(harness.MachineContext(ctx, selfPAT, ""), &iamv1.GetMeRequest{})
	harness.AssertCode(t, err, connect.CodeUnauthenticated, "")
	_, err = userA.GetMe(harness.BrowserContext(ctx, userA), &iamv1.GetMeRequest{})
	harness.AssertCode(t, err, connect.CodeUnauthenticated, "")

	// 3. Brute-force rate-limit (CodeResourceExhausted / iam.rate_limited) on SendEmailOTP & VerifyEmailOTP.
	f.assertOTPRateLimits(t)

	// 4. CSRF checks: Origin: https://evil.example, Origin: null, Sec-Fetch-Site: cross-site -> HTTP 403.
	f.assertCSRFRejected(t, userB)

	// 5. Route-before-authn: invalid Bearer to unregistered path -> HTTP 404 (NOT 401) on public listener.
	assertUnregisteredPathReturns404(t, f.public, secUnregisteredRPCURL)

	// 6. Global \x00 wire hygiene -> CodeInvalidArgument (rpc.invalid_string), ZERO 500s.
	_, err = userB.UpdateMyProfile(harness.BrowserContext(ctx, userB), &iamv1.UpdateMyProfileRequest{
		DisplayName: new("alice\x00evil"),
	})
	harness.AssertCode(t, err, connect.CodeInvalidArgument, rpckit.CodeInvalidString)
	_, err = userB.CreateTeam(harness.BrowserContext(ctx, userB), &iamv1.CreateTeamRequest{
		Slug: "nul-wire-check", DisplayName: "team\x00evil",
	})
	harness.AssertCode(t, err, connect.CodeInvalidArgument, rpckit.CodeInvalidString)

	// 7. Negative page_size -> CodeInvalidArgument (pagination.invalid_page_size).
	_, err = userB.ListTeamMembers(harness.BrowserTeamContext(ctx, userB, teamB), &iamv1.ListTeamMembersRequest{PageSize: -1})
	harness.AssertCode(t, err, connect.CodeInvalidArgument, pagination.CodeInvalidPageSize)

	// 8. Notifications hardening: fabricated channel key, mandatory category protection, and per-user preference isolation.
	f.assertNotificationsHardening(t, userB)
}

func (f securityE2EFixture) assertOTPRateLimits(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	probe := harness.NewBrowser(t, f.public)

	const sendTarget = "sec-rl-send@example.com"
	for i := range secRateLimitPerEmail {
		resp, err := probe.SendEmailOTP(harness.BrowserContext(ctx, probe), &iamv1.SendEmailOTPRequest{Email: sendTarget, Locale: "en-US"})
		if err != nil {
			t.Fatalf("SendEmailOTP attempt %d unexpectedly failed: %v", i+1, err)
		}
		if resp.GetChallengeId() == "" {
			t.Fatalf("SendEmailOTP attempt %d returned empty challenge_id", i+1)
		}
	}
	_, err := probe.SendEmailOTP(harness.BrowserContext(ctx, probe), &iamv1.SendEmailOTPRequest{Email: sendTarget, Locale: "en-US"})
	harness.AssertCode(t, err, connect.CodeResourceExhausted, iampub.CodeRateLimited)

	const verifyTarget = "sec-rl-verify@example.com"
	sentResp, err := probe.SendEmailOTP(harness.BrowserContext(ctx, probe), &iamv1.SendEmailOTPRequest{Email: verifyTarget, Locale: "en-US"})
	challengeID := harness.Must(t, sentResp, err).GetChallengeId()
	for range secRateLimitPerEmail {
		_, verifyErr := probe.VerifyEmailOTP(harness.BrowserContext(ctx, probe), &iamv1.VerifyEmailOTPRequest{
			Email: verifyTarget, ChallengeId: challengeID, Code: "000000",
		})
		harness.AssertCode(t, verifyErr, connect.CodeUnauthenticated, iampub.CodeOTPInvalid)
	}
	_, err = probe.VerifyEmailOTP(harness.BrowserContext(ctx, probe), &iamv1.VerifyEmailOTPRequest{
		Email: verifyTarget, ChallengeId: challengeID, Code: "000000",
	})
	harness.AssertCode(t, err, connect.CodeResourceExhausted, iampub.CodeRateLimited)
}

func (f securityE2EFixture) assertCSRFRejected(t *testing.T, browser harness.Browser) {
	t.Helper()
	cookies := browser.Cookies.Cookies(browser.Origin)
	if len(cookies) == 0 {
		t.Fatal("expected active browser session cookie for CSRF test")
	}
	cases := []struct {
		name         string
		origin       string
		secFetchSite string
	}{
		{name: "evil_origin", origin: "https://evil.example"},
		{name: "null_origin", origin: "null"},
		{name: "cross_site_fetch", secFetchSite: "cross-site"},
	}
	for _, tc := range cases {
		req, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodPost,
			f.public.URL+iamv1connect.AccountServiceUpdateMyProfileProcedure,
			bytes.NewBufferString(`{"displayName":"csrf-attack"}`),
		)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Connect-Protocol-Version", "1")
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		if tc.secFetchSite != "" {
			req.Header.Set("Sec-Fetch-Site", tc.secFetchSite)
		}
		for _, c := range cookies {
			req.AddCookie(c)
		}
		res, err := f.public.Client().Do(req)
		if err != nil {
			t.Fatalf("CSRF probe %s: %v", tc.name, err)
		}
		body, _ := io.ReadAll(io.LimitReader(res.Body, 16<<10))
		_ = res.Body.Close()
		if res.StatusCode != http.StatusForbidden {
			t.Fatalf("CSRF probe %s status = %d, want 403 (body=%s)", tc.name, res.StatusCode, string(body))
		}
		assertConnectJSONErrorDetail(t, tc.name, body, "permission_denied", httpkit.CodeCSRFRejected)
	}
}

func (f securityE2EFixture) assertNotificationsHardening(t *testing.T, userB harness.Browser) {
	t.Helper()
	ctx := t.Context()

	userC := harness.NewBrowser(t, f.public)
	harness.LoginWithMailer(t, userC, f.mailer, "sec-notif-c@example.com", "")

	notifB := notificationsv1connect.NewNotificationServiceClient(rpckit.NewClient(userB.Client, f.public.URL))
	notifC := notificationsv1connect.NewNotificationServiceClient(rpckit.NewClient(userC.Client, f.public.URL))

	// Fabricated channel key MUST be rejected with CodeInvalidArgument.
	_, err := notifB.UpdatePreferences(harness.BrowserContext(ctx, userB), &notificationsv1.UpdatePreferencesRequest{
		Patches: []*notificationsv1.ChannelPreferencePatch{
			{
				Category: string(notifpub.CategoryTeam),
				Channel:  "evil_key",
				Action:   &notificationsv1.ChannelPreferencePatch_Enabled{Enabled: true},
			},
		},
	})
	harness.AssertCode(t, err, connect.CodeInvalidArgument, notifpub.CodeInvalidInput)

	// Mandatory SECURITY category cannot be disabled on in_app.
	_, err = notifB.UpdatePreferences(harness.BrowserContext(ctx, userB), &notificationsv1.UpdatePreferencesRequest{
		Patches: []*notificationsv1.ChannelPreferencePatch{
			{
				Category: string(notifpub.CategorySecurity),
				Channel:  string(notifpub.ChannelInApp),
				Action:   &notificationsv1.ChannelPreferencePatch_Enabled{Enabled: false},
			},
		},
	})
	harness.AssertCode(t, err, connect.CodeInvalidArgument, notifpub.CodeMandatoryCategory)

	// User B disabling TEAM in_app preference MUST NOT affect User C (actor RLS isolation).
	updatedB, err := notifB.UpdatePreferences(harness.BrowserContext(ctx, userB), &notificationsv1.UpdatePreferencesRequest{
		Patches: []*notificationsv1.ChannelPreferencePatch{
			{
				Category: string(notifpub.CategoryTeam),
				Channel:  string(notifpub.ChannelInApp),
				Action:   &notificationsv1.ChannelPreferencePatch_Enabled{Enabled: false},
			},
		},
	})
	if findChannelEnabled(t, harness.Must(t, updatedB, err).GetPreferences(), string(notifpub.CategoryTeam), string(notifpub.ChannelInApp)) {
		t.Fatal("User B TEAM/in_app preference remained enabled after disabling")
	}

	prefsC, err := notifC.GetPreferences(harness.BrowserContext(ctx, userC), &notificationsv1.GetPreferencesRequest{})
	if !findChannelEnabled(t, harness.Must(t, prefsC, err).GetPreferences(), string(notifpub.CategoryTeam), string(notifpub.ChannelInApp)) {
		t.Fatal("User C TEAM/in_app preference unexpectedly changed after User B update")
	}

	resetB, err := notifB.ResetPreferences(harness.BrowserContext(ctx, userB), &notificationsv1.ResetPreferencesRequest{
		Category: new(string(notifpub.CategoryTeam)),
	})
	if !findChannelEnabled(t, harness.Must(t, resetB, err).GetPreferences(), string(notifpub.CategoryTeam), string(notifpub.ChannelInApp)) {
		t.Fatal("User B TEAM/in_app preference did not reset to default enabled")
	}
}

func assertUnregisteredPathReturns404(t *testing.T, srv *httptest.Server, path string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+path, bytes.NewBufferString(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("Authorization", "Bearer bad")
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	body, _ := io.ReadAll(io.LimitReader(res.Body, 16<<10))
	_ = res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("route-before-authn POST %s with invalid Bearer: HTTP %d, want 404 (body=%s)", path, res.StatusCode, string(body))
	}
	var wireErr struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(body, &wireErr)
	if wireErr.Code == "unauthenticated" {
		t.Fatalf("route-before-authn POST %s leaked unauthenticated error: %s", path, string(body))
	}
}

func assertConnectJSONErrorDetail(t *testing.T, label string, body []byte, wantConnectCode, wantDetailCode string) {
	t.Helper()
	var wire struct {
		Code    string `json:"code"`
		Details []struct {
			Type  string `json:"type"`
			Value string `json:"value"`
		} `json:"details"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatalf("%s decode connect JSON error: %v (body=%s)", label, err, string(body))
	}
	if wire.Code != wantConnectCode {
		t.Fatalf("%s connect JSON code = %q, want %q (body=%s)", label, wire.Code, wantConnectCode, string(body))
	}
	for _, d := range wire.Details {
		raw, err := base64.RawStdEncoding.DecodeString(d.Value)
		if err != nil {
			continue
		}
		var detail commonv1.ErrorDetail
		if proto.Unmarshal(raw, &detail) == nil && detail.GetCode() == wantDetailCode {
			return
		}
	}
	t.Fatalf("%s connect JSON details missing %q (body=%s)", label, wantDetailCode, string(body))
}

func findChannelEnabled(t *testing.T, prefs []*notificationsv1.CategoryPreference, category, channel string) bool {
	t.Helper()
	for _, cat := range prefs {
		if cat.GetCategory() != category {
			continue
		}
		for _, ch := range cat.GetChannels() {
			if ch.GetChannel() == channel {
				return ch.GetEnabled()
			}
		}
	}
	t.Fatalf("notification preference (%s, %s) not found in %+v", category, channel, prefs)
	return false
}
