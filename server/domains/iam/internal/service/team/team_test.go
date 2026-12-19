package team_test

import (
	"bytes"
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/team"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type collidingTeamRepo struct {
	*iamtest.TeamRepo
	failRemaining int
	seenSlugs     []string
}

func (r *collidingTeamRepo) InsertTeam(ctx context.Context, tx db.Tx, teamRec public.Team) (public.Team, error) {
	r.seenSlugs = append(r.seenSlugs, teamRec.Slug)
	if r.failRemaining > 0 {
		r.failRemaining--
		return public.Team{}, apperr.New(apperr.KindConflict, public.CodeTeamSlugTaken, "team slug is already taken")
	}
	return r.TeamRepo.InsertTeam(ctx, tx, teamRec)
}

func TestSingleTxSPIMiddlewareAndPATScopeEnforcementAndPagination(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	owner := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized, u.DisplayName = "owner@example.com", "owner@example.com", "Owner"
	})
	member := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized, u.DisplayName = "member@example.com", "member@example.com", "Member"
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(owner, member)
	tx := &dbtest.FakeTeamTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	sysReader := &dbtest.FakeSystemReadRunner{}
	pub := &eventstest.FakePublisher{}
	enq := jobstest.NewFakeEnqueuer(jobs.NewRegistry())

	// Verify SPI CreateTeam/TransferOwnership/DeleteTeam receive active tx ScopedReader/Reader
	// and pre-fetched owned team IDs in the SAME transaction without nested tx errors.
	var (
		createScopeSeen    bool
		createOwnedTeamIDs []public.TeamID
		transferScopeSeen  bool
		transferToOwnerIDs []public.TeamID
		deleteReaderSeen   bool
	)
	mw := iamspi.TeamAdmissionMiddlewares{
		CreateTeam: []iamspi.CreateTeamMiddleware{
			func(ctx context.Context, scope db.ScopedReader, _ public.UserID, ownedTeamIDs []public.TeamID, next func(context.Context) error) error {
				createScopeSeen = scope != nil
				createOwnedTeamIDs = ownedTeamIDs
				return next(ctx)
			},
		},
		TransferOwnership: []iamspi.TransferOwnershipMiddleware{
			func(ctx context.Context, scope db.ScopedReader, _ public.TeamID, _, _ public.UserID, toOwnerTeamIDs []public.TeamID, next func(context.Context) error) error {
				transferScopeSeen = scope != nil
				transferToOwnerIDs = toOwnerTeamIDs
				return next(ctx)
			},
		},
		DeleteTeam: []iamspi.DeleteTeamMiddleware{
			func(ctx context.Context, r db.Reader, _ public.TeamID, _ public.UserID, next func(context.Context) error) error {
				deleteReaderSeen = r != nil
				return next(ctx)
			},
		},
	}

	clock := shared.NewClock(func() time.Time { return now })
	policy := shared.NewPolicy(nil, public.EnvLive)
	settings := shared.CustomerSettings{
		TeamDeletionGrace: 7 * 24 * time.Hour,
		Admission:         public.AdmissionPolicy{AllowTeamInviteSignup: true},
	}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	rates := shared.NewRateGuard(redistest.NewFakeRateLimiter(true), nil, shared.RateLimitSettings{Invite: 10})
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)

	svc := team.New(team.Deps{
		Tx:           tx,
		SystemReader: sysReader,
		Users:        st.Users,
		Teams:        st.Teams,
		TeamMembers:  st.Teams,
		TeamPurge:    st.Teams,
		Invitations:  st.Invitations,
		Events:       pub,
		Jobs:         enq,
		Flags:        flags.NewStore(nil, nil),
		Mailer:       shared.NewOutboundMailer(&iamtest.FakeOutboundMailer{}, enq, nil),
		Middlewares:  mw,
		Sessions:     sessions,
		Security:     security,
		Rates:        rates,
		Policy:       policy,
		CursorSealer: iamtest.NewTestCursorSealer(),
		Clock:        clock,
		Settings:     settings,
	})

	created, err := svc.CreateTeam(t.Context(), public.CreateTeamInput{
		OwnerID:     owner.ID,
		Slug:        "alpha-team",
		DisplayName: "Alpha Team",
	})
	if err != nil {
		t.Fatalf("CreateTeam failed: %v", err)
	}
	if !createScopeSeen {
		t.Fatal("expected SPI CreateTeamMiddleware to receive active tx db.ScopedReader")
	}
	if len(createOwnedTeamIDs) != 0 {
		t.Fatalf("expected 0 pre-existing owned teams on first CreateTeam, got %v", createOwnedTeamIDs)
	}

	// Add second member directly to test pagination and transfer.
	st.Teams.SeedMember(public.TeamMember{
		TeamID:   created.Team.ID,
		UserID:   member.ID,
		Role:     public.RoleAdmin,
		JoinedAt: now.Add(time.Minute),
	})

	// Machine PAT held by OWNER without PermInvitationManage must be rejected on CreateInvitation.
	patCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialPAT,
		ActorID:        owner.ID.UUID(),
		TeamID:         created.Team.ID.UUID(),
		Permissions:    []authctx.Permission{public.PermTeamRead},
	})
	_, err = svc.CreateInvitation(patCtx, public.CreateTeamInvitationInput{
		TeamID:  created.Team.ID,
		ActorID: owner.ID,
		Email:   "newbie@example.com",
		Role:    public.RoleMember,
	})
	_ = apperrtest.RequireKind(t, err, apperr.KindPermissionDenied)

	// Bidirectional pagination on ListTeamMembers (page_size=1 returns page 1 + cursor, page 2 returns remaining item + prev cursor).
	page1, err := svc.ListTeamMembers(t.Context(), public.ListTeamMembersInput{
		TeamID:   created.Team.ID,
		ActorID:  owner.ID,
		PageSize: 1,
	})
	if err != nil || len(page1.Items) != 1 || page1.NextPageToken == "" || page1.PrevPageToken != "" {
		t.Fatalf("ListTeamMembers page1 = (%d items, next=%q, prev=%q, err=%v)", len(page1.Items), page1.NextPageToken, page1.PrevPageToken, err)
	}
	page2, err := svc.ListTeamMembers(t.Context(), public.ListTeamMembersInput{
		TeamID:    created.Team.ID,
		ActorID:   owner.ID,
		PageSize:  1,
		PageToken: page1.NextPageToken,
	})
	if err != nil || len(page2.Items) != 1 || page2.NextPageToken != "" || page2.PrevPageToken == "" {
		t.Fatalf("ListTeamMembers page2 = (%d items, next=%q, prev=%q, err=%v)", len(page2.Items), page2.NextPageToken, page2.PrevPageToken, err)
	}
	back1, err := svc.ListTeamMembers(t.Context(), public.ListTeamMembersInput{
		TeamID:    created.Team.ID,
		ActorID:   owner.ID,
		PageSize:  1,
		PageToken: page2.PrevPageToken,
	})
	if err != nil || len(back1.Items) != 1 || back1.Items[0].UserID != page1.Items[0].UserID || back1.PrevPageToken != "" || back1.NextPageToken == "" {
		t.Fatalf("ListTeamMembers prev->page1 = (%+v, err=%v)", back1, err)
	}
	// Invalid cursor returns KindInvalidInput / pagination.invalid_page_token.
	_, err = svc.ListTeamMembers(t.Context(), public.ListTeamMembersInput{
		TeamID:    created.Team.ID,
		ActorID:   owner.ID,
		PageToken: "not-a-valid-cursor",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, pagination.CodeInvalidPageToken)

	// Batch TeamReader ListTeamsByIDsGlobal deduplicates duplicate IDs and drops zero IDs.
	batch, err := svc.ListTeamsByIDsGlobal(t.Context(), []public.TeamID{created.Team.ID, {}, created.Team.ID})
	if err != nil || len(batch) != 1 || batch[created.Team.ID].Slug != "alpha-team" || !slices.Equal(st.Teams.LastListByIDs(), []public.TeamID{created.Team.ID}) {
		t.Fatalf("ListTeamsByIDsGlobal = (%+v, %v, queried=%v)", batch, err, st.Teams.LastListByIDs())
	}

	// Authenticated customer session with empty SessionID must ALWAYS fail closed on step-up actions.
	emptySessCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		ActorID:        owner.ID.UUID(),
		TeamID:         created.Team.ID.UUID(),
		SessionID:      "",
		Permissions:    public.PermissionsForRole(public.RoleOwner),
	})
	_, emptyErr := svc.TransferOwnership(emptySessCtx, public.TeamMemberInput{
		TeamID:  created.Team.ID,
		ActorID: owner.ID,
		UserID:  member.ID,
	})
	_ = apperrtest.RequireCode(t, emptyErr, public.CodeTeamForbidden)
	_, emptyErr = svc.ScheduleTeamDeletion(emptySessCtx, public.TeamActor{
		TeamID:  created.Team.ID,
		ActorID: owner.ID,
	})
	_ = apperrtest.RequireCode(t, emptyErr, public.CodeTeamForbidden)

	// TransferOwnership + ScheduleTeamDeletion verify single-tx ScopedReader/Reader injection.
	if _, transferErr := svc.TransferOwnership(t.Context(), public.TeamMemberInput{
		TeamID:  created.Team.ID,
		ActorID: owner.ID,
		UserID:  member.ID,
	}); transferErr != nil {
		t.Fatalf("TransferOwnership failed: %v", transferErr)
	}
	if !transferScopeSeen || len(transferToOwnerIDs) != 0 {
		t.Fatalf("expected SPI TransferOwnershipMiddleware to receive active tx db.ScopedReader and 0 owned teams, got seen=%v ids=%v", transferScopeSeen, transferToOwnerIDs)
	}
	if _, delErr := svc.ScheduleTeamDeletion(t.Context(), public.TeamActor{TeamID: created.Team.ID, ActorID: member.ID}); delErr != nil {
		t.Fatalf("ScheduleTeamDeletion failed: %v", delErr)
	}
	if !deleteReaderSeen {
		t.Fatal("expected SPI DeleteTeamMiddleware to receive active tx db.Reader")
	}

	// ListMyTeams status filter honors PENDING_DELETION for owner.
	pending, err := svc.ListMyTeams(t.Context(), public.ListMyTeamsInput{
		ActorID:  member.ID,
		Statuses: []public.TeamStatus{public.TeamPendingDeletion},
	})
	if err != nil || len(pending.Items) != 1 || pending.Items[0].Team.Status != public.TeamPendingDeletion {
		t.Fatalf("ListMyTeams(PENDING_DELETION) = (%+v, %v)", pending, err)
	}

	// Second CreateTeam for member passes the already-owned PENDING_DELETION team ID into CreateTeamMiddleware.
	if _, err := svc.CreateTeam(t.Context(), public.CreateTeamInput{
		OwnerID:     member.ID,
		Slug:        "beta-team",
		DisplayName: "Beta Team",
	}); err != nil {
		t.Fatalf("second CreateTeam failed: %v", err)
	}
	if len(createOwnedTeamIDs) != 1 || createOwnedTeamIDs[0] != created.Team.ID {
		t.Fatalf("expected CreateTeamMiddleware to receive pre-fetched ownedTeamIDs=[%s], got %v", created.Team.ID, createOwnedTeamIDs)
	}
}

func TestInvitationDedupResendGetCurrentTeamRoleAndNegativeLimit(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	curTime := now
	owner := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized, u.DisplayName = "owner@example.com", "owner@example.com", "Owner"
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(owner)
	mailer := &iamtest.FakeOutboundMailer{}
	enq := jobstest.NewFakeEnqueuer(jobs.NewRegistry())
	tx := &dbtest.FakeTeamTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return curTime })
	policy := shared.NewPolicy(nil, public.EnvLive)
	settings := shared.CustomerSettings{
		InvitationTTL: 24 * time.Hour,
		Admission:     public.AdmissionPolicy{AllowTeamInviteSignup: true},
	}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	rates := shared.NewRateGuard(redistest.NewFakeRateLimiter(true), nil, shared.RateLimitSettings{Invite: 20})
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)

	svc := team.New(team.Deps{
		Tx: tx, Users: st.Users, Teams: st.Teams, TeamMembers: st.Teams, TeamPurge: st.Teams, Invitations: st.Invitations,
		Events: pub, Jobs: enq, Mailer: shared.NewOutboundMailer(mailer, enq, nil), Sessions: sessions, Security: security, Rates: rates,
		Policy: policy, CursorSealer: iamtest.NewTestCursorSealer(), Clock: clock, Settings: settings,
	})

	created, err := svc.CreateTeam(t.Context(), public.CreateTeamInput{OwnerID: owner.ID, Slug: "gamma", DisplayName: "Gamma"})
	if err != nil {
		t.Fatalf("CreateTeam: %v", err)
	}
	teamID := created.Team.ID

	// 1. GetCurrentTeam resolves caller's role for session/PAT and empty role for Team API key.
	ownerSess := iamtest.NewTestSession(owner.ID, func(s *public.Session) {
		s.CreatedAt = now
		s.ExpiresAt = now.Add(24 * time.Hour)
	})
	st.Sessions.Seed(ownerSess)
	ownerCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		ActorID:        owner.ID.UUID(),
		TeamID:         teamID.UUID(),
		SessionID:      public.FormatSessionID(ownerSess.ID),
		Permissions:    public.PermissionsForRole(public.RoleOwner),
	})
	gotTeam, gotRole, err := svc.GetCurrentTeam(ownerCtx, teamID)
	if err != nil || gotTeam.ID != teamID || gotRole != public.RoleOwner {
		t.Fatalf("GetCurrentTeam(session) = (%+v, %q, %v), want OWNER", gotTeam, gotRole, err)
	}
	apiKeyCtx := authctxtest.WithMachine(t.Context(), uuid.Nil(), teamID.UUID(), authctx.CredentialTeamAPIKey, public.PermTeamRead)
	_, apiKeyRole, err := svc.GetCurrentTeam(apiKeyCtx, teamID)
	if err != nil || apiKeyRole != "" {
		t.Fatalf("GetCurrentTeam(team_api_key) role = %q, err = %v; want empty role", apiKeyRole, err)
	}

	// 2. Duplicate simultaneous PENDING invitation returns 409 Conflict (iam.team_invitation_already_pending).
	issued1, err := svc.CreateInvitation(ownerCtx, public.CreateTeamInvitationInput{
		TeamID:  teamID,
		ActorID: owner.ID,
		Email:   "Guest@Example.com",
		Role:    public.RoleMember,
	})
	if err != nil {
		t.Fatalf("first CreateInvitation failed: %v", err)
	}
	if issued1.DeliveryMode != public.InvitationDeliveryModeEmail || issued1.ManualInvitePath != "" {
		t.Fatalf("CreateInvitation with mailer = (%q, %q), want EMAIL with empty ManualInvitePath", issued1.DeliveryMode, issued1.ManualInvitePath)
	}
	inv1 := issued1.Invitation
	origDigest := st.Invitations.Digest(inv1.ID)
	_, dupErr := svc.CreateInvitation(ownerCtx, public.CreateTeamInvitationInput{
		TeamID:  teamID,
		ActorID: owner.ID,
		Email:   "guest@example.com",
		Role:    public.RoleAdmin,
	})
	_ = apperrtest.RequireError(t, dupErr, apperr.KindConflict, public.CodeTeamInvitationAlreadyPending)

	// 3. ResendInvitation rotates token digest, extends expiry, and uses a distinct dedup key.
	curTime = now.Add(2 * time.Hour)
	resentIssued, err := svc.ResendInvitation(ownerCtx, public.ResendTeamInvitationInput{
		TeamID:       teamID,
		ActorID:      owner.ID,
		InvitationID: inv1.ID,
	})
	if err != nil {
		t.Fatalf("ResendInvitation failed: %v", err)
	}
	if resentIssued.DeliveryMode != public.InvitationDeliveryModeEmail || resentIssued.ManualInvitePath != "" {
		t.Fatalf("ResendInvitation with mailer = (%q, %q), want EMAIL with empty ManualInvitePath", resentIssued.DeliveryMode, resentIssued.ManualInvitePath)
	}
	resent := resentIssued.Invitation
	if resent.ID != inv1.ID || !resent.ExpiresAt.After(inv1.ExpiresAt) || bytes.Equal(origDigest, st.Invitations.Digest(inv1.ID)) {
		t.Fatalf("ResendInvitation did not rotate token & extend expiry: before=%+v after=%+v", inv1, resent)
	}
	enqueued := mailer.TeamInvitations()
	if len(enqueued) != 2 || enqueued[0].DedupKey == enqueued[1].DedupKey {
		t.Fatalf("expected distinct dedup keys for initial and resent invites, got %+v", enqueued)
	}
	if enqueued[0].RecipientUserID != nil || enqueued[1].RecipientUserID != nil {
		t.Fatalf("expected unregistered guest invitee RecipientUserID=nil, got %+v", enqueued)
	}
	if enq.InsertTxCalls != 2 || len(enq.Enqueued()) != 2 {
		t.Fatalf("expected 2 transactional River job inserts for invites, got insertTxCalls=%d enqueued=%d", enq.InsertTxCalls, len(enq.Enqueued()))
	}

	// 3b. Inviting an already-registered user forwards RecipientUserID and the user's locale on TeamInvitationMail.
	registeredInvitee := iamtest.NewTestUser(func(u *public.User) {
		u.Email = "registered@example.com"
		u.EmailNormalized = "registered@example.com"
		u.DisplayName = "Registered User"
		u.Locale = "ja-JP"
	})
	st.Users.Seed(registeredInvitee)
	if _, regInvErr := svc.CreateInvitation(ownerCtx, public.CreateTeamInvitationInput{
		TeamID: teamID, ActorID: owner.ID, Email: "REGISTERED@example.com", Role: public.RoleMember,
	}); regInvErr != nil {
		t.Fatalf("CreateInvitation(registered) failed: %v", regInvErr)
	}
	enqueuedAfterReg := mailer.TeamInvitations()
	lastMail := enqueuedAfterReg[len(enqueuedAfterReg)-1]
	if lastMail.RecipientUserID == nil || *lastMail.RecipientUserID != registeredInvitee.ID.UUID() || lastMail.Locale != "ja-JP" {
		t.Fatalf("expected registered invitee mail to forward RecipientUserID=%s and locale=ja-JP, got %+v", registeredInvitee.ID.UUID(), lastMail)
	}

	// 4. Revoked invite rejects ResendInvitation (KindPrecondition) and allows creating a fresh invite for same email.
	if _, revErr := svc.RevokeInvitation(ownerCtx, public.RevokeTeamInvitationInput{
		TeamID: teamID, ActorID: owner.ID, InvitationID: inv1.ID,
	}); revErr != nil {
		t.Fatalf("RevokeInvitation failed: %v", revErr)
	}
	_, resendRevokedErr := svc.ResendInvitation(ownerCtx, public.ResendTeamInvitationInput{
		TeamID: teamID, ActorID: owner.ID, InvitationID: inv1.ID,
	})
	_ = apperrtest.RequireError(t, resendRevokedErr, apperr.KindPrecondition, public.CodeTeamInvitationNotPending)
	if _, reinvErr := svc.CreateInvitation(ownerCtx, public.CreateTeamInvitationInput{
		TeamID: teamID, ActorID: owner.ID, Email: "guest@example.com", Role: public.RoleMember,
	}); reinvErr != nil {
		t.Fatalf("CreateInvitation after revoke failed: %v", reinvErr)
	}

	// 5. Negative page_size returns 400 (KindInvalidInput / pagination.invalid_page_size) on ListTeamMembers & ListInvitations.
	_, err = svc.ListTeamMembers(ownerCtx, public.ListTeamMembersInput{TeamID: teamID, ActorID: owner.ID, PageSize: -1})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, pagination.CodeInvalidPageSize)
	_, err = svc.ListInvitations(ownerCtx, public.ListTeamInvitationsInput{TeamID: teamID, ActorID: owner.ID, PageSize: -5})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, pagination.CodeInvalidPageSize)

	// 6. Without OutboundMailer wired, CreateInvitation and ResendInvitation emit MANUAL_LINK with a one-time path and enqueue zero mail jobs.
	noMailSvc := team.New(team.Deps{
		Tx: tx, Users: st.Users, Teams: st.Teams, TeamMembers: st.Teams, TeamPurge: st.Teams, Invitations: st.Invitations,
		Events: pub, Jobs: enq, Sessions: sessions, Security: security, Rates: rates,
		Policy: policy, Clock: clock, Settings: settings,
	})
	jobsBeforeManual := enq.InsertTxCalls
	manualCreated, noMailCreateErr := noMailSvc.CreateInvitation(ownerCtx, public.CreateTeamInvitationInput{
		TeamID: teamID, ActorID: owner.ID, Email: "nomail-guest@example.com", Role: public.RoleMember,
	})
	if noMailCreateErr != nil {
		t.Fatalf("CreateInvitation without mailer failed: %v", noMailCreateErr)
	}
	if manualCreated.DeliveryMode != public.InvitationDeliveryModeManualLink || manualCreated.ManualInvitePath == "" {
		t.Fatalf("CreateInvitation without mailer = (%q, %q), want MANUAL_LINK with non-empty path", manualCreated.DeliveryMode, manualCreated.ManualInvitePath)
	}
	manualDigest1 := st.Invitations.Digest(manualCreated.Invitation.ID)
	curTime = now.Add(4 * time.Hour)
	manualResent, noMailResendErr := noMailSvc.ResendInvitation(ownerCtx, public.ResendTeamInvitationInput{
		TeamID: teamID, ActorID: owner.ID, InvitationID: manualCreated.Invitation.ID,
	})
	if noMailResendErr != nil {
		t.Fatalf("ResendInvitation without mailer failed: %v", noMailResendErr)
	}
	if manualResent.DeliveryMode != public.InvitationDeliveryModeManualLink || manualResent.ManualInvitePath == "" || manualResent.ManualInvitePath == manualCreated.ManualInvitePath {
		t.Fatalf("ResendInvitation without mailer did not rotate manual link: before=%q after=%q", manualCreated.ManualInvitePath, manualResent.ManualInvitePath)
	}
	if bytes.Equal(manualDigest1, st.Invitations.Digest(manualCreated.Invitation.ID)) {
		t.Fatal("ResendInvitation without mailer did not rotate persisted SHA-256 digest")
	}
	if enq.InsertTxCalls != jobsBeforeManual {
		t.Fatalf("manual link invitations unexpectedly enqueued %d mail jobs", enq.InsertTxCalls-jobsBeforeManual)
	}
}

func TestIsTeamMemberChecksActiveTeamAndActiveMembership(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)
	teamsRepo := iamtest.NewTeamRepo()
	tx := &dbtest.FakeTeamTransactor{}
	svc := team.New(team.Deps{
		Tx:          tx,
		Teams:       teamsRepo,
		TeamMembers: teamsRepo,
		Clock:       shared.NewClock(func() time.Time { return now }),
	})

	activeTeam := public.TeamIDFromUUID(uuid.NewV7())
	suspendedTeam := public.TeamIDFromUUID(uuid.NewV7())
	pendingDelTeam := public.TeamIDFromUUID(uuid.NewV7())
	deletedTeam := public.TeamIDFromUUID(uuid.NewV7())
	missingTeam := public.TeamIDFromUUID(uuid.NewV7())

	ownerID := public.UserIDFromUUID(uuid.NewV7())
	coOwnerID := public.UserIDFromUUID(uuid.NewV7())
	adminID := public.UserIDFromUUID(uuid.NewV7())
	memberID := public.UserIDFromUUID(uuid.NewV7())
	suspendedUserID := public.UserIDFromUUID(uuid.NewV7())
	outsiderID := public.UserIDFromUUID(uuid.NewV7())

	teamsRepo.SeedTeam(public.Team{ID: activeTeam, Slug: "active-tm", Status: public.TeamActive})
	teamsRepo.SeedTeam(public.Team{ID: suspendedTeam, Slug: "susp-tm", Status: public.TeamActive, SuspendedAt: new(now)})
	teamsRepo.SeedTeam(public.Team{ID: pendingDelTeam, Slug: "del-pending-tm", Status: public.TeamPendingDeletion})
	teamsRepo.SeedTeam(public.Team{ID: deletedTeam, Slug: "deleted-tm", Status: public.TeamDeleted})

	for _, m := range []public.TeamMember{
		{TeamID: activeTeam, UserID: ownerID, Role: public.RoleOwner, UserStatus: public.UserActive},
		{TeamID: activeTeam, UserID: coOwnerID, Role: public.RoleOwner, UserStatus: public.UserActive},
		{TeamID: activeTeam, UserID: adminID, Role: public.RoleAdmin, UserStatus: public.UserActive},
		{TeamID: activeTeam, UserID: memberID, Role: public.RoleMember, UserStatus: public.UserActive},
		{TeamID: activeTeam, UserID: suspendedUserID, Role: public.RoleMember, UserStatus: public.UserSuspended},
		{TeamID: suspendedTeam, UserID: memberID, Role: public.RoleMember, UserStatus: public.UserActive},
		{TeamID: pendingDelTeam, UserID: ownerID, Role: public.RoleOwner, UserStatus: public.UserActive},
		{TeamID: deletedTeam, UserID: ownerID, Role: public.RoleOwner, UserStatus: public.UserActive},
	} {
		teamsRepo.SeedMember(m)
	}

	ctx := t.Context()
	for _, tc := range []struct {
		name   string
		teamID public.TeamID
		userID public.UserID
		want   bool
	}{
		{name: "primary_owner_active_team", teamID: activeTeam, userID: ownerID, want: true},
		{name: "secondary_owner_active_team", teamID: activeTeam, userID: coOwnerID, want: true},
		{name: "admin_active_team", teamID: activeTeam, userID: adminID, want: true},
		{name: "member_active_team", teamID: activeTeam, userID: memberID, want: true},
		{name: "suspended_member_denied", teamID: activeTeam, userID: suspendedUserID, want: false},
		{name: "outsider_denied", teamID: activeTeam, userID: outsiderID, want: false},
		{name: "missing_team_denied", teamID: missingTeam, userID: ownerID, want: false},
		{name: "suspended_team_denied", teamID: suspendedTeam, userID: memberID, want: false},
		{name: "pending_deletion_team_denied", teamID: pendingDelTeam, userID: ownerID, want: false},
		{name: "deleted_team_denied", teamID: deletedTeam, userID: ownerID, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := svc.IsTeamMember(ctx, tc.teamID, tc.userID)
			if err != nil {
				t.Fatalf("IsTeamMember(%s) unexpected error: %v", tc.name, err)
			}
			if got != tc.want {
				t.Fatalf("IsTeamMember(%s) = %t, want %t", tc.name, got, tc.want)
			}
		})
	}

	if _, err := svc.IsTeamMember(ctx, public.TeamID{}, ownerID); err == nil {
		t.Fatal("expected error for zero team_id")
	} else {
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	}
	if _, err := svc.IsTeamMember(ctx, activeTeam, public.UserID{}); err == nil {
		t.Fatal("expected error for zero user_id")
	} else {
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	}

	unconfigured := team.New(team.Deps{})
	if _, err := unconfigured.IsTeamMember(ctx, activeTeam, ownerID); err == nil {
		t.Fatal("expected fail-closed error when transactor is nil")
	}
}

func TestCreateInvitationEnforcesAllowTeamInviteSignupPolicy(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	owner := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized, u.DisplayName = "owner@example.com", "owner@example.com", "Owner"
	})
	existingActive := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized, u.DisplayName = "existing@example.com", "existing@example.com", "Existing"
	})
	existingSuspended := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized, u.DisplayName = "suspended@example.com", "suspended@example.com", "Suspended"
		u.Status = public.UserSuspended
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(owner, existingActive, existingSuspended)
	tx := &dbtest.FakeTeamTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	policy := shared.NewPolicy(nil, public.EnvLive)
	settings := shared.CustomerSettings{
		InvitationTTL: 24 * time.Hour,
		Admission: public.AdmissionPolicy{
			OpenSignup:            false,
			WaitlistEnabled:       false,
			AllowTeamInviteSignup: false,
		},
	}
	admission := iamtest.NewFakeSignupAdmissionHook()
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	rates := shared.NewRateGuard(redistest.NewFakeRateLimiter(true), nil, shared.RateLimitSettings{Invite: 20})
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)

	svc := team.New(team.Deps{
		Tx: tx, Users: st.Users, Teams: st.Teams, TeamMembers: st.Teams, TeamPurge: st.Teams, Invitations: st.Invitations,
		SignupAdmission: admission, Events: pub, Sessions: sessions, Security: security, Rates: rates,
		Policy: policy, Clock: clock, Settings: settings,
	})

	created, err := svc.CreateTeam(t.Context(), public.CreateTeamInput{OwnerID: owner.ID, Slug: "policy-team", DisplayName: "Policy Team"})
	if err != nil {
		t.Fatalf("CreateTeam failed: %v", err)
	}
	ownerSess := iamtest.NewTestSession(owner.ID, func(s *public.Session) {
		s.CreatedAt = now
		s.ExpiresAt = now.Add(24 * time.Hour)
	})
	st.Sessions.Seed(ownerSess)
	ownerCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		ActorID:        owner.ID.UUID(),
		TeamID:         created.Team.ID.UUID(),
		SessionID:      public.FormatSessionID(ownerSess.ID),
		Permissions:    public.PermissionsForRole(public.RoleOwner),
	})

	// 1. Unregistered email rejected with CodeTeamInviteSignupDisabled when open_signup=false && allow_team_invite_signup=false.
	_, err = svc.CreateInvitation(ownerCtx, public.CreateTeamInvitationInput{
		TeamID: created.Team.ID, ActorID: owner.ID, Email: "brandnew@example.com", Role: public.RoleMember,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeTeamInviteSignupDisabled)

	// 2. Suspended user email is also rejected (only ACTIVE registered users remain inviteable).
	_, err = svc.CreateInvitation(ownerCtx, public.CreateTeamInvitationInput{
		TeamID: created.Team.ID, ActorID: owner.ID, Email: "suspended@example.com", Role: public.RoleMember,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeTeamInviteSignupDisabled)

	// 3. Existing registered active user remains inviteable!
	issued, err := svc.CreateInvitation(ownerCtx, public.CreateTeamInvitationInput{
		TeamID: created.Team.ID, ActorID: owner.ID, Email: "EXISTING@example.com", Role: public.RoleMember,
	})
	if err != nil || issued.Invitation.EmailNormalized != "existing@example.com" {
		t.Fatalf("expected existing active user to be inviteable, got (%+v, %v)", issued, err)
	}

	// 4. Runtime override enabling allow_team_invite_signup=true permits unregistered emails immediately.
	admission.SetPolicyOverride(&public.AdmissionPolicy{AllowTeamInviteSignup: true})
	unregIssued, err := svc.CreateInvitation(ownerCtx, public.CreateTeamInvitationInput{
		TeamID: created.Team.ID, ActorID: owner.ID, Email: "brandnew@example.com", Role: public.RoleMember,
	})
	if err != nil {
		t.Fatalf("expected unregistered user to be inviteable after override, got %v", err)
	}

	// 5. Turning allow_team_invite_signup back off blocks ResendInvitation for unregistered emails while preserving existing active users.
	admission.SetPolicyOverride(&public.AdmissionPolicy{AllowTeamInviteSignup: false})
	_, err = svc.ResendInvitation(ownerCtx, public.ResendTeamInvitationInput{
		TeamID:       created.Team.ID,
		ActorID:      owner.ID,
		InvitationID: unregIssued.Invitation.ID,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeTeamInviteSignupDisabled)

	if _, resendErr := svc.ResendInvitation(ownerCtx, public.ResendTeamInvitationInput{
		TeamID:       created.Team.ID,
		ActorID:      owner.ID,
		InvitationID: issued.Invitation.ID,
	}); resendErr != nil {
		t.Fatalf("expected ResendInvitation for existing active user to succeed, got %v", resendErr)
	}
}

func TestUpdateTeamAuditEmitsMachineActorForPATAndCustomerForSession(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	owner := iamtest.NewTestUser(func(u *public.User) {
		u.Email = "owner@acme.test"
		u.EmailNormalized = "owner@acme.test"
		u.CreatedAt, u.UpdatedAt = now, now
	})
	st.Users.Seed(owner)

	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	policy := shared.NewPolicy(nil, public.EnvLive)
	settings := shared.CustomerSettings{MaxTeamsPerUser: 5}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	sessions := shared.NewSessionHelper(&dbtest.FakeGlobalTransactor{}, st.Repositories(), security, nil, nil, clock, settings)
	svc := team.New(team.Deps{
		Tx: dbtest.NewFakeTransactor(), Users: st.Users, Teams: st.Teams, TeamMembers: st.Teams,
		Events: pub, Sessions: sessions, Security: security, Policy: policy, CursorSealer: iamtest.NewTestCursorSealer(), Clock: clock,
		Settings: settings,
	})

	created, err := svc.CreateTeam(t.Context(), public.CreateTeamInput{OwnerID: owner.ID, Slug: "delta", DisplayName: "Delta"})
	if err != nil {
		t.Fatalf("CreateTeam failed: %v", err)
	}
	teamID := created.Team.ID

	// 1. PAT invocation emits actor_type="machine" with PAT UUID and owner_user_id metadata.
	patID := uuid.NewV7()
	patCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialPAT,
		CredentialID:   public.FormatPersonalAccessTokenID(patID),
		ActorID:        owner.ID.UUID(),
		TeamID:         teamID.UUID(),
		Permissions:    []authctx.Permission{public.PermTeamWrite},
	})
	if _, err := svc.UpdateTeam(patCtx, public.UpdateTeamInput{
		TeamID:      teamID,
		ActorID:     owner.ID,
		DisplayName: new("Delta Renamed"),
	}); err != nil {
		t.Fatalf("UpdateTeam(PAT) failed: %v", err)
	}

	// 2. Browser session invocation emits actor_type="customer" with user UUID.
	sessCtx := authctxtest.WithCustomer(t.Context(), owner.ID.UUID(), teamID.UUID(), public.PermTeamWrite)
	if _, err := svc.UpdateTeam(sessCtx, public.UpdateTeamInput{
		TeamID:      teamID,
		ActorID:     owner.ID,
		DisplayName: new("Delta Final"),
	}); err != nil {
		t.Fatalf("UpdateTeam(session) failed: %v", err)
	}

	var audits []public.TeamAuditRecordedV1
	for _, env := range pub.Snapshot() {
		if env.Type == public.EventTeamAuditRecordedV1 {
			evt, ok := env.Data.(public.TeamAuditRecordedV1)
			if !ok {
				t.Fatalf("unexpected team audit payload type: %T", env.Data)
			}
			audits = append(audits, evt)
		}
	}
	if len(audits) != 2 {
		t.Fatalf("got %d team audit events, want 2", len(audits))
	}
	if audits[0].ActorType != string(authctx.PlaneMachine) || audits[0].ActorID != patID ||
		audits[0].TargetType != shared.AuditTargetTeam ||
		audits[0].Metadata["credential_kind"] != string(authctx.CredentialPAT) ||
		audits[0].Metadata["owner_user_id"] != owner.ID.String() {
		t.Fatalf("unexpected PAT team audit event: %+v", audits[0])
	}
	if audits[1].ActorType != shared.SecurityActorCustomer || audits[1].ActorID != owner.ID.UUID() ||
		audits[1].TargetType != shared.AuditTargetTeam ||
		audits[1].Metadata["credential_kind"] != nil {
		t.Fatalf("unexpected session team audit event: %+v", audits[1])
	}
}

func TestListMyTeamsKeysetPaginationAndVisibility(t *testing.T) {
	t.Parallel()

	curTime := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	owner := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "pager@example.com", "pager@example.com"
	})
	other := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "other@example.com", "other@example.com"
	})
	st.Users.Seed(owner, other)

	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return curTime })
	policy := shared.NewPolicy(nil, public.EnvLive)
	settings := shared.CustomerSettings{MaxTeamsPerUser: 10}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	sessions := shared.NewSessionHelper(&dbtest.FakeGlobalTransactor{}, st.Repositories(), security, nil, nil, clock, settings)
	svc := team.New(team.Deps{
		Tx: dbtest.NewFakeTransactor(), Users: st.Users, Teams: st.Teams, TeamMembers: st.Teams,
		Events: pub, Sessions: sessions, Security: security, Policy: policy, CursorSealer: iamtest.NewTestCursorSealer(), Clock: clock,
		Settings: settings,
	})

	// Create three visible teams at distinct timestamps plus one non-owner PENDING_DELETION team that must be excluded.
	created := make([]public.Membership, 0, 3)
	for _, spec := range []struct{ slug, name string }{
		{"team-one", "Team One"},
		{"team-two", "Team Two"},
		{"team-three", "Team Three"},
	} {
		curTime = curTime.Add(time.Minute)
		m, err := svc.CreateTeam(t.Context(), public.CreateTeamInput{
			OwnerID: owner.ID, Slug: spec.slug, DisplayName: spec.name,
		})
		if err != nil {
			t.Fatalf("CreateTeam(%s): %v", spec.slug, err)
		}
		created = append(created, m)
	}
	curTime = curTime.Add(time.Minute)
	hiddenTeam := public.Team{
		ID: public.NewTeamID(), Slug: "hidden-del", DisplayName: "Hidden Del",
		CreatedBy: other.ID, Status: public.TeamPendingDeletion, CreatedAt: curTime,
	}
	st.Teams.SeedTeam(hiddenTeam)
	st.Teams.SeedMember(public.TeamMember{
		TeamID: hiddenTeam.ID, UserID: owner.ID, Role: public.RoleMember, JoinedAt: curTime,
	})

	// Page 1 (page_size=2) returns the first two visible teams in ascending joined_at order with next_page_token.
	p1, err := svc.ListMyTeams(t.Context(), public.ListMyTeamsInput{ActorID: owner.ID, PageSize: 2})
	if err != nil || len(p1.Items) != 2 || p1.NextPageToken == "" || p1.PrevPageToken != "" ||
		p1.Items[0].Team.ID != created[0].Team.ID || p1.Items[1].Team.ID != created[1].Team.ID {
		t.Fatalf("ListMyTeams page 1 = (%+v, %v)", p1, err)
	}

	// Page 2 returns the remaining visible team and omits the hidden non-owner PENDING_DELETION team.
	p2, err := svc.ListMyTeams(t.Context(), public.ListMyTeamsInput{ActorID: owner.ID, PageSize: 2, PageToken: p1.NextPageToken})
	if err != nil || len(p2.Items) != 1 || p2.NextPageToken != "" || p2.PrevPageToken == "" || p2.Items[0].Team.ID != created[2].Team.ID {
		t.Fatalf("ListMyTeams page 2 = (%+v, %v)", p2, err)
	}

	// Bidirectional walk back to Page 1 restores original ascending display order.
	backP1, err := svc.ListMyTeams(t.Context(), public.ListMyTeamsInput{ActorID: owner.ID, PageSize: 2, PageToken: p2.PrevPageToken})
	if err != nil || len(backP1.Items) != 2 || backP1.PrevPageToken != "" || backP1.NextPageToken == "" ||
		backP1.Items[0].Team.ID != created[0].Team.ID || backP1.Items[1].Team.ID != created[1].Team.ID {
		t.Fatalf("ListMyTeams prev -> page 1 = (%+v, %v)", backP1, err)
	}

	// Invalid page_size and malformed page_token return KindInvalidInput.
	_, err = svc.ListMyTeams(t.Context(), public.ListMyTeamsInput{ActorID: owner.ID, PageSize: -1})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, pagination.CodeInvalidPageSize)
	_, err = svc.ListMyTeams(t.Context(), public.ListMyTeamsInput{ActorID: owner.ID, PageToken: "bad-cursor"})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, pagination.CodeInvalidPageToken)
}

func TestTeamListsAuthenticateBeforeOpeningCursor(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	owner := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "owner-auth@example.com", "owner-auth@example.com"
	})
	outsider := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "outsider-auth@example.com", "outsider-auth@example.com"
	})
	suspended := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "suspended-auth@example.com", "suspended-auth@example.com"
		u.Status = public.UserSuspended
	})
	st.Users.Seed(owner, outsider, suspended)

	teamRec := public.Team{
		ID: public.NewTeamID(), Slug: "auth-team", DisplayName: "Auth Team",
		CreatedBy: owner.ID, Status: public.TeamActive, CreatedAt: now,
	}
	st.Teams.SeedTeam(teamRec)
	st.Teams.SeedMember(public.TeamMember{
		TeamID: teamRec.ID, UserID: owner.ID, Role: public.RoleOwner, JoinedAt: now,
	})

	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	policy := shared.NewPolicy(nil, public.EnvLive)
	settings := shared.CustomerSettings{MaxTeamsPerUser: 10}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	sessions := shared.NewSessionHelper(&dbtest.FakeGlobalTransactor{}, st.Repositories(), security, nil, nil, clock, settings)
	svc := team.New(team.Deps{
		Tx: dbtest.NewFakeTransactor(), Users: st.Users, Teams: st.Teams, TeamMembers: st.Teams,
		Invitations: st.Invitations, Events: pub, Sessions: sessions, Security: security,
		Policy: policy, CursorSealer: iamtest.NewTestCursorSealer(), Clock: clock, Settings: settings,
	})

	// Missing team_id must fail with required-field validation before touching page_token.
	_, err := svc.ListTeamMembers(t.Context(), public.ListTeamMembersInput{
		ActorID:   owner.ID,
		PageToken: "tampered-cursor",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, err = svc.ListInvitations(t.Context(), public.ListTeamInvitationsInput{
		ActorID:   owner.ID,
		PageToken: "tampered-cursor",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	// Non-member callers must receive PermissionDenied rather than InvalidPageToken (no AAD guessing oracle).
	_, err = svc.ListTeamMembers(t.Context(), public.ListTeamMembersInput{
		TeamID:    teamRec.ID,
		ActorID:   outsider.ID,
		PageToken: "tampered-cursor",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTeamForbidden)
	_, err = svc.ListInvitations(t.Context(), public.ListTeamInvitationsInput{
		TeamID:    teamRec.ID,
		ActorID:   outsider.ID,
		PageToken: "tampered-cursor",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTeamForbidden)

	// Suspended user calling ListMyTeams must receive UserInactive before page_token is opened.
	_, err = svc.ListMyTeams(t.Context(), public.ListMyTeamsInput{
		ActorID:   suspended.ID,
		PageToken: "tampered-cursor",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeUserInactive)
}

func TestCreateTeamAutoSlugGenerationAndCollisionRetry(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	owner := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized, u.DisplayName = "slug-owner@example.com", "slug-owner@example.com", "Slug Owner"
	})
	st.Users.Seed(owner)

	repo := &collidingTeamRepo{TeamRepo: st.Teams}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	policy := shared.NewPolicy(nil, public.EnvLive)
	settings := shared.CustomerSettings{MaxTeamsPerUser: 10}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	sessions := shared.NewSessionHelper(&dbtest.FakeGlobalTransactor{}, st.Repositories(), security, nil, nil, clock, settings)
	svc := team.New(team.Deps{
		Tx: dbtest.NewFakeTransactor(), Users: st.Users, Teams: repo, TeamMembers: st.Teams,
		Invitations: st.Invitations, Events: pub, Sessions: sessions, Security: security,
		Policy: policy, CursorSealer: iamtest.NewTestCursorSealer(), Clock: clock, Settings: settings,
	})

	// Empty display_name with empty slug still fails validation before touching the store.
	_, err := svc.CreateTeam(t.Context(), public.CreateTeamInput{OwnerID: owner.ID, DisplayName: "   "})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	if len(repo.seenSlugs) != 0 {
		t.Fatalf("expected no InsertTeam attempts on blank display_name, saw %v", repo.seenSlugs)
	}

	// Empty slug derives readable RFC 1123 slugs from DisplayName (including single-letter & CJK fallback).
	suffixPattern := regexp.MustCompile(`^[0-9a-hjkmnp-tv-z]{6}$`)
	for _, spec := range []struct {
		displayName string
		wantPrefix  string
	}{
		{displayName: "Acme Labs", wantPrefix: "acme-labs-"},
		{displayName: "A", wantPrefix: "a-"},
		{displayName: "个人空间", wantPrefix: "team-"},
	} {
		created, createErr := svc.CreateTeam(t.Context(), public.CreateTeamInput{
			OwnerID:     owner.ID,
			DisplayName: spec.displayName,
		})
		if createErr != nil {
			t.Fatalf("CreateTeam(%q) failed: %v", spec.displayName, createErr)
		}
		if !strings.HasPrefix(created.Team.Slug, spec.wantPrefix) {
			t.Fatalf("CreateTeam(%q) slug = %q, want prefix %q", spec.displayName, created.Team.Slug, spec.wantPrefix)
		}
		suffix := strings.TrimPrefix(created.Team.Slug, spec.wantPrefix)
		if !suffixPattern.MatchString(suffix) {
			t.Fatalf("CreateTeam(%q) suffix = %q, want 6-char Crockford Base32", spec.displayName, suffix)
		}
	}

	// Collision on auto-generated slug retries with fresh suffixes and succeeds.
	repo.seenSlugs = nil
	repo.failRemaining = 2
	retried, err := svc.CreateTeam(t.Context(), public.CreateTeamInput{
		OwnerID:     owner.ID,
		DisplayName: "Retry Co",
	})
	if err != nil {
		t.Fatalf("CreateTeam auto-slug collision retry failed: %v", err)
	}
	if len(repo.seenSlugs) != 3 || !strings.HasPrefix(retried.Team.Slug, "retry-co-") {
		t.Fatalf("expected 3 attempts ending in retry-co-* slug, got attempts=%v final=%q", repo.seenSlugs, retried.Team.Slug)
	}

	// Explicit slug must NEVER silently retry or mutate on conflict.
	repo.seenSlugs = nil
	repo.failRemaining = 1
	_, err = svc.CreateTeam(t.Context(), public.CreateTeamInput{
		OwnerID:     owner.ID,
		Slug:        "taken-explicit",
		DisplayName: "Explicit Team",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindConflict, public.CodeTeamSlugTaken)
	if len(repo.seenSlugs) != 1 || repo.seenSlugs[0] != "taken-explicit" {
		t.Fatalf("expected exactly 1 attempt for explicit slug, saw %v", repo.seenSlugs)
	}
}

func TestTransferOwnershipEnforcesMaxTeamsPerUserQuota(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	ownerA := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized, u.DisplayName = "owner-a@example.com", "owner-a@example.com", "Owner A"
	})
	ownerB := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized, u.DisplayName = "owner-b@example.com", "owner-b@example.com", "Owner B"
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(ownerA, ownerB)

	clock := shared.NewClock(func() time.Time { return now })
	pub := &eventstest.FakePublisher{}
	policy := shared.NewPolicy(nil, public.EnvLive)
	settings := shared.CustomerSettings{MaxTeamsPerUser: 1}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	sessions := shared.NewSessionHelper(&dbtest.FakeGlobalTransactor{}, st.Repositories(), security, nil, nil, clock, settings)
	svc := team.New(team.Deps{
		Tx: dbtest.NewFakeTransactor(), Users: st.Users, Teams: st.Teams, TeamMembers: st.Teams,
		Invitations: st.Invitations, Events: pub, Sessions: sessions, Security: security,
		Policy: policy, CursorSealer: iamtest.NewTestCursorSealer(), Clock: clock, Settings: settings,
	})

	teamA, err := svc.CreateTeam(t.Context(), public.CreateTeamInput{OwnerID: ownerA.ID, Slug: "quota-team-a", DisplayName: "Quota Team A"})
	if err != nil {
		t.Fatalf("CreateTeam A: %v", err)
	}
	if _, err = svc.CreateTeam(t.Context(), public.CreateTeamInput{OwnerID: ownerB.ID, Slug: "quota-team-b", DisplayName: "Quota Team B"}); err != nil {
		t.Fatalf("CreateTeam B: %v", err)
	}
	st.Teams.SeedMember(public.TeamMember{
		TeamID:   teamA.Team.ID,
		UserID:   ownerB.ID,
		Role:     public.RoleAdmin,
		JoinedAt: now,
	})

	// ownerB already owns 1 active team (MaxTeamsPerUser=1), so TransferOwnership must be rejected.
	_, err = svc.TransferOwnership(t.Context(), public.TeamMemberInput{
		TeamID:  teamA.Team.ID,
		ActorID: ownerA.ID,
		UserID:  ownerB.ID,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTeamForbidden)

	// Roles must remain unchanged.
	memA, err := st.Teams.GetTeamMember(t.Context(), nil, teamA.Team.ID, ownerA.ID)
	if err != nil || memA.Role != public.RoleOwner {
		t.Fatalf("expected ownerA to remain OWNER, got (%+v, %v)", memA, err)
	}
	memB, err := st.Teams.GetTeamMember(t.Context(), nil, teamA.Team.ID, ownerB.ID)
	if err != nil || memB.Role != public.RoleAdmin {
		t.Fatalf("expected ownerB to remain ADMIN, got (%+v, %v)", memB, err)
	}
}

func TestInvitationMutationsRejectSuspendedActorAndRevokedOrExpiredSession(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	owner := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized, u.DisplayName = "inv-owner@example.com", "inv-owner@example.com", "Invite Owner"
	})
	other := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized, u.DisplayName = "inv-other@example.com", "inv-other@example.com", "Other User"
	})
	liveSess := iamtest.NewTestSession(owner.ID, func(s *public.Session) {
		s.CreatedAt = now.Add(-time.Minute)
		s.ExpiresAt = now.Add(time.Hour)
	})
	revokedSess := iamtest.NewTestSession(owner.ID, func(s *public.Session) {
		s.CreatedAt = now.Add(-time.Minute)
		s.ExpiresAt = now.Add(time.Hour)
		s.RevokedAt = new(now.Add(-time.Second))
	})
	expiredSess := iamtest.NewTestSession(owner.ID, func(s *public.Session) {
		s.CreatedAt = now.Add(-2 * time.Hour)
		s.ExpiresAt = now.Add(-time.Second)
	})
	otherSess := iamtest.NewTestSession(other.ID, func(s *public.Session) {
		s.CreatedAt = now.Add(-time.Minute)
		s.ExpiresAt = now.Add(time.Hour)
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(owner, other)
	st.Sessions.Seed(liveSess, revokedSess, expiredSess, otherSess)

	clock := shared.NewClock(func() time.Time { return now })
	pub := &eventstest.FakePublisher{}
	policy := shared.NewPolicy(nil, public.EnvLive)
	settings := shared.CustomerSettings{
		InvitationTTL: 24 * time.Hour,
		Admission:     public.AdmissionPolicy{AllowTeamInviteSignup: true},
	}
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	rates := shared.NewRateGuard(redistest.NewFakeRateLimiter(true), nil, shared.RateLimitSettings{Invite: 50})
	sessions := shared.NewSessionHelper(&dbtest.FakeGlobalTransactor{}, st.Repositories(), security, nil, rates, clock, settings)
	svc := team.New(team.Deps{
		Tx: dbtest.NewFakeTransactor(), Users: st.Users, Teams: st.Teams, TeamMembers: st.Teams,
		Invitations: st.Invitations, Events: pub, Sessions: sessions, Security: security,
		Rates: rates, Policy: policy, Clock: clock, Settings: settings,
	})

	createdTeam, err := svc.CreateTeam(t.Context(), public.CreateTeamInput{
		OwnerID: owner.ID, Slug: "inv-guard-team", DisplayName: "Invite Guard Team",
	})
	if err != nil {
		t.Fatalf("CreateTeam failed: %v", err)
	}
	teamID := createdTeam.Team.ID

	sessCtx := func(sessionID string) context.Context {
		return authctx.WithContext(t.Context(), authctx.AuthContext{
			Plane:          authctx.PlaneCustomer,
			CredentialKind: authctx.CredentialSession,
			ActorID:        owner.ID.UUID(),
			TeamID:         teamID.UUID(),
			SessionID:      sessionID,
			Permissions:    public.PermissionsForRole(public.RoleOwner),
		})
	}

	// Seed one pending invitation using the live session.
	issued, err := svc.CreateInvitation(sessCtx(public.FormatSessionID(liveSess.ID)), public.CreateTeamInvitationInput{
		TeamID: teamID, ActorID: owner.ID, Email: "pending-guest@example.com", Role: public.RoleMember,
	})
	if err != nil {
		t.Fatalf("CreateInvitation(live session) failed: %v", err)
	}

	// 1. Revoked, expired, foreign, bare-UUID, and missing browser sessions must fail closed on CreateInvitation & ResendInvitation.
	for _, tc := range []struct {
		name   string
		sessID string
	}{
		{name: "revoked", sessID: public.FormatSessionID(revokedSess.ID)},
		{name: "expired", sessID: public.FormatSessionID(expiredSess.ID)},
		{name: "foreign", sessID: public.FormatSessionID(otherSess.ID)},
		{name: "bare_uuid", sessID: liveSess.ID.String()},
		{name: "missing", sessID: ""},
	} {
		ctx := sessCtx(tc.sessID)
		_, err = svc.CreateInvitation(ctx, public.CreateTeamInvitationInput{
			TeamID: teamID, ActorID: owner.ID, Email: tc.name + "@example.com", Role: public.RoleMember,
		})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeSessionNotFound)

		_, err = svc.ResendInvitation(ctx, public.ResendTeamInvitationInput{
			TeamID: teamID, ActorID: owner.ID, InvitationID: issued.Invitation.ID,
		})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeSessionNotFound)
	}

	// 2. Suspended actor must fail closed on CreateInvitation & ResendInvitation for both session and PAT/direct callers.
	suspended := owner
	suspended.Status = public.UserSuspended
	st.Users.Seed(suspended)

	patCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialPAT,
		ActorID:        owner.ID.UUID(),
		TeamID:         teamID.UUID(),
		Permissions:    public.PermissionsForRole(public.RoleOwner),
	})
	for _, ctx := range []context.Context{sessCtx(public.FormatSessionID(liveSess.ID)), patCtx, t.Context()} {
		_, err = svc.CreateInvitation(ctx, public.CreateTeamInvitationInput{
			TeamID: teamID, ActorID: owner.ID, Email: "after-suspend@example.com", Role: public.RoleMember,
		})
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeUserInactive)

		_, err = svc.ResendInvitation(ctx, public.ResendTeamInvitationInput{
			TeamID: teamID, ActorID: owner.ID, InvitationID: issued.Invitation.ID,
		})
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeUserInactive)
	}
}

func TestIsTeamPendingDeletionOrDeletedTx(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	suspendedAt := now.Add(-time.Hour)
	deleteAfter := now.Add(7 * 24 * time.Hour)

	activeID := public.NewTeamID()
	suspendedID := public.NewTeamID()
	pendingDelID := public.NewTeamID()
	activeWithDeadlineID := public.NewTeamID()
	deletedID := public.NewTeamID()
	missingID := public.NewTeamID()

	st.Teams.SeedTeam(public.Team{ID: activeID, Slug: "active-team", Status: public.TeamActive})
	st.Teams.SeedTeam(public.Team{ID: suspendedID, Slug: "suspended-team", Status: public.TeamActive, SuspendedAt: &suspendedAt})
	st.Teams.SeedTeam(public.Team{ID: pendingDelID, Slug: "pending-del-team", Status: public.TeamPendingDeletion, DeleteAfter: &deleteAfter})
	st.Teams.SeedTeam(public.Team{ID: activeWithDeadlineID, Slug: "deadline-team", Status: public.TeamActive, DeleteAfter: &deleteAfter})
	st.Teams.SeedTeam(public.Team{ID: deletedID, Slug: "deleted-team", Status: public.TeamDeleted})

	svc := team.New(team.Deps{
		Tx:    dbtest.NewFakeTransactor(),
		Teams: st.Teams,
		Clock: shared.NewClock(func() time.Time { return now }),
	})

	cases := []struct {
		name        string
		teamID      public.TeamID
		wantActive  bool
		wantDeleted bool
	}{
		{name: "active", teamID: activeID, wantActive: true, wantDeleted: false},
		{name: "active_reversibly_suspended", teamID: suspendedID, wantActive: false, wantDeleted: false},
		{name: "pending_deletion", teamID: pendingDelID, wantActive: false, wantDeleted: true},
		{name: "active_with_delete_after", teamID: activeWithDeadlineID, wantActive: false, wantDeleted: true},
		{name: "deleted", teamID: deletedID, wantActive: false, wantDeleted: true},
		{name: "missing", teamID: missingID, wantActive: false, wantDeleted: true},
	}

	reader := dbtest.FakeTx()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotActive, err := svc.IsTeamActiveTx(t.Context(), reader, tc.teamID)
			if err != nil || gotActive != tc.wantActive {
				t.Fatalf("IsTeamActiveTx(%s) = (%v, %v), want (%v, nil)", tc.name, gotActive, err, tc.wantActive)
			}
			gotDeleted, err := svc.IsTeamPendingDeletionOrDeletedTx(t.Context(), reader, tc.teamID)
			if err != nil || gotDeleted != tc.wantDeleted {
				t.Fatalf("IsTeamPendingDeletionOrDeletedTx(%s) = (%v, %v), want (%v, nil)", tc.name, gotDeleted, err, tc.wantDeleted)
			}
		})
	}
}
