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
	"github.com/felinics/memoh/v2/server/kernel/pagination/paginationtest"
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
	mail       *iamtest.FakeOutboundMailer
	cookieName string
}

type ossTestClient struct {
	lifecycleBrowser
	cred iamv1connect.CredentialServiceClient
}

func newOSSConcurrencyFixture(t *testing.T, maxTenantsPerUser int) *ossConcurrencyFixture {
	t.Helper()
	dbtest.RequirePostgres(t)

	testDB := ossIAMCluster.NewDatabase(t)
	appPool := testDB.OpenRolePool(t, dbtest.RoleAppTenant, 8)
	adminRW := testDB.OpenRolePool(t, dbtest.RoleAdminRW, 8)
	adminRO := testDB.OpenRolePool(t, dbtest.RoleAdminRO, 4)
	workerPool := testDB.OpenRolePool(t, dbtest.RoleWorker, 4)

	observer := testDB.OpenSuperuser(t)

	cfg := iam.DefaultConfig()
	cfg.Tenancy.Mode = public.TenancyModeMulti
	cfg.Admission = iam.AdmissionConfig{
		OpenSignup:              true,
		AllowTenantInviteSignup: true,
	}
	if maxTenantsPerUser > 0 {
		cfg.MaxTenantsPerUser = maxTenantsPerUser
	}
	cfg.OTPPepper = config.NewSecret(uuid.NewV4().String())
	cfg.PublicRateLimitPerIP = 500

	mail := &iamtest.FakeOutboundMailer{}
	jobEnq := &jobstest.FakeEnqueuer{}
	pub := events.NewTxPublisher(jobEnq)

	mod := iam.New(cfg, iam.Dependencies{
		Pool:         appPool,
		GlobalReader: adminRO,
		SystemReader: workerPool,
		Events:       pub,
		Jobs:         jobEnq,
		Limiter:      redis.NewMemoryRateLimiter(),
		CursorSealer: paginationtest.NewSealer(),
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
		tenant:  iamv1connect.NewTenantServiceClient(cli),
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

func TestMemberPermissionAfterConcurrentRemovalPG(t *testing.T) {
	t.Parallel()
	h := newIAMServiceHarness(t)
	owner := h.seedUser()
	member := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "bob@example.com", "bob@example.com" })
	tid := h.seedTenant(owner.ID).ID
	h.seedMember(tid, owner.ID, public.RoleOwner, h.currentNow())
	h.seedMember(tid, member.ID, public.RoleMember, h.currentNow())
	actor := public.TenantActor{TenantID: tid, ActorID: member.ID}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	removal, pid := beginRawBlockerTx(t, h.appPool)
	_, err := removal.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tid.UUID().String())
	okResult(t, err)
	_, err = removal.Exec(ctx, `SELECT id FROM public.iam_tenants WHERE id = $1 FOR UPDATE`, tid.UUID())
	okResult(t, err)
	_, err = removal.Exec(ctx, `DELETE FROM public.iam_tenant_members WHERE tenant_id = $1 AND user_id = $2`, tid.UUID(), member.ID.UUID())
	okResult(t, err)

	// Preflight still sees the member. The locked check must see the removal.
	okResult(t, h.appPool.WithinTenantRead(ctx, tid.UUID(), func(c context.Context, r db.Reader) error {
		before, readErr := h.tenantSvc.HasMemberPermissionTx(c, r, actor, public.PermTenantRead)
		if readErr == nil && !before {
			return errors.New("preflight did not see the original membership")
		}
		return readErr
	}))
	var allowed bool
	done := make(chan error, 1)
	go func() {
		done <- h.appPool.WithinTenantTx(ctx, tid.UUID(), &db.TxOptions{IsoLevel: db.IsoReadCommitted}, func(c context.Context, tx db.Tx) error {
			var lockErr error
			allowed, lockErr = h.tenantSvc.LockMemberForPermissionTx(c, tx, actor, public.PermTenantRead)
			return lockErr
		})
	}()
	waitForOSSBlockedByPID(t, h.observer, pid)
	okResult(t, removal.Commit(ctx))
	okResult(t, <-done)
	if allowed {
		t.Fatal("the locked check accepted a member removed while it waited")
	}
}

func TestOSSAdminRevocationGrantsMigrationUpDownUpAndLeastPrivilege(t *testing.T) {
	t.Parallel()
	f := newOSSConcurrencyFixture(t, 0)
	ctx := t.Context()

	// 1. Verify least-privilege column-scoped grants on role_admin_rw:
	// reading device_code_sha256 or deleting PATs must be denied by PostgreSQL privileges.
	var dummy []byte
	err := f.adminRW.RawPool().QueryRow(ctx, `SELECT device_code_sha256 FROM public.iam_device_authorizations LIMIT 1`).Scan(&dummy)
	dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)

	_, err = f.adminRW.RawPool().Exec(ctx, `DELETE FROM public.iam_personal_access_tokens WHERE false`)
	dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)

	// 2. Verify Down -> Up reversibility of iam_core on role_migrator and confirm all folded
	// role_admin_rw privileges and clean iam_email_change_requests columns are restored intact.
	connCfg, err := pgx.ParseConfig(f.testDB.Migrator)
	okResult(t, err)
	sqlDB := stdlib.OpenDB(*connCfg)
	defer func() { _ = sqlDB.Close() }()

	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS, goose.WithAllowOutofOrder(true))
	okResult(t, err)

	sources := provider.ListSources()
	var prevVersion int64
	foundCoreMigration := false
	for idx, src := range sources {
		if strings.Contains(src.Path, "iam_core") {
			foundCoreMigration = true
			if idx > 0 {
				prevVersion = sources[idx-1].Version
			}
			break
		}
	}
	if !foundCoreMigration {
		t.Fatalf("expected iam_core migration in sources, got %d sources", len(sources))
	}

	downResults, err := provider.DownTo(ctx, prevVersion)
	okResult(t, err)
	rolledBackCore := false
	for _, res := range downResults {
		if res != nil && res.Source != nil && strings.Contains(res.Source.Path, "iam_core") {
			rolledBackCore = true
			break
		}
	}
	if !rolledBackCore {
		t.Fatalf("expected DownTo(%d) to roll back iam_core, got %+v", prevVersion, downResults)
	}
	var regclass *string
	okResult(t, sqlDB.QueryRowContext(ctx, `SELECT to_regclass('public.iam_users')`).Scan(&regclass))
	if regclass != nil {
		t.Fatalf("expected public.iam_users to be dropped after DownTo(%d), got %q", prevVersion, *regclass)
	}

	// Re-apply Up and verify all folded role_admin_rw privileges and least-privilege bounds hold cleanly.
	upRes, err := provider.Up(ctx)
	okResult(t, err)
	if len(upRes) != len(downResults) {
		t.Fatalf("expected %d migrations re-applied on Up, got %d", len(downResults), len(upRes))
	}
	assertAdminRWStatementsAllowed(t, f.adminRW, []string{
		`UPDATE public.iam_personal_access_tokens SET revoked_at = now() WHERE false`,
		`UPDATE public.iam_device_authorizations SET status = 'DENIED' WHERE false`,
		`DELETE FROM public.iam_totp_factors WHERE false`,
		`DELETE FROM public.iam_passkey_credentials WHERE false`,
		`DELETE FROM public.iam_recovery_codes WHERE false`,
		`UPDATE public.iam_tenant_members SET role = 'ADMIN' WHERE false`,
		`UPDATE public.iam_email_change_requests SET status = 'CANCELED' WHERE false`,
		`UPDATE public.iam_otp_challenges SET expires_at = now() WHERE false`,
	})
	err = f.adminRW.RawPool().QueryRow(ctx, `SELECT device_code_sha256 FROM public.iam_device_authorizations LIMIT 1`).Scan(&dummy)
	dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)
	_, err = f.adminRW.RawPool().Exec(ctx, `DELETE FROM public.iam_personal_access_tokens WHERE false`)
	dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)
	assertRoleAdminRWMFACredentialReadsDenied(t, f.adminRW)
	assertRoleAdminRWRecoverySecretReadsAndMutationBoundsDenied(t, f.adminRW)

	var obsoleteEmailChangeCols int
	okResult(t, f.observer.QueryRow(ctx, `
		SELECT count(*)
		FROM information_schema.columns
		WHERE table_schema = 'public'
		  AND table_name = 'iam_email_change_requests'
		  AND column_name IN (
			'requires_old_email_confirm',
			'old_email_code_hmac',
			'old_email_confirmed_at',
			'new_email_confirmed_at'
		  )`).Scan(&obsoleteEmailChangeCols))
	if obsoleteEmailChangeCols != 0 {
		t.Fatalf("expected 0 obsolete dual-code columns on public.iam_email_change_requests, got %d", obsoleteEmailChangeCols)
	}
	var magicTokenIdx *string
	okResult(t, sqlDB.QueryRowContext(ctx, `SELECT to_regclass('public.idx_iam_otp_challenges_magic_token')`).Scan(&magicTokenIdx))
	if magicTokenIdx == nil {
		t.Fatal("expected public.idx_iam_otp_challenges_magic_token to be restored after DownTo -> Up")
	}
}

func TestOSSAdminMFAResetGrantsMigrationUpDownUpAndHostAdminReset(t *testing.T) {
	t.Parallel()
	f := newOSSConcurrencyFixture(t, 0)
	ctx := t.Context()

	assertRoleAdminRWMFACredentialReadsDenied(t, f.adminRW)
	assertAdminRWStatementsAllowed(t, f.adminRW, []string{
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
	t.Parallel()
	f := newOSSConcurrencyFixture(t, 0)
	ctx := t.Context()

	assertRoleAdminRWRecoverySecretReadsAndMutationBoundsDenied(t, f.adminRW)
	assertAdminRWStatementsAllowed(t, f.adminRW, []string{
		`UPDATE public.iam_tenant_members SET role = 'ADMIN' WHERE false`,
		`UPDATE public.iam_email_change_requests SET status = 'CANCELED' WHERE false`,
		`UPDATE public.iam_otp_challenges SET expires_at = now() WHERE false`,
	})

	// 1. Seed owner + admin member on one tenant and execute ForceTransferTenantOwnershipTx under role_admin_rw.
	ownerCli := newOSSTestClientWithJar(t, f.pubSrv)
	ownerLogin, _ := sendAndVerify(t, ownerCli.lifecycleBrowser, f.mail, "force-owner@example.com", "", f.cookieName)
	ownerID, err := public.ParseUserID(ownerLogin.GetUser().GetId())
	okResult(t, err)
	tenantStr := ownerLogin.GetTenants()[0].GetTenant().GetId()
	tenantID, err := public.ParseTenantID(tenantStr)
	okResult(t, err)

	adminCli := newOSSTestClientWithJar(t, f.pubSrv)
	adminLogin, _ := sendAndVerify(t, adminCli.lifecycleBrowser, f.mail, "force-admin@example.com", "", f.cookieName)
	adminID, err := public.ParseUserID(adminLogin.GetUser().GetId())
	okResult(t, err)

	_, err = ownerCli.tenant.CreateTenantInvitation(tenantCtx(ctx, tenantStr), &iamv1.CreateTenantInvitationRequest{
		Email: "force-admin@example.com",
		Role:  string(public.RoleAdmin),
	})
	okResult(t, err)
	_, err = adminCli.tenant.AcceptTenantInvitation(ctx, &iamv1.AcceptTenantInvitationRequest{
		Token: lastInviteToken(f.mail),
	})
	okResult(t, err)

	now := time.Now().UTC().Truncate(time.Microsecond)
	var transferOut public.TenantOwnershipTransferResult
	okResult(t, f.adminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var txErr error
		transferOut, txErr = f.mod.HostAdminAdapter().ForceTransferTenantOwnershipTx(txCtx, tx, tenantID, adminID, now)
		return txErr
	}))
	if transferOut.PreviousOwnerUserID != ownerID || transferOut.NewOwner.UserID != adminID || transferOut.NewOwner.Role != public.RoleOwner {
		t.Fatalf("HostAdminAdapter.ForceTransferTenantOwnershipTx = %+v", transferOut)
	}
	var oldRole, newRole string
	okResult(t, f.observer.QueryRow(ctx, `SELECT role FROM public.iam_tenant_members WHERE tenant_id = $1 AND user_id = $2`, tenantID.UUID(), ownerID.UUID()).Scan(&oldRole))
	okResult(t, f.observer.QueryRow(ctx, `SELECT role FROM public.iam_tenant_members WHERE tenant_id = $1 AND user_id = $2`, tenantID.UUID(), adminID.UUID()).Scan(&newRole))
	if oldRole != string(public.RoleAdmin) || newRole != string(public.RoleOwner) {
		t.Fatalf("roles after transfer = (old=%s, new=%s), want (ADMIN, OWNER)", oldRole, newRole)
	}
	assertObserverCount(t, f.observer, `SELECT count(*) FROM public.iam_auth_security_events WHERE action = $1 AND target_id = $2`, shared.AuditTenantTransferOwnershipForced, tenantID.String(), 1)

	// Verify operator CLI path ForceTransferTenantOwnership resolves tenant by slug under role_app_tenant + FORCE RLS.
	backOut, err := f.mod.ForceTransferTenantOwnership(ctx, transferOut.Tenant.Slug, "force-owner@example.com")
	okResult(t, err)
	if backOut.PreviousOwnerUserID != adminID || backOut.NewOwner.UserID != ownerID || backOut.NewOwner.Role != public.RoleOwner {
		t.Fatalf("ForceTransferTenantOwnership(by slug) = %+v", backOut)
	}

	// 2. Seed pending email change + old/new OTP challenges + approved device grant + active session
	// and execute ChangeUserEmailTx under role_admin_rw.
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

	alertsBefore := len(f.mail.SecurityAlerts())
	emailChangeNow := time.Now().UTC().Truncate(time.Microsecond)
	var emailOut public.EmailChangeResult
	okResult(t, f.adminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var txErr error
		emailOut, txErr = f.mod.HostAdminAdapter().ChangeUserEmailTx(txCtx, tx, adminID, "recovered-admin@example.com", emailChangeNow)
		return txErr
	}))
	if emailOut.PreviousEmailNormalized != "force-admin@example.com" ||
		emailOut.User.EmailNormalized != "recovered-admin@example.com" ||
		emailOut.PendingEmailChangesAborted != 1 ||
		emailOut.SessionsRevoked < 1 {
		t.Fatalf("HostAdminAdapter.ChangeUserEmailTx = %+v", emailOut)
	}
	assertObserverCount(t, f.observer, `SELECT count(*) FROM public.iam_email_change_requests WHERE user_id = $1 AND status = 'PENDING'`, adminID.UUID(), 0)
	assertObserverCount(t, f.observer, `SELECT count(*) FROM public.iam_otp_challenges WHERE email_normalized = $1 AND consumed_at IS NULL AND expires_at > $2`, "force-admin@example.com", emailChangeNow, 0)
	assertObserverCount(t, f.observer, `SELECT count(*) FROM public.iam_otp_challenges WHERE email_normalized = $1 AND consumed_at IS NULL AND expires_at > $2`, "recovered-admin@example.com", emailChangeNow, 0)
	assertObserverCount(t, f.observer, `SELECT count(*) FROM public.iam_sessions WHERE user_id = $1 AND revoked_at IS NULL`, adminID.UUID(), 0)
	assertObserverCount(t, f.observer, `SELECT count(*) FROM public.iam_device_authorizations WHERE approved_by_user_id = $1 AND status = 'APPROVED'`, adminID.UUID(), 0)
	assertObserverCount(t, f.observer, `SELECT count(*) FROM public.iam_auth_security_events WHERE action = $1 AND target_id = $2`, shared.AuditUserEmailAdminChanged, adminID.String(), 1)
	if _, pollErr := adminCli.auth.PollDeviceToken(ctx, &iamv1.PollDeviceTokenRequest{DeviceCode: devStart.GetDeviceCode()}); pollErr == nil {
		t.Fatal("expected PollDeviceToken to fail after ChangeUserEmailTx")
	}
	assertOldMailboxAdminEmailAlert(t, f.mail.SecurityAlerts()[alertsBefore:], "force-admin@example.com")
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
	t.Parallel()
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
	otpCode := lastOTPCode(f.mail)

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

	// Deterministic PG18 barrier: ChangeUserEmailTx acquires sorted LockAdmissionEmail(old, new)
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
			_, txErr := f.mod.HostAdminAdapter().ChangeUserEmailTx(txCtx, tx, userID, newEmail, now)
			return txErr
		})
	}()

	waitForOSSBlockedByPID(t, f.observer, blockerPID)
	// Lock iam_users and both OTP challenges while ChangeUserEmailTx waits on LockAdmissionEmail(oldEmail):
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
		oldOTPCode := lastOTPCode(f.mail)

		newCli := newOSSTestClientWithJar(t, f.pubSrv)
		newOTPResp, err := newCli.auth.SendEmailOTP(ctx, &iamv1.SendEmailOTPRequest{Email: newEmail})
		okResult(t, err)
		newOTPCode := lastOTPCode(f.mail)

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
				_, txErr := f.mod.HostAdminAdapter().ChangeUserEmailTx(txCtx, tx, userID, newEmail, time.Now().UTC())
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
		`SELECT magic_token_sha256 FROM public.iam_otp_challenges LIMIT 1`,
	} {
		err := adminRW.RawPool().QueryRow(ctx, query).Scan(&secret)
		dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)
	}
	for _, stmt := range []string{
		`DELETE FROM public.iam_tenant_members WHERE false`,
		`DELETE FROM public.iam_email_change_requests WHERE false`,
		`DELETE FROM public.iam_otp_challenges WHERE false`,
	} {
		_, err := adminRW.RawPool().Exec(ctx, stmt)
		dbtest.AssertSQLState(t, err, pgerrcode.InsufficientPrivilege)
	}
}

func assertAdminRWStatementsAllowed(t *testing.T, adminRW *db.Pool, probeStatements []string) {
	t.Helper()
	ctx := t.Context()
	for _, stmt := range probeStatements {
		_, err := adminRW.RawPool().Exec(ctx, stmt)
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
	t.Parallel()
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
	_, _, err = f.mod.CredentialResolver().ResolveCredential(ctx, public.CredentialRequest{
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
	_, _, err = f.mod.CredentialResolver().ResolveCredential(ctx, public.CredentialRequest{
		Token: rawPAT,
		Kind:  authctx.CredentialPAT,
	})
	_ = apperrtest.RequireKind(t, err, apperr.KindUnauthenticated)
}

func TestOSSInFlightPATCreateBlocksOnConcurrentSessionRevocationPG18(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	f := newOSSConcurrencyFixture(t, 1)
	ctx := t.Context()

	// 1. TransferOwnership enforces MaxTenantsPerUser=1 in PG18.
	ownerCli := newOSSTestClientWithJar(t, f.pubSrv)
	ownerLogin, _ := sendAndVerify(t, ownerCli.lifecycleBrowser, f.mail, "quota-owner@example.com", "", f.cookieName)
	tenantA := ownerLogin.GetTenants()[0].GetTenant().GetId()

	targetCli := newOSSTestClientWithJar(t, f.pubSrv)
	targetLogin, _ := sendAndVerify(t, targetCli.lifecycleBrowser, f.mail, "quota-target@example.com", "", f.cookieName)
	targetUserID := targetLogin.GetUser().GetId()

	// Invite target into Tenant A (target already owns 1 personal tenant, hitting MaxTenantsPerUser=1).
	_, err := ownerCli.tenant.CreateTenantInvitation(tenantCtx(ctx, tenantA), &iamv1.CreateTenantInvitationRequest{
		Email: "quota-target@example.com",
		Role:  string(public.RoleAdmin),
	})
	okResult(t, err)
	_, err = targetCli.tenant.AcceptTenantInvitation(ctx, &iamv1.AcceptTenantInvitationRequest{
		Token: lastInviteToken(f.mail),
	})
	okResult(t, err)

	completeStepUp(t, ownerCli.lifecycleBrowser, f.mail)
	_, err = ownerCli.tenant.TransferTenantOwnership(tenantCtx(ctx, tenantA), &iamv1.TransferTenantOwnershipRequest{
		UserId: targetUserID,
	})
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("expected CodePermissionDenied when target is at MaxTenantsPerUser, got %v", err)
	}

	// 2. Deterministic PG18 barrier: TransferOwnership locks iam_users BEFORE iam_tenants.
	// Holding FOR UPDATE on targetUser blocks TransferOwnership before it touches iam_tenants,
	// so the blocker can immediately lock iam_tenants (matching DeleteMyAccount/RespondTenantInvitation) with zero 40P01!
	targetUID, err := public.ParseUserID(targetUserID)
	okResult(t, err)
	tenantAID, err := public.ParseTenantID(tenantA)
	okResult(t, err)

	blocker, blockerPID := beginRawBlockerTx(t, f.adminRW)
	var lockedID uuid.UUID
	okResult(t, blocker.QueryRow(ctx, `SELECT id FROM public.iam_users WHERE id = $1 FOR UPDATE`, targetUID.UUID()).Scan(&lockedID))

	transferErrCh := make(chan error, 1)
	go func() {
		_, callErr := ownerCli.tenant.TransferTenantOwnership(tenantCtx(ctx, tenantA), &iamv1.TransferTenantOwnershipRequest{
			UserId: targetUserID,
		})
		transferErrCh <- callErr
	}()

	waitForOSSBlockedByPID(t, f.observer, blockerPID)
	// Lock iam_tenants while TransferOwnership waits on iam_users: reversed tenants -> users order would deadlock (40P01).
	_, err = blocker.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantAID.UUID().String())
	okResult(t, err)
	okResult(t, blocker.QueryRow(ctx, `SELECT id FROM public.iam_tenants WHERE id = $1 FOR UPDATE`, tenantAID.UUID()).Scan(&lockedID))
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

	// 4. Deterministic PG18 barrier: UnsuspendTenantTx share-locks owner iam_users BEFORE iam_tenants,
	// preventing READ COMMITTED race with SuspendUserTx AND AB-BA deadlock with DeleteMyAccount.
	hostAdmin := f.mod.HostAdminAdapter()
	now := time.Now().UTC()
	okResult(t, f.adminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		_, _, suspErr := hostAdmin.SuspendTenantTx(txCtx, tx, tenantAID, now)
		return suspErr
	}))

	unsuspBlocker, unsuspBlockerPID := beginRawBlockerTx(t, f.adminRW)
	okResult(t, unsuspBlocker.QueryRow(ctx, `SELECT id FROM public.iam_users WHERE id = $1 FOR UPDATE`, ownerUID.UUID()).Scan(&lockedID))

	unsuspErrCh := make(chan error, 1)
	go func() {
		unsuspErrCh <- f.adminRW.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
			_, uErr := hostAdmin.UnsuspendTenantTx(txCtx, tx, tenantAID, now.Add(time.Second))
			return uErr
		})
	}()

	waitForOSSBlockedByPID(t, f.observer, unsuspBlockerPID)
	// Lock iam_tenants AND suspend the sole owner while UnsuspendTenantTx waits on LockCustomerForShare(owner).
	_, err = unsuspBlocker.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantAID.UUID().String())
	okResult(t, err)
	okResult(t, unsuspBlocker.QueryRow(ctx, `SELECT id FROM public.iam_tenants WHERE id = $1 FOR UPDATE`, tenantAID.UUID()).Scan(&lockedID))
	_, err = unsuspBlocker.Exec(ctx, `UPDATE public.iam_users SET status = 'SUSPENDED', updated_at = now() WHERE id = $1`, ownerUID.UUID())
	okResult(t, err)
	okResult(t, unsuspBlocker.Commit(ctx))

	unsuspErr := <-unsuspErrCh
	assertNoPGDeadlock(t, unsuspErr)
	_ = apperrtest.RequireError(t, unsuspErr, apperr.KindPrecondition, public.CodeTenantNoActiveOwner)

	// Verify tenant remained suspended in PostgreSQL.
	var suspendedAt *time.Time
	okResult(t, f.adminRO.RawPool().QueryRow(ctx, `SELECT suspended_at FROM public.iam_tenants WHERE id = $1`, tenantAID.UUID()).Scan(&suspendedAt))
	if suspendedAt == nil {
		t.Fatal("expected tenant to remain suspended when sole owner was suspended concurrently")
	}

	// 5. Simultaneous race hammer: TransferOwnership vs DeleteMyAccount (multi-round zero 40P01).
	fUnlimited := newOSSConcurrencyFixture(t, 10)
	for round := range 6 {
		aCli := newOSSTestClientWithJar(t, fUnlimited.pubSrv)
		aLogin, _ := sendAndVerify(t, aCli.lifecycleBrowser, fUnlimited.mail, fmt.Sprintf("race-a-%d@example.com", round), "", fUnlimited.cookieName)
		raceTenant := aLogin.GetTenants()[0].GetTenant().GetId()

		bCli := newOSSTestClientWithJar(t, fUnlimited.pubSrv)
		bEmail := fmt.Sprintf("race-b-%d@example.com", round)
		bLogin, _ := sendAndVerify(t, bCli.lifecycleBrowser, fUnlimited.mail, bEmail, "", fUnlimited.cookieName)
		bUserID := bLogin.GetUser().GetId()
		bPersonalTenant := bLogin.GetTenants()[0].GetTenant().GetId()

		// Schedule deletion of B's personal tenant so DeleteMyAccount can proceed cleanly.
		completeStepUp(t, bCli.lifecycleBrowser, fUnlimited.mail)
		_, err = bCli.tenant.ScheduleTenantDeletion(tenantCtx(ctx, bPersonalTenant), &iamv1.ScheduleTenantDeletionRequest{})
		okResult(t, err)

		// Add B to A's tenant.
		_, err = aCli.tenant.CreateTenantInvitation(tenantCtx(ctx, raceTenant), &iamv1.CreateTenantInvitationRequest{
			Email: bEmail,
			Role:  string(public.RoleAdmin),
		})
		okResult(t, err)
		_, err = bCli.tenant.AcceptTenantInvitation(ctx, &iamv1.AcceptTenantInvitationRequest{
			Token: lastInviteToken(fUnlimited.mail),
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
			_, errA = aCli.tenant.TransferTenantOwnership(tenantCtx(ctx, raceTenant), &iamv1.TransferTenantOwnershipRequest{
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
	t.Parallel()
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

func TestOSSInvitationAndTenantKeyLockOrderFKDeadlockHammerAndStaleRejectionPG18(t *testing.T) {
	t.Parallel()
	f := newOSSConcurrencyFixture(t, 10)
	ctx := t.Context()

	// 1. Deterministic PG18 barrier: CreateInvitation acquires iam_users FOR SHARE strictly BEFORE
	// iam_tenants FOR UPDATE, preventing FK FOR KEY SHARE vs FOR UPDATE 40P01 deadlocks and suspended-actor commits.
	owner1 := newOSSTestClientWithJar(t, f.pubSrv)
	login1, _ := sendAndVerify(t, owner1.lifecycleBrowser, f.mail, "inv-lock-owner1@example.com", "", f.cookieName)
	owner1UID, err := public.ParseUserID(login1.GetUser().GetId())
	okResult(t, err)
	tenant1Str := login1.GetTenants()[0].GetTenant().GetId()
	tenant1ID, err := public.ParseTenantID(tenant1Str)
	okResult(t, err)

	blocker1, blocker1PID := beginRawBlockerTx(t, f.adminRW)
	var lockedID uuid.UUID
	okResult(t, blocker1.QueryRow(ctx, `SELECT id FROM public.iam_users WHERE id = $1 FOR UPDATE`, owner1UID.UUID()).Scan(&lockedID))

	invErrCh := make(chan error, 1)
	go func() {
		_, callErr := owner1.tenant.CreateTenantInvitation(tenantCtx(ctx, tenant1Str), &iamv1.CreateTenantInvitationRequest{
			Email: "blocked-invitee@example.com",
			Role:  string(public.RoleMember),
		})
		invErrCh <- callErr
	}()

	waitForOSSBlockedByPID(t, f.observer, blocker1PID)
	// Lock iam_tenants while CreateInvitation waits on iam_users: reversed tenants -> users FK order would deadlock (40P01).
	_, err = blocker1.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant1ID.UUID().String())
	okResult(t, err)
	okResult(t, blocker1.QueryRow(ctx, `SELECT id FROM public.iam_tenants WHERE id = $1 FOR UPDATE`, tenant1ID.UUID()).Scan(&lockedID))
	_, err = blocker1.Exec(ctx, `UPDATE public.iam_users SET status = 'SUSPENDED', updated_at = now() WHERE id = $1`, owner1UID.UUID())
	okResult(t, err)
	okResult(t, blocker1.Commit(ctx))

	invErr := <-invErrCh
	assertNoPGDeadlock(t, invErr)
	if connect.CodeOf(invErr) != connect.CodePermissionDenied {
		t.Fatalf("expected CodePermissionDenied for CreateInvitation after concurrent actor suspension, got %v", invErr)
	}
	var invCount int64
	okResult(t, f.adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_tenant_invitations WHERE tenant_id = $1`, tenant1ID.UUID()).Scan(&invCount))
	if invCount != 0 {
		t.Fatalf("expected 0 invitations created by concurrently suspended actor, got %d", invCount)
	}

	// 2. Deterministic PG18 barrier: ResendInvitation rejects concurrent caller session revocation without rotating digest.
	owner2 := newOSSTestClientWithJar(t, f.pubSrv)
	login2, owner2Tok := sendAndVerify(t, owner2.lifecycleBrowser, f.mail, "inv-resend-stale@example.com", "", f.cookieName)
	tenant2Str := login2.GetTenants()[0].GetTenant().GetId()
	createdInv, err := owner2.tenant.CreateTenantInvitation(tenantCtx(ctx, tenant2Str), &iamv1.CreateTenantInvitationRequest{
		Email: "resend-target@example.com",
		Role:  string(public.RoleMember),
	})
	okResult(t, err)
	inv2ID, err := public.ParseTenantInvitationUUID(createdInv.GetInvitation().GetId())
	okResult(t, err)
	var origHash []byte
	okResult(t, f.observer.QueryRow(ctx, `SELECT token_sha256 FROM public.iam_tenant_invitations WHERE id = $1`, inv2ID).Scan(&origHash))

	owner2Digest := crypto.SHA256Sum(owner2Tok)
	var owner2SessID uuid.UUID
	okResult(t, f.adminRW.RawPool().QueryRow(ctx, `SELECT id FROM public.iam_sessions WHERE token_sha256 = $1`, owner2Digest[:]).Scan(&owner2SessID))

	blocker2, blocker2PID := beginRawBlockerTx(t, f.adminRW)
	okResult(t, blocker2.QueryRow(ctx, `SELECT id FROM public.iam_sessions WHERE id = $1 FOR UPDATE`, owner2SessID).Scan(&lockedID))

	resendErrCh := make(chan error, 1)
	go func() {
		_, callErr := owner2.tenant.ResendTenantInvitation(tenantCtx(ctx, tenant2Str), &iamv1.ResendTenantInvitationRequest{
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
	okResult(t, f.observer.QueryRow(ctx, `SELECT token_sha256 FROM public.iam_tenant_invitations WHERE id = $1`, inv2ID).Scan(&afterHash))
	if !bytes.Equal(origHash, afterHash) {
		t.Fatal("expected invitation token digest unchanged after rejected ResendInvitation")
	}

	// 3. Deterministic PG18 barrier: direct non-session CreateTenantAPIKey locks iam_users BEFORE iam_tenants
	// (preventing FK iam_tenant_api_keys_created_by_user_id_fkey reverse lock order and suspended-actor commits).
	owner3 := newOSSTestClientWithJar(t, f.pubSrv)
	login3, _ := sendAndVerify(t, owner3.lifecycleBrowser, f.mail, "direct-teamkey-lock@example.com", "", f.cookieName)
	owner3UID, err := public.ParseUserID(login3.GetUser().GetId())
	okResult(t, err)
	tenant3Str := login3.GetTenants()[0].GetTenant().GetId()
	tenant3ID, err := public.ParseTenantID(tenant3Str)
	okResult(t, err)

	pgStore := store.New()
	clock := shared.NewClock(nil)
	securityRec := shared.NewSecurityRecorder(pgStore, nil, nil, nil, clock)
	sessionHelper := shared.NewSessionHelper(f.appPool, f.appPool, pgStore, securityRec, nil, nil, clock, shared.CustomerSettings{})
	directCredSvc := credential.New(credential.Deps{
		Tx:         f.appPool,
		GlobalTx:   f.appPool,
		GlobalRead: f.appPool,
		GlobalExec: f.appPool,
		Store:      pgStore,
		Sessions:   sessionHelper,
		Security:   securityRec,
		Policy:     shared.NewPolicy(nil, public.EnvLive),
		Clock:      clock,
	})

	blocker3, blocker3PID := beginRawBlockerTx(t, f.adminRW)
	okResult(t, blocker3.QueryRow(ctx, `SELECT id FROM public.iam_users WHERE id = $1 FOR UPDATE`, owner3UID.UUID()).Scan(&lockedID))

	keyErrCh := make(chan error, 1)
	go func() {
		_, callErr := directCredSvc.CreateTenantAPIKey(ctx, public.CreateTenantAPIKeyInput{
			TenantID: tenant3ID,
			ActorID:  owner3UID,
			Name:     "direct-minted-key",
			Scopes:   []string{string(public.PermTenantRead)},
		})
		keyErrCh <- callErr
	}()

	waitForOSSBlockedByPID(t, f.observer, blocker3PID)
	_, err = blocker3.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant3ID.UUID().String())
	okResult(t, err)
	okResult(t, blocker3.QueryRow(ctx, `SELECT id FROM public.iam_tenants WHERE id = $1 FOR UPDATE`, tenant3ID.UUID()).Scan(&lockedID))
	_, err = blocker3.Exec(ctx, `UPDATE public.iam_users SET status = 'SUSPENDED', updated_at = now() WHERE id = $1`, owner3UID.UUID())
	okResult(t, err)
	okResult(t, blocker3.Commit(ctx))

	keyErr := <-keyErrCh
	assertNoPGDeadlock(t, keyErr)
	_ = apperrtest.RequireError(t, keyErr, apperr.KindUnauthenticated, public.CodeUserInactive)
	var keyCount int64
	okResult(t, f.adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_tenant_api_keys WHERE tenant_id = $1`, tenant3ID.UUID()).Scan(&keyCount))
	if keyCount != 0 {
		t.Fatalf("expected 0 tenant API keys created by concurrently suspended direct caller, got %d", keyCount)
	}

	// 4. Multi-round PG18 FK 40P01 deadlock hammer: CreateInvitation (session & PAT) vs CreateTenantAPIKey
	// (session RPC & direct non-session service call) and vs TransferOwnership.
	for round := range 6 {
		aCli := newOSSTestClientWithJar(t, f.pubSrv)
		aLogin, _ := sendAndVerify(t, aCli.lifecycleBrowser, f.mail, fmt.Sprintf("fk-hammer-a-%d@example.com", round), "", f.cookieName)
		aUID, parseErr := public.ParseUserID(aLogin.GetUser().GetId())
		okResult(t, parseErr)
		raceTenant := aLogin.GetTenants()[0].GetTenant().GetId()
		raceTenantID, parseErr := public.ParseTenantID(raceTenant)
		okResult(t, parseErr)

		bCli := newOSSTestClientWithJar(t, f.pubSrv)
		bEmail := fmt.Sprintf("fk-hammer-b-%d@example.com", round)
		bLogin, _ := sendAndVerify(t, bCli.lifecycleBrowser, f.mail, bEmail, "", f.cookieName)
		bUserID := bLogin.GetUser().GetId()

		_, err = aCli.tenant.CreateTenantInvitation(tenantCtx(ctx, raceTenant), &iamv1.CreateTenantInvitationRequest{
			Email: bEmail,
			Role:  string(public.RoleAdmin),
		})
		okResult(t, err)
		_, err = bCli.tenant.AcceptTenantInvitation(ctx, &iamv1.AcceptTenantInvitationRequest{
			Token: lastInviteToken(f.mail),
		})
		okResult(t, err)

		aPAT, patErr := aCli.cred.CreatePersonalAccessToken(ctx, &iamv1.CreatePersonalAccessTokenRequest{
			Name:   "fk-hammer-pat",
			Scopes: []string{string(authctx.SelfRead), string(public.PermTenantRead), string(public.PermInvitationManage)},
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
				_, errInv = aCli.tenant.CreateTenantInvitation(tenantCtx(ctx, raceTenant), &iamv1.CreateTenantInvitationRequest{
					Email: fmt.Sprintf("fk-guest-sess-%d@example.com", round),
					Role:  string(public.RoleMember),
				})
			} else {
				_, errInv = aPATCli.tenant.CreateTenantInvitation(patTenantCtx(ctx, aPAT.GetRawToken(), raceTenant), &iamv1.CreateTenantInvitationRequest{
					Email: fmt.Sprintf("fk-guest-pat-%d@example.com", round),
					Role:  string(public.RoleMember),
				})
			}
		}()
		go func() {
			defer wg.Done()
			<-startCh
			if round%2 == 0 {
				_, errKey = aCli.cred.CreateTenantAPIKey(tenantCtx(ctx, raceTenant), &iamv1.CreateTenantAPIKeyRequest{
					Name:   fmt.Sprintf("fk-key-sess-%d", round),
					Scopes: []string{string(public.PermTenantRead)},
				})
			} else {
				_, errKey = directCredSvc.CreateTenantAPIKey(ctx, public.CreateTenantAPIKeyInput{
					TenantID: raceTenantID,
					ActorID:  aUID,
					Name:     fmt.Sprintf("fk-key-direct-%d", round),
					Scopes:   []string{string(public.PermTenantRead)},
				})
			}
		}()
		go func() {
			defer wg.Done()
			<-startCh
			_, errTransfer = aCli.tenant.TransferTenantOwnership(tenantCtx(ctx, raceTenant), &iamv1.TransferTenantOwnershipRequest{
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
