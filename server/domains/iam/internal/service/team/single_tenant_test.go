package team_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/team"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

func TestSingleTenantTenancyPolicyGuardsAndManualInviteAccept(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()
	tx := &dbtest.FakeTeamTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	enq := &jobstest.FakeEnqueuer{}
	pub := &eventstest.FakePublisher{}
	clock := shared.NewClock(func() time.Time { return now })
	policy := shared.NewPolicy(nil, public.EnvLive)
	settings := shared.CustomerSettings{
		TenancyMode:          public.TenancyModeSingle,
		SingleTenantTeamName: "Default Team",
		SingleTenantTeamSlug: "default",
		TeamDeletionGrace:    7 * 24 * time.Hour,
		InvitationTTL:        7 * 24 * time.Hour,
	}
	rates := shared.NewRateGuard(redis.NewMemoryRateLimiter(), nil, shared.RateLimitSettings{
		PublicPerIP: 30, PublicPerEmail: 5, AuthAction: 10, Invite: 30,
	})
	security := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, clock)
	// Nil mailer enables explicit MANUAL_LINK invitations.
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), security, nil, rates, clock, settings)

	owner := public.User{
		ID: public.NewUserID(), Email: "owner@example.com", EmailNormalized: "owner@example.com",
		DisplayName: "Owner", Status: public.UserActive, Locale: "en-US", CreatedAt: now, UpdatedAt: now,
	}
	invitee := public.User{
		ID: public.NewUserID(), Email: "invitee@example.com", EmailNormalized: "invitee@example.com",
		DisplayName: "Invitee", Status: public.UserActive, Locale: "en-US", CreatedAt: now, UpdatedAt: now,
	}
	joiner := public.User{
		ID: public.NewUserID(), Email: "joiner@example.com", EmailNormalized: "joiner@example.com",
		DisplayName: "Joiner", Status: public.UserActive, Locale: "en-US", CreatedAt: now, UpdatedAt: now,
	}
	st.Users.Seed(owner, invitee, joiner)

	defaultTeamID := public.NewTeamID()
	st.Teams.SeedTeam(public.Team{
		ID: defaultTeamID, Slug: "default", DisplayName: "Default Team",
		CreatedBy: owner.ID, Status: public.TeamActive, CreatedAt: now, UpdatedAt: now,
	})
	st.Teams.SeedMember(public.TeamMember{
		TeamID: defaultTeamID, UserID: owner.ID, Role: public.RoleOwner, JoinedAt: now,
	})

	svc := team.New(team.Deps{
		Tx: tx, Users: st.Users, Teams: st.Teams, TeamMembers: st.Teams, TeamPurge: st.Teams, Invitations: st.Invitations,
		Events: pub, Jobs: enq, Flags: flags.NewStore(nil, nil), Sessions: sessions, Security: security,
		Rates: rates, Policy: policy, Clock: clock, Settings: settings,
	})

	ownerSess := iamtest.NewTestSession(owner.ID, func(s *public.Session) {
		s.CreatedAt = now
		s.ExpiresAt = now.Add(24 * time.Hour)
	})
	st.Sessions.Seed(ownerSess)

	ctx := t.Context()
	ownerCtx := authctx.WithContext(ctx, authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		ActorID:        owner.ID.UUID(),
		TeamID:         defaultTeamID.UUID(),
		SessionID:      public.FormatSessionID(ownerSess.ID),
		Permissions:    public.PermissionsForRole(public.RoleOwner),
	})

	// 1. All 4 multi-tenant mutations fail cleanly with CodeSingleTenantMode at service entry.
	_, err := svc.CreateTeam(ownerCtx, public.CreateTeamInput{OwnerID: owner.ID, Slug: "second", DisplayName: "Second"})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeSingleTenantMode)

	_, err = svc.ScheduleTeamDeletion(ownerCtx, public.TeamActor{TeamID: defaultTeamID, ActorID: owner.ID})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeSingleTenantMode)

	_, err = svc.RestoreTeam(ownerCtx, public.TeamActor{TeamID: defaultTeamID, ActorID: owner.ID})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeSingleTenantMode)

	err = svc.LeaveTeam(ownerCtx, public.TeamActor{TeamID: defaultTeamID, ActorID: owner.ID})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeSingleTenantMode)

	// 2. Manual link invitation issuance, preview, and acceptance join the default team cleanly.
	issued, err := svc.CreateInvitation(ownerCtx, public.CreateTeamInvitationInput{
		TeamID:  defaultTeamID,
		ActorID: owner.ID,
		Email:   invitee.Email,
		Role:    public.RoleMember,
	})
	if err != nil {
		t.Fatalf("CreateInvitation(manual) failed: %v", err)
	}
	if issued.DeliveryMode != public.InvitationDeliveryModeManualLink {
		t.Fatalf("DeliveryMode = %q, want MANUAL_LINK", issued.DeliveryMode)
	}
	rawToken, ok := strings.CutPrefix(issued.ManualInvitePath, settings.TeamInvitePathPrefixOrDefault())
	if !ok || rawToken == "" {
		t.Fatalf("unexpected ManualInvitePath = %q", issued.ManualInvitePath)
	}
	preview, err := svc.InspectTeamInvitation(ctx, public.InspectTeamInvitationInput{Token: rawToken, ClientIP: "198.51.100.1"})
	if err != nil || preview.TeamSlug != "default" || preview.Status != public.TeamInvitationPending {
		t.Fatalf("InspectTeamInvitation(manual) = (%+v, %v)", preview, err)
	}
	joined, err := svc.AcceptTeamInvitation(ctx, public.RespondTeamInvitationInput{UserID: invitee.ID, Token: rawToken})
	if err != nil || joined.Team.ID != defaultTeamID || joined.Member.Role != public.RoleMember {
		t.Fatalf("AcceptTeamInvitation(manual) = (%+v, %v)", joined, err)
	}

	// 3. AddMemberToExistingTeamTx enrolls a user as MEMBER and is idempotent on repeat calls.
	var added public.Membership
	if txErr := tx.WithinTeamTx(ctx, defaultTeamID.UUID(), nil, func(txCtx context.Context, teamTx db.Tx) error {
		var addErr error
		added, addErr = svc.AddMemberToExistingTeamTx(txCtx, teamTx, defaultTeamID, joiner.ID, public.RoleMember, now)
		if addErr != nil {
			return addErr
		}
		_, addErr = svc.AddMemberToExistingTeamTx(txCtx, teamTx, defaultTeamID, joiner.ID, public.RoleMember, now)
		return addErr
	}); txErr != nil {
		t.Fatalf("AddMemberToExistingTeamTx failed: %v", txErr)
	}
	if added.Team.ID != defaultTeamID || added.Member.UserID != joiner.ID || added.Member.Role != public.RoleMember {
		t.Fatalf("unexpected AddMemberToExistingTeamTx membership: %+v", added)
	}
}

func TestSingleTenantScanExpiredPendingDeletionTeamsSkipsWithoutCrossRead(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	st := iamtest.NewMemStore()

	singleSvc := team.New(team.Deps{
		TeamPurge: st.Teams,
		Settings:  shared.CustomerSettings{TenancyMode: public.TenancyModeSingle},
	})
	ids, _, hasMore, err := singleSvc.ScanExpiredPendingDeletionTeams(t.Context(), now, ports.TeamPurgeCursor{}, 10)
	if err != nil || len(ids) != 0 || hasMore {
		t.Fatalf("single-tenant ScanExpiredPendingDeletionTeams without crossRead = (ids=%d, hasMore=%v, err=%v), want empty nil", len(ids), hasMore, err)
	}

	multiSvc := team.New(team.Deps{
		TeamPurge: st.Teams,
		Settings:  shared.CustomerSettings{TenancyMode: public.TenancyModeMulti},
	})
	multiIDs, _, multiMore, multiErr := multiSvc.ScanExpiredPendingDeletionTeams(t.Context(), now, ports.TeamPurgeCursor{}, 10)
	if multiErr == nil || !strings.Contains(multiErr.Error(), "not configured") || len(multiIDs) != 0 || multiMore {
		t.Fatalf("multi-tenant ScanExpiredPendingDeletionTeams without crossRead = (ids=%d, hasMore=%v, err=%v), want not configured", len(multiIDs), multiMore, multiErr)
	}
}
