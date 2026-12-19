package integration_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http/cookiejar"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/iam"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type ossConcurrencyFixture struct {
	testDB     *dbtest.TestDatabase
	appPool    *db.Pool
	adminRW    *db.Pool
	adminRO    *db.Pool
	workerPool *db.Pool
	observer   *pgx.Conn
	mod        *iam.Module
	pubSrv     *rpckittest.EdgeServer
	mail       *lifecycleMailRecorder
	cookieName string
}

type ossTestClient struct {
	lifecycleBrowser
	cred iamv1connect.CredentialServiceClient
}

func newOSSConcurrencyFixture(t *testing.T, maxTeamsPerUser int) *ossConcurrencyFixture {
	t.Helper()
	dbtest.RequirePostgres(t)

	cluster := dbtest.StartCluster(t, dbtest.ClusterSpec{
		Migrate: migrateIAMOSSSchema,
	})
	testDB := cluster.NewDatabase(t)
	appPool := testDB.OpenRolePool(t, dbtest.RoleAppTenant, 8)
	adminRW := testDB.OpenRolePool(t, dbtest.RoleAdminRW, 8)
	adminRO := testDB.OpenRolePool(t, dbtest.RoleAdminRO, 4)
	workerPool := testDB.OpenRolePool(t, dbtest.RoleWorker, 4)

	observer, err := pgx.Connect(t.Context(), testDB.Superuser)
	okResult(t, err)
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		_ = observer.Close(cleanCtx)
	})

	cfg := iam.DefaultConfig()
	cfg.Tenancy.Mode = public.TenancyModeMulti
	cfg.Admission = iam.AdmissionConfig{
		OpenSignup:            true,
		AllowTeamInviteSignup: true,
	}
	if maxTeamsPerUser > 0 {
		cfg.MaxTeamsPerUser = maxTeamsPerUser
	}
	cfg.OTPPepper = config.NewSecret(uuid.NewV4().String())
	cfg.PublicRateLimitPerIP = 500

	mail := &lifecycleMailRecorder{}
	jobEnq := &jobstest.FakeEnqueuer{}
	pub := events.NewTxPublisher(jobEnq)

	mod := iam.New(cfg, iam.Dependencies{
		Pool:         appPool,
		GlobalReader: adminRO,
		SystemReader: workerPool,
		Events:       pub,
		Jobs:         jobEnq,
		Limiter:      redis.NewMemoryRateLimiter(),
		CursorSealer: iamtest.NewTestCursorSealer(),
		Extension: iamspi.Extension{
			Mailer: mail,
		},
	})

	cookieName := public.SessionCookieName(cfg.SessionCookieName, false)
	pubSrv := mountIAMTestServer(t, mod, cookieName)

	return &ossConcurrencyFixture{
		testDB:     testDB,
		appPool:    appPool,
		adminRW:    adminRW,
		adminRO:    adminRO,
		workerPool: workerPool,
		observer:   observer,
		mod:        mod,
		pubSrv:     pubSrv,
		mail:       mail,
		cookieName: cookieName,
	}
}

func newOSSTestClientWithJar(t *testing.T, srv *rpckittest.EdgeServer) ossTestClient {
	t.Helper()
	origin, err := url.Parse(srv.URL())
	okResult(t, err)
	jar, err := cookiejar.New(nil)
	okResult(t, err)
	httpCli := *srv.Client()
	httpCli.Jar = jar
	cli := rpckit.NewClient(&httpCli, srv.URL())
	return ossTestClient{
		auth:    iamv1connect.NewAuthServiceClient(cli),
		account: iamv1connect.NewAccountServiceClient(cli),
		team:    iamv1connect.NewTeamServiceClient(cli),
		origin:  origin,
		cred:    iamv1connect.NewCredentialServiceClient(cli),
	}
}

// waitForOSSBlockedByPID deterministically waits until another PG18 backend is waiting on blockerPID.
func waitForOSSBlockedByPID(t *testing.T, observer *pgx.Conn, blockerPID int32) {
	t.Helper()
	deadlineCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for {
		var blocked bool
		err := observer.QueryRow(deadlineCtx, `
			SELECT EXISTS (
				SELECT 1
				FROM pg_stat_activity
				WHERE pid <> $1
				  AND wait_event_type = 'Lock'
				  AND $1 = ANY(pg_blocking_pids(pid))
			)`, blockerPID).Scan(&blocked)
		if err != nil {
			t.Fatalf("query pg_blocking_pids(%d): %v", blockerPID, err)
		}
		if blocked {
			return
		}
		runtime.Gosched()
	}
}

func beginRawBlockerTx(t *testing.T, pool *db.Pool) (pgx.Tx, int32) {
	t.Helper()
	tx, err := pool.RawPool().Begin(t.Context())
	okResult(t, err)
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanCtx)
	})
	var pid int32
	okResult(t, tx.QueryRow(t.Context(), `SELECT pg_backend_pid()`).Scan(&pid))
	return tx, pid
}

func assertNoPGDeadlock(t *testing.T, err error) {
	t.Helper()
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == pgerrcode.DeadlockDetected {
		t.Fatalf("unexpected PostgreSQL 40P01 deadlock: %v", err)
	}
	if err != nil && strings.Contains(err.Error(), "deadlock detected") {
		t.Fatalf("unexpected PostgreSQL deadlock message: %v", err)
	}
}

func TestOSSAdminRevocationGrantsMigrationUpDownUpAndLeastPrivilege(t *testing.T) {
	f := newOSSConcurrencyFixture(t, 0)
	ctx := t.Context()

	// 1. Verify least-privilege column-scoped grants on role_admin_rw:
	// reading device_code_sha256 or deleting PATs must be denied by PostgreSQL privileges.
	var dummy []byte
	err := f.adminRW.RawPool().QueryRow(ctx, `SELECT device_code_sha256 FROM public.iam_device_authorizations LIMIT 1`).Scan(&dummy)
	dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)

	_, err = f.adminRW.RawPool().Exec(ctx, `DELETE FROM public.iam_personal_access_tokens WHERE false`)
	dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)

	// 2. Verify Down -> Up reversibility of the admin revocation grants migration on role_migrator.
	connCfg, err := pgx.ParseConfig(f.testDB.Migrator)
	okResult(t, err)
	sqlDB := stdlib.OpenDB(*connCfg)
	defer func() { _ = sqlDB.Close() }()

	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS, goose.WithAllowOutofOrder(true))
	okResult(t, err)

	sources := provider.ListSources()
	var prevVersion int64
	foundGrantsMigration := false
	for idx, src := range sources {
		if strings.Contains(src.Path, "iam_admin_revocation_grants") {
			foundGrantsMigration = true
			if idx > 0 {
				prevVersion = sources[idx-1].Version
			}
			break
		}
	}
	if !foundGrantsMigration {
		t.Fatalf("expected iam_admin_revocation_grants migration in sources, got %d sources", len(sources))
	}

	downResults, err := provider.DownTo(ctx, prevVersion)
	okResult(t, err)
	rolledBackGrants := false
	for _, res := range downResults {
		if res != nil && res.Source != nil && strings.Contains(res.Source.Path, "iam_admin_revocation_grants") {
			rolledBackGrants = true
			break
		}
	}
	if !rolledBackGrants {
		t.Fatalf("expected DownTo(%d) to roll back iam_admin_revocation_grants, got %+v", prevVersion, downResults)
	}

	// After DownTo, role_admin_rw must lose UPDATE on iam_personal_access_tokens and iam_device_authorizations.
	_, err = f.adminRW.RawPool().Exec(ctx, `UPDATE public.iam_personal_access_tokens SET revoked_at = now() WHERE false`)
	dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)
	_, err = f.adminRW.RawPool().Exec(ctx, `UPDATE public.iam_device_authorizations SET status = 'DENIED' WHERE false`)
	dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)

	// Re-apply Up and verify privileges are restored cleanly.
	upRes, err := provider.Up(ctx)
	okResult(t, err)
	if len(upRes) != len(downResults) {
		t.Fatalf("expected %d migrations re-applied on Up, got %d", len(downResults), len(upRes))
	}
	_, err = f.adminRW.RawPool().Exec(ctx, `UPDATE public.iam_personal_access_tokens SET revoked_at = now() WHERE false`)
	okResult(t, err)
	_, err = f.adminRW.RawPool().Exec(ctx, `UPDATE public.iam_device_authorizations SET status = 'DENIED' WHERE false`)
	okResult(t, err)
}

func TestOSSAdminMFAResetGrantsMigrationUpDownUpAndHostAdminReset(t *testing.T) {
	f := newOSSConcurrencyFixture(t, 0)
	ctx := t.Context()

	assertRoleAdminRWMFACredentialReadsDenied(t, f.adminRW)
	verifyAdminGrantsMigrationUpDownUp(t, f, "iam_admin_mfa_reset_grants", []string{
		`DELETE FROM public.iam_totp_factors WHERE false`,
		`DELETE FROM public.iam_passkey_credentials WHERE false`,
		`DELETE FROM public.iam_recovery_codes WHERE false`,
	})

	cli := newOSSTestClientWithJar(t, f.pubSrv)
	loginResp, _ := sendAndVerify(t, cli.lifecycleBrowser, f.mail, "admin-mfa-reset@example.com", "", f.cookieName)
	userID, err := public.ParseUserID(loginResp.GetUser().GetId())
	okResult(t, err)

	seedCustomerMFAFactorsForAdminReset(t, f.observer, userID.UUID())
	devStart, err := cli.auth.StartDeviceAuthorization(ctx, &iamv1.StartDeviceAuthorizationRequest{
		ClientName: "memoh-cli",
		Scopes:     []string{string(authctx.SelfRead)},
	})
	okResult(t, err)
	_, err = cli.auth.ApproveDeviceAuthorization(ctx, &iamv1.ApproveDeviceAuthorizationRequest{
		UserCode: devStart.GetUserCode(),
	})
	okResult(t, err)

	now := time.Now().UTC().Truncate(time.Microsecond)
	var resetOut public.MFAResetResult
	okResult(t, f.adminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var txErr error
		resetOut, txErr = f.mod.HostAdminAdapter().ResetUserMFATx(txCtx, tx, userID, now)
		return txErr
	}))
	want := public.MFAResetResult{
		TOTPRemoved:          true,
		PasskeysRemoved:      2,
		RecoveryCodesRevoked: 3,
		SessionsRevoked:      1,
	}
	if resetOut != want {
		t.Fatalf("HostAdminAdapter.ResetUserMFATx = %+v, want %+v", resetOut, want)
	}

	assertObserverCount(t, f.observer, `SELECT count(*) FROM public.iam_totp_factors WHERE user_id = $1`, userID.UUID(), 0)
	assertObserverCount(t, f.observer, `SELECT count(*) FROM public.iam_passkey_credentials WHERE user_id = $1`, userID.UUID(), 0)
	assertObserverCount(t, f.observer, `SELECT count(*) FROM public.iam_recovery_codes WHERE user_id = $1`, userID.UUID(), 0)
	assertObserverCount(t, f.observer, `SELECT count(*) FROM public.iam_sessions WHERE user_id = $1 AND revoked_at IS NULL`, userID.UUID(), 0)
	assertObserverCount(t, f.observer, `SELECT count(*) FROM public.iam_auth_security_events WHERE action = $1 AND target_id = $2`, shared.AuditMFAReset, userID.String(), 1)

	var revokedAt *time.Time
	okResult(t, f.observer.QueryRow(ctx, `SELECT credentials_revoked_at FROM public.iam_users WHERE id = $1`, userID.UUID()).Scan(&revokedAt))
	if revokedAt == nil || revokedAt.Before(now) {
		t.Fatalf("credentials_revoked_at = %v, want >= %v", revokedAt, now)
	}
	if _, err = cli.auth.PollDeviceToken(ctx, &iamv1.PollDeviceTokenRequest{DeviceCode: devStart.GetDeviceCode()}); err == nil {
		t.Fatal("expected PollDeviceToken to fail after ResetUserMFATx")
	}

	// Verify operator ResetUserMFAByEmail also deletes pending (unverified) TOTP rows under role_app_tenant.
	_, err = f.observer.Exec(ctx, `INSERT INTO public.iam_totp_factors (user_id, secret_ciphertext) VALUES ($1, $2)`, userID.UUID(), []byte("pending-ciphertext"))
	okResult(t, err)
	pendingOut, err := f.mod.ResetUserMFAByEmail(ctx, "admin-mfa-reset@example.com")
	okResult(t, err)
	if !pendingOut.TOTPRemoved || pendingOut.PasskeysRemoved != 0 || pendingOut.RecoveryCodesRevoked != 0 {
		t.Fatalf("ResetUserMFAByEmail(pending TOTP) = %+v, want TOTPRemoved=true only", pendingOut)
	}
	assertObserverCount(t, f.observer, `SELECT count(*) FROM public.iam_totp_factors WHERE user_id = $1`, userID.UUID(), 0)
}

func TestOSSAdminRecoveryGrantsMigrationUpDownUpAndHostAdminRecovery(t *testing.T) {
	f := newOSSConcurrencyFixture(t, 0)
	ctx := t.Context()

	assertRoleAdminRWRecoverySecretReadsAndMutationBoundsDenied(t, f.adminRW)
	verifyAdminGrantsMigrationUpDownUp(t, f, "iam_admin_recovery_grants", []string{
		`UPDATE public.iam_team_members SET role = 'ADMIN' WHERE false`,
		`UPDATE public.iam_email_change_requests SET status = 'CANCELED' WHERE false`,
		`UPDATE public.iam_otp_challenges SET expires_at = now() WHERE false`,
	})

	// 1. Seed owner + admin member on one team and execute ForceTransferTeamOwnershipTx under role_admin_rw.
	ownerCli := newOSSTestClientWithJar(t, f.pubSrv)
	ownerLogin, _ := sendAndVerify(t, ownerCli.lifecycleBrowser, f.mail, "force-owner@example.com", "", f.cookieName)
	ownerID, err := public.ParseUserID(ownerLogin.GetUser().GetId())
	okResult(t, err)
	teamStr := ownerLogin.GetTeams()[0].GetTeam().GetId()
	teamID, err := public.ParseTeamID(teamStr)
	okResult(t, err)

	adminCli := newOSSTestClientWithJar(t, f.pubSrv)
	adminLogin, _ := sendAndVerify(t, adminCli.lifecycleBrowser, f.mail, "force-admin@example.com", "", f.cookieName)
	adminID, err := public.ParseUserID(adminLogin.GetUser().GetId())
	okResult(t, err)

	_, err = ownerCli.team.CreateTeamInvitation(teamCtx(ctx, teamStr), &iamv1.CreateTeamInvitationRequest{
		Email: "force-admin@example.com",
		Role:  string(public.RoleAdmin),
	})
	okResult(t, err)
	_, err = adminCli.team.AcceptTeamInvitation(ctx, &iamv1.AcceptTeamInvitationRequest{
		Token: f.mail.lastInviteToken(),
	})
	okResult(t, err)

	now := time.Now().UTC().Truncate(time.Microsecond)
	var transferOut public.TeamOwnershipTransferResult
	okResult(t, f.adminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var txErr error
		transferOut, txErr = f.mod.HostAdminAdapter().ForceTransferTeamOwnershipTx(txCtx, tx, teamID, adminID, now)
		return txErr
	}))
	if transferOut.PreviousOwnerUserID != ownerID || transferOut.NewOwner.UserID != adminID || transferOut.NewOwner.Role != public.RoleOwner {
		t.Fatalf("HostAdminAdapter.ForceTransferTeamOwnershipTx = %+v", transferOut)
	}
	var oldRole, newRole string
	okResult(t, f.observer.QueryRow(ctx, `SELECT role FROM public.iam_team_members WHERE team_id = $1 AND user_id = $2`, teamID.UUID(), ownerID.UUID()).Scan(&oldRole))
	okResult(t, f.observer.QueryRow(ctx, `SELECT role FROM public.iam_team_members WHERE team_id = $1 AND user_id = $2`, teamID.UUID(), adminID.UUID()).Scan(&newRole))
	if oldRole != string(public.RoleAdmin) || newRole != string(public.RoleOwner) {
		t.Fatalf("roles after transfer = (old=%s, new=%s), want (ADMIN, OWNER)", oldRole, newRole)
	}
	assertObserverCount(t, f.observer, `SELECT count(*) FROM public.iam_auth_security_events WHERE action = $1 AND target_id = $2`, shared.AuditTeamTransferOwnershipForced, teamID.String(), 1)

	// Verify operator CLI path ForceTransferTeamOwnership resolves team by slug under role_app_tenant + FORCE RLS.
	backOut, err := f.mod.ForceTransferTeamOwnership(ctx, transferOut.Team.Slug, "force-owner@example.com")
	okResult(t, err)
	if backOut.PreviousOwnerUserID != adminID || backOut.NewOwner.UserID != ownerID || backOut.NewOwner.Role != public.RoleOwner {
		t.Fatalf("ForceTransferTeamOwnership(by slug) = %+v", backOut)
	}

	// 2. Seed pending email change + old/new OTP challenges + approved device grant + active session
	// and execute AdminChangeUserEmailTx under role_admin_rw.
	completeStepUp(t, adminCli.lifecycleBrowser, f.mail)
	_, err = adminCli.account.BeginEmailChange(ctx, &iamv1.BeginEmailChangeRequest{NewEmail: "pending-unused@example.com"})
	okResult(t, err)
	_, err = adminCli.auth.SendEmailOTP(ctx, &iamv1.SendEmailOTPRequest{Email: "force-admin@example.com"})
	okResult(t, err)
	_, err = adminCli.auth.SendEmailOTP(ctx, &iamv1.SendEmailOTPRequest{Email: "recovered-admin@example.com"})
	okResult(t, err)
	devStart, err := adminCli.auth.StartDeviceAuthorization(ctx, &iamv1.StartDeviceAuthorizationRequest{
		ClientName: "memoh-cli",
		Scopes:     []string{string(authctx.SelfRead)},
	})
	okResult(t, err)
	_, err = adminCli.auth.ApproveDeviceAuthorization(ctx, &iamv1.ApproveDeviceAuthorizationRequest{
		UserCode: devStart.GetUserCode(),
	})
	okResult(t, err)

	alertsBefore := len(f.mail.securityAlertSnapshot())
	emailChangeNow := time.Now().UTC().Truncate(time.Microsecond)
	var emailOut public.AdminEmailChangeResult
	okResult(t, f.adminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var txErr error
		emailOut, txErr = f.mod.HostAdminAdapter().AdminChangeUserEmailTx(txCtx, tx, adminID, "recovered-admin@example.com", emailChangeNow)
		return txErr
	}))
	if emailOut.PreviousEmailNormalized != "force-admin@example.com" ||
		emailOut.User.EmailNormalized != "recovered-admin@example.com" ||
		emailOut.PendingEmailChangesAborted != 1 ||
		emailOut.SessionsRevoked < 1 {
		t.Fatalf("HostAdminAdapter.AdminChangeUserEmailTx = %+v", emailOut)
	}
	assertObserverCount(t, f.observer, `SELECT count(*) FROM public.iam_email_change_requests WHERE user_id = $1 AND status = 'PENDING'`, adminID.UUID(), 0)
	assertObserverCount(t, f.observer, `SELECT count(*) FROM public.iam_otp_challenges WHERE email_normalized = $1 AND consumed_at IS NULL AND expires_at > $2`, "force-admin@example.com", emailChangeNow, 0)
	assertObserverCount(t, f.observer, `SELECT count(*) FROM public.iam_otp_challenges WHERE email_normalized = $1 AND consumed_at IS NULL AND expires_at > $2`, "recovered-admin@example.com", emailChangeNow, 0)
	assertObserverCount(t, f.observer, `SELECT count(*) FROM public.iam_sessions WHERE user_id = $1 AND revoked_at IS NULL`, adminID.UUID(), 0)
	assertObserverCount(t, f.observer, `SELECT count(*) FROM public.iam_device_authorizations WHERE approved_by_user_id = $1 AND status = 'APPROVED'`, adminID.UUID(), 0)
	assertObserverCount(t, f.observer, `SELECT count(*) FROM public.iam_auth_security_events WHERE action = $1 AND target_id = $2`, shared.AuditUserEmailAdminChanged, adminID.String(), 1)
	if _, pollErr := adminCli.auth.PollDeviceToken(ctx, &iamv1.PollDeviceTokenRequest{DeviceCode: devStart.GetDeviceCode()}); pollErr == nil {
		t.Fatal("expected PollDeviceToken to fail after AdminChangeUserEmailTx")
	}
	assertOldMailboxAdminEmailAlert(t, f.mail.securityAlertSnapshot()[alertsBefore:], "force-admin@example.com")
}

func assertOldMailboxAdminEmailAlert(t *testing.T, alerts []iamspi.SecurityAlertMail, oldEmail string) {
	t.Helper()
	for _, a := range alerts {
		if a.ToEmail == oldEmail && a.AlertKind == public.SecurityAlertEmailAdminChanged && a.NewEmailMasked != "" {
			return
		}
	}
	t.Fatalf("expected direct %s alert to old mailbox %q, got %+v", public.SecurityAlertEmailAdminChanged, oldEmail, alerts)
}

func TestOSSAdminEmailChangeAndVerifyEmailOTPLockOrderAndDeadlockHammerPG18(t *testing.T) {
	f := newOSSConcurrencyFixture(t, 0)
	verifyOTPLockOrderBarrierPG18(t, f)
	verifyAdminEmailChangeLockOrderBarrierPG18(t, f)
	hammerAdminEmailChangeVsVerifyOTPPG18(t, f)
}

func verifyOTPLockOrderBarrierPG18(t *testing.T, f *ossConcurrencyFixture) {
	t.Helper()
	ctx := t.Context()

	// Deterministic PG18 barrier: VerifyEmailOTP acquires LockAdmissionEmail(email) strictly BEFORE
	// locking iam_otp_challenges FOR UPDATE or iam_users FOR UPDATE.
	cli := newOSSTestClientWithJar(t, f.pubSrv)
	const oldEmail = "barrier-otp-old@example.com"
	loginResp, _ := sendAndVerify(t, cli.lifecycleBrowser, f.mail, oldEmail, "", f.cookieName)
	userID, err := public.ParseUserID(loginResp.GetUser().GetId())
	okResult(t, err)

	otpResp, err := cli.auth.SendEmailOTP(ctx, &iamv1.SendEmailOTPRequest{Email: oldEmail})
	okResult(t, err)
	otpCode := f.mail.lastCode()

	blocker, blockerPID := beginRawBlockerTx(t, f.adminRW)
	_, err = blocker.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('iam.admission:' || $1, 0))`, oldEmail)
	okResult(t, err)

	verifyErrCh := make(chan error, 1)
	go func() {
		_, callErr := cli.auth.VerifyEmailOTP(ctx, &iamv1.VerifyEmailOTPRequest{
			ChallengeId: otpResp.GetChallengeId(),
			Code:        otpCode,
			Email:       oldEmail,
		})
		verifyErrCh <- callErr
	}()

	waitForOSSBlockedByPID(t, f.observer, blockerPID)
	// Lock iam_users and expire iam_otp_challenges under role_admin_rw while VerifyEmailOTP waits on
	// LockAdmissionEmail: reversed OTP -> LockAdmissionEmail ordering would deadlock (40P01).
	var lockedID uuid.UUID
	okResult(t, blocker.QueryRow(ctx, `SELECT id FROM public.iam_users WHERE id = $1 FOR UPDATE`, userID.UUID()).Scan(&lockedID))
	_, err = blocker.Exec(ctx, `UPDATE public.iam_otp_challenges SET expires_at = now() - interval '1 second' WHERE email_normalized = $1 AND consumed_at IS NULL AND expires_at > now()`, oldEmail)
	okResult(t, err)
	okResult(t, blocker.Commit(ctx))

	verifyErr := <-verifyErrCh
	assertNoPGDeadlock(t, verifyErr)
	if verifyErr == nil {
		t.Fatal("expected VerifyEmailOTP to reject challenge expired while waiting on admission lock")
	}
}

func verifyAdminEmailChangeLockOrderBarrierPG18(t *testing.T, f *ossConcurrencyFixture) {
	t.Helper()
	ctx := t.Context()

	// Deterministic PG18 barrier: AdminChangeUserEmailTx acquires sorted LockAdmissionEmail(old, new)
	// strictly BEFORE LockCustomer or ExpireEmailOTPChallenges on either mailbox.
	cli := newOSSTestClientWithJar(t, f.pubSrv)
	const (
		oldEmail = "barrier-admin-z@example.com"
		newEmail = "barrier-admin-a@example.com"
	)
	loginResp, _ := sendAndVerify(t, cli.lifecycleBrowser, f.mail, oldEmail, "", f.cookieName)
	userID, err := public.ParseUserID(loginResp.GetUser().GetId())
	okResult(t, err)

	oldOTPResp, err := cli.auth.SendEmailOTP(ctx, &iamv1.SendEmailOTPRequest{Email: oldEmail})
	okResult(t, err)
	oldOTPID, err := public.ParseChallengeUUID(oldOTPResp.GetChallengeId())
	okResult(t, err)
	newOTPResp, err := cli.auth.SendEmailOTP(ctx, &iamv1.SendEmailOTPRequest{Email: newEmail})
	okResult(t, err)
	newOTPID, err := public.ParseChallengeUUID(newOTPResp.GetChallengeId())
	okResult(t, err)

	blocker, blockerPID := beginRawBlockerTx(t, f.appPool)
	_, err = blocker.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('iam.admission:' || $1, 0))`, oldEmail)
	okResult(t, err)

	changeErrCh := make(chan error, 1)
	now := time.Now().UTC().Truncate(time.Microsecond)
	go func() {
		changeErrCh <- f.adminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
			_, txErr := f.mod.HostAdminAdapter().AdminChangeUserEmailTx(txCtx, tx, userID, newEmail, now)
			return txErr
		})
	}()

	waitForOSSBlockedByPID(t, f.observer, blockerPID)
	// Lock iam_users and both OTP challenges while AdminChangeUserEmailTx waits on LockAdmissionEmail(oldEmail):
	// reversed LockCustomer/OTP -> LockAdmissionEmail ordering would deadlock (40P01).
	var lockedID uuid.UUID
	okResult(t, blocker.QueryRow(ctx, `SELECT id FROM public.iam_users WHERE id = $1 FOR UPDATE`, userID.UUID()).Scan(&lockedID))
	okResult(t, blocker.QueryRow(ctx, `SELECT id FROM public.iam_otp_challenges WHERE id = $1 FOR UPDATE`, oldOTPID).Scan(&lockedID))
	okResult(t, blocker.QueryRow(ctx, `SELECT id FROM public.iam_otp_challenges WHERE id = $1 FOR UPDATE`, newOTPID).Scan(&lockedID))
	okResult(t, blocker.Commit(ctx))

	changeErr := <-changeErrCh
	assertNoPGDeadlock(t, changeErr)
	okResult(t, changeErr)
	assertObserverCount(t, f.observer, `SELECT count(*) FROM public.iam_otp_challenges WHERE id IN ($1, $2) AND expires_at > $3`, oldOTPID, newOTPID, now, 0)
}

func hammerAdminEmailChangeVsVerifyOTPPG18(t *testing.T, f *ossConcurrencyFixture) {
	t.Helper()
	ctx := t.Context()

	for round := range 6 {
		oldEmail := fmt.Sprintf("hammer-email-old-%d@example.com", round)
		newEmail := fmt.Sprintf("hammer-email-new-%d@example.com", round)
		seedCli := newOSSTestClientWithJar(t, f.pubSrv)
		loginResp, _ := sendAndVerify(t, seedCli.lifecycleBrowser, f.mail, oldEmail, "", f.cookieName)
		userID, err := public.ParseUserID(loginResp.GetUser().GetId())
		okResult(t, err)

		oldCli := newOSSTestClientWithJar(t, f.pubSrv)
		oldOTPResp, err := oldCli.auth.SendEmailOTP(ctx, &iamv1.SendEmailOTPRequest{Email: oldEmail})
		okResult(t, err)
		oldOTPCode := f.mail.lastCode()

		newCli := newOSSTestClientWithJar(t, f.pubSrv)
		newOTPResp, err := newCli.auth.SendEmailOTP(ctx, &iamv1.SendEmailOTPRequest{Email: newEmail})
		okResult(t, err)
		newOTPCode := f.mail.lastCode()

		startCh := make(chan struct{})
		var (
			wg        sync.WaitGroup
			errAdmin  error
			errOldOTP error
			errNewOTP error
		)
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-startCh
			errAdmin = f.adminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
				_, txErr := f.mod.HostAdminAdapter().AdminChangeUserEmailTx(txCtx, tx, userID, newEmail, time.Now().UTC())
				return txErr
			})
		}()
		go func() {
			defer wg.Done()
			<-startCh
			_, errOldOTP = oldCli.auth.VerifyEmailOTP(ctx, &iamv1.VerifyEmailOTPRequest{
				ChallengeId: oldOTPResp.GetChallengeId(),
				Code:        oldOTPCode,
				Email:       oldEmail,
			})
		}()
		go func() {
			defer wg.Done()
			<-startCh
			_, errNewOTP = newCli.auth.VerifyEmailOTP(ctx, &iamv1.VerifyEmailOTPRequest{
				ChallengeId: newOTPResp.GetChallengeId(),
				Code:        newOTPCode,
				Email:       newEmail,
			})
		}()
		close(startCh)
		wg.Wait()

		assertNoPGDeadlock(t, errAdmin)
		assertNoPGDeadlock(t, errOldOTP)
		assertNoPGDeadlock(t, errNewOTP)

		var newEmailOwners int64
		okResult(t, f.observer.QueryRow(ctx, `SELECT count(*) FROM public.iam_users WHERE email_normalized = $1`, newEmail).Scan(&newEmailOwners))
		if newEmailOwners != 1 {
			t.Fatalf("round %d: expected exactly 1 owner of %s after race (errAdmin=%v, errNewOTP=%v), got %d", round, newEmail, errAdmin, errNewOTP, newEmailOwners)
		}
		if errAdmin != nil {
			_ = apperrtest.RequireError(t, errAdmin, apperr.KindConflict, public.CodeEmailUnavailable)
		}
	}
}

func assertRoleAdminRWRecoverySecretReadsAndMutationBoundsDenied(t *testing.T, adminRW *db.Pool) {
	t.Helper()
	ctx := t.Context()
	var secret []byte
	for _, query := range []string{
		`SELECT new_email_code_hmac FROM public.iam_email_change_requests LIMIT 1`,
		`SELECT cancel_token_sha256 FROM public.iam_email_change_requests LIMIT 1`,
		`SELECT code_hmac FROM public.iam_otp_challenges LIMIT 1`,
	} {
		err := adminRW.RawPool().QueryRow(ctx, query).Scan(&secret)
		dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)
	}
	for _, stmt := range []string{
		`DELETE FROM public.iam_team_members WHERE false`,
		`DELETE FROM public.iam_email_change_requests WHERE false`,
		`DELETE FROM public.iam_otp_challenges WHERE false`,
	} {
		_, err := adminRW.RawPool().Exec(ctx, stmt)
		dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)
	}
}

func verifyAdminGrantsMigrationUpDownUp(t *testing.T, f *ossConcurrencyFixture, migrationNeedle string, probeStatements []string) {
	t.Helper()
	ctx := t.Context()
	connCfg, err := pgx.ParseConfig(f.testDB.Migrator)
	okResult(t, err)
	sqlDB := stdlib.OpenDB(*connCfg)
	defer func() { _ = sqlDB.Close() }()

	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS, goose.WithAllowOutofOrder(true))
	okResult(t, err)

	sources := provider.ListSources()
	var prevVersion int64
	found := false
	for idx, src := range sources {
		if strings.Contains(src.Path, migrationNeedle) {
			found = true
			if idx > 0 {
				prevVersion = sources[idx-1].Version
			}
			break
		}
	}
	if !found {
		t.Fatalf("expected %s migration in sources, got %d sources", migrationNeedle, len(sources))
	}

	downResults, err := provider.DownTo(ctx, prevVersion)
	okResult(t, err)
	if len(downResults) == 0 {
		t.Fatalf("expected DownTo(%d) to roll back %s", prevVersion, migrationNeedle)
	}
	for _, stmt := range probeStatements {
		_, err = f.adminRW.RawPool().Exec(ctx, stmt)
		dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)
	}

	upRes, err := provider.Up(ctx)
	okResult(t, err)
	if len(upRes) != len(downResults) {
		t.Fatalf("expected %d migrations re-applied on Up, got %d", len(downResults), len(upRes))
	}
	for _, stmt := range probeStatements {
		_, err = f.adminRW.RawPool().Exec(ctx, stmt)
		okResult(t, err)
	}
}

func assertRoleAdminRWMFACredentialReadsDenied(t *testing.T, adminRW *db.Pool) {
	t.Helper()
	ctx := t.Context()
	var secret []byte
	for _, query := range []string{
		`SELECT secret_ciphertext FROM public.iam_totp_factors LIMIT 1`,
		`SELECT public_key FROM public.iam_passkey_credentials LIMIT 1`,
		`SELECT credential_id FROM public.iam_passkey_credentials LIMIT 1`,
		`SELECT code_hmac FROM public.iam_recovery_codes LIMIT 1`,
	} {
		err := adminRW.RawPool().QueryRow(ctx, query).Scan(&secret)
		dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)
	}
}

func seedCustomerMFAFactorsForAdminReset(t *testing.T, observer *pgx.Conn, userID uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC()
	_, err := observer.Exec(ctx, `INSERT INTO public.iam_totp_factors (user_id, secret_ciphertext, verified_at) VALUES ($1, $2, $3)`, userID, []byte("verified-totp-ct"), now.Add(-time.Hour))
	okResult(t, err)
	for i := range 2 {
		_, err = observer.Exec(ctx,
			`INSERT INTO public.iam_passkey_credentials (id, user_id, credential_id, public_key, nickname) VALUES ($1, $2, $3, $4, $5)`,
			uuid.NewV7(), userID, []byte(fmt.Sprintf("cred-reset-%d", i)), []byte(fmt.Sprintf("pk-reset-%d", i)), fmt.Sprintf("Key %d", i+1),
		)
		okResult(t, err)
	}
	_, err = observer.Exec(ctx,
		`INSERT INTO public.iam_recovery_codes (id, user_id, code_hmac, used_at) VALUES ($1, $2, $3, $4)`,
		uuid.NewV7(), userID, []byte("consumed-code-hmac"), now.Add(-30*time.Minute),
	)
	okResult(t, err)
	for i := range 3 {
		_, err = observer.Exec(ctx,
			`INSERT INTO public.iam_recovery_codes (id, user_id, code_hmac) VALUES ($1, $2, $3)`,
			uuid.NewV7(), userID, []byte(fmt.Sprintf("unused-code-hmac-%d", i)),
		)
		okResult(t, err)
	}
}

func assertObserverCount(t *testing.T, observer *pgx.Conn, query string, args ...any) {
	t.Helper()
	want, ok := args[len(args)-1].(int)
	if !ok {
		t.Fatalf("last argument to assertObserverCount must be int, got %T", args[len(args)-1])
	}
	var got int
	okResult(t, observer.QueryRow(t.Context(), query, args[:len(args)-1]...).Scan(&got))
	if got != want {
		t.Fatalf("query %q count = %d, want %d", query, got, want)
	}
}

func TestOSSUserSuspensionRevokesPATsAndDeviceGrantsUnderRoleAdminRW(t *testing.T) {
	f := newOSSConcurrencyFixture(t, 0)
	ctx := t.Context()

	cli := newOSSTestClientWithJar(t, f.pubSrv)
	loginResp, _ := sendAndVerify(t, cli.lifecycleBrowser, f.mail, "suspend-pat-dev@example.com", "", f.cookieName)
	userID, err := public.ParseUserID(loginResp.GetUser().GetId())
	okResult(t, err)

	// Mint a customer PAT.
	patResp, err := cli.cred.CreatePersonalAccessToken(ctx, &iamv1.CreatePersonalAccessTokenRequest{
		Name:   "cli-pat",
		Scopes: []string{string(authctx.SelfRead)},
	})
	okResult(t, err)
	rawPAT := patResp.GetRawToken()

	// Start and approve a CLI device grant.
	devStart1, err := cli.auth.StartDeviceAuthorization(ctx, &iamv1.StartDeviceAuthorizationRequest{
		ClientName: "memoh-cli",
		Scopes:     []string{string(authctx.SelfRead)},
	})
	okResult(t, err)
	_, err = cli.auth.ApproveDeviceAuthorization(ctx, &iamv1.ApproveDeviceAuthorizationRequest{
		UserCode: devStart1.GetUserCode(),
	})
	okResult(t, err)

	hostAdmin := f.mod.HostAdminAdapter()
	now := time.Now().UTC()

	// 1. RevokeUserSessionsTx under role_admin_rw cancels APPROVED device grants so polling cannot mint a PAT.
	okResult(t, f.adminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		revoked, revErr := hostAdmin.RevokeUserSessionsTx(txCtx, tx, userID, now)
		if revErr != nil || revoked != 1 {
			return fmt.Errorf("RevokeUserSessionsTx = (%d, %w), want (1, nil)", revoked, revErr)
		}
		return nil
	}))
	_, err = cli.auth.PollDeviceToken(ctx, &iamv1.PollDeviceTokenRequest{DeviceCode: devStart1.GetDeviceCode()})
	if err == nil {
		t.Fatal("expected PollDeviceToken to fail after RevokeUserSessionsTx")
	}

	// Re-authenticate, approve a second device grant, and verify SuspendUserTx revokes PAT + device grant permanently.
	_, _ = sendAndVerify(t, cli.lifecycleBrowser, f.mail, "suspend-pat-dev@example.com", "", f.cookieName)
	devStart2, err := cli.auth.StartDeviceAuthorization(ctx, &iamv1.StartDeviceAuthorizationRequest{
		ClientName: "memoh-cli",
		Scopes:     []string{string(authctx.SelfRead)},
	})
	okResult(t, err)
	_, err = cli.auth.ApproveDeviceAuthorization(ctx, &iamv1.ApproveDeviceAuthorizationRequest{
		UserCode: devStart2.GetUserCode(),
	})
	okResult(t, err)

	okResult(t, f.adminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		_, _, suspErr := hostAdmin.SuspendUserTx(txCtx, tx, userID, now.Add(time.Second))
		return suspErr
	}))

	// Both PAT and device grant must fail immediately.
	_, err = f.mod.CredentialResolver().ResolveCredential(ctx, public.CredentialRequest{
		Token: rawPAT,
		Kind:  authctx.CredentialPAT,
	})
	_ = apperrtest.RequireKind(t, err, apperr.KindUnauthenticated)
	_, err = cli.auth.PollDeviceToken(ctx, &iamv1.PollDeviceTokenRequest{DeviceCode: devStart2.GetDeviceCode()})
	if err == nil {
		t.Fatal("expected PollDeviceToken to fail after SuspendUserTx")
	}

	// After UnsuspendUserTx, previously revoked PAT MUST NOT resurrect!
	okResult(t, f.adminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		_, unsuspErr := hostAdmin.UnsuspendUserTx(txCtx, tx, userID, now.Add(2*time.Second))
		return unsuspErr
	}))
	_, err = f.mod.CredentialResolver().ResolveCredential(ctx, public.CredentialRequest{
		Token: rawPAT,
		Kind:  authctx.CredentialPAT,
	})
	_ = apperrtest.RequireKind(t, err, apperr.KindUnauthenticated)
}

func TestOSSInFlightPATCreateBlocksOnConcurrentSessionRevocationPG18(t *testing.T) {
	f := newOSSConcurrencyFixture(t, 0)
	ctx := t.Context()

	cli := newOSSTestClientWithJar(t, f.pubSrv)
	loginResp, sessionToken := sendAndVerify(t, cli.lifecycleBrowser, f.mail, "inflight-pat@example.com", "", f.cookieName)
	userID, err := public.ParseUserID(loginResp.GetUser().GetId())
	okResult(t, err)

	// Look up the live session ID from PostgreSQL using role_admin_rw (role_admin_ro cannot read iam_sessions).
	digest := crypto.SHA256Sum(sessionToken)
	var sessionID uuid.UUID
	okResult(t, f.adminRW.RawPool().QueryRow(ctx, `SELECT id FROM public.iam_sessions WHERE token_sha256 = $1`, digest[:]).Scan(&sessionID))

	// Hold FOR UPDATE on the session row: auth middleware plain SELECT passes, write tx blocks on LockCustomerSession.
	blocker, blockerPID := beginRawBlockerTx(t, f.adminRW)
	var lockedID uuid.UUID
	okResult(t, blocker.QueryRow(ctx, `SELECT id FROM public.iam_sessions WHERE id = $1 FOR UPDATE`, sessionID).Scan(&lockedID))

	errCh := make(chan error, 1)
	go func() {
		_, callErr := cli.cred.CreatePersonalAccessToken(ctx, &iamv1.CreatePersonalAccessTokenRequest{
			Name:   "after-logout-pat",
			Scopes: []string{string(authctx.SelfRead)},
		})
		errCh <- callErr
	}()

	waitForOSSBlockedByPID(t, f.observer, blockerPID)
	_, err = blocker.Exec(ctx, `UPDATE public.iam_sessions SET revoked_at = now() WHERE id = $1`, sessionID)
	okResult(t, err)
	okResult(t, blocker.Commit(ctx))

	inFlightErr := <-errCh
	if connect.CodeOf(inFlightErr) != connect.CodeUnauthenticated {
		t.Fatalf("expected CodeUnauthenticated for in-flight PAT create during session revocation, got %v", inFlightErr)
	}

	// Verify zero PAT rows were persisted for userID.
	var patCount int64
	okResult(t, f.adminRW.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_personal_access_tokens WHERE user_id = $1`, userID.UUID()).Scan(&patCount))
	if patCount != 0 {
		t.Fatalf("expected 0 PATs created after concurrent session revocation, got %d", patCount)
	}
}

func TestOSSCanonicalLockOrderingDeadlockFreedomQuotaAndEXPLAINPG18(t *testing.T) {
	f := newOSSConcurrencyFixture(t, 1)
	ctx := t.Context()

	// 1. TransferOwnership enforces MaxTeamsPerUser=1 in PG18.
	ownerCli := newOSSTestClientWithJar(t, f.pubSrv)
	ownerLogin, _ := sendAndVerify(t, ownerCli.lifecycleBrowser, f.mail, "quota-owner@example.com", "", f.cookieName)
	teamA := ownerLogin.GetTeams()[0].GetTeam().GetId()

	targetCli := newOSSTestClientWithJar(t, f.pubSrv)
	targetLogin, _ := sendAndVerify(t, targetCli.lifecycleBrowser, f.mail, "quota-target@example.com", "", f.cookieName)
	targetUserID := targetLogin.GetUser().GetId()

	// Invite target into Team A (target already owns 1 personal team, hitting MaxTeamsPerUser=1).
	_, err := ownerCli.team.CreateTeamInvitation(teamCtx(ctx, teamA), &iamv1.CreateTeamInvitationRequest{
		Email: "quota-target@example.com",
		Role:  string(public.RoleAdmin),
	})
	okResult(t, err)
	_, err = targetCli.team.AcceptTeamInvitation(ctx, &iamv1.AcceptTeamInvitationRequest{
		Token: f.mail.lastInviteToken(),
	})
	okResult(t, err)

	completeStepUp(t, ownerCli.lifecycleBrowser, f.mail)
	_, err = ownerCli.team.TransferTeamOwnership(teamCtx(ctx, teamA), &iamv1.TransferTeamOwnershipRequest{
		UserId: targetUserID,
	})
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("expected CodePermissionDenied when target is at MaxTeamsPerUser, got %v", err)
	}

	// 2. Deterministic PG18 barrier: TransferOwnership locks iam_users BEFORE iam_teams.
	// Holding FOR UPDATE on targetUser blocks TransferOwnership before it touches iam_teams,
	// so the blocker can immediately lock iam_teams (matching DeleteMyAccount/RespondTeamInvitation) with zero 40P01!
	targetUID, err := public.ParseUserID(targetUserID)
	okResult(t, err)
	teamAID, err := public.ParseTeamID(teamA)
	okResult(t, err)

	blocker, blockerPID := beginRawBlockerTx(t, f.adminRW)
	var lockedID uuid.UUID
	okResult(t, blocker.QueryRow(ctx, `SELECT id FROM public.iam_users WHERE id = $1 FOR UPDATE`, targetUID.UUID()).Scan(&lockedID))

	transferErrCh := make(chan error, 1)
	go func() {
		_, callErr := ownerCli.team.TransferTeamOwnership(teamCtx(ctx, teamA), &iamv1.TransferTeamOwnershipRequest{
			UserId: targetUserID,
		})
		transferErrCh <- callErr
	}()

	waitForOSSBlockedByPID(t, f.observer, blockerPID)
	// Lock iam_teams while TransferOwnership waits on iam_users: reversed teams -> users order would deadlock (40P01).
	_, err = blocker.Exec(ctx, `SELECT set_config('app.team_id', $1, true)`, teamAID.UUID().String())
	okResult(t, err)
	okResult(t, blocker.QueryRow(ctx, `SELECT id FROM public.iam_teams WHERE id = $1 FOR UPDATE`, teamAID.UUID()).Scan(&lockedID))
	okResult(t, blocker.Commit(ctx))

	transferErr := <-transferErrCh
	assertNoPGDeadlock(t, transferErr)

	// 3. Deterministic PG18 barrier: PollDeviceToken locks iam_users BEFORE iam_device_authorizations,
	// eliminating AB-BA deadlocks with DeleteMyAccount.
	devStart, err := ownerCli.auth.StartDeviceAuthorization(ctx, &iamv1.StartDeviceAuthorizationRequest{
		ClientName: "memoh-cli",
		Scopes:     []string{string(authctx.SelfRead)},
	})
	okResult(t, err)
	_, err = ownerCli.auth.ApproveDeviceAuthorization(ctx, &iamv1.ApproveDeviceAuthorizationRequest{
		UserCode: devStart.GetUserCode(),
	})
	okResult(t, err)
	ownerUID, err := public.ParseUserID(ownerLogin.GetUser().GetId())
	okResult(t, err)

	devBlocker, devBlockerPID := beginRawBlockerTx(t, f.appPool)
	okResult(t, devBlocker.QueryRow(ctx, `SELECT id FROM public.iam_users WHERE id = $1 FOR UPDATE`, ownerUID.UUID()).Scan(&lockedID))

	pollErrCh := make(chan error, 1)
	go func() {
		_, callErr := ownerCli.auth.PollDeviceToken(ctx, &iamv1.PollDeviceTokenRequest{
			DeviceCode: devStart.GetDeviceCode(),
		})
		pollErrCh <- callErr
	}()

	waitForOSSBlockedByPID(t, f.observer, devBlockerPID)
	// Delete device authorization row while PollDeviceToken waits on iam_users (exact DeleteMyAccount order).
	_, err = devBlocker.Exec(ctx, `DELETE FROM public.iam_device_authorizations WHERE approved_by_user_id = $1`, ownerUID.UUID())
	assertNoPGDeadlock(t, err)
	okResult(t, err)
	okResult(t, devBlocker.Commit(ctx))

	pollErr := <-pollErrCh
	assertNoPGDeadlock(t, pollErr)
	if pollErr == nil {
		t.Fatal("expected PollDeviceToken to fail after concurrent device authorization deletion")
	}

	// 4. Deterministic PG18 barrier: UnsuspendTeamTx share-locks owner iam_users BEFORE iam_teams,
	// preventing READ COMMITTED race with SuspendUserTx AND AB-BA deadlock with DeleteMyAccount.
	hostAdmin := f.mod.HostAdminAdapter()
	now := time.Now().UTC()
	okResult(t, f.adminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		_, _, suspErr := hostAdmin.SuspendTeamTx(txCtx, tx, teamAID, now)
		return suspErr
	}))

	unsuspBlocker, unsuspBlockerPID := beginRawBlockerTx(t, f.adminRW)
	okResult(t, unsuspBlocker.QueryRow(ctx, `SELECT id FROM public.iam_users WHERE id = $1 FOR UPDATE`, ownerUID.UUID()).Scan(&lockedID))

	unsuspErrCh := make(chan error, 1)
	go func() {
		unsuspErrCh <- f.adminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
			_, uErr := hostAdmin.UnsuspendTeamTx(txCtx, tx, teamAID, now.Add(time.Second))
			return uErr
		})
	}()

	waitForOSSBlockedByPID(t, f.observer, unsuspBlockerPID)
	// Lock iam_teams AND suspend the sole owner while UnsuspendTeamTx waits on LockCustomerForShare(owner).
	_, err = unsuspBlocker.Exec(ctx, `SELECT set_config('app.team_id', $1, true)`, teamAID.UUID().String())
	okResult(t, err)
	okResult(t, unsuspBlocker.QueryRow(ctx, `SELECT id FROM public.iam_teams WHERE id = $1 FOR UPDATE`, teamAID.UUID()).Scan(&lockedID))
	_, err = unsuspBlocker.Exec(ctx, `UPDATE public.iam_users SET status = 'SUSPENDED', updated_at = now() WHERE id = $1`, ownerUID.UUID())
	okResult(t, err)
	okResult(t, unsuspBlocker.Commit(ctx))

	unsuspErr := <-unsuspErrCh
	assertNoPGDeadlock(t, unsuspErr)
	_ = apperrtest.RequireError(t, unsuspErr, apperr.KindPrecondition, public.CodeTeamNoActiveOwner)

	// Verify team remained suspended in PostgreSQL.
	var suspendedAt *time.Time
	okResult(t, f.adminRO.RawPool().QueryRow(ctx, `SELECT suspended_at FROM public.iam_teams WHERE id = $1`, teamAID.UUID()).Scan(&suspendedAt))
	if suspendedAt == nil {
		t.Fatal("expected team to remain suspended when sole owner was suspended concurrently")
	}

	// 5. Simultaneous race hammer: TransferOwnership vs DeleteMyAccount (multi-round zero 40P01).
	fUnlimited := newOSSConcurrencyFixture(t, 10)
	for round := range 6 {
		aCli := newOSSTestClientWithJar(t, fUnlimited.pubSrv)
		aLogin, _ := sendAndVerify(t, aCli.lifecycleBrowser, fUnlimited.mail, fmt.Sprintf("race-a-%d@example.com", round), "", fUnlimited.cookieName)
		raceTeam := aLogin.GetTeams()[0].GetTeam().GetId()

		bCli := newOSSTestClientWithJar(t, fUnlimited.pubSrv)
		bEmail := fmt.Sprintf("race-b-%d@example.com", round)
		bLogin, _ := sendAndVerify(t, bCli.lifecycleBrowser, fUnlimited.mail, bEmail, "", fUnlimited.cookieName)
		bUserID := bLogin.GetUser().GetId()
		bPersonalTeam := bLogin.GetTeams()[0].GetTeam().GetId()

		// Schedule deletion of B's personal team so DeleteMyAccount can proceed cleanly.
		completeStepUp(t, bCli.lifecycleBrowser, fUnlimited.mail)
		_, err = bCli.team.ScheduleTeamDeletion(teamCtx(ctx, bPersonalTeam), &iamv1.ScheduleTeamDeletionRequest{})
		okResult(t, err)

		// Add B to A's team.
		_, err = aCli.team.CreateTeamInvitation(teamCtx(ctx, raceTeam), &iamv1.CreateTeamInvitationRequest{
			Email: bEmail,
			Role:  string(public.RoleAdmin),
		})
		okResult(t, err)
		_, err = bCli.team.AcceptTeamInvitation(ctx, &iamv1.AcceptTeamInvitationRequest{
			Token: fUnlimited.mail.lastInviteToken(),
		})
		okResult(t, err)
		completeStepUp(t, aCli.lifecycleBrowser, fUnlimited.mail)

		startCh := make(chan struct{})
		var (
			wg   sync.WaitGroup
			errA error
			errB error
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-startCh
			_, errA = aCli.team.TransferTeamOwnership(teamCtx(ctx, raceTeam), &iamv1.TransferTeamOwnershipRequest{
				UserId: bUserID,
			})
		}()
		go func() {
			defer wg.Done()
			<-startCh
			_, errB = bCli.account.DeleteMyAccount(ctx, &iamv1.DeleteMyAccountRequest{})
		}()
		close(startCh)
		wg.Wait()

		assertNoPGDeadlock(t, errA)
		assertNoPGDeadlock(t, errB)
	}

	// 6. Verify EXPLAIN index usage on all new OSS SQL queries under production roles.
	explainAdminTx, _ := beginRawBlockerTx(t, f.adminRW)
	defer func() { _ = explainAdminTx.Rollback(context.WithoutCancel(ctx)) }()
	_, err = explainAdminTx.Exec(ctx, `SET LOCAL enable_seqscan = off`)
	okResult(t, err)
	for name, q := range map[string]struct {
		sql  string
		args []any
	}{
		"LockCustomerForShare": {
			sql:  `EXPLAIN (COSTS OFF) SELECT id, status FROM public.iam_users WHERE id = $1 FOR SHARE`,
			args: []any{ownerUID.UUID()},
		},
		"RevokeAllUserPATs": {
			sql:  `EXPLAIN (COSTS OFF) UPDATE public.iam_personal_access_tokens SET revoked_at = $2 WHERE user_id = $1 AND revoked_at IS NULL RETURNING token_sha256`,
			args: []any{ownerUID.UUID(), now},
		},
		"CancelApprovedDeviceAuthorizationsByApprover": {
			sql:  `EXPLAIN (COSTS OFF) UPDATE public.iam_device_authorizations SET status = 'DENIED' WHERE approved_by_user_id = $1 AND status = 'APPROVED'`,
			args: []any{ownerUID.UUID()},
		},
	} {
		rows, expErr := explainAdminTx.Query(ctx, q.sql, q.args...)
		okResult(t, expErr)
		var lines []string
		for rows.Next() {
			var line string
			okResult(t, rows.Scan(&line))
			lines = append(lines, line)
		}
		rows.Close()
		okResult(t, rows.Err())
		plan := strings.Join(lines, "\n")
		if strings.Contains(plan, "Seq Scan") {
			t.Fatalf("%s unexpectedly used Seq Scan:\n%s", name, plan)
		}
	}

	explainAppTx, _ := beginRawBlockerTx(t, f.appPool)
	defer func() { _ = explainAppTx.Rollback(context.WithoutCancel(ctx)) }()
	_, err = explainAppTx.Exec(ctx, `SET LOCAL enable_seqscan = off`)
	okResult(t, err)
	probeDigest := crypto.SHA256Sum("probe")
	rows, expErr := explainAppTx.Query(
		ctx,
		`EXPLAIN (COSTS OFF) SELECT id, status, approved_by_user_id FROM public.iam_device_authorizations WHERE device_code_sha256 = $1`,
		probeDigest[:],
	)
	okResult(t, expErr)
	var devLines []string
	for rows.Next() {
		var line string
		okResult(t, rows.Scan(&line))
		devLines = append(devLines, line)
	}
	rows.Close()
	okResult(t, rows.Err())
	if strings.Contains(strings.Join(devLines, "\n"), "Seq Scan") {
		t.Fatalf("GetDeviceAuthorizationByHash unexpectedly used Seq Scan:\n%s", strings.Join(devLines, "\n"))
	}
}

func TestOSSRevokeOtherSessionsLockOrderDeadlockHammerAndStaleRejectionPG18(t *testing.T) {
	f := newOSSConcurrencyFixture(t, 0)
	ctx := t.Context()

	lookupSessionID := func(token string) uuid.UUID {
		t.Helper()
		digest := crypto.SHA256Sum(token)
		var sid uuid.UUID
		okResult(t, f.adminRW.RawPool().QueryRow(ctx, `SELECT id FROM public.iam_sessions WHERE token_sha256 = $1`, digest[:]).Scan(&sid))
		return sid
	}

	// 1. Deterministic PG18 barrier: RevokeOtherSessions acquires iam_users FOR UPDATE strictly BEFORE
	// iam_sessions, eliminating AB-BA deadlocks with SuspendUserTx/CreatePAT and rejecting concurrent suspension.
	cli1 := newOSSTestClientWithJar(t, f.pubSrv)
	cli2 := newOSSTestClientWithJar(t, f.pubSrv)
	login1, _ := sendAndVerify(t, cli1.lifecycleBrowser, f.mail, "rev-others-lock@example.com", "", f.cookieName)
	_, tok2 := sendAndVerify(t, cli2.lifecycleBrowser, f.mail, "rev-others-lock@example.com", "", f.cookieName)
	userID, err := public.ParseUserID(login1.GetUser().GetId())
	okResult(t, err)
	sess2ID := lookupSessionID(tok2)

	blocker, blockerPID := beginRawBlockerTx(t, f.adminRW)
	var lockedID uuid.UUID
	okResult(t, blocker.QueryRow(ctx, `SELECT id FROM public.iam_users WHERE id = $1 FOR UPDATE`, userID.UUID()).Scan(&lockedID))

	revErrCh := make(chan error, 1)
	go func() {
		_, callErr := cli1.account.RevokeOtherSessions(ctx, &iamv1.RevokeOtherSessionsRequest{})
		revErrCh <- callErr
	}()

	waitForOSSBlockedByPID(t, f.observer, blockerPID)
	// Mutate s2 and suspend user while RevokeOtherSessions waits on iam_users (exact SuspendUserTx order).
	// Reversed iam_sessions -> iam_users order would trigger PostgreSQL 40P01 deadlock here.
	_, err = blocker.Exec(ctx, `UPDATE public.iam_sessions SET revoked_at = now() WHERE id = $1`, sess2ID)
	assertNoPGDeadlock(t, err)
	okResult(t, err)
	_, err = blocker.Exec(ctx, `UPDATE public.iam_users SET status = 'SUSPENDED', updated_at = now() WHERE id = $1`, userID.UUID())
	okResult(t, err)
	okResult(t, blocker.Commit(ctx))

	revErr := <-revErrCh
	assertNoPGDeadlock(t, revErr)
	if connect.CodeOf(revErr) != connect.CodePermissionDenied {
		t.Fatalf("expected CodePermissionDenied when user suspended before RevokeOtherSessions, got %v", revErr)
	}
	var watermark *time.Time
	okResult(t, f.adminRO.RawPool().QueryRow(ctx, `SELECT credentials_revoked_at FROM public.iam_users WHERE id = $1`, userID.UUID()).Scan(&watermark))
	if watermark != nil {
		t.Fatalf("expected credentials_revoked_at to remain NULL after rejected RevokeOtherSessions, got %v", watermark)
	}

	// 2. Deterministic PG18 barrier: concurrent revocation of the caller session rejects in-flight
	// RevokeOtherSessions without revoking sibling sessions or advancing credentials_revoked_at.
	staleCli1 := newOSSTestClientWithJar(t, f.pubSrv)
	staleCli2 := newOSSTestClientWithJar(t, f.pubSrv)
	staleLogin, staleTok1 := sendAndVerify(t, staleCli1.lifecycleBrowser, f.mail, "rev-others-stale@example.com", "", f.cookieName)
	_, staleTok2 := sendAndVerify(t, staleCli2.lifecycleBrowser, f.mail, "rev-others-stale@example.com", "", f.cookieName)
	staleUID, err := public.ParseUserID(staleLogin.GetUser().GetId())
	okResult(t, err)
	staleSess1ID := lookupSessionID(staleTok1)
	staleSess2ID := lookupSessionID(staleTok2)

	sessBlocker, sessBlockerPID := beginRawBlockerTx(t, f.adminRW)
	okResult(t, sessBlocker.QueryRow(ctx, `SELECT id FROM public.iam_sessions WHERE id = $1 FOR UPDATE`, staleSess1ID).Scan(&lockedID))

	staleErrCh := make(chan error, 1)
	go func() {
		_, callErr := staleCli1.account.RevokeOtherSessions(ctx, &iamv1.RevokeOtherSessionsRequest{})
		staleErrCh <- callErr
	}()

	waitForOSSBlockedByPID(t, f.observer, sessBlockerPID)
	_, err = sessBlocker.Exec(ctx, `UPDATE public.iam_sessions SET revoked_at = now() WHERE id = $1`, staleSess1ID)
	okResult(t, err)
	okResult(t, sessBlocker.Commit(ctx))

	staleErr := <-staleErrCh
	assertNoPGDeadlock(t, staleErr)
	if connect.CodeOf(staleErr) != connect.CodeUnauthenticated {
		t.Fatalf("expected CodeUnauthenticated for in-flight RevokeOtherSessions after caller logout, got %v", staleErr)
	}
	var s2RevokedAt *time.Time
	okResult(t, f.adminRW.RawPool().QueryRow(ctx, `SELECT revoked_at FROM public.iam_sessions WHERE id = $1`, staleSess2ID).Scan(&s2RevokedAt))
	if s2RevokedAt != nil {
		t.Fatalf("expected sibling session s2 to remain live after rejected RevokeOtherSessions, got revoked_at=%v", s2RevokedAt)
	}
	okResult(t, f.adminRO.RawPool().QueryRow(ctx, `SELECT credentials_revoked_at FROM public.iam_users WHERE id = $1`, staleUID.UUID()).Scan(&watermark))
	if watermark != nil {
		t.Fatalf("expected credentials_revoked_at to remain NULL after stale caller rejection, got %v", watermark)
	}

	// 3. Concurrent PG18 deadlock hammer: RevokeOtherSessions vs SuspendUserTx and vs CreatePersonalAccessToken.
	hostAdmin := f.mod.HostAdminAdapter()
	for round := range 6 {
		email := fmt.Sprintf("hammer-susp-%d@example.com", round)
		b1 := newOSSTestClientWithJar(t, f.pubSrv)
		b2 := newOSSTestClientWithJar(t, f.pubSrv)
		lg, _ := sendAndVerify(t, b1.lifecycleBrowser, f.mail, email, "", f.cookieName)
		_, _ = sendAndVerify(t, b2.lifecycleBrowser, f.mail, email, "", f.cookieName)
		uid, parseErr := public.ParseUserID(lg.GetUser().GetId())
		okResult(t, parseErr)

		startCh := make(chan struct{})
		var (
			wg      sync.WaitGroup
			errRev  error
			errSusp error
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-startCh
			_, errRev = b1.account.RevokeOtherSessions(ctx, &iamv1.RevokeOtherSessionsRequest{})
		}()
		go func() {
			defer wg.Done()
			<-startCh
			errSusp = f.adminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
				_, _, sErr := hostAdmin.SuspendUserTx(txCtx, tx, uid, time.Now().UTC())
				return sErr
			})
		}()
		close(startCh)
		wg.Wait()

		assertNoPGDeadlock(t, errRev)
		assertNoPGDeadlock(t, errSusp)
		okResult(t, errSusp)
	}

	for round := range 6 {
		email := fmt.Sprintf("hammer-pat-%d@example.com", round)
		b1 := newOSSTestClientWithJar(t, f.pubSrv)
		b2 := newOSSTestClientWithJar(t, f.pubSrv)
		lg, _ := sendAndVerify(t, b1.lifecycleBrowser, f.mail, email, "", f.cookieName)
		_, _ = sendAndVerify(t, b2.lifecycleBrowser, f.mail, email, "", f.cookieName)
		uid, parseErr := public.ParseUserID(lg.GetUser().GetId())
		okResult(t, parseErr)

		startCh := make(chan struct{})
		var (
			wg     sync.WaitGroup
			errRev error
			errPAT error
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-startCh
			_, errRev = b1.account.RevokeOtherSessions(ctx, &iamv1.RevokeOtherSessionsRequest{})
		}()
		go func() {
			defer wg.Done()
			<-startCh
			_, errPAT = b2.cred.CreatePersonalAccessToken(ctx, &iamv1.CreatePersonalAccessTokenRequest{
				Name:   "race-pat",
				Scopes: []string{string(authctx.SelfRead)},
			})
		}()
		close(startCh)
		wg.Wait()

		assertNoPGDeadlock(t, errRev)
		assertNoPGDeadlock(t, errPAT)
		okResult(t, errRev)

		var liveSessions int64
		okResult(t, f.adminRW.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_sessions WHERE user_id = $1 AND revoked_at IS NULL`, uid.UUID()).Scan(&liveSessions))
		if liveSessions != 1 {
			t.Fatalf("round %d: expected exactly 1 live session (b1) after RevokeOtherSessions, got %d", round, liveSessions)
		}
	}
}

func TestOSSInvitationAndTeamKeyLockOrderFKDeadlockHammerAndStaleRejectionPG18(t *testing.T) {
	f := newOSSConcurrencyFixture(t, 10)
	ctx := t.Context()

	// 1. Deterministic PG18 barrier: CreateInvitation acquires iam_users FOR SHARE strictly BEFORE
	// iam_teams FOR UPDATE, preventing FK FOR KEY SHARE vs FOR UPDATE 40P01 deadlocks and suspended-actor commits.
	owner1 := newOSSTestClientWithJar(t, f.pubSrv)
	login1, _ := sendAndVerify(t, owner1.lifecycleBrowser, f.mail, "inv-lock-owner1@example.com", "", f.cookieName)
	owner1UID, err := public.ParseUserID(login1.GetUser().GetId())
	okResult(t, err)
	team1Str := login1.GetTeams()[0].GetTeam().GetId()
	team1ID, err := public.ParseTeamID(team1Str)
	okResult(t, err)

	blocker1, blocker1PID := beginRawBlockerTx(t, f.adminRW)
	var lockedID uuid.UUID
	okResult(t, blocker1.QueryRow(ctx, `SELECT id FROM public.iam_users WHERE id = $1 FOR UPDATE`, owner1UID.UUID()).Scan(&lockedID))

	invErrCh := make(chan error, 1)
	go func() {
		_, callErr := owner1.team.CreateTeamInvitation(teamCtx(ctx, team1Str), &iamv1.CreateTeamInvitationRequest{
			Email: "blocked-invitee@example.com",
			Role:  string(public.RoleMember),
		})
		invErrCh <- callErr
	}()

	waitForOSSBlockedByPID(t, f.observer, blocker1PID)
	// Lock iam_teams while CreateInvitation waits on iam_users: reversed teams -> users FK order would deadlock (40P01).
	_, err = blocker1.Exec(ctx, `SELECT set_config('app.team_id', $1, true)`, team1ID.UUID().String())
	okResult(t, err)
	okResult(t, blocker1.QueryRow(ctx, `SELECT id FROM public.iam_teams WHERE id = $1 FOR UPDATE`, team1ID.UUID()).Scan(&lockedID))
	_, err = blocker1.Exec(ctx, `UPDATE public.iam_users SET status = 'SUSPENDED', updated_at = now() WHERE id = $1`, owner1UID.UUID())
	okResult(t, err)
	okResult(t, blocker1.Commit(ctx))

	invErr := <-invErrCh
	assertNoPGDeadlock(t, invErr)
	if connect.CodeOf(invErr) != connect.CodePermissionDenied {
		t.Fatalf("expected CodePermissionDenied for CreateInvitation after concurrent actor suspension, got %v", invErr)
	}
	var invCount int64
	okResult(t, f.adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_team_invitations WHERE team_id = $1`, team1ID.UUID()).Scan(&invCount))
	if invCount != 0 {
		t.Fatalf("expected 0 invitations created by concurrently suspended actor, got %d", invCount)
	}

	// 2. Deterministic PG18 barrier: ResendInvitation rejects concurrent caller session revocation without rotating digest.
	owner2 := newOSSTestClientWithJar(t, f.pubSrv)
	login2, owner2Tok := sendAndVerify(t, owner2.lifecycleBrowser, f.mail, "inv-resend-stale@example.com", "", f.cookieName)
	team2Str := login2.GetTeams()[0].GetTeam().GetId()
	createdInv, err := owner2.team.CreateTeamInvitation(teamCtx(ctx, team2Str), &iamv1.CreateTeamInvitationRequest{
		Email: "resend-target@example.com",
		Role:  string(public.RoleMember),
	})
	okResult(t, err)
	inv2ID, err := public.ParseTeamInvitationUUID(createdInv.GetInvitation().GetId())
	okResult(t, err)
	var origHash []byte
	okResult(t, f.observer.QueryRow(ctx, `SELECT token_sha256 FROM public.iam_team_invitations WHERE id = $1`, inv2ID).Scan(&origHash))

	owner2Digest := crypto.SHA256Sum(owner2Tok)
	var owner2SessID uuid.UUID
	okResult(t, f.adminRW.RawPool().QueryRow(ctx, `SELECT id FROM public.iam_sessions WHERE token_sha256 = $1`, owner2Digest[:]).Scan(&owner2SessID))

	blocker2, blocker2PID := beginRawBlockerTx(t, f.adminRW)
	okResult(t, blocker2.QueryRow(ctx, `SELECT id FROM public.iam_sessions WHERE id = $1 FOR UPDATE`, owner2SessID).Scan(&lockedID))

	resendErrCh := make(chan error, 1)
	go func() {
		_, callErr := owner2.team.ResendTeamInvitation(teamCtx(ctx, team2Str), &iamv1.ResendTeamInvitationRequest{
			InvitationId: createdInv.GetInvitation().GetId(),
		})
		resendErrCh <- callErr
	}()

	waitForOSSBlockedByPID(t, f.observer, blocker2PID)
	_, err = blocker2.Exec(ctx, `UPDATE public.iam_sessions SET revoked_at = now() WHERE id = $1`, owner2SessID)
	okResult(t, err)
	okResult(t, blocker2.Commit(ctx))

	resendErr := <-resendErrCh
	assertNoPGDeadlock(t, resendErr)
	if connect.CodeOf(resendErr) != connect.CodeUnauthenticated {
		t.Fatalf("expected CodeUnauthenticated for in-flight ResendInvitation after caller logout, got %v", resendErr)
	}
	var afterHash []byte
	okResult(t, f.observer.QueryRow(ctx, `SELECT token_sha256 FROM public.iam_team_invitations WHERE id = $1`, inv2ID).Scan(&afterHash))
	if !bytes.Equal(origHash, afterHash) {
		t.Fatal("expected invitation token digest unchanged after rejected ResendInvitation")
	}

	// 3. Deterministic PG18 barrier: direct non-session CreateTeamAPIKey locks iam_users BEFORE iam_teams
	// (preventing FK iam_team_api_keys_created_by_user_id_fkey reverse lock order and suspended-actor commits).
	owner3 := newOSSTestClientWithJar(t, f.pubSrv)
	login3, _ := sendAndVerify(t, owner3.lifecycleBrowser, f.mail, "direct-teamkey-lock@example.com", "", f.cookieName)
	owner3UID, err := public.ParseUserID(login3.GetUser().GetId())
	okResult(t, err)
	team3Str := login3.GetTeams()[0].GetTeam().GetId()
	team3ID, err := public.ParseTeamID(team3Str)
	okResult(t, err)

	pgStore := store.New()
	repos := pgStore.Repositories()
	clock := shared.NewClock(nil)
	securityRec := shared.NewSecurityRecorder(repos.SecurityEvents, nil, nil, nil, clock)
	sessionHelper := shared.NewSessionHelper(f.appPool, repos, securityRec, nil, nil, clock, shared.CustomerSettings{})
	directCredSvc := credential.New(credential.Deps{
		Tx:          f.appPool,
		GlobalTx:    f.appPool,
		GlobalRead:  f.appPool,
		GlobalExec:  f.appPool,
		Teams:       repos.Teams,
		TeamMembers: repos.TeamMembers,
		SessionRepo: repos.Sessions,
		TeamAPIKeys: repos.TeamAPIKeys,
		PATs:        repos.PATs,
		Sessions:    sessionHelper,
		Security:    securityRec,
		Policy:      shared.NewPolicy(nil, public.EnvLive),
		Clock:       clock,
	})

	blocker3, blocker3PID := beginRawBlockerTx(t, f.adminRW)
	okResult(t, blocker3.QueryRow(ctx, `SELECT id FROM public.iam_users WHERE id = $1 FOR UPDATE`, owner3UID.UUID()).Scan(&lockedID))

	keyErrCh := make(chan error, 1)
	go func() {
		_, callErr := directCredSvc.CreateTeamAPIKey(ctx, public.CreateTeamAPIKeyInput{
			TeamID:  team3ID,
			ActorID: owner3UID,
			Name:    "direct-minted-key",
			Scopes:  []string{string(public.PermTeamRead)},
		})
		keyErrCh <- callErr
	}()

	waitForOSSBlockedByPID(t, f.observer, blocker3PID)
	_, err = blocker3.Exec(ctx, `SELECT set_config('app.team_id', $1, true)`, team3ID.UUID().String())
	okResult(t, err)
	okResult(t, blocker3.QueryRow(ctx, `SELECT id FROM public.iam_teams WHERE id = $1 FOR UPDATE`, team3ID.UUID()).Scan(&lockedID))
	_, err = blocker3.Exec(ctx, `UPDATE public.iam_users SET status = 'SUSPENDED', updated_at = now() WHERE id = $1`, owner3UID.UUID())
	okResult(t, err)
	okResult(t, blocker3.Commit(ctx))

	keyErr := <-keyErrCh
	assertNoPGDeadlock(t, keyErr)
	_ = apperrtest.RequireError(t, keyErr, apperr.KindUnauthenticated, public.CodeUserInactive)
	var keyCount int64
	okResult(t, f.adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_team_api_keys WHERE team_id = $1`, team3ID.UUID()).Scan(&keyCount))
	if keyCount != 0 {
		t.Fatalf("expected 0 team API keys created by concurrently suspended direct caller, got %d", keyCount)
	}

	// 4. Multi-round PG18 FK 40P01 deadlock hammer: CreateInvitation (session & PAT) vs CreateTeamAPIKey
	// (session RPC & direct non-session service call) and vs TransferOwnership.
	for round := range 6 {
		aCli := newOSSTestClientWithJar(t, f.pubSrv)
		aLogin, _ := sendAndVerify(t, aCli.lifecycleBrowser, f.mail, fmt.Sprintf("fk-hammer-a-%d@example.com", round), "", f.cookieName)
		aUID, parseErr := public.ParseUserID(aLogin.GetUser().GetId())
		okResult(t, parseErr)
		raceTeam := aLogin.GetTeams()[0].GetTeam().GetId()
		raceTeamID, parseErr := public.ParseTeamID(raceTeam)
		okResult(t, parseErr)

		bCli := newOSSTestClientWithJar(t, f.pubSrv)
		bEmail := fmt.Sprintf("fk-hammer-b-%d@example.com", round)
		bLogin, _ := sendAndVerify(t, bCli.lifecycleBrowser, f.mail, bEmail, "", f.cookieName)
		bUserID := bLogin.GetUser().GetId()

		_, err = aCli.team.CreateTeamInvitation(teamCtx(ctx, raceTeam), &iamv1.CreateTeamInvitationRequest{
			Email: bEmail,
			Role:  string(public.RoleAdmin),
		})
		okResult(t, err)
		_, err = bCli.team.AcceptTeamInvitation(ctx, &iamv1.AcceptTeamInvitationRequest{
			Token: f.mail.lastInviteToken(),
		})
		okResult(t, err)

		aPAT, patErr := aCli.cred.CreatePersonalAccessToken(ctx, &iamv1.CreatePersonalAccessTokenRequest{
			Name:   "fk-hammer-pat",
			Scopes: []string{string(authctx.SelfRead), string(public.PermTeamRead), string(public.PermInvitationManage)},
		})
		okResult(t, patErr)
		aPATCli := newOSSTestClientWithJar(t, f.pubSrv)
		completeStepUp(t, aCli.lifecycleBrowser, f.mail)

		startCh := make(chan struct{})
		var (
			wg          sync.WaitGroup
			errInv      error
			errKey      error
			errTransfer error
		)
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-startCh
			if round%2 == 0 {
				_, errInv = aCli.team.CreateTeamInvitation(teamCtx(ctx, raceTeam), &iamv1.CreateTeamInvitationRequest{
					Email: fmt.Sprintf("fk-guest-sess-%d@example.com", round),
					Role:  string(public.RoleMember),
				})
			} else {
				_, errInv = aPATCli.team.CreateTeamInvitation(patTeamCtx(ctx, aPAT.GetRawToken(), raceTeam), &iamv1.CreateTeamInvitationRequest{
					Email: fmt.Sprintf("fk-guest-pat-%d@example.com", round),
					Role:  string(public.RoleMember),
				})
			}
		}()
		go func() {
			defer wg.Done()
			<-startCh
			if round%2 == 0 {
				_, errKey = aCli.cred.CreateTeamAPIKey(teamCtx(ctx, raceTeam), &iamv1.CreateTeamAPIKeyRequest{
					Name:   fmt.Sprintf("fk-key-sess-%d", round),
					Scopes: []string{string(public.PermTeamRead)},
				})
			} else {
				_, errKey = directCredSvc.CreateTeamAPIKey(ctx, public.CreateTeamAPIKeyInput{
					TeamID:  raceTeamID,
					ActorID: aUID,
					Name:    fmt.Sprintf("fk-key-direct-%d", round),
					Scopes:  []string{string(public.PermTeamRead)},
				})
			}
		}()
		go func() {
			defer wg.Done()
			<-startCh
			_, errTransfer = aCli.team.TransferTeamOwnership(teamCtx(ctx, raceTeam), &iamv1.TransferTeamOwnershipRequest{
				UserId: bUserID,
			})
		}()
		close(startCh)
		wg.Wait()

		assertNoPGDeadlock(t, errInv)
		assertNoPGDeadlock(t, errKey)
		assertNoPGDeadlock(t, errTransfer)
	}
}
