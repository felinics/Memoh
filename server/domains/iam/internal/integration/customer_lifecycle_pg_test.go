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
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/team"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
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
	team    iamv1connect.TeamServiceClient
	origin  *url.URL
}

type lifecycleMailRecorder struct {
	mu            sync.Mutex
	criticalCalls int
	code          string
	inviteToken   string
}

type lifecycleMailJobArgs struct {
	KindName string `json:"kind_name"`
	DedupKey string `json:"dedup_key"`
}

type spiStats struct {
	createTeamQueries int
	transferChecks    int
	deleteChecks      int
	lastOwnedTeamIDs  []public.TeamID
}

type spiProbe struct {
	mu                sync.Mutex
	createTeamQueries int
	lastOwnedTeamIDs  []public.TeamID
	transferChecks    int
	deleteChecks      int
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
		team:    iamv1connect.NewTeamServiceClient(cli),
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
	return jobs.BatchItem{Args: lifecycleMailJobArgs{KindName: "security_alert", DedupKey: mail.DedupKey}}, nil
}

func (m *lifecycleMailRecorder) PrepareTeamInvitation(_ context.Context, mail iamspi.TeamInvitationMail) (jobs.BatchItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.inviteToken = strings.TrimPrefix(mail.ActionPath.Reveal(), iam.DefaultConfig().Routes.TeamInvitePathPrefix)
	return jobs.BatchItem{Args: lifecycleMailJobArgs{KindName: "team_invitation", DedupKey: mail.DedupKey}}, nil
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

func (p *spiProbe) middlewares() iamspi.TeamAdmissionMiddlewares {
	return iamspi.TeamAdmissionMiddlewares{
		CreateTeam: []iamspi.CreateTeamMiddleware{
			func(ctx context.Context, scope db.ScopedReader, ownerUserID public.UserID, ownedTeamIDs []public.TeamID, next func(context.Context) error) error {
				p.mu.Lock()
				p.lastOwnedTeamIDs = slices.Clone(ownedTeamIDs)
				p.mu.Unlock()
				if len(ownedTeamIDs) > 0 {
					// Prove db.WithTeamReadScope switches FORCE RLS team scope read-only on the same tx.
					if scopeErr := db.WithTeamReadScope(ctx, scope, ownedTeamIDs[0].UUID(), func(rCtx context.Context, r db.Reader) error {
						_, teamErr := store.New().GetTeamByID(rCtx, r, ownedTeamIDs[0])
						return teamErr
					}); scopeErr != nil {
						return fmt.Errorf("SPI middleware WithTeamReadScope failed: %w", scopeErr)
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
				p.createTeamQueries++
				p.mu.Unlock()
				return nil
			},
		},
		TransferOwnership: []iamspi.TransferOwnershipMiddleware{
			func(ctx context.Context, scope db.ScopedReader, _ public.TeamID, _, toOwnerID public.UserID, _ []public.TeamID, next func(context.Context) error) error {
				if _, qErr := store.New().GetUserByID(ctx, scope, toOwnerID); qErr != nil {
					return fmt.Errorf("SPI transfer middleware query failed: %w", qErr)
				}
				p.mu.Lock()
				p.transferChecks++
				p.mu.Unlock()
				return next(ctx)
			},
		},
		DeleteTeam: []iamspi.DeleteTeamMiddleware{
			func(ctx context.Context, r db.Reader, teamID public.TeamID, _ public.UserID, next func(context.Context) error) error {
				if _, qErr := store.New().GetTeamByID(ctx, r, teamID); qErr != nil {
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
		createTeamQueries: p.createTeamQueries,
		transferChecks:    p.transferChecks,
		deleteChecks:      p.deleteChecks,
		lastOwnedTeamIDs:  slices.Clone(p.lastOwnedTeamIDs),
	}
}

func TestCustomerLifecycleOnTenantPostgres(t *testing.T) {
	pool, adminWriter, adminReader, workerPool := openLifecycleRolePools(t)

	// Single-tx SPI admission middleware proves CreateTeam, TransferOwnership, and DeleteTeam
	// pre-fetch owned team IDs on the same tx and run read-only checks on MaxConns=1 without
	// ErrNestedTx or connection-pool deadlock.
	probe := &spiProbe{}
	cfg := iam.DefaultConfig()
	cfg.Tenancy.Mode = public.TenancyModeMulti
	cfg.Admission = iam.AdmissionConfig{
		OpenSignup:            true,
		AllowTeamInviteSignup: true,
	}
	cfg.OTPPepper = config.NewSecret(uuid.NewV4().String())
	mail := &lifecycleMailRecorder{}
	jobEnq := &jobstest.FakeEnqueuer{}
	pub := events.NewTxPublisher(jobEnq, events.NewSubscriberRegistry())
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
			TeamMiddlewares: probe.middlewares(),
			SignupAdmission: admission,
			Mailer:          mail,
		},
	})

	sessionCookieName := public.SessionCookieName(cfg.SessionCookieName, false)
	pubSrv := mountIAMTestServer(t, mod, sessionCookieName)

	ctx := t.Context()
	setPolicy := func(openSignup, allowTeamInviteSignup bool) {
		t.Helper()
		admission.SetPolicyOverride(&public.AdmissionPolicy{
			OpenSignup:            openSignup,
			AllowTeamInviteSignup: allowTeamInviteSignup,
		})
	}
	ownerBrowser := newLifecycleBrowser(t, pubSrv)

	email := uuid.NewV4().String() + "@example.test"
	login, firstSessionToken := sendAndVerify(t, ownerBrowser, mail, email, "", sessionCookieName)
	if login.GetUser().GetEmail() != email || len(login.GetTeams()) != 1 || login.GetTeams()[0].GetMember().GetRole() != string(public.RoleOwner) {
		t.Fatalf("open signup did not create an owner and personal team: %+v", login)
	}
	if stats := probe.snapshot(); stats.createTeamQueries < 1 {
		t.Fatalf("expected single-tx SPI CreateTeam middleware to run on signup, got %d calls", stats.createTeamQueries)
	}
	mineResp, err := ownerBrowser.team.ListMyTeams(ctx, &iamv1.ListMyTeamsRequest{})
	okResult(t, err)
	mine := mineResp.GetItems()
	if len(mine) != 1 || mine[0].GetTeam().GetId() != login.GetActiveTeamId() {
		t.Fatalf("ListMyTeams returned unexpected memberships: %+v", mine)
	}
	ownerTeamIDStr := mine[0].GetTeam().GetId()
	_, leaveErr := ownerBrowser.team.LeaveTeam(teamCtx(ctx, ownerTeamIDStr), &iamv1.LeaveTeamRequest{})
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
	if len(approvedLogin.GetTeams()) != 1 || approvedLogin.GetTeams()[0].GetMember().GetRole() != string(public.RoleOwner) {
		t.Fatalf("a staff-approved email could not create a personal team in INVITE_ONLY: %+v", approvedLogin)
	}
	inviteEmail := uuid.NewV4().String() + "@example.test"
	before := mail.criticalCount()
	suppressedResp, err := modeSwitchBrowser.auth.SendEmailOTP(ctx, &iamv1.SendEmailOTPRequest{Email: inviteEmail})
	okResult(t, err)
	suppressedID, parseErr := uuid.Parse(suppressedResp.GetChallengeId())
	okResult(t, parseErr)
	if suppressedID == uuid.Nil() || !suppressedResp.GetExpiresAt().AsTime().After(time.Now()) || mail.criticalCount() != before {
		t.Fatalf("suppressed branch sent a message or returned a distinguishable shape: %+v", suppressedResp)
	}
	_, err = ownerBrowser.team.CreateTeamInvitation(teamCtx(ctx, ownerTeamIDStr), &iamv1.CreateTeamInvitationRequest{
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
	invitedTeamsResp, err := invitedBrowser.team.ListMyTeams(ctx, &iamv1.ListMyTeamsRequest{})
	okResult(t, err)
	invitedTeams := invitedTeamsResp.GetItems()
	if len(invitedTeams) != 1 || invitedTeams[0].GetTeam().GetId() != ownerTeamIDStr || invitedTeams[0].GetMember().GetRole() != string(public.RoleMember) {
		t.Fatalf("invited signup did not join exactly the target team: %+v", invitedTeams)
	}
	_, delErr := invitedBrowser.team.ScheduleTeamDeletion(teamCtx(ctx, ownerTeamIDStr), &iamv1.ScheduleTeamDeletionRequest{})
	rpckittest.RequireCode(t, delErr, connect.CodePermissionDenied, authctx.CodeForbidden)
	completeStepUp(t, ownerBrowser, mail)
	_, transferErr := ownerBrowser.team.TransferTeamOwnership(teamCtx(ctx, ownerTeamIDStr), &iamv1.TransferTeamOwnershipRequest{
		UserId: invitedLogin.GetUser().GetId(),
	})
	okResult(t, transferErr)
	if stats := probe.snapshot(); stats.transferChecks < 1 {
		t.Fatalf("expected single-tx SPI TransferOwnership middleware to run, got %d", stats.transferChecks)
	}
	_, delErr = ownerBrowser.team.ScheduleTeamDeletion(teamCtx(ctx, ownerTeamIDStr), &iamv1.ScheduleTeamDeletionRequest{})
	rpckittest.RequireCode(t, delErr, connect.CodePermissionDenied, authctx.CodeForbidden)
	completeStepUp(t, invitedBrowser, mail)
	scheduledResp, err := invitedBrowser.team.ScheduleTeamDeletion(teamCtx(ctx, ownerTeamIDStr), &iamv1.ScheduleTeamDeletionRequest{})
	okResult(t, err)
	if stats := probe.snapshot(); stats.deleteChecks < 1 {
		t.Fatalf("expected single-tx SPI DeleteTeam middleware to run, got %d", stats.deleteChecks)
	}
	scheduled := scheduledResp.GetTeam()
	if scheduled.GetStatus() != string(public.TeamPendingDeletion) || scheduled.GetDeleteAfter() == nil {
		t.Fatalf("unexpected scheduled team deletion state: %+v", scheduled)
	}
	_, teamErr := invitedBrowser.team.GetCurrentTeam(teamCtx(ctx, ownerTeamIDStr), &iamv1.GetCurrentTeamRequest{})
	rpckittest.RequireCode(t, teamErr, connect.CodePermissionDenied, authctx.CodeTeamRequired)

	// Admin SuspendTeam on role_admin_rw + GDPR account erasure under FORCE RLS and WithTeamScope:
	// approvedLogin owns 1 ACTIVE team (approvedTeamID). Create a second team (suspendedTeamID),
	// schedule approvedTeamID for deletion, suspend suspendedTeamID via AdminWriter, and verify
	// DeleteMyAccount succeeds without GDPR deadlock (expedites PENDING_DELETION to DELETED and
	// detaches SUSPENDED team).
	if adminWriter != nil {
		approvedTeamIDStr := approvedLogin.GetActiveTeamId()
		approvedTeamID, parseTeamErr := public.ParseTeamID(approvedTeamIDStr)
		okResult(t, parseTeamErr)
		approvedUserID, parseUserErr := public.ParseUserID(approvedLogin.GetUser().GetId())
		okResult(t, parseUserErr)

		secondTeamResp, teamCreateErr := approvedBrowser.team.CreateTeam(ctx, &iamv1.CreateTeamRequest{
			Slug:        "gdpr-susp-" + uuid.NewV4().String()[:8],
			DisplayName: "Suspended Team",
		})
		okResult(t, teamCreateErr)
		lastOwnedTeamIDs := probe.snapshot().lastOwnedTeamIDs
		if len(lastOwnedTeamIDs) != 1 || lastOwnedTeamIDs[0] != approvedTeamID {
			t.Fatalf("expected CreateTeamMiddleware ownedTeamIDs=[%s], got %v", approvedTeamID, lastOwnedTeamIDs)
		}
		suspendedTeamIDStr := secondTeamResp.GetMembership().GetTeam().GetId()
		suspendedTeamID, parseSuspErr := public.ParseTeamID(suspendedTeamIDStr)
		okResult(t, parseSuspErr)

		// Verify CreateTeam updated last_team_id, SetLastTeam rejects foreign teams, and fresh login lands on persisted last_team_id.
		meAfterCreate, meErr := approvedBrowser.account.GetMe(ctx, &iamv1.GetMeRequest{})
		okResult(t, meErr)
		if meAfterCreate.GetUser().GetLastTeamId() != suspendedTeamIDStr {
			t.Fatalf("GetMe.last_team_id after CreateTeam = %q, want %q", meAfterCreate.GetUser().GetLastTeamId(), suspendedTeamIDStr)
		}
		_, foreignLastErr := approvedBrowser.account.SetLastTeam(ctx, &iamv1.SetLastTeamRequest{TeamId: ownerTeamIDStr})
		rpckittest.RequireCode(t, foreignLastErr, connect.CodePermissionDenied, public.CodeTeamForbidden)
		setBackResp, setBackErr := approvedBrowser.account.SetLastTeam(ctx, &iamv1.SetLastTeamRequest{TeamId: approvedTeamIDStr})
		okResult(t, setBackErr)
		if setBackResp.GetLastTeamId() != approvedTeamIDStr {
			t.Fatalf("SetLastTeam = %q, want %q", setBackResp.GetLastTeamId(), approvedTeamIDStr)
		}
		_, setSecondErr := approvedBrowser.account.SetLastTeam(ctx, &iamv1.SetLastTeamRequest{TeamId: suspendedTeamIDStr})
		okResult(t, setSecondErr)
		reloginBrowser := newLifecycleBrowser(t, pubSrv)
		reloginResp, _ := sendAndVerify(t, reloginBrowser, mail, approvedEmail, "", sessionCookieName)
		if reloginResp.GetActiveTeamId() != suspendedTeamIDStr || reloginResp.GetUser().GetLastTeamId() != suspendedTeamIDStr {
			t.Fatalf("relogin landed on active=%q last=%q, want %q", reloginResp.GetActiveTeamId(), reloginResp.GetUser().GetLastTeamId(), suspendedTeamIDStr)
		}

		// Verify ListTeamsByIDsGlobal batch loader works on live PG18.
		teamMap, listErr := mod.ListTeamsByIDsGlobal(ctx, []public.TeamID{approvedTeamID, suspendedTeamID})
		okResult(t, listErr)
		if len(teamMap) != 2 {
			t.Fatalf("ListTeamsByIDsGlobal returned %d teams, want 2", len(teamMap))
		}

		// Suspend second team on role_admin_rw via HostAdminAdapter (proves WithTeamScope on AdminWriter).
		var suspTeam public.Team
		suspErr := adminWriter.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
			var txErr error
			suspTeam, _, txErr = mod.HostAdminAdapter().SuspendTeamTx(txCtx, tx, suspendedTeamID, time.Now().UTC())
			return txErr
		})
		okResult(t, suspErr)
		if suspTeam.Status != public.TeamActive || !suspTeam.IsSuspended() || suspTeam.SuspendedAt == nil {
			t.Fatalf("SuspendTeamTx = status:%s suspended:%v suspended_at:%v, want ACTIVE + suspended",
				suspTeam.Status, suspTeam.IsSuspended(), suspTeam.SuspendedAt)
		}

		// Complete step-up verification on approvedBrowser so DeleteMyAccount and ScheduleTeamDeletion pass step-up check.
		completeStepUp(t, approvedBrowser, mail)

		// While approvedTeamID is still ACTIVE, DeleteMyAccount must fail with CodeSoleOwnerMustTransferOrDeleteTeam.
		_, activeDelErr := approvedBrowser.account.DeleteMyAccount(ctx, &iamv1.DeleteMyAccountRequest{})
		rpckittest.RequireCode(t, activeDelErr, connect.CodeFailedPrecondition, public.CodeSoleOwnerMustTransferOrDeleteTeam)

		// Schedule approvedTeamID for deletion; now the user owns only PENDING_DELETION + SUSPENDED teams.
		schedTeamResp, schedErr := approvedBrowser.team.ScheduleTeamDeletion(teamCtx(ctx, approvedTeamIDStr), &iamv1.ScheduleTeamDeletionRequest{})
		okResult(t, schedErr)
		deleteAfter := schedTeamResp.GetTeam().GetDeleteAfter()
		if deleteAfter == nil {
			t.Fatal("ScheduleTeamDeletion returned nil DeleteAfter")
		}

		// Verify periodic recovery sweeper query on real PG18 via role_system_ro: excluded before deadline,
		// keyset-paginated in (delete_after ASC, id ASC) order after deadline.
		sweeper := team.New(team.Deps{
			SystemReader: workerPool,
			GlobalReader: adminReader,
			TeamPurge:    store.New().Repositories().TeamPurge,
		})
		beforeDue, _, _, scanBeforeErr := sweeper.ScanExpiredPendingDeletionTeams(ctx, time.Now().UTC(), ports.TeamPurgeCursor{}, 10)
		okResult(t, scanBeforeErr)
		if len(beforeDue) != 0 {
			t.Fatalf("ScanExpiredPendingDeletionTeams before DeleteAfter = %v, want empty", beforeDue)
		}
		scanNow := deleteAfter.AsTime().Add(time.Minute)
		var scanned []public.TeamID
		var cursor ports.TeamPurgeCursor
		for range 10 {
			page, nextCursor, hasMore, scanPageErr := sweeper.ScanExpiredPendingDeletionTeams(ctx, scanNow, cursor, 1)
			okResult(t, scanPageErr)
			scanned = append(scanned, page...)
			cursor = nextCursor
			if !hasMore {
				break
			}
		}
		if len(scanned) < 2 || scanned[len(scanned)-1] != approvedTeamID {
			t.Fatalf("keyset-paginated ScanExpiredPendingDeletionTeams = %v, want >=2 entries ending with %s", scanned, approvedTeamID)
		}
		afterCursor, _, _, scanNextErr := sweeper.ScanExpiredPendingDeletionTeams(ctx, scanNow, cursor, 10)
		okResult(t, scanNextErr)
		if len(afterCursor) != 0 {
			t.Fatalf("ScanExpiredPendingDeletionTeams after final cursor = %v, want empty", afterCursor)
		}

		// DeleteMyAccount must succeed cleanly under real FORCE RLS without deadlocking.
		_, eraseErr := approvedBrowser.account.DeleteMyAccount(ctx, &iamv1.DeleteMyAccountRequest{})
		okResult(t, eraseErr)

		// Verify user is tombstoned, PENDING_DELETION team was expedited to DELETED, and SUSPENDED team remains SUSPENDED.
		tombstoned, userReadErr := mod.GetUserByIDGlobal(ctx, approvedUserID)
		okResult(t, userReadErr)
		if tombstoned.Status != public.UserDeletedTombstone {
			t.Fatalf("erased user status = %s, want DELETED_TOMBSTONE", tombstoned.Status)
		}
		expedited, expReadErr := mod.GetTeamByIDGlobal(ctx, approvedTeamID)
		okResult(t, expReadErr)
		if expedited.Status != public.TeamDeleted {
			t.Fatalf("PENDING_DELETION team status after account erasure = %s, want DELETED", expedited.Status)
		}
		stillSuspended, suspReadErr := mod.GetTeamByIDGlobal(ctx, suspendedTeamID)
		okResult(t, suspReadErr)
		if stillSuspended.Status != public.TeamActive || !stillSuspended.IsSuspended() {
			t.Fatalf("SUSPENDED team after account erasure = status:%s suspended:%v, want ACTIVE + suspended",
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
			cookie, err := r.Cookie(sessionCookieName)
			if errors.Is(err, http.ErrNoCookie) || strings.TrimSpace(cookie.Value) == "" {
				return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
			}
			var (
				teamID       uuid.UUID
				teamSupplied bool
			)
			if rawTeam := strings.TrimSpace(r.Header.Get(httpkit.DefaultTeamHeader)); rawTeam != "" {
				parsed, parseErr := public.ParseTeamID(rawTeam)
				if parseErr != nil {
					return authctx.AuthContext{}, apperr.FieldError("auth.invalid_team_header", "invalid team header", "x_team_id", apperr.ViolationInvalidFormat, "invalid team header")
				}
				teamID, teamSupplied = parsed.UUID(), true
			}
			return mod.CredentialResolver().ResolveCredential(r.Context(), public.CredentialRequest{
				Token:        cookie.Value,
				Kind:         authctx.CredentialSession,
				TeamID:       teamID,
				TeamSupplied: teamSupplied,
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
	if err := db.MigrateUp(ctx, cfg, migrations.FS, "."); err != nil {
		return err
	}
	return jobs.MigrateWithConfig(ctx, cfg)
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
		Email:               email,
		TeamInvitationToken: invite,
	})
	okResult(t, err)
	verifyCtx, verifyInfo := connect.NewClientContext(t.Context())
	verifyResp, err := browser.auth.VerifyEmailOTP(verifyCtx, &iamv1.VerifyEmailOTPRequest{
		ChallengeId:         challengeResp.GetChallengeId(),
		Code:                mail.lastCode(),
		TeamInvitationToken: invite,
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

func teamCtx(ctx context.Context, teamID string) context.Context {
	out, info := connect.NewClientContext(ctx)
	if teamID != "" {
		info.RequestHeader().Set(httpkit.DefaultTeamHeader, teamID)
	}
	return out
}

func okResult(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
