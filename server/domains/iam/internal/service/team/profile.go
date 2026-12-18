package team

import (
	"context"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

const maxGeneratedSlugAttempts = 3

type teamCursorPageSpec[T any] struct {
	actor        public.TeamActor
	perm         authctx.Permission
	procedure    string
	sortField    string
	sortDir      pagination.SortDir
	filterDigest string
	pageToken    string
	pageSize     int32
	fetch        func(ctx context.Context, tx db.Reader, cursorTs *time.Time, cursorID *uuid.UUID, backward bool) ([]T, error)
	cursorFor    func(T) pagination.Cursor
}

// CreateTeam creates a new team for an existing active user, executing SPI admission guards on the active tx.
func (s *Service) CreateTeam(ctx context.Context, in public.CreateTeamInput) (public.Membership, error) {
	if err := s.requireMultiTenant(ctx, "create_team"); err != nil {
		s.metrics.RecordTeamLifecycle(ctx, metricTeamActionCreate, metrics.OutcomeDenied)
		return public.Membership{}, err
	}
	if in.OwnerID.IsZero() {
		return public.Membership{}, domain.FieldError("user_id", apperr.ViolationRequired, "owner user_id is required")
	}
	if s.flags != nil && s.flags.IsKillSwitchActive(ctx, public.FlagTeamCreationPaused, uuid.Nil()) {
		s.metrics.RecordTeamLifecycle(ctx, metricTeamActionCreate, metrics.OutcomeDenied)
		return public.Membership{}, apperr.New(apperr.KindPermissionDenied, public.CodeRegistrationDisabled, "team registration is temporarily disabled")
	}
	id := public.NewTeamID()
	now := s.clock.Now()
	autoSlug := strings.TrimSpace(in.Slug) == ""
	teamAgg, createdEvt, err := newCreateTeamAggregate(id, in, now, autoSlug)
	if err != nil {
		return public.Membership{}, err
	}
	if s.tx == nil || s.teams == nil || s.teamMembers == nil {
		return public.Membership{}, shared.NotConfigured("team database transactor")
	}
	out, err := s.persistCreatedTeamWithRetry(ctx, id, in, now, autoSlug, teamAgg, createdEvt)
	if err != nil {
		s.metrics.RecordTeamLifecycle(ctx, metricTeamActionCreate, metrics.OutcomeError)
		return public.Membership{}, err
	}
	s.metrics.RecordTeamLifecycle(ctx, metricTeamActionCreate, metrics.OutcomeSuccess)
	return out, nil
}

func (s *Service) persistCreatedTeamWithRetry(
	ctx context.Context,
	id public.TeamID,
	in public.CreateTeamInput,
	now time.Time,
	autoSlug bool,
	teamAgg *domain.Team,
	createdEvt public.TeamCreatedV1,
) (public.Membership, error) {
	attempts := 1
	if autoSlug {
		attempts = maxGeneratedSlugAttempts
	}
	var (
		out public.Membership
		err error
	)
	for attempt := range attempts {
		if attempt > 0 {
			teamAgg, createdEvt, err = newCreateTeamAggregate(id, in, now, true)
			if err != nil {
				return public.Membership{}, err
			}
		}
		err = s.tx.WithinTeamTx(ctx, id.UUID(), nil, func(txCtx context.Context, tx db.Tx) error {
			var txErr error
			out, txErr = s.createTeamInTx(txCtx, tx, in.OwnerID, teamAgg, createdEvt)
			return txErr
		})
		if err == nil || !autoSlug || !shared.HasCode(err, public.CodeTeamSlugTaken) {
			return out, err
		}
	}
	return public.Membership{}, err
}

func newCreateTeamAggregate(
	id public.TeamID,
	in public.CreateTeamInput,
	now time.Time,
	autoSlug bool,
) (*domain.Team, public.TeamCreatedV1, error) {
	slug := in.Slug
	if autoSlug {
		if strings.TrimSpace(in.DisplayName) == "" {
			return nil, public.TeamCreatedV1{}, domain.FieldError("display_name", apperr.ViolationRequired, "display_name is required")
		}
		var err error
		slug, err = domain.GenerateTeamSlug(in.DisplayName)
		if err != nil {
			return nil, public.TeamCreatedV1{}, err
		}
	}
	return domain.NewTeam(id, slug, in.DisplayName, in.OwnerID, now)
}

func (s *Service) createTeamInTx(
	ctx context.Context,
	tx db.Tx,
	ownerID public.UserID,
	teamAgg *domain.Team,
	createdEvt public.TeamCreatedV1,
) (public.Membership, error) {
	if lockErr := s.teams.LockTeamOwner(ctx, tx, ownerID); lockErr != nil {
		return public.Membership{}, lockErr
	}
	if _, activeErr := s.sessions.ActiveUserForWrite(ctx, tx, ownerID); activeErr != nil {
		return public.Membership{}, activeErr
	}
	var ownedTeamIDs []public.TeamID
	if listErr := db.WithActorScope(ctx, tx, ownerID.UUID(), func(aCtx context.Context) error {
		var qErr error
		ownedTeamIDs, qErr = s.teamMembers.ListOwnedActiveTeamIDsInTx(aCtx, tx, ownerID, s.policy.OwnerRoles())
		return qErr
	}); listErr != nil {
		return public.Membership{}, listErr
	}
	if s.settings.MaxTeamsPerUser > 0 && len(ownedTeamIDs) >= s.settings.MaxTeamsPerUser {
		return public.Membership{}, apperr.New(apperr.KindPermissionDenied, public.CodeTeamForbidden, "maximum owned teams limit reached")
	}
	var out public.Membership
	err := s.middlewares.RunCreateTeam(ctx, tx, ownerID, ownedTeamIDs, func(mwCtx context.Context) error {
		if ctxErr := mwCtx.Err(); ctxErr != nil {
			return ctxErr
		}
		var persistErr error
		out, persistErr = s.PersistNewTeam(ctx, tx, teamAgg, createdEvt)
		return persistErr
	})
	return out, err
}

// PersistNewTeam inserts the Team, initial OWNER membership, and TeamCreatedV1 outbox event in tx.
func (s *Service) PersistNewTeam(ctx context.Context, tx db.Tx, teamAgg *domain.Team, evt public.TeamCreatedV1) (public.Membership, error) {
	team, err := s.teams.InsertTeam(ctx, tx, teamAgg.Record)
	if err != nil {
		return public.Membership{}, err
	}
	member, err := s.teamMembers.InsertTeamMember(ctx, tx, teamAgg.Members[0])
	if err != nil {
		return public.Membership{}, err
	}
	if s.events != nil {
		if err := s.events.PublishTx(ctx, tx, events.Envelope{
			ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventTeamCreatedV1,
			Scope: events.ScopeTenant, TeamID: team.ID.UUID(), Subject: team.ID.String(), Time: evt.CreatedAt,
			Data: evt,
		}); err != nil {
			return public.Membership{}, err
		}
	}
	return public.Membership{Team: team, Member: member}, nil
}

// GetCurrentTeam retrieves the active or suspended Team and caller's team role inside a 1-RTT FORCE RLS read-only transaction.
func (s *Service) GetCurrentTeam(ctx context.Context, teamID public.TeamID) (public.Team, public.Role, error) {
	if teamID.IsZero() {
		return public.Team{}, "", domain.FieldError("team_id", apperr.ViolationRequired, "team_id is required")
	}
	if s.tx == nil || s.teams == nil {
		return public.Team{}, "", shared.NotConfigured("database transactor")
	}
	ac, hasAuth := authctx.FromContext(ctx)
	needRole := hasAuth && ac.CredentialKind != authctx.CredentialTeamAPIKey && ac.ActorID != uuid.Nil() && s.teamMembers != nil
	var (
		out  public.Team
		role public.Role
	)
	err := db.SingleTeamRead(ctx, s.tx, teamID.UUID(), func(txCtx context.Context, r db.Reader) error {
		var (
			team    public.Team
			readErr error
		)
		if needRole {
			team, role, readErr = s.teams.GetTeamWithMemberRole(txCtx, r, teamID, public.UserIDFromUUID(ac.ActorID))
		} else {
			team, readErr = s.teams.GetTeamByID(txCtx, r, teamID)
		}
		if readErr != nil {
			return readErr
		}
		if !domain.RehydrateTeam(team, nil).IsReadableInLifeline() {
			return domain.TeamNotFound()
		}
		out = team
		return nil
	})
	if err != nil {
		return public.Team{}, "", err
	}
	return out, role, nil
}

// GetTeamByIDGlobal reads any team by ID (preferring team-scoped read tx when available).
func (s *Service) GetTeamByIDGlobal(ctx context.Context, teamID public.TeamID) (public.Team, error) {
	if teamID.IsZero() {
		return public.Team{}, domain.FieldError("team_id", apperr.ViolationRequired, "team_id is required")
	}
	if s.teams == nil {
		return public.Team{}, shared.NotConfigured("team repository")
	}
	if s.tx != nil {
		var out public.Team
		err := s.tx.WithinTeamRead(ctx, teamID.UUID(), func(txCtx context.Context, r db.Reader) error {
			var readErr error
			out, readErr = s.teams.GetTeamByID(txCtx, r, teamID)
			return readErr
		})
		return out, err
	}
	if s.crossRead != nil {
		var out public.Team
		err := s.crossRead.WithinCrossTenantRead(ctx, func(txCtx context.Context, r db.GlobalReader) error {
			var readErr error
			out, readErr = s.teams.GetTeamByIDGlobal(txCtx, r, teamID)
			return readErr
		})
		return out, err
	}
	return public.Team{}, shared.NotConfigured("team database reader")
}

// ListTeamsByIDsGlobal batch-fetches teams by ID on role_system_ro (or adminReader fallback) without N+1 queries.
func (s *Service) ListTeamsByIDsGlobal(ctx context.Context, teamIDs []public.TeamID) (map[public.TeamID]public.Team, error) {
	if s.teams == nil {
		return nil, shared.NotConfigured("team repository")
	}
	deduped := shared.DedupeIDs(teamIDs, public.TeamID.IsZero)
	if len(deduped) == 0 {
		return map[public.TeamID]public.Team{}, nil
	}
	rows, err := s.fetchTeamsByIDsGlobal(ctx, deduped)
	if err != nil {
		return nil, err
	}
	out := make(map[public.TeamID]public.Team, len(rows))
	for _, row := range rows {
		out[row.ID] = row
	}
	return out, nil
}

// GetTeamSummary reads both the team record and its primary OWNER inside a single team-scoped FORCE RLS read tx.
func (s *Service) GetTeamSummary(ctx context.Context, teamID public.TeamID) (public.TeamSummary, error) {
	if teamID.IsZero() {
		return public.TeamSummary{}, domain.FieldError("team_id", apperr.ViolationRequired, "team_id is required")
	}
	if s.tx == nil || s.teams == nil || s.teamMembers == nil {
		return public.TeamSummary{}, shared.NotConfigured("team database transactor")
	}
	var out public.TeamSummary
	err := s.tx.WithinTeamRead(ctx, teamID.UUID(), func(txCtx context.Context, r db.Reader) error {
		team, readErr := s.teams.GetTeamByID(txCtx, r, teamID)
		if readErr != nil {
			return readErr
		}
		members, listErr := s.teamMembers.ListTeamMembers(txCtx, r, teamID)
		if listErr != nil {
			return listErr
		}
		owner, ownerErr := domain.RehydrateTeam(team, members).PrimaryOwner()
		if ownerErr != nil {
			return ownerErr
		}
		out = public.TeamSummary{Team: team, PrimaryOwner: owner}
		return nil
	})
	if err != nil {
		return public.TeamSummary{}, err
	}
	return out, nil
}

// GetTeamPrimaryOwner returns the primary OWNER user ID for teamID inside a team-scoped FORCE RLS read tx.
func (s *Service) GetTeamPrimaryOwner(ctx context.Context, teamID public.TeamID) (public.UserID, error) {
	summary, err := s.GetTeamSummary(ctx, teamID)
	if err != nil {
		return public.UserID{}, err
	}
	return summary.PrimaryOwner, nil
}

// IsTeamMember reports whether userID is an active member of an ACTIVE teamID inside a single team-scoped FORCE RLS read tx.
func (s *Service) IsTeamMember(ctx context.Context, teamID public.TeamID, userID public.UserID) (bool, error) {
	v := apperr.NewValidator(public.CodeInvalidInput, "team_id and user_id are required")
	if teamID.IsZero() {
		v.Add("team_id", apperr.ViolationRequired, "team_id is required")
	}
	if userID.IsZero() {
		v.Add("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if err := v.Err(); err != nil {
		return false, err
	}
	if s.tx == nil || s.teams == nil || s.teamMembers == nil {
		return false, shared.NotConfigured("team database transactor")
	}
	var isMember bool
	err := s.tx.WithinTeamRead(ctx, teamID.UUID(), func(txCtx context.Context, r db.Reader) error {
		team, readErr := s.teams.GetTeamByID(txCtx, r, teamID)
		if readErr != nil {
			if shared.HasCode(readErr, public.CodeTeamNotFound) {
				return nil
			}
			return readErr
		}
		if !domain.RehydrateTeam(team, nil).IsVisible() {
			return nil
		}
		member, memErr := s.teamMembers.GetTeamMember(txCtx, r, teamID, userID)
		if memErr != nil {
			if shared.HasCode(memErr, public.CodeMemberNotFound) {
				return nil
			}
			return memErr
		}
		isMember = member.UserStatus == public.UserActive
		return nil
	})
	if err != nil {
		return false, err
	}
	return isMember, nil
}

// IsTeamActiveTx reads teamID on a peer domain's already-scoped team transaction reader r
// (e.g. immediately after acquiring the team lifecycle advisory lock) and reports whether
// the team is ACTIVE with no scheduled deletion timestamp.
func (s *Service) IsTeamActiveTx(ctx context.Context, r db.Reader, teamID public.TeamID) (bool, error) {
	if teamID.IsZero() {
		return false, domain.FieldError("team_id", apperr.ViolationRequired, "team_id is required")
	}
	if s.teams == nil {
		return false, shared.NotConfigured("team repository")
	}
	team, err := s.teams.GetTeamByID(ctx, r, teamID)
	if err != nil {
		if shared.HasCode(err, public.CodeTeamNotFound) {
			return false, nil
		}
		return false, err
	}
	return team.Status == public.TeamActive && !team.IsSuspended() && team.DeleteAfter == nil, nil
}

// IsTeamPendingDeletionOrDeletedTx reads teamID on a peer domain's already-scoped team transaction
// reader r (e.g. immediately after acquiring the team lifecycle advisory lock) and reports whether
// the team is missing, PENDING_DELETION, DELETED, or has a scheduled deletion timestamp.
// Reversible administrative suspension on an ACTIVE team returns false.
func (s *Service) IsTeamPendingDeletionOrDeletedTx(ctx context.Context, r db.Reader, teamID public.TeamID) (bool, error) {
	if teamID.IsZero() {
		return false, domain.FieldError("team_id", apperr.ViolationRequired, "team_id is required")
	}
	if s.teams == nil {
		return false, shared.NotConfigured("team repository")
	}
	team, err := s.teams.GetTeamByID(ctx, r, teamID)
	if err != nil {
		if shared.HasCode(err, public.CodeTeamNotFound) {
			return true, nil
		}
		return false, err
	}
	return team.Status == public.TeamPendingDeletion || team.Status == public.TeamDeleted || team.DeleteAfter != nil, nil
}

// ListOwnedActiveTeams returns all non-deleted teams owned by ownerUserID using actor-scoped RLS.
func (s *Service) ListOwnedActiveTeams(ctx context.Context, ownerUserID public.UserID) ([]public.Team, error) {
	if ownerUserID.IsZero() {
		return nil, domain.FieldError("owner_user_id", apperr.ViolationRequired, "owner_user_id is required")
	}
	if s.teamMembers == nil {
		return nil, shared.NotConfigured("team member repository")
	}
	var teams []public.Team
	err := s.sessions.WithinActorRead(ctx, ownerUserID, func(txCtx context.Context, r db.GlobalReader) error {
		var (
			cursorTs *time.Time
			cursorID *uuid.UUID
		)
		for {
			page, err := s.teamMembers.ListUserMemberships(txCtx, r, ports.ListUserMembershipsFilter{
				UserID:   ownerUserID,
				CursorTs: cursorTs,
				CursorID: cursorID,
				Limit:    maxTeamListPageSize,
			})
			if err != nil {
				return err
			}
			for _, m := range page {
				if s.policy.IsOwnerRole(m.Member.Role) && m.Team.Status != public.TeamDeleted {
					teams = append(teams, m.Team)
				}
			}
			if len(page) < int(maxTeamListPageSize) {
				return nil
			}
			last := page[len(page)-1]
			ts := last.Member.JoinedAt
			tid := last.Team.ID.UUID()
			cursorTs, cursorID = &ts, &tid
		}
	})
	if err != nil {
		return nil, err
	}
	return teams, nil
}

// ListMyTeams returns a filtered, keyset-paginated page of the customer's visible or restorable team memberships.
func (s *Service) ListMyTeams(ctx context.Context, in public.ListMyTeamsInput) (public.ListMyTeamsResult, error) {
	if in.ActorID.IsZero() {
		return public.ListMyTeamsResult{}, domain.FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if s.teamMembers == nil {
		return public.ListMyTeamsResult{}, shared.NotConfigured("team member repository")
	}
	baseFilter, digest, pageSize, err := buildMyTeamsListBase(in)
	if err != nil {
		return public.ListMyTeamsResult{}, err
	}

	var page pagination.PageResult[public.Membership]
	err = s.sessions.WithinActorRead(ctx, in.ActorID, func(txCtx context.Context, r db.GlobalReader) error {
		if _, userErr := s.sessions.ActiveUser(txCtx, r, in.ActorID); userErr != nil {
			return userErr
		}
		scope, scopeErr := pagination.BindScope(procListMyTeams, pagination.PrincipalUser(in.ActorID.UUID()), "joined_at", pagination.SortAsc, digest)
		if scopeErr != nil {
			return scopeErr
		}
		cursor, cursorTs, cursorID, curErr := openTimeUUIDCursor(s.cursorSealer, scope, in.PageToken)
		if curErr != nil {
			return curErr
		}
		seekFilter := baseFilter
		seekFilter.CursorTs, seekFilter.CursorID, seekFilter.Backward = cursorTs, cursorID, cursor.IsBackward()
		rows, listErr := s.teamMembers.ListUserMemberships(txCtx, r, seekFilter)
		if listErr != nil {
			return listErr
		}
		var finErr error
		page, finErr = pagination.FinalizePageWithFallback(
			txCtx, s.cursorSealer, scope, cursor, rows, pageSize,
			func(m public.Membership) pagination.Cursor {
				return pagination.TimeUUIDCursor(m.Member.JoinedAt, m.Team.ID.UUID())
			},
			func(fbCtx context.Context) ([]public.Membership, error) {
				return s.teamMembers.ListUserMemberships(fbCtx, r, baseFilter)
			},
		)
		return finErr
	})
	if err != nil {
		return public.ListMyTeamsResult{}, err
	}
	return public.ListMyTeamsResult{
		Items:         page.Items,
		NextPageToken: page.NextPageToken,
		PrevPageToken: page.PrevPageToken,
	}, nil
}

func buildMyTeamsListBase(in public.ListMyTeamsInput) (ports.ListUserMembershipsFilter, string, int32, error) {
	pageSize, err := pagination.ValidatePageSize(in.PageSize, defaultTeamListPageSize, maxTeamListPageSize)
	if err != nil {
		return ports.ListUserMembershipsFilter{}, "", 0, err
	}
	statusStrings, err := normalizeTeamStatusFilter(in.Statuses)
	if err != nil {
		return ports.ListUserMembershipsFilter{}, "", 0, err
	}
	digest := pagination.NewFilterHasher().StringSet("statuses", statusStrings).Hex()
	baseFilter := ports.ListUserMembershipsFilter{
		UserID:      in.ActorID,
		Statuses:    statusStrings,
		VisibleOnly: true,
		Limit:       pageSize + 1,
	}
	return baseFilter, digest, pageSize, nil
}

func openTimeUUIDCursor(sealer *pagination.Sealer, scope pagination.Scope, pageToken string) (*pagination.Cursor, *time.Time, *uuid.UUID, error) {
	cursor, err := sealer.Open(pageToken, scope)
	if err != nil || cursor == nil {
		return nil, nil, nil, err
	}
	if err := cursor.RequireTime(false); err != nil {
		return nil, nil, nil, err
	}
	if err := cursor.RequireUUID(); err != nil {
		return nil, nil, nil, err
	}
	return cursor, cursor.TimeParam(), cursor.UUIDParam(), nil
}

func paginateTeamRead[T any](ctx context.Context, s *Service, spec teamCursorPageSpec[T]) (pagination.PageResult[T], error) {
	var page pagination.PageResult[T]
	err := s.withTeamReadPermission(ctx, spec.actor, spec.perm, func(txCtx context.Context, tx db.Reader, _ public.Team) error {
		scope, scopeErr := pagination.BindScope(spec.procedure, pagination.PrincipalTeam(spec.actor.TeamID.UUID()), spec.sortField, spec.sortDir, spec.filterDigest)
		if scopeErr != nil {
			return scopeErr
		}
		cursor, cursorTs, cursorID, curErr := openTimeUUIDCursor(s.cursorSealer, scope, spec.pageToken)
		if curErr != nil {
			return curErr
		}
		rows, listErr := spec.fetch(txCtx, tx, cursorTs, cursorID, cursor.IsBackward())
		if listErr != nil {
			return listErr
		}
		var finErr error
		page, finErr = pagination.FinalizePageWithFallback(
			txCtx, s.cursorSealer, scope, cursor, rows, spec.pageSize,
			spec.cursorFor,
			func(fbCtx context.Context) ([]T, error) {
				return spec.fetch(fbCtx, tx, nil, nil, false)
			},
		)
		return finErr
	})
	return page, err
}

// UpdateTeam updates mutable profile fields (display_name and/or slug) on a visible team.
func (s *Service) UpdateTeam(ctx context.Context, in public.UpdateTeamInput) (public.Team, error) {
	if err := s.checkTeamActor(in.TeamActor); err != nil {
		return public.Team{}, err
	}
	var updated public.Team
	err := s.withLockedTeam(ctx, in.TeamActor, func(txCtx context.Context, tx db.Tx, team public.Team) error {
		if permErr := s.RequireMemberPermission(txCtx, tx, in.TeamActor, public.PermTeamWrite); permErr != nil {
			return permErr
		}
		now := s.clock.Now()
		teamAgg := domain.RehydrateTeam(team, nil)
		if updErr := teamAgg.UpdateProfile(in.DisplayName, in.Slug, now); updErr != nil {
			return updErr
		}
		var saveErr error
		updated, saveErr = s.teams.UpdateTeamProfile(txCtx, tx, in.TeamID, teamAgg.Record.DisplayName, teamAgg.Record.Slug, now)
		if saveErr != nil {
			return saveErr
		}
		return s.security.RecordTeamAudit(txCtx, tx, in.TeamID, in.ActorID, shared.AuditTeamUpdate, shared.AuditTargetTeam, in.TeamID.String(), map[string]any{
			"old_display_name": team.DisplayName,
			"new_display_name": updated.DisplayName,
			"old_slug":         team.Slug,
			"new_slug":         updated.Slug,
		})
	})
	if err != nil {
		return public.Team{}, err
	}
	return updated, nil
}

func (s *Service) fetchTeamsByIDsGlobal(ctx context.Context, deduped []public.TeamID) ([]public.Team, error) {
	switch {
	case s.crossRead != nil:
		var rows []public.Team
		err := s.crossRead.WithinCrossTenantRead(ctx, func(txCtx context.Context, r db.GlobalReader) error {
			var listErr error
			rows, listErr = s.teams.ListTeamsByIDs(txCtx, r, deduped)
			return listErr
		})
		return rows, err
	case s.tx != nil:
		rows := make([]public.Team, 0, len(deduped))
		for _, id := range deduped {
			team, getErr := s.GetTeamByIDGlobal(ctx, id)
			if shared.HasCode(getErr, public.CodeTeamNotFound) {
				continue
			}
			if getErr != nil {
				return nil, getErr
			}
			rows = append(rows, team)
		}
		return rows, nil
	default:
		return nil, shared.NotConfigured("team global reader")
	}
}
