package integration_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/iam"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/tenant"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type lifecycleBrowser struct {
	auth    iamv1connect.AuthServiceClient
	account iamv1connect.AccountServiceClient
	tenant  iamv1connect.TenantServiceClient
	origin  *url.URL
}

type lifecycleMailRecorder struct {
	mu             sync.Mutex
	criticalCalls  int
	code           string
	inviteToken    string
	securityAlerts []iamspi.SecurityAlertMail
}

type lifecycleMailJobArgs struct {
	KindName string `json:"kind_name"`
	DedupKey string `json:"dedup_key"`
}

type spiStats struct {
	createTenantQueries int
	transferChecks      int
	deleteChecks        int
	lastOwnedTenantIDs  []public.TenantID
}

type spiProbe struct {
	mu                  sync.Mutex
	createTenantQueries int
	lastOwnedTenantIDs  []public.TenantID
	transferChecks      int
	deleteChecks        int
}

func newLifecycleBrowser(t *testing.T, srv *rpckittest.EdgeServer) lifecycleBrowser {
	t.Helper()
	origin, err := url.Parse(srv.URL())
	okResult(t, err)
	jar, err := cookiejar.New(nil)
	okResult(t, err)
	client := *srv.Client()
	client.Jar = jar
	cli := rpckit.NewClient(&client, srv.URL())
	return lifecycleBrowser{
		auth:    iamv1connect.NewAuthServiceClient(cli),
		account: iamv1connect.NewAccountServiceClient(cli),
		tenant:  iamv1connect.NewTenantServiceClient(cli),
		origin:  origin,
	}
}

func (lifecycleMailJobArgs) Kind() string { return "iam.integration.mail" }

func (lifecycleMailJobArgs) InsertPolicy() jobs.InsertOpts {
	return jobs.InsertOpts{Queue: jobs.QueueDefault, MaxAttempts: 1}
}

func (m *lifecycleMailRecorder) PrepareAuthOTP(_ context.Context, mail iamspi.AuthOTPMail) (jobs.BatchItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.criticalCalls++
	m.code = mail.Code.Reveal()
	return jobs.BatchItem{Args: lifecycleMailJobArgs{KindName: "auth_otp", DedupKey: mail.DedupKey}}, nil
}

func (m *lifecycleMailRecorder) PrepareEmailChangeConfirm(_ context.Context, mail iamspi.EmailChangeConfirmMail) (jobs.BatchItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.criticalCalls++
	return jobs.BatchItem{Args: lifecycleMailJobArgs{KindName: "email_change_confirm", DedupKey: mail.DedupKey}}, nil
}

func (m *lifecycleMailRecorder) PrepareSecurityAlert(_ context.Context, mail iamspi.SecurityAlertMail) (jobs.BatchItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.criticalCalls++
	m.securityAlerts = append(m.securityAlerts, mail)
	return jobs.BatchItem{Args: lifecycleMailJobArgs{KindName: "security_alert", DedupKey: mail.DedupKey}}, nil
}

func (m *lifecycleMailRecorder) PrepareTenantInvitation(_ context.Context, mail iamspi.TenantInvitationMail) (jobs.BatchItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.inviteToken = strings.TrimPrefix(mail.ActionPath.Reveal(), iam.DefaultConfig().Routes.TenantInvitePathPrefix)
	return jobs.BatchItem{Args: lifecycleMailJobArgs{KindName: "tenant_invitation", DedupKey: mail.DedupKey}}, nil
}

func (m *lifecycleMailRecorder) lastCode() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.code
}

func (m *lifecycleMailRecorder) criticalCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.criticalCalls
}

func (m *lifecycleMailRecorder) lastInviteToken() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.inviteToken
}

func (m *lifecycleMailRecorder) securityAlertSnapshot() []iamspi.SecurityAlertMail {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]iamspi.SecurityAlertMail, len(m.securityAlerts))
	copy(out, m.securityAlerts)
	return out
}

func (p *spiProbe) middlewares() iamspi.TenantAdmissionMiddlewares {
	return iamspi.TenantAdmissionMiddlewares{
		CreateTenant: []iamspi.CreateTenantMiddleware{
			func(ctx context.Context, scope db.ScopedReader, ownerUserID public.UserID, ownedTenantIDs []public.TenantID, next func(context.Context) error) error {
				p.mu.Lock()
				p.lastOwnedTenantIDs = slices.Clone(ownedTenantIDs)
				p.mu.Unlock()
				if len(ownedTenantIDs) > 0 {
					// Prove db.WithTenantReadScope switches FORCE RLS tenant scope read-only on the same tx.
					if scopeErr := db.WithTenantReadScope(ctx, scope, ownedTenantIDs[0].UUID(), func(rCtx context.Context, r db.Reader) error {
						_, tenantErr := store.New().GetTenantByID(rCtx, r, ownedTenantIDs[0])
						return tenantErr
					}); scopeErr != nil {
						return fmt.Errorf("SPI middleware WithTenantReadScope failed: %w", scopeErr)
					}
				}
				if err := next(ctx); err != nil {
					return err
				}
				// Querying the newly inserted owner inside the same tx on MaxConns=1 proves both
				// single-transaction visibility and zero connection-pool deadlock.
				if _, qErr := store.New().GetUserByID(ctx, scope, ownerUserID); qErr != nil {
					return fmt.Errorf("SPI middleware query on tx db.ScopedReader failed: %w", qErr)
				}
				p.mu.Lock()
				p.createTenantQueries++
				p.mu.Unlock()
				return nil
			},
		},
		TransferOwnership: []iamspi.TransferOwnershipMiddleware{
			func(ctx context.Context, scope db.ScopedReader, _ public.TenantID, _, toOwnerID public.UserID, _ []public.TenantID, next func(context.Context) error) error {
				if _, qErr := store.New().GetUserByID(ctx, scope, toOwnerID); qErr != nil {
					return fmt.Errorf("SPI transfer middleware query failed: %w", qErr)
				}
				p.mu.Lock()
				p.transferChecks++
				p.mu.Unlock()
				return next(ctx)
			},
		},
		DeleteTenant: []iamspi.DeleteTenantMiddleware{
			func(ctx context.Context, r db.Reader, tenantID public.TenantID, _ public.UserID, next func(context.Context) error) error {
				if _, qErr := store.New().GetTenantByID(ctx, r, tenantID); qErr != nil {
					return fmt.Errorf("SPI delete middleware query failed: %w", qErr)
				}
				p.mu.Lock()
				p.deleteChecks++
				p.mu.Unlock()
				return next(ctx)
			},
		},
	}
}

func (p *spiProbe) snapshot() spiStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return spiStats{
		createTenantQueries: p.createTenantQueries,
		transferChecks:      p.transferChecks,
		deleteChecks:        p.deleteChecks,
		lastOwnedTenantIDs:  slices.Clone(p.lastOwnedTenantIDs),
	}
}

func TestCustomerLifecycleOnTenantPostgres(t *testing.T) {
	pool, adminWriter, adminReader, workerPool := openLifecycleRolePools(t)

	// Single-tx SPI admission middleware proves CreateTenant, TransferOwnership, and DeleteTenant
	// pre-fetch owned tenant IDs on the same tx and run read-only checks on MaxConns=1 without
	// ErrNestedTx or connection-pool deadlock.
	probe := &spiProbe{}
	cfg := iam.DefaultConfig()
	cfg.Tenancy.Mode = public.TenancyModeMulti
	cfg.Admission = iam.AdmissionConfig{
		OpenSignup:              true,
		AllowTenantInviteSignup: true,
	}
	cfg.OTPPepper = config.NewSecret(uuid.NewV4().String())
	mail := &lifecycleMailRecorder{}
	jobEnq := &jobstest.FakeEnqueuer{}
	pub := events.NewTxPublisher(jobEnq)
	admission := iamtest.NewFakeSignupAdmissionHook()

	mod := iam.New(cfg, iam.Dependencies{
		Pool:         pool,
		GlobalReader: adminReader,
		SystemReader: workerPool,
		Events:       pub,
		Jobs:         jobEnq,
		Limiter:      redis.NewMemoryRateLimiter(),
		CursorSealer: iamtest.NewTestCursorSealer(),
		Extension: iamspi.Extension{
			TenantMiddlewares: probe.middlewares(),
			SignupAdmission:   admission,
			Mailer:            mail,
		},
	})

	sessionCookieName := public.SessionCookieName(cfg.SessionCookieName, false)
	pubSrv := mountIAMTestServer(t, mod, sessionCookieName)

	ctx := t.Context()
	setPolicy := func(openSignup, allowTenantInviteSignup bool) {
		t.Helper()
		admission.SetPolicyOverride(&public.AdmissionPolicy{
			OpenSignup:              openSignup,
			AllowTenantInviteSignup: allowTenantInviteSignup,
		})
	}
	ownerBrowser := newLifecycleBrowser(t, pubSrv)

	email := uuid.NewV4().String() + "@example.test"
	login, firstSessionToken := sendAndVerify(t, ownerBrowser, mail, email, "", sessionCookieName)
	if login.GetUser().GetEmail() != email || len(login.GetTenants()) != 1 || login.GetTenants()[0].GetMember().GetRole() != string(public.RoleOwner) {
		t.Fatalf("open signup did not create an owner and personal tenant: %+v", login)
	}
	if stats := probe.snapshot(); stats.createTenantQueries < 1 {
		t.Fatalf("expected single-tx SPI CreateTenant middleware to run on signup, got %d calls", stats.createTenantQueries)
	}
	mineResp, err := ownerBrowser.tenant.ListMyTenants(ctx, &iamv1.ListMyTenantsRequest{})
	okResult(t, err)
	mine := mineResp.GetItems()
	if len(mine) != 1 || mine[0].GetTenant().GetId() != login.GetActiveTenantId() {
		t.Fatalf("ListMyTenants returned unexpected memberships: %+v", mine)
	}
	ownerTenantIDStr := mine[0].GetTenant().GetId()
	_, leaveErr := ownerBrowser.tenant.LeaveTenant(tenantCtx(ctx, ownerTenantIDStr), &iamv1.LeaveTenantRequest{})
	rpckittest.RequireCode(t, leaveErr, connect.CodeFailedPrecondition, public.CodeLastOwner)

	approvedEmail := uuid.NewV4().String() + "@example.test"
	admission.ApproveEmail(approvedEmail, "Approved", "en-US")

	modeSwitchBrowser := newLifecycleBrowser(t, pubSrv)
	modeSwitchEmail := uuid.NewV4().String() + "@example.test"
	modeSwitchChallenge, err := modeSwitchBrowser.auth.SendEmailOTP(ctx, &iamv1.SendEmailOTPRequest{Email: modeSwitchEmail})
	okResult(t, err)
	setPolicy(false, true)
	modeSwitchIn := &iamv1.VerifyEmailOTPRequest{
		Email:       modeSwitchEmail,
		ChallengeId: modeSwitchChallenge.GetChallengeId(),
		Code:        mail.lastCode(),
	}
	invReqCtx, invReqInfo := connect.NewClientContext(ctx)
	inviteRequiredResp, err := modeSwitchBrowser.auth.VerifyEmailOTP(invReqCtx, modeSwitchIn)
	okResult(t, err)
	if inviteRequiredResp.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_INVITE_REQUIRED ||
		inviteRequiredResp.GetUser() != nil ||
		extractCookieToken(invReqInfo.ResponseHeader(), sessionCookieName) != "" {
		t.Fatalf("verified email bypassed closed admission: %+v", inviteRequiredResp)
	}
	_, verifyErr := modeSwitchBrowser.auth.VerifyEmailOTP(ctx, modeSwitchIn)
	rpckittest.RequireCode(t, verifyErr, connect.CodeUnauthenticated, public.CodeOTPInvalid)

	approvedBrowser := newLifecycleBrowser(t, pubSrv)
	approvedLogin, _ := sendAndVerify(t, approvedBrowser, mail, approvedEmail, "", sessionCookieName)
	if len(approvedLogin.GetTenants()) != 1 || approvedLogin.GetTenants()[0].GetMember().GetRole() != string(public.RoleOwner) {
		t.Fatalf("a staff-approved email could not create a personal tenant in INVITE_ONLY: %+v", approvedLogin)
	}
	inviteEmail := uuid.NewV4().String() + "@example.test"
	before := mail.criticalCount()
	suppressedResp, err := modeSwitchBrowser.auth.SendEmailOTP(ctx, &iamv1.SendEmailOTPRequest{Email: inviteEmail})
	okResult(t, err)
	suppressedID, parseErr := public.ParseChallengeUUID(suppressedResp.GetChallengeId())
	okResult(t, parseErr)
	if suppressedID == uuid.Nil() || !suppressedResp.GetExpiresAt().AsTime().After(time.Now()) || mail.criticalCount() != before {
		t.Fatalf("suppressed branch sent a message or returned a distinguishable shape: %+v", suppressedResp)
	}
	_, err = ownerBrowser.tenant.CreateTenantInvitation(tenantCtx(ctx, ownerTenantIDStr), &iamv1.CreateTenantInvitationRequest{
		Email: inviteEmail,
		Role:  string(public.RoleMember),
	})
	okResult(t, err)
	inviteToken := mail.lastInviteToken()
	if inviteToken == "" {
		t.Fatal("missing invitation delivery token")
	}
	invitedBrowser := newLifecycleBrowser(t, pubSrv)
	invitedLogin, _ := sendAndVerify(t, invitedBrowser, mail, inviteEmail, inviteToken, sessionCookieName)
	invitedTenantsResp, err := invitedBrowser.tenant.ListMyTenants(ctx, &iamv1.ListMyTenantsRequest{})
	okResult(t, err)
	invitedTenants := invitedTenantsResp.GetItems()
	if len(invitedTenants) != 1 || invitedTenants[0].GetTenant().GetId() != ownerTenantIDStr || invitedTenants[0].GetMember().GetRole() != string(public.RoleMember) {
		t.Fatalf("invited signup did not join exactly the target tenant: %+v", invitedTenants)
	}
	_, delErr := invitedBrowser.tenant.ScheduleTenantDeletion(tenantCtx(ctx, ownerTenantIDStr), &iamv1.ScheduleTenantDeletionRequest{})
	rpckittest.RequireCode(t, delErr, connect.CodePermissionDenied, authctx.CodeForbidden)
	completeStepUp(t, ownerBrowser, mail)
	_, transferErr := ownerBrowser.tenant.TransferTenantOwnership(tenantCtx(ctx, ownerTenantIDStr), &iamv1.TransferTenantOwnershipRequest{
		UserId: invitedLogin.GetUser().GetId(),
	})
	okResult(t, transferErr)
	if stats := probe.snapshot(); stats.transferChecks < 1 {
		t.Fatalf("expected single-tx SPI TransferOwnership middleware to run, got %d", stats.transferChecks)
	}
	_, delErr = ownerBrowser.tenant.ScheduleTenantDeletion(tenantCtx(ctx, ownerTenantIDStr), &iamv1.ScheduleTenantDeletionRequest{})
	rpckittest.RequireCode(t, delErr, connect.CodePermissionDenied, authctx.CodeForbidden)
	completeStepUp(t, invitedBrowser, mail)
	scheduledResp, err := invitedBrowser.tenant.ScheduleTenantDeletion(tenantCtx(ctx, ownerTenantIDStr), &iamv1.ScheduleTenantDeletionRequest{})
	okResult(t, err)
	if stats := probe.snapshot(); stats.deleteChecks < 1 {
		t.Fatalf("expected single-tx SPI DeleteTenant middleware to run, got %d", stats.deleteChecks)
	}
	scheduled := scheduledResp.GetTenant()
	if scheduled.GetStatus() != string(public.TenantPendingDeletion) || scheduled.GetDeleteAfter() == nil {
		t.Fatalf("unexpected scheduled tenant deletion state: %+v", scheduled)
	}
	_, tenantErr := invitedBrowser.tenant.GetCurrentTenant(tenantCtx(ctx, ownerTenantIDStr), &iamv1.GetCurrentTenantRequest{})
	rpckittest.RequireCode(t, tenantErr, connect.CodePermissionDenied, authctx.CodeTenantRequired)

	// Admin SuspendTenant on role_admin_rw + GDPR account erasure under FORCE RLS and WithTenantScope:
	// approvedLogin owns 1 ACTIVE tenant (approvedTenantID). Create a second tenant (suspendedTenantID),
	// schedule approvedTenantID for deletion, suspend suspendedTenantID via AdminWriter, and verify
	// DeleteMyAccount succeeds without GDPR deadlock (expedites PENDING_DELETION to DELETED and
	// detaches SUSPENDED tenant).
	if adminWriter != nil {
		approvedTenantIDStr := approvedLogin.GetActiveTenantId()
		approvedTenantID, parseTenantErr := public.ParseTenantID(approvedTenantIDStr)
		okResult(t, parseTenantErr)
		approvedUserID, parseUserErr := public.ParseUserID(approvedLogin.GetUser().GetId())
		okResult(t, parseUserErr)

		secondTenantResp, tenantCreateErr := approvedBrowser.tenant.CreateTenant(ctx, &iamv1.CreateTenantRequest{
			Slug:        "gdpr-susp-" + uuid.NewV4().String()[:8],
			DisplayName: "Suspended Tenant",
		})
		okResult(t, tenantCreateErr)
		lastOwnedTenantIDs := probe.snapshot().lastOwnedTenantIDs
		if len(lastOwnedTenantIDs) != 1 || lastOwnedTenantIDs[0] != approvedTenantID {
			t.Fatalf("expected CreateTenantMiddleware ownedTenantIDs=[%s], got %v", approvedTenantID, lastOwnedTenantIDs)
		}
		suspendedTenantIDStr := secondTenantResp.GetMembership().GetTenant().GetId()
		suspendedTenantID, parseSuspErr := public.ParseTenantID(suspendedTenantIDStr)
		okResult(t, parseSuspErr)

		// Verify ListTenantsByIDsGlobal batch loader works on live PG18.
		tenantMap, listErr := mod.ListTenantsByIDsGlobal(ctx, []public.TenantID{approvedTenantID, suspendedTenantID})
		okResult(t, listErr)
		if len(tenantMap) != 2 {
			t.Fatalf("ListTenantsByIDsGlobal returned %d tenants, want 2", len(tenantMap))
		}

		// Suspend second tenant on role_admin_rw via HostAdminAdapter (proves WithTenantScope on AdminWriter).
		var suspTenant public.Tenant
		suspErr := adminWriter.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
			var txErr error
			suspTenant, _, txErr = mod.HostAdminAdapter().SuspendTenantTx(txCtx, tx, suspendedTenantID, time.Now().UTC())
			return txErr
		})
		okResult(t, suspErr)
		if suspTenant.Status != public.TenantActive || !suspTenant.IsSuspended() || suspTenant.SuspendedAt == nil {
			t.Fatalf("SuspendTenantTx = status:%s suspended:%v suspended_at:%v, want ACTIVE + suspended",
				suspTenant.Status, suspTenant.IsSuspended(), suspTenant.SuspendedAt)
		}

		// Complete step-up verification on approvedBrowser so DeleteMyAccount and ScheduleTenantDeletion pass step-up check.
		completeStepUp(t, approvedBrowser, mail)

		// While approvedTenantID is still ACTIVE, DeleteMyAccount must fail with CodeSoleOwnerMustTransferOrDeleteTenant.
		_, activeDelErr := approvedBrowser.account.DeleteMyAccount(ctx, &iamv1.DeleteMyAccountRequest{})
		rpckittest.RequireCode(t, activeDelErr, connect.CodeFailedPrecondition, public.CodeSoleOwnerMustTransferOrDeleteTenant)

		// Schedule approvedTenantID for deletion; now the user owns only PENDING_DELETION + SUSPENDED tenants.
		schedTenantResp, schedErr := approvedBrowser.tenant.ScheduleTenantDeletion(tenantCtx(ctx, approvedTenantIDStr), &iamv1.ScheduleTenantDeletionRequest{})
		okResult(t, schedErr)
		deleteAfter := schedTenantResp.GetTenant().GetDeleteAfter()
		if deleteAfter == nil {
			t.Fatal("ScheduleTenantDeletion returned nil DeleteAfter")
		}

		// Verify periodic recovery sweeper query on real PG18 via role_system_ro: excluded before deadline,
		// keyset-paginated in (delete_after ASC, id ASC) order after deadline.
		sweeper := tenant.New(tenant.Deps{
			SystemReader: workerPool,
			GlobalReader: adminReader,
			TenantPurge:  store.New().Repositories().TenantPurge,
		})
		beforeDue, _, _, scanBeforeErr := sweeper.ScanExpiredPendingDeletionTenants(ctx, time.Now().UTC(), ports.TenantPurgeCursor{}, 10)
		okResult(t, scanBeforeErr)
		if len(beforeDue) != 0 {
			t.Fatalf("ScanExpiredPendingDeletionTenants before DeleteAfter = %v, want empty", beforeDue)
		}
		scanNow := deleteAfter.AsTime().Add(time.Minute)
		var scanned []public.TenantID
		var cursor ports.TenantPurgeCursor
		for range 10 {
			page, nextCursor, hasMore, scanPageErr := sweeper.ScanExpiredPendingDeletionTenants(ctx, scanNow, cursor, 1)
			okResult(t, scanPageErr)
			scanned = append(scanned, page...)
			cursor = nextCursor
			if !hasMore {
				break
			}
		}
		if len(scanned) < 2 || scanned[len(scanned)-1] != approvedTenantID {
			t.Fatalf("keyset-paginated ScanExpiredPendingDeletionTenants = %v, want >=2 entries ending with %s", scanned, approvedTenantID)
		}
		afterCursor, _, _, scanNextErr := sweeper.ScanExpiredPendingDeletionTenants(ctx, scanNow, cursor, 10)
		okResult(t, scanNextErr)
		if len(afterCursor) != 0 {
			t.Fatalf("ScanExpiredPendingDeletionTenants after final cursor = %v, want empty", afterCursor)
		}

		// DeleteMyAccount must succeed cleanly under real FORCE RLS without deadlocking.
		_, eraseErr := approvedBrowser.account.DeleteMyAccount(ctx, &iamv1.DeleteMyAccountRequest{})
		okResult(t, eraseErr)

		// Verify user is tombstoned, PENDING_DELETION tenant was expedited to DELETED, and SUSPENDED tenant remains SUSPENDED.
		tombstoned, userReadErr := mod.GetUserByIDGlobal(ctx, approvedUserID)
		okResult(t, userReadErr)
		if tombstoned.Status != public.UserDeletedTombstone {
			t.Fatalf("erased user status = %s, want DELETED_TOMBSTONE", tombstoned.Status)
		}
		expedited, expReadErr := mod.GetTenantByIDGlobal(ctx, approvedTenantID)
		okResult(t, expReadErr)
		if expedited.Status != public.TenantDeleted {
			t.Fatalf("PENDING_DELETION tenant status after account erasure = %s, want DELETED", expedited.Status)
		}
		stillSuspended, suspReadErr := mod.GetTenantByIDGlobal(ctx, suspendedTenantID)
		okResult(t, suspReadErr)
		if stillSuspended.Status != public.TenantActive || !stillSuspended.IsSuspended() {
			t.Fatalf("SUSPENDED tenant after account erasure = status:%s suspended:%v, want ACTIVE + suspended",
				stillSuspended.Status, stillSuspended.IsSuspended())
		}
	}

	// Existing ACTIVE accounts can still log in when admission is closed, and revocation invalidates resolution immediately.
	secondBrowser := newLifecycleBrowser(t, pubSrv)
	_, secondSessionToken := sendAndVerify(t, secondBrowser, mail, email, "", sessionCookieName)
	sessionsResp, err := secondBrowser.account.ListSessions(ctx, &iamv1.ListSessionsRequest{})
	okResult(t, err)
	sessions := sessionsResp.GetItems()
	if len(sessions) != 2 || !sessions[0].GetIsCurrent() || sessions[1].GetIsCurrent() {
		t.Fatalf("unexpected session list: %+v", sessions)
	}
	_, err = secondBrowser.account.RevokeOtherSessions(ctx, &iamv1.RevokeOtherSessionsRequest{})
	okResult(t, err)
	_, resolveErr := mod.CredentialResolver().ResolveCredential(ctx, public.CredentialRequest{
		Kind:  authctx.CredentialSession,
		Token: firstSessionToken,
	})
	_ = apperrtest.RequireError(t, resolveErr, apperr.KindUnauthenticated, "auth.invalid_token")
	_, err = secondBrowser.auth.Logout(ctx, &iamv1.LogoutRequest{})
	okResult(t, err)
	_, resolveErr = mod.CredentialResolver().ResolveCredential(ctx, public.CredentialRequest{
		Kind:  authctx.CredentialSession,
		Token: secondSessionToken,
	})
	_ = apperrtest.RequireError(t, resolveErr, apperr.KindUnauthenticated, "auth.invalid_token")
}

func mountIAMTestServer(
	t *testing.T,
	mod *iam.Module,
	sessionCookieName string,
) *rpckittest.EdgeServer {
	t.Helper()

	return rpckittest.NewEdgeServer(
		t,
		mod.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithTLS(),
		rpckittest.WithAuthenticator(httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
			var (
				token string
				kind  authctx.CredentialKind
			)
			if authz := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(authz, "Bearer ") {
				token = strings.TrimSpace(strings.TrimPrefix(authz, "Bearer "))
				kind = authctx.CredentialPAT
			} else {
				cookie, err := r.Cookie(sessionCookieName)
				if errors.Is(err, http.ErrNoCookie) || strings.TrimSpace(cookie.Value) == "" {
					return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
				}
				token = cookie.Value
				kind = authctx.CredentialSession
			}
			if token == "" {
				return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
			}
			var (
				tenantID       uuid.UUID
				tenantSupplied bool
			)
			if rawTenant := strings.TrimSpace(r.Header.Get(httpkit.DefaultTenantHeader)); rawTenant != "" {
				parsed, parseErr := public.ParseTenantID(rawTenant)
				if parseErr != nil {
					return authctx.AuthContext{}, apperr.FieldError("auth.invalid_tenant_header", "invalid tenant header", "x_tenant_id", apperr.ViolationInvalidFormat, "invalid tenant header")
				}
				tenantID, tenantSupplied = parsed.UUID(), true
			}
			return mod.CredentialResolver().ResolveCredential(r.Context(), public.CredentialRequest{
				Token:          token,
				Kind:           kind,
				TenantID:       tenantID,
				TenantSupplied: tenantSupplied,
			})
		})),
	)
}

func openLifecycleRolePools(t *testing.T) (*db.Pool, *db.Pool, *db.Pool, *db.Pool) {
	t.Helper()
	dsn := os.Getenv("MEMOH_IAM_STORE_TEST_DSN")
	if dsn == "" {
		dbtest.RequirePostgres(t)
		cluster := dbtest.StartCluster(t, dbtest.ClusterSpec{
			Migrate: migrateIAMOSSSchema,
		})
		testDB := cluster.NewDatabase(t)
		// Single-connection pool on tenant role proves SPI middlewares run on the same tx without pool deadlock.
		return testDB.OpenRolePool(t, dbtest.RoleAppTenant, 1),
			testDB.OpenRolePool(t, dbtest.RoleAdminRW, 2),
			testDB.OpenRolePool(t, dbtest.RoleAdminRO, 2),
			testDB.OpenRolePool(t, dbtest.RoleWorker, 2)
	}

	pool := openLifecyclePool(t, dsn, 1)
	var adminWriter, adminReader, workerPool *db.Pool
	if adminRWDSN := os.Getenv("MEMOH_IAM_ADMIN_RW_TEST_DSN"); adminRWDSN != "" {
		adminWriter = openLifecyclePool(t, adminRWDSN, 2)
	}
	if adminRODSN := os.Getenv("MEMOH_IAM_ADMIN_RO_TEST_DSN"); adminRODSN != "" {
		adminReader = openLifecyclePool(t, adminRODSN, 2)
	}
	if workerDSN := os.Getenv("MEMOH_IAM_WORKER_TEST_DSN"); workerDSN != "" {
		workerPool = openLifecyclePool(t, workerDSN, 2)
	}
	return pool, adminWriter, adminReader, workerPool
}

func migrateIAMOSSSchema(ctx context.Context, cfg db.MigrateConfig) error {
	if err := db.MigrateUp(ctx, cfg, migrations.FS); err != nil {
		return err
	}
	return jobs.MigrateWithConfig(ctx, cfg, app.RiverMigrateOptions())
}

func openLifecyclePool(t *testing.T, dsn string, maxConns int32) *db.Pool {
	t.Helper()
	poolCfg := db.DefaultPoolConfig()
	poolCfg.DSN = config.NewSecret(dsn)
	poolCfg.MinConns, poolCfg.MaxConns = 0, maxConns
	pool, err := db.Open(t.Context(), poolCfg)
	okResult(t, err)
	t.Cleanup(pool.Close)
	return pool
}

func sendAndVerify(
	t *testing.T,
	browser lifecycleBrowser,
	mail *lifecycleMailRecorder,
	email, invite, cookieName string,
) (*iamv1.VerifyEmailOTPResponse, string) {
	t.Helper()
	challengeResp, err := browser.auth.SendEmailOTP(t.Context(), &iamv1.SendEmailOTPRequest{
		Email:                 email,
		TenantInvitationToken: invite,
	})
	okResult(t, err)
	verifyCtx, verifyInfo := connect.NewClientContext(t.Context())
	verifyResp, err := browser.auth.VerifyEmailOTP(verifyCtx, &iamv1.VerifyEmailOTPRequest{
		ChallengeId:           challengeResp.GetChallengeId(),
		Code:                  mail.lastCode(),
		TenantInvitationToken: invite,
	})
	okResult(t, err)
	if verifyResp.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED {
		t.Fatalf("expected authenticated OTP outcome, got %v", verifyResp.GetOutcome())
	}
	token := extractCookieToken(verifyInfo.ResponseHeader(), cookieName)
	if token == "" {
		t.Fatal("login did not issue a session cookie")
	}
	return verifyResp, token
}

func completeStepUp(t *testing.T, browser lifecycleBrowser, mail *lifecycleMailRecorder) {
	t.Helper()
	beginResp, err := browser.account.BeginStepUp(t.Context(), &iamv1.BeginStepUpRequest{})
	okResult(t, err)
	_, err = browser.account.VerifyStepUp(t.Context(), &iamv1.VerifyStepUpRequest{
		ChallengeId: beginResp.GetChallengeId(),
		OtpCode:     mail.lastCode(),
	})
	okResult(t, err)
}

func extractCookieToken(headers *connect.Header, name string) string {
	for _, c := range (&http.Response{Header: http.Header{httpkit.HeaderSetCookie: headers.Values(httpkit.HeaderSetCookie)}}).Cookies() {
		if c.Name == name && c.Value != "" {
			return c.Value
		}
	}
	return ""
}

func tenantCtx(ctx context.Context, tenantID string) context.Context {
	out, info := connect.NewClientContext(ctx)
	if tenantID != "" {
		info.RequestHeader().Set(httpkit.DefaultTenantHeader, tenantID)
	}
	return out
}

func patTenantCtx(ctx context.Context, rawPAT, tenantID string) context.Context {
	out, info := connect.NewClientContext(ctx)
	info.RequestHeader().Set("Authorization", "Bearer "+rawPAT)
	if tenantID != "" {
		info.RequestHeader().Set(httpkit.DefaultTenantHeader, tenantID)
	}
	return out
}

func okResult(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
