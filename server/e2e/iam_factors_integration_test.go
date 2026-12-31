package e2e_test

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/jackc/pgx/v5"
	"github.com/pquerna/otp/totp"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const testWebAuthnOrigin = "http://localhost:3000"

func TestIAMFactorsPostgres18(t *testing.T) {
	app := harness.StartOSSApp(t, harness.WithMemoryMailer(), harness.WithWorker())
	pg := app.OpenMigrator(t)
	adminRO := app.Stack.DB.OpenRolePool(t, dbtest.RoleAdminRO, 2)

	t.Run("passkeys_step_up_and_anti_lockout", func(t *testing.T) {
		testPasskeys(t, app.Public, pg, adminRO, app.Mailer)
	})
	t.Run("TOTP_MFA_and_one_time_recovery", func(t *testing.T) {
		testTOTP(t, app.Public, pg, app.Deps.Redis, app.Mailer, app.Stack.API.IAM.OTPPepper.ExposeSecret())
	})
	t.Run("email_step_up_is_session_and_purpose_bound", func(t *testing.T) {
		testEmailStepUp(t, app.Public, pg, app.Mailer)
	})
}

func testPasskeys(t *testing.T, server *httptest.Server, pg *pgx.Conn, adminRO *db.Pool, mailer *harness.MemoryMailer) {
	t.Helper()
	ctx := t.Context()
	const email = "factors-passkeys@example.com"
	owner := harness.NewBrowser(t, server)
	other := harness.NewBrowser(t, server)
	uid := customerUserUUID(t, harness.LoginWithMailer(t, owner, mailer, email, "").GetUser())
	harness.LoginWithMailer(t, other, mailer, email, "")
	staleEmailProof := beginEmailStepUp(t, other, mailer, email)

	synced := newTestAuthenticator(t, true)
	begin, err := owner.BeginPasskeyRegistration(harness.BrowserContext(ctx, owner), &iamv1.BeginPasskeyRegistrationRequest{})
	creation := harness.Must(t, begin, err)
	register := &iamv1.FinishPasskeyRegistrationRequest{
		ChallengeId: creation.GetChallengeId(), Nickname: "Synced",
		CredentialCreationResponseJson: synced.registration(t, creation.GetOptionsJson(), testWebAuthnOrigin, 0),
	}
	_, err = other.FinishPasskeyRegistration(harness.BrowserContext(ctx, other), register)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodePasskeyInvalid)
	finCtx, finInfo := connect.NewClientContext(ctx)
	registered, err := owner.FinishPasskeyRegistration(harness.BrowserContext(finCtx, owner), register)
	regResp := harness.Must(t, registered, err)
	if finInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatal("FinishPasskeyRegistration did not disable caching for response carrying initial recovery codes")
	}
	key := regResp.GetPasskey()
	if !key.GetBackupEligible() || !key.GetBackupState() || key.GetNickname() != "Synced" {
		t.Fatal("registration did not persist passkey metadata")
	}
	if len(regResp.GetRecoveryCodes()) != 10 {
		t.Fatalf("first passkey registration returned %d recovery codes, want 10", len(regResp.GetRecoveryCodes()))
	}
	harness.AssertCount(t, pg.QueryRow(ctx, `SELECT count(*) FROM iam_recovery_codes WHERE user_id=$1 AND used_at IS NULL`, uid), 10)
	assertBrowserSession(t, pg, owner, "AAL2", true)
	harness.AssertCount(t, pg.QueryRow(ctx, `SELECT count(*) FROM iam_auth_security_events WHERE action='iam.passkey.register' AND target_id=$1`, key.GetId()), 1)
	admin := adminRO.RawPool()
	harness.AssertCount(t, admin.QueryRow(ctx, `SELECT count(*) FROM public.river_job WHERE kind=$1 AND args->>'event_type'=$2 AND args->>'subject'=$3 AND args->'payload'->>'alert_kind'=$4`, events.OutboxEventJobKind, iampub.EventSecurityAlertV1, uid, string(iampub.SecurityAlertPasskeyAdded)), 1)
	eventuallyCount(t, admin, `SELECT count(*) FROM notif_inbox_items WHERE recipient_user_id=$1 AND category='SECURITY'`, 1, uid)
	_, err = owner.FinishPasskeyRegistration(harness.BrowserContext(ctx, owner), register)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodePasskeyInvalid)
	_, err = other.VerifyStepUp(harness.BrowserContext(ctx, other), staleEmailProof)
	harness.AssertCode(t, err, connect.CodePermissionDenied, iampub.CodeStepUpRequired)
	_, err = other.BeginPasskeyRegistration(harness.BrowserContext(ctx, other), &iamv1.BeginPasskeyRegistrationRequest{})
	harness.AssertCode(t, err, connect.CodePermissionDenied, iampub.CodeStepUpRequired)

	device := newTestAuthenticator(t, false)
	deviceKey := registerTestPasskey(t, owner, device, 8, synced.credentialID)
	// Adding a second passkey preserves the existing unused recovery codes without replacing them.
	harness.AssertCount(t, pg.QueryRow(ctx, `SELECT count(*) FROM iam_recovery_codes WHERE user_id=$1 AND used_at IS NULL`, uid), 10)
	keyUUID, err := iampub.ParsePasskeyUUID(key.GetId())
	if err != nil {
		t.Fatalf("ParsePasskeyUUID(%q): %v", key.GetId(), err)
	}
	deviceKeyUUID, err := iampub.ParsePasskeyUUID(deviceKey.GetId())
	if err != nil {
		t.Fatalf("ParsePasskeyUUID(%q): %v", deviceKey.GetId(), err)
	}
	loginBrowser := harness.NewBrowser(t, server)
	// A backup-eligible authenticator can switch from a nonzero counter to zero.
	loginPasskey(t, pg, loginBrowser, synced, 3)
	loginPasskey(t, pg, loginBrowser, synced, 0)
	harness.AssertCount(t, pg.QueryRow(ctx, `SELECT count(*) FROM iam_passkey_credentials WHERE id=$1 AND backup_eligible AND last_used_at IS NOT NULL`, keyUUID), 1)

	unverified := *device
	unverified.flags &^= protocol.FlagUserVerified
	badProof := discoverableProof(t, loginBrowser, &unverified, testWebAuthnOrigin, 9)
	_, err = loginBrowser.FinishPasskeyLogin(harness.BrowserContext(ctx, loginBrowser), badProof)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodePasskeyInvalid)
	badOrigin := discoverableProof(t, loginBrowser, device, "https://other.example.com", 9)
	_, err = loginBrowser.FinishPasskeyLogin(harness.BrowserContext(ctx, loginBrowser), badOrigin)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodePasskeyInvalid)
	loginPasskey(t, pg, loginBrowser, device, 9)
	cloned := discoverableProof(t, loginBrowser, device, testWebAuthnOrigin, 8)
	_, err = loginBrowser.FinishPasskeyLogin(harness.BrowserContext(ctx, loginBrowser), cloned)
	harness.AssertCode(t, err, connect.CodePermissionDenied, iampub.CodePasskeyCloned)
	harness.AssertCount(t, pg.QueryRow(ctx, `SELECT count(*) FROM iam_passkey_credentials WHERE id=$1 AND sign_count=9`, deviceKeyUUID), 1)

	deleteKey := &iamv1.DeletePasskeyRequest{PasskeyId: deviceKey.GetId()}
	_, err = other.DeletePasskey(harness.BrowserContext(ctx, other), deleteKey)
	harness.AssertCode(t, err, connect.CodePermissionDenied, iampub.CodeStepUpRequired)
	step, err := other.BeginPasskeyStepUp(harness.BrowserContext(ctx, other), &iamv1.BeginPasskeyStepUpRequest{})
	stepOptions := harness.Must(t, step, err)
	proof := &iamv1.FinishPasskeyStepUpRequest{ChallengeId: stepOptions.GetChallengeId(), AssertionJson: synced.assertion(t, stepOptions.GetOptionsJson(), testWebAuthnOrigin, 0)}
	_, err = owner.FinishPasskeyStepUp(harness.BrowserContext(ctx, owner), proof)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodePasskeyInvalid)
	verified, err := other.FinishPasskeyStepUp(harness.BrowserContext(ctx, other), proof)
	harness.Must(t, verified, err)
	assertBrowserSession(t, pg, other, "AAL2", true)

	deleted, err := other.DeletePasskey(harness.BrowserContext(ctx, other), deleteKey)
	harness.Must(t, deleted, err)
	harness.AssertCount(t, admin.QueryRow(ctx, `SELECT count(*) FROM public.river_job WHERE kind=$1 AND args->>'event_type'=$2 AND args->>'subject'=$3 AND args->'payload'->>'alert_kind'=$4`, events.OutboxEventJobKind, iampub.EventSecurityAlertV1, uid, string(iampub.SecurityAlertPasskeyCloned)), 1)
	harness.AssertCount(t, admin.QueryRow(ctx, `SELECT count(*) FROM public.river_job WHERE kind=$1 AND args->>'event_type'=$2 AND args->>'subject'=$3 AND args->'payload'->>'alert_kind'=$4`, events.OutboxEventJobKind, iampub.EventSecurityAlertV1, uid, string(iampub.SecurityAlertPasskeyRemoved)), 1)
	// 2 passkeys added + 1 cloned passkey alert + 1 passkey removed = 4 security inbox notifications.
	eventuallyCount(t, admin, `SELECT count(*) FROM notif_inbox_items WHERE recipient_user_id=$1 AND category='SECURITY'`, 4, uid)
	harness.AssertCount(t, pg.QueryRow(ctx, `SELECT count(*) FROM iam_auth_security_events WHERE action='iam.passkey.delete' AND target_id=$1`, deviceKey.GetId()), 1)

	// Remove the email login path without touching the only remaining key.
	if _, execErr := pg.Exec(ctx, `UPDATE iam_users SET email='', email_normalized='' WHERE id=$1`, uid); execErr != nil {
		t.Fatal(execErr)
	}
	last := &iamv1.DeletePasskeyRequest{PasskeyId: key.GetId()}
	_, err = other.DeletePasskey(harness.BrowserContext(ctx, other), last)
	harness.AssertCode(t, err, connect.CodeFailedPrecondition, iampub.CodeAntiLockout)
	harness.AssertCount(t, pg.QueryRow(ctx, `SELECT count(*) FROM iam_passkey_credentials WHERE id=$1`, keyUUID), 1)
	if _, execErr := pg.Exec(ctx, `UPDATE iam_users SET email=$2, email_normalized=$2 WHERE id=$1`, uid, email); execErr != nil {
		t.Fatal(execErr)
	}
	// With Email OTP available, removing the last key is allowed and purges unused recovery codes.
	deleted, err = other.DeletePasskey(harness.BrowserContext(ctx, other), last)
	harness.Must(t, deleted, err)
	listed, err := other.ListPasskeys(harness.BrowserContext(ctx, other), &iamv1.ListPasskeysRequest{})
	if len(harness.Must(t, listed, err).GetItems()) != 0 {
		t.Fatal("passkey deletion did not remove the credential")
	}
	harness.AssertCount(t, pg.QueryRow(ctx, `SELECT count(*) FROM iam_recovery_codes WHERE user_id=$1 AND used_at IS NULL`, uid), 0)
}

func testTOTP(t *testing.T, server *httptest.Server, pg *pgx.Conn, rc *redis.Client, mailer *harness.MemoryMailer, pepper string) {
	t.Helper()
	ctx := t.Context()
	const email = "factors-totp@example.com"
	owner := harness.NewBrowser(t, server)
	uid := customerUserUUID(t, harness.LoginWithMailer(t, owner, mailer, email, "").GetUser())
	proofBeforeBinding := beginEmailStepUp(t, owner, mailer, email)
	assertBrowserSession(t, pg, owner, "AAL1", false)
	beginCtx, beginInfo := connect.NewClientContext(ctx)
	begin, err := owner.BeginTOTPEnrollment(harness.BrowserContext(beginCtx, owner), &iamv1.BeginTOTPEnrollmentRequest{})
	enrollment := harness.Must(t, begin, err)
	if beginInfo.ResponseHeader().Get("Cache-Control") != "no-store" || !strings.HasPrefix(enrollment.GetOtpauthUri(), "otpauth://totp/") {
		t.Fatal("TOTP enrollment did not return an uncached provisioning URI")
	}
	var ciphertext []byte
	if scanErr := pg.QueryRow(ctx, `SELECT secret_ciphertext FROM iam_totp_factors WHERE user_id=$1 AND verified_at IS NULL`, uid).Scan(&ciphertext); scanErr != nil {
		t.Fatal(scanErr)
	}
	secret := enrollment.GetSecretBase32()
	var env crypto.SealedEnvelope
	if secret == "" || bytes.Contains(ciphertext, []byte(secret)) || json.Unmarshal(ciphertext, &env) != nil || env.V != 1 || env.Kid == "" {
		t.Fatal("the secret is not encrypted in a versioned Keyring sealed envelope")
	}
	rawSealed, err := base64.StdEncoding.DecodeString(env.CT)
	if err != nil || len(rawSealed) != 12+len(secret)+16 {
		t.Fatal("the sealed envelope ciphertext does not contain nonce and authentication tag")
	}
	code := generateTestTOTP(t, secret, time.Now())
	confirmed, err := owner.ConfirmTOTPEnrollment(harness.BrowserContext(ctx, owner), &iamv1.ConfirmTOTPEnrollmentRequest{Code: code})
	codes := harness.Must(t, confirmed, err).GetRecoveryCodes()
	assertStoredRecoveryCodes(t, pg, uid, pepper, codes)
	assertBrowserSession(t, pg, owner, "AAL2", true)
	_, err = owner.VerifyStepUp(harness.BrowserContext(ctx, owner), proofBeforeBinding)
	harness.AssertCode(t, err, connect.CodePermissionDenied, iampub.CodeStepUpRequired)
	_, err = owner.ConfirmTOTPEnrollment(harness.BrowserContext(ctx, owner), &iamv1.ConfirmTOTPEnrollmentRequest{Code: code})
	harness.AssertCode(t, err, connect.CodeAlreadyExists, iampub.CodeTOTPAlreadyEnabled)

	recoveryBrowser := harness.NewBrowser(t, server)
	ticket := beginMFALogin(t, recoveryBrowser, mailer, email, []string{"totp", "recovery_code"})
	harness.AssertCount(t, pg.QueryRow(ctx, `SELECT count(*) FROM iam_sessions WHERE user_id=$1`, uid), 1)
	_, err = recoveryBrowser.VerifyMFAChallenge(harness.BrowserContext(ctx, recoveryBrowser), &iamv1.VerifyMFAChallengeRequest{MfaTicket: ticket, TotpCode: code})
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeMFAInvalid)
	digest := crypto.SHA256Sum(ticket)
	ticketHex := hex.EncodeToString(digest[:])
	rawRC, rawErr := rc.Raw(ctx)
	if rawErr != nil {
		t.Fatalf("rc.Raw: %v", rawErr)
	}
	if gotTries, triesErr := rawRC.Do(ctx, rawRC.B().Get().Key(rc.Key("iam:mfa:tries:"+ticketHex)).Build()).ToString(); triesErr != nil || gotTries != "1" {
		t.Fatalf("expected Redis MFA attempt count=1, got %q (err=%v)", gotTries, triesErr)
	}
	if exists, exErr := rawRC.Do(ctx, rawRC.B().Exists().Key(rc.Key("iam:mfa:ticket:v1:"+ticketHex)).Build()).AsInt64(); exErr != nil || exists != 1 {
		t.Fatalf("expected Redis MFA ticket still live after 1 failed attempt, exists=%d err=%v", exists, exErr)
	}
	formatted := strings.ToLower(strings.ReplaceAll(codes[0], "-", " "))
	recCtx, recInfo := connect.NewClientContext(ctx)
	recoverResp, err := recoveryBrowser.VerifyMFAChallenge(harness.BrowserContext(recCtx, recoveryBrowser), &iamv1.VerifyMFAChallengeRequest{MfaTicket: ticket, RecoveryCode: formatted})
	recOut := harness.Must(t, recoverResp, err)
	if recOut.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED || !recOut.GetUsedRecoveryCode() || recOut.GetRecoveryCodesRemaining() != 9 {
		t.Fatalf("valid recovery code did not complete login with remaining count: %+v", recOut)
	}
	assertBrowserLoginCookie(t, recInfo)
	assertBrowserSession(t, pg, recoveryBrowser, "AAL2", true)
	_, err = recoveryBrowser.VerifyMFAChallenge(harness.BrowserContext(ctx, recoveryBrowser), &iamv1.VerifyMFAChallengeRequest{MfaTicket: ticket, RecoveryCode: codes[1]})
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeMFAExpired)

	totpBrowser := harness.NewBrowser(t, server)
	totpTicket := beginMFALogin(t, totpBrowser, mailer, email, []string{"totp", "recovery_code"})
	_, err = totpBrowser.VerifyMFAChallenge(harness.BrowserContext(ctx, totpBrowser), &iamv1.VerifyMFAChallengeRequest{MfaTicket: totpTicket, RecoveryCode: codes[0]})
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeMFAInvalid)
	status, err := owner.GetMFAStatus(harness.BrowserContext(ctx, owner), &iamv1.GetMFAStatusRequest{})
	if state := harness.Must(t, status, err); !state.GetTotpEnabled() || state.GetRecoveryCodesRemaining() != 9 || state.LoginMfaEnabled == nil || !state.GetLoginMfaEnabled() {
		t.Fatal("MFA status did not report the consumed recovery code and active login MFA policy")
	}

	// Step up with a newly valid TOTP step, then verify cross-flow replay protection.
	digestOwner := browserSessionDigest(t, owner)
	if _, execErr := pg.Exec(ctx, `UPDATE iam_sessions SET step_up_verified_at=now()-interval '6 minutes' WHERE token_sha256=$1`, digestOwner); execErr != nil {
		t.Fatal(execErr)
	}
	_, err = owner.DisableTOTP(harness.BrowserContext(ctx, owner), &iamv1.DisableTOTPRequest{})
	harness.AssertCode(t, err, connect.CodePermissionDenied, iampub.CodeStepUpRequired)
	_, err = owner.RegenerateRecoveryCodes(harness.BrowserContext(ctx, owner), &iamv1.RegenerateRecoveryCodesRequest{})
	harness.AssertCode(t, err, connect.CodePermissionDenied, iampub.CodeStepUpRequired)
	proofTime := time.Now()
	// Use the current step if it already advanced; otherwise use the accepted +1 skew.
	var lastStep int64
	if scanErr := pg.QueryRow(ctx, `SELECT last_used_step FROM iam_totp_factors WHERE user_id=$1`, uid).Scan(&lastStep); scanErr != nil {
		t.Fatal(scanErr)
	}
	if proofTime.Unix()/30 <= lastStep {
		proofTime = proofTime.Add(30 * time.Second)
	}
	fresh := generateTestTOTP(t, secret, proofTime)
	totpCtx, totpInfo := connect.NewClientContext(ctx)
	totpResp, err := totpBrowser.VerifyMFAChallenge(harness.BrowserContext(totpCtx, totpBrowser), &iamv1.VerifyMFAChallengeRequest{MfaTicket: totpTicket, TotpCode: fresh})
	if harness.Must(t, totpResp, err).GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED {
		t.Fatal("valid TOTP did not complete login")
	}
	assertBrowserLoginCookie(t, totpInfo)
	assertBrowserSession(t, pg, totpBrowser, "AAL2", true)
	_, err = owner.VerifyStepUp(harness.BrowserContext(ctx, owner), &iamv1.VerifyStepUpRequest{TotpCode: fresh})
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeOTPInvalid)

	testPasskeyMFA(t, server, pg, mailer, recoveryBrowser, email)
	regenerated, err := recoveryBrowser.RegenerateRecoveryCodes(harness.BrowserContext(ctx, recoveryBrowser), &iamv1.RegenerateRecoveryCodesRequest{})
	assertStoredRecoveryCodes(t, pg, uid, pepper, harness.Must(t, regenerated, err).GetRecoveryCodes())
	disabled, err := recoveryBrowser.DisableTOTP(harness.BrowserContext(ctx, recoveryBrowser), &iamv1.DisableTOTPRequest{})
	harness.Must(t, disabled, err)
	harness.AssertCount(t, pg.QueryRow(ctx, `SELECT count(*) FROM iam_totp_factors WHERE user_id=$1`, uid), 0)
	// Passkey remains enrolled from testPasskeyMFA, so unused recovery codes are preserved until no strong factor remains.
	harness.AssertCount(t, pg.QueryRow(ctx, `SELECT count(*) FROM iam_recovery_codes WHERE user_id=$1 AND used_at IS NULL`, uid), 10)
}

func testPasskeyMFA(t *testing.T, server *httptest.Server, pg *pgx.Conn, mailer *harness.MemoryMailer, owner harness.Browser, email string) {
	t.Helper()
	ctx := t.Context()
	authenticator := newTestAuthenticator(t, true)
	registerTestPasskey(t, owner, authenticator, 0, nil)
	client := harness.NewBrowser(t, server)
	methods := []string{"totp", "passkey", "recovery_code"}
	ticket := beginMFALogin(t, client, mailer, email, methods)
	otherTicket := beginMFALogin(t, client, mailer, email, methods)
	begin, err := client.BeginPasskeyMFAChallenge(harness.BrowserContext(ctx, client), &iamv1.BeginPasskeyMFAChallengeRequest{MfaTicket: ticket})
	options := harness.Must(t, begin, err)
	assertion := authenticator.assertion(t, options.GetOptionsJson(), testWebAuthnOrigin, 0)
	proof := &iamv1.FinishPasskeyMFAChallengeRequest{MfaTicket: otherTicket, ChallengeId: options.GetChallengeId(), AssertionJson: assertion}
	_, err = client.FinishPasskeyMFAChallenge(harness.BrowserContext(ctx, client), proof)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeMFAInvalid)
	proof.MfaTicket = ticket
	verCtx, verInfo := connect.NewClientContext(ctx)
	verified, err := client.FinishPasskeyMFAChallenge(harness.BrowserContext(verCtx, client), proof)
	if harness.Must(t, verified, err).GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED {
		t.Fatal("valid passkey assertion did not complete MFA")
	}
	assertBrowserLoginCookie(t, verInfo)
	assertBrowserSession(t, pg, client, "AAL2", true)
	_, err = client.FinishPasskeyMFAChallenge(harness.BrowserContext(ctx, client), proof)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeMFAExpired)
	// With TOTP still enabled a discoverable passkey login satisfies MFA directly.
	loginPasskey(t, pg, harness.NewBrowser(t, server), authenticator, 0)
}

func testEmailStepUp(t *testing.T, server *httptest.Server, pg *pgx.Conn, mailer *harness.MemoryMailer) {
	t.Helper()
	ctx := t.Context()
	const email = "factors-email-stepup@example.com"
	owner := harness.NewBrowser(t, server)
	other := harness.NewBrowser(t, server)
	harness.LoginWithMailer(t, owner, mailer, email, "")
	harness.LoginWithMailer(t, other, mailer, email, "")
	if _, err := pg.Exec(ctx, `UPDATE iam_sessions SET created_at=now()-interval '16 minutes' WHERE token_sha256=$1`, browserSessionDigest(t, owner)); err != nil {
		t.Fatal(err)
	}
	_, err := owner.BeginPasskeyRegistration(harness.BrowserContext(ctx, owner), &iamv1.BeginPasskeyRegistrationRequest{})
	harness.AssertCode(t, err, connect.CodePermissionDenied, iampub.CodeStepUpRequired)
	proof := beginEmailStepUp(t, owner, mailer, email)
	_, err = other.VerifyStepUp(harness.BrowserContext(ctx, other), proof)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeOTPInvalid)
	_, err = owner.VerifyEmailOTP(harness.BrowserContext(ctx, owner), &iamv1.VerifyEmailOTPRequest{ChallengeId: proof.GetChallengeId(), Code: proof.GetOtpCode()})
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeOTPInvalid)
	verified, err := owner.VerifyStepUp(harness.BrowserContext(ctx, owner), proof)
	harness.Must(t, verified, err)
	assertBrowserSession(t, pg, owner, "AAL1", true)
	assertBrowserSession(t, pg, other, "AAL1", false)
	_, err = owner.VerifyStepUp(harness.BrowserContext(ctx, owner), proof)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodeOTPInvalid)
	begin, err := owner.BeginPasskeyRegistration(harness.BrowserContext(ctx, owner), &iamv1.BeginPasskeyRegistrationRequest{})
	harness.Must(t, begin, err)
}

func beginEmailStepUp(t *testing.T, browser harness.Browser, mailer *harness.MemoryMailer, email string) *iamv1.VerifyStepUpRequest {
	t.Helper()
	before := mailer.Count()
	resp, err := browser.BeginStepUp(harness.BrowserContext(t.Context(), browser), &iamv1.BeginStepUpRequest{})
	options := harness.Must(t, resp, err)
	if !slices.Equal(options.GetMethods(), []string{"email_otp"}) || options.GetChallengeId() == "" {
		t.Fatal("email OTP should be available without a strong factor")
	}
	captured := mailer.WaitAuthOTP(t, before, email)
	return &iamv1.VerifyStepUpRequest{ChallengeId: options.GetChallengeId(), OtpCode: captured.Code}
}

func beginMFALogin(t *testing.T, browser harness.Browser, mailer *harness.MemoryMailer, email string, methods []string) string {
	t.Helper()
	challenge := harness.ChallengeWithMailer(t, browser, mailer, email, "")
	callCtx, info := connect.NewClientContext(t.Context())
	resp, err := browser.VerifyEmailOTP(harness.BrowserContext(callCtx, browser), challenge)
	login := harness.Must(t, resp, err)
	if login.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_MFA_REQUIRED || login.GetUser() != nil || len(login.GetTenants()) != 0 || login.GetActiveTenantId() != "" {
		t.Fatalf("expected MFA_REQUIRED without account/tenant, got %+v", login)
	}
	cookies := harness.ResponseCookies(info)
	if len(cookies) != 1 || !cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].Value != login.GetMfaTicket() || iampub.IsSessionTokenShape(cookies[0].Value) {
		t.Fatalf("expected single secure HttpOnly MFA ticket cookie (no session cookie), got %+v", cookies)
	}
	jarCookies := browser.Cookies.Cookies(browser.Origin)
	if len(jarCookies) != 1 || jarCookies[0].Value != login.GetMfaTicket() {
		t.Fatalf("browser jar after MFA_REQUIRED = %+v, want only MFA ticket cookie", jarCookies)
	}
	if info.ResponseHeader().Get("Cache-Control") != "no-store" || !strings.HasPrefix(login.GetMfaTicket(), "mc_mfa_") || !slices.Equal(login.GetMfaMethods(), methods) {
		t.Fatal("OTP returned an invalid MFA gate")
	}
	return login.GetMfaTicket()
}

func registerTestPasskey(t *testing.T, owner harness.Browser, a *testAuthenticator, count uint32, excluded []byte) *iamv1.Passkey {
	t.Helper()
	resp, err := owner.BeginPasskeyRegistration(harness.BrowserContext(t.Context(), owner), &iamv1.BeginPasskeyRegistrationRequest{})
	opt := harness.Must(t, resp, err)
	if excluded != nil {
		var creation protocol.CredentialCreation
		if unmarshalErr := json.Unmarshal([]byte(opt.GetOptionsJson()), &creation); unmarshalErr != nil {
			t.Fatal(unmarshalErr)
		}
		if !slices.ContainsFunc(creation.Response.CredentialExcludeList, func(desc protocol.CredentialDescriptor) bool { return bytes.Equal(desc.CredentialID, excluded) }) {
			t.Fatal("existing key was not excluded from registration")
		}
	}
	reg, err := owner.FinishPasskeyRegistration(harness.BrowserContext(t.Context(), owner), &iamv1.FinishPasskeyRegistrationRequest{
		ChallengeId: opt.GetChallengeId(), CredentialCreationResponseJson: a.registration(t, opt.GetOptionsJson(), testWebAuthnOrigin, count),
	})
	out := harness.Must(t, reg, err)
	if excluded != nil && len(out.GetRecoveryCodes()) != 0 {
		t.Fatalf("subsequent passkey registration unexpectedly reissued %d recovery codes", len(out.GetRecoveryCodes()))
	}
	return out.GetPasskey()
}

func discoverableProof(t *testing.T, browser harness.Browser, a *testAuthenticator, origin string, count uint32) *iamv1.FinishPasskeyLoginRequest {
	t.Helper()
	resp, err := browser.BeginPasskeyLogin(harness.BrowserContext(t.Context(), browser), &iamv1.BeginPasskeyLoginRequest{})
	opt := harness.Must(t, resp, err)
	return &iamv1.FinishPasskeyLoginRequest{ChallengeId: opt.GetChallengeId(), CredentialAssertionResponseJson: a.assertion(t, opt.GetOptionsJson(), origin, count)}
}

func loginPasskey(t *testing.T, pg *pgx.Conn, browser harness.Browser, a *testAuthenticator, count uint32) {
	t.Helper()
	proof := discoverableProof(t, browser, a, testWebAuthnOrigin, count)
	callCtx, info := connect.NewClientContext(t.Context())
	resp, err := browser.FinishPasskeyLogin(harness.BrowserContext(callCtx, browser), proof)
	if login := harness.Must(t, resp, err); login.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED || login.GetActiveTenantId() == "" {
		t.Fatal("passkey did not directly authenticate the customer")
	}
	assertBrowserLoginCookie(t, info)
	assertBrowserSession(t, pg, browser, "AAL2", true)
	_, err = browser.FinishPasskeyLogin(harness.BrowserContext(t.Context(), browser), proof)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, iampub.CodePasskeyInvalid)
}

func assertStoredRecoveryCodes(t *testing.T, pg *pgx.Conn, uid, pepper string, codes []string) {
	t.Helper()
	format := regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{4}(?:-[0-9A-HJKMNP-TV-Z]{4}){3}$`)
	if len(codes) != 10 {
		t.Fatal("expected ten recovery codes")
	}
	seen := map[string]bool{}
	for _, code := range codes {
		if !format.MatchString(code) || seen[code] {
			t.Fatal("recovery code format or uniqueness is incorrect")
		}
		seen[code] = true
		digest := crypto.HMACSHA256([]byte(pepper), uid+"\x00"+strings.ReplaceAll(code, "-", ""))
		harness.AssertCount(t, pg.QueryRow(t.Context(), `SELECT count(*) FROM iam_recovery_codes WHERE user_id=$1 AND code_hmac=$2 AND used_at IS NULL`, uid, digest), 1)
	}
	harness.AssertCount(t, pg.QueryRow(t.Context(), `SELECT count(*) FROM iam_recovery_codes WHERE user_id=$1`, uid), 10)
}

func assertBrowserLoginCookie(t *testing.T, info *connect.CallInfo) {
	t.Helper()
	cookies := harness.ResponseCookies(info)
	var sessionCookies int
	for _, c := range cookies {
		if c.MaxAge < 0 && c.Value == "" && strings.HasSuffix(c.Name, "mfa_ticket") {
			continue
		}
		if !c.Secure || !c.HttpOnly || !iampub.IsSessionTokenShape(c.Value) {
			t.Fatalf("strong login emitted unexpected cookie %+v", c)
		}
		sessionCookies++
	}
	if sessionCookies != 1 || info.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("strong login did not issue an uncached secure session cookie (cookies=%+v)", cookies)
	}
}

func assertBrowserSession(t *testing.T, pg *pgx.Conn, browser harness.Browser, wantAAL string, wantStepUp bool) {
	t.Helper()
	var aal string
	var stepUp *time.Time
	if err := pg.QueryRow(t.Context(), `SELECT aal, step_up_verified_at FROM iam_sessions WHERE token_sha256=$1`, browserSessionDigest(t, browser)).Scan(&aal, &stepUp); err != nil {
		t.Fatal(err)
	}
	if aal != wantAAL || (stepUp != nil) != wantStepUp || (stepUp != nil && time.Since(*stepUp) > time.Minute) {
		t.Fatalf("session assurance = %s, verification = %v; expected %s, verification %v", aal, stepUp, wantAAL, wantStepUp)
	}
}

func browserSessionDigest(t *testing.T, browser harness.Browser) []byte {
	t.Helper()
	cookies := browser.Cookies.Cookies(browser.Origin)
	if len(cookies) != 1 {
		t.Fatal("expected one live session cookie in the browser")
	}
	digest := crypto.SHA256Sum(cookies[0].Value)
	return digest[:]
}

func customerUserUUID(t *testing.T, user *iamv1.User) string {
	t.Helper()
	id, err := iampub.ParseUserID(user.GetId())
	if err != nil {
		t.Fatal(err)
	}
	return id.UUID().String()
}

func generateTestTOTP(t *testing.T, secret string, at time.Time) string {
	t.Helper()
	code, err := totp.GenerateCode(secret, at)
	if err != nil {
		t.Fatal(err)
	}
	return code
}
