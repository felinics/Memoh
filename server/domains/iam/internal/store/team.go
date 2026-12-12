package store

import (
	"context"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// LockTeamOwner serializes team creation and ownership changes for ownerID within the active transaction.
func (s *Store) LockTeamOwner(ctx context.Context, tx db.WriteTx, ownerID public.UserID) error {
	return storeError(s.q.LockTeamOwner(ctx, raw.UnwrapWriteTx(tx), ownerID.UUID().String()), "failed to lock team owner")
}

// LockTeamLifecycle serializes team lifecycle mutations for teamID within the active transaction.
func (s *Store) LockTeamLifecycle(ctx context.Context, tx db.WriteTx, teamID public.TeamID) error {
	return storeError(s.q.LockTeamLifecycle(ctx, raw.UnwrapWriteTx(tx), teamID.UUID().String()), "failed to lock team lifecycle")
}

// GetUserTeamMembership looks up a single actor-scoped membership joined with team details.
func (s *Store) GetUserTeamMembership(ctx context.Context, r db.GlobalReader, userID public.UserID, teamID public.TeamID) (public.Membership, error) {
	row, err := s.q.GetUserTeamMembership(ctx, raw.UnwrapGlobalReader(r), sqlcgen.GetUserTeamMembershipParams{
		UserID: userID.UUID(),
		TeamID: teamID.UUID(),
	})
	if err != nil {
		return public.Membership{}, notFoundOrStoreError(err, public.CodeMemberNotFound, "team membership not found", "failed to query user team membership")
	}
	member := toDomainHydratedMember(row.IamTeamMember.TeamID, row.IamTeamMember.UserID, row.IamTeamMember.Role, row.IamTeamMember.JoinedAt, row.UserEmail, row.UserDisplayName, row.UserStatus)
	return public.Membership{Team: toDomainTeam(row.IamTeam), Member: member}, nil
}

// ListUserMemberships joins memberships to teams for the user established in app.actor_id,
// optionally narrowed by team statuses, visibility rules, and keyset cursor.
func (s *Store) ListUserMemberships(ctx context.Context, r db.GlobalReader, f ports.ListUserMembershipsFilter) ([]public.Membership, error) {
	conn := raw.UnwrapGlobalReader(r)
	switch {
	case f.CursorTs == nil || f.CursorID == nil:
		rows, err := s.q.ListUserMembershipsFirst(ctx, conn, sqlcgen.ListUserMembershipsFirstParams{
			UserID:      f.UserID.UUID(),
			Statuses:    f.Statuses,
			VisibleOnly: f.VisibleOnly,
			PageLimit:   f.Limit,
		})
		if err != nil {
			return nil, storeError(err, "failed to list user memberships")
		}
		return mapMembershipRows(rows, func(row sqlcgen.ListUserMembershipsFirstRow) (sqlcgen.IamTeamMember, sqlcgen.IamTeam, string, string, string) {
			return row.IamTeamMember, row.IamTeam, row.UserEmail, row.UserDisplayName, row.UserStatus
		}), nil
	case f.Backward:
		rows, err := s.q.ListUserMembershipsDescSeek(ctx, conn, sqlcgen.ListUserMembershipsDescSeekParams{
			UserID:      f.UserID.UUID(),
			Statuses:    f.Statuses,
			VisibleOnly: f.VisibleOnly,
			CursorTs:    f.CursorTs.UTC(),
			CursorID:    *f.CursorID,
			PageLimit:   f.Limit,
		})
		if err != nil {
			return nil, storeError(err, "failed to list user memberships")
		}
		return mapMembershipRows(rows, func(row sqlcgen.ListUserMembershipsDescSeekRow) (sqlcgen.IamTeamMember, sqlcgen.IamTeam, string, string, string) {
			return row.IamTeamMember, row.IamTeam, row.UserEmail, row.UserDisplayName, row.UserStatus
		}), nil
	default:
		rows, err := s.q.ListUserMembershipsAscSeek(ctx, conn, sqlcgen.ListUserMembershipsAscSeekParams{
			UserID:      f.UserID.UUID(),
			Statuses:    f.Statuses,
			VisibleOnly: f.VisibleOnly,
			CursorTs:    f.CursorTs.UTC(),
			CursorID:    *f.CursorID,
			PageLimit:   f.Limit,
		})
		if err != nil {
			return nil, storeError(err, "failed to list user memberships")
		}
		return mapMembershipRows(rows, func(row sqlcgen.ListUserMembershipsAscSeekRow) (sqlcgen.IamTeamMember, sqlcgen.IamTeam, string, string, string) {
			return row.IamTeamMember, row.IamTeam, row.UserEmail, row.UserDisplayName, row.UserStatus
		}), nil
	}
}

func mapMembershipRows[T any](
	rows []T,
	extract func(T) (sqlcgen.IamTeamMember, sqlcgen.IamTeam, string, string, string),
) []public.Membership {
	out := make([]public.Membership, 0, len(rows))
	for _, row := range rows {
		m, t, email, displayName, status := extract(row)
		member := toDomainHydratedMember(m.TeamID, m.UserID, m.Role, m.JoinedAt, email, displayName, status)
		out = append(out, public.Membership{Team: toDomainTeam(t), Member: member})
	}
	return out
}

// ListOwnedActiveTeamIDsInTx returns all non-deleted team IDs owned by userID inside an active
// transaction whose caller has established app.actor_id via db.WithActorScope.
func (s *Store) ListOwnedActiveTeamIDsInTx(
	ctx context.Context,
	r db.Reader,
	userID public.UserID,
	ownerRoles []string,
) ([]public.TeamID, error) {
	if len(ownerRoles) == 0 {
		return nil, nil
	}
	rows, err := s.q.ListOwnedActiveTeamIDsInTx(ctx, raw.UnwrapReader(r), sqlcgen.ListOwnedActiveTeamIDsInTxParams{
		UserID:     userID.UUID(),
		OwnerRoles: ownerRoles,
	})
	if err != nil {
		return nil, storeError(err, "failed to list owned active teams")
	}
	out := make([]public.TeamID, 0, len(rows))
	for _, id := range rows {
		out = append(out, public.TeamIDFromUUID(id))
	}
	return out, nil
}

// ListTeamMembersPaginated returns a keyset-paginated, filtered page of team members inside a FORCE RLS read tx.
func (s *Store) ListTeamMembersPaginated(ctx context.Context, r db.Reader, filter ports.ListTeamMembersFilter) ([]public.TeamMember, error) {
	return s.listTeamMembersPaginated(ctx, raw.UnwrapReader(r), filter)
}

func (s *Store) listTeamMembersPaginated(ctx context.Context, dbtx sqlcgen.DBTX, filter ports.ListTeamMembersFilter) ([]public.TeamMember, error) {
	switch {
	case filter.CursorTs == nil || filter.CursorUserID == nil:
		rows, err := s.q.ListTeamMembersPaginatedFirst(ctx, dbtx, sqlcgen.ListTeamMembersPaginatedFirstParams{
			TeamID:    filter.TeamID.UUID(),
			Roles:     filter.Roles,
			QueryLike: filter.QueryLike,
			PageLimit: filter.Limit,
		})
		if err != nil {
			return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to list team members")
		}
		out := make([]public.TeamMember, 0, len(rows))
		for _, row := range rows {
			out = append(out, toDomainHydratedMember(row.TeamID, row.UserID, row.Role, row.JoinedAt, row.Email, row.DisplayName, row.UserStatus))
		}
		return out, nil
	case filter.Backward:
		rows, err := s.q.ListTeamMembersPaginatedDescSeek(ctx, dbtx, sqlcgen.ListTeamMembersPaginatedDescSeekParams{
			TeamID:       filter.TeamID.UUID(),
			Roles:        filter.Roles,
			QueryLike:    filter.QueryLike,
			CursorTs:     filter.CursorTs.UTC(),
			CursorUserID: *filter.CursorUserID,
			PageLimit:    filter.Limit,
		})
		if err != nil {
			return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to list team members")
		}
		out := make([]public.TeamMember, 0, len(rows))
		for _, row := range rows {
			out = append(out, toDomainHydratedMember(row.TeamID, row.UserID, row.Role, row.JoinedAt, row.Email, row.DisplayName, row.UserStatus))
		}
		return out, nil
	default:
		rows, err := s.q.ListTeamMembersPaginatedAscSeek(ctx, dbtx, sqlcgen.ListTeamMembersPaginatedAscSeekParams{
			TeamID:       filter.TeamID.UUID(),
			Roles:        filter.Roles,
			QueryLike:    filter.QueryLike,
			CursorTs:     filter.CursorTs.UTC(),
			CursorUserID: *filter.CursorUserID,
			PageLimit:    filter.Limit,
		})
		if err != nil {
			return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to list team members")
		}
		out := make([]public.TeamMember, 0, len(rows))
		for _, row := range rows {
			out = append(out, toDomainHydratedMember(row.TeamID, row.UserID, row.Role, row.JoinedAt, row.Email, row.DisplayName, row.UserStatus))
		}
		return out, nil
	}
}

// GetTeamForUpdate locks the specified team before checking team-level mutation invariants.
func (s *Store) GetTeamForUpdate(ctx context.Context, tx db.Tx, teamID public.TeamID) (public.Team, error) {
	row, err := s.q.GetTeamForUpdate(ctx, raw.UnwrapTx(tx), teamID.UUID())
	return toDomainTeam(row), notFoundOrStoreError(err, public.CodeTeamNotFound, "team not found", "failed to lock team")
}

// UpdateTeamStatus sets a team's lifecycle state and optional scheduled deletion time.
func (s *Store) UpdateTeamStatus(ctx context.Context, tx db.Tx, teamID public.TeamID, status public.TeamStatus, deleteAfter *time.Time, at time.Time) (public.Team, error) {
	row, err := s.q.UpdateTeamStatus(ctx, raw.UnwrapTx(tx), sqlcgen.UpdateTeamStatusParams{
		ID: teamID.UUID(), Status: string(status), DeleteAfter: deleteAfter, UpdatedAt: at,
	})
	return toDomainTeam(row), notFoundOrStoreError(err, public.CodeTeamNotFound, "team not found", "failed to update team status")
}

// UpdateTeamSuspension sets or clears a team's orthogonal administrative suspension timestamp.
func (s *Store) UpdateTeamSuspension(ctx context.Context, tx db.Tx, teamID public.TeamID, suspendedAt *time.Time, at time.Time) (public.Team, error) {
	row, err := s.q.UpdateTeamSuspension(ctx, raw.UnwrapTx(tx), sqlcgen.UpdateTeamSuspensionParams{
		SuspendedAt: suspendedAt,
		UpdatedAt:   at,
		ID:          teamID.UUID(),
	})
	return toDomainTeam(row), notFoundOrStoreError(err, public.CodeTeamNotFound, "team not found", "failed to update team suspension")
}

// UpdateTeamProfile updates a team's display_name and slug inside a team-scoped RLS transaction.
func (s *Store) UpdateTeamProfile(ctx context.Context, tx db.Tx, teamID public.TeamID, displayName, slug string, at time.Time) (public.Team, error) {
	row, err := s.q.UpdateTeamProfile(ctx, raw.UnwrapTx(tx), sqlcgen.UpdateTeamProfileParams{
		ID:          teamID.UUID(),
		DisplayName: displayName,
		Slug:        slug,
		UpdatedAt:   at,
	})
	if err != nil {
		if isPgCode(err, pgerrcode.UniqueViolation) {
			return public.Team{}, apperr.Wrap(err, apperr.KindConflict, public.CodeTeamSlugTaken, "team slug is already taken")
		}
		return public.Team{}, notFoundOrStoreError(err, public.CodeTeamNotFound, "team not found", "failed to update team profile")
	}
	return toDomainTeam(row), nil
}

// GetTeamMember finds one membership in the selected team.
func (s *Store) GetTeamMember(ctx context.Context, r db.Reader, teamID public.TeamID, userID public.UserID) (public.TeamMember, error) {
	row, err := s.q.GetTeamMember(ctx, raw.UnwrapReader(r), sqlcgen.GetTeamMemberParams{TeamID: teamID.UUID(), UserID: userID.UUID()})
	return toDomainHydratedMember(row.TeamID, row.UserID, row.Role, row.JoinedAt, row.Email, row.DisplayName, row.UserStatus), memberError(err, "failed to query team member")
}

// CountTeamMembersByRole counts members of a role, e.g. owners before transfer or removal.
func (s *Store) CountTeamMembersByRole(ctx context.Context, r db.Reader, teamID public.TeamID, role public.Role) (int64, error) {
	n, err := s.q.CountTeamMembersByRole(ctx, raw.UnwrapReader(r), sqlcgen.CountTeamMembersByRoleParams{
		TeamID: teamID.UUID(), Role: string(role),
	})
	return n, storeError(err, "failed to count team members")
}

// UpdateTeamMemberRole changes only the role on the specified team/user membership.
func (s *Store) UpdateTeamMemberRole(ctx context.Context, tx db.Tx, teamID public.TeamID, userID public.UserID, role public.Role) (public.TeamMember, error) {
	row, err := s.q.UpdateTeamMemberRole(ctx, raw.UnwrapTx(tx), sqlcgen.UpdateTeamMemberRoleParams{
		TeamID: teamID.UUID(), UserID: userID.UUID(), Role: string(role),
	})
	return toDomainHydratedMember(row.TeamID, row.UserID, row.Role, row.JoinedAt, row.Email, row.DisplayName, row.UserStatus), memberError(err, "failed to update team member role")
}

// DeleteTeamMember removes only the specified team/user membership.
func (s *Store) DeleteTeamMember(ctx context.Context, tx db.Tx, teamID public.TeamID, userID public.UserID) (public.TeamMember, error) {
	row, err := s.q.DeleteTeamMember(ctx, raw.UnwrapTx(tx), sqlcgen.DeleteTeamMemberParams{TeamID: teamID.UUID(), UserID: userID.UUID()})
	return toDomainMember(row), memberError(err, "failed to delete team member")
}

// ListExpiredPendingDeletionTeams scans keyset-paginated PENDING_DELETION teams whose delete_after deadline has elapsed.
func (s *Store) ListExpiredPendingDeletionTeams(
	ctx context.Context,
	r db.GlobalReader,
	now time.Time,
	cursor *ports.TeamPurgeCursor,
	limit int32,
) ([]ports.ExpiredPendingDeletionTeam, error) {
	conn := raw.UnwrapGlobalReader(r)
	if cursor == nil || cursor.DeleteAfter.IsZero() || cursor.TeamID == uuid.Nil() {
		rows, err := s.q.ListExpiredPendingDeletionTeamsFirst(ctx, conn, sqlcgen.ListExpiredPendingDeletionTeamsFirstParams{
			NowAt:     now.UTC(),
			PageLimit: limit,
		})
		if err != nil {
			return nil, storeError(err, "failed to scan expired pending-deletion teams")
		}
		out := make([]ports.ExpiredPendingDeletionTeam, 0, len(rows))
		for _, row := range rows {
			if row.DeleteAfter == nil {
				continue
			}
			out = append(out, ports.ExpiredPendingDeletionTeam{
				TeamID:      public.TeamIDFromUUID(row.ID),
				DeleteAfter: row.DeleteAfter.UTC(),
			})
		}
		return out, nil
	}
	rows, err := s.q.ListExpiredPendingDeletionTeamsSeek(ctx, conn, sqlcgen.ListExpiredPendingDeletionTeamsSeekParams{
		NowAt:             now.UTC(),
		CursorDeleteAfter: cursor.DeleteAfter.UTC(),
		CursorTeamID:      cursor.TeamID,
		PageLimit:         limit,
	})
	if err != nil {
		return nil, storeError(err, "failed to scan expired pending-deletion teams")
	}
	out := make([]ports.ExpiredPendingDeletionTeam, 0, len(rows))
	for _, row := range rows {
		if row.DeleteAfter == nil {
			continue
		}
		out = append(out, ports.ExpiredPendingDeletionTeam{
			TeamID:      public.TeamIDFromUUID(row.ID),
			DeleteAfter: row.DeleteAfter.UTC(),
		})
	}
	return out, nil
}

func memberError(err error, operation string) error {
	return notFoundOrStoreError(err, public.CodeMemberNotFound, "team member not found", operation)
}
