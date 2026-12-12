package store

import (
	"context"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// SetInviteTokenSHA256 enables digest-scoped invitation discovery on this transaction only.
func (s *Store) SetInviteTokenSHA256(ctx context.Context, tx db.GlobalTx, digest []byte) error {
	return storeError(s.q.SetInviteTokenSHA256(ctx, raw.UnwrapGlobalTx(tx), digest), "failed to set invitation scope")
}

// DiscoverTeamInvitationByHash sets the digest scope, resolves the invitation, and clears the private GUC before returning.
func (s *Store) DiscoverTeamInvitationByHash(ctx context.Context, tx db.GlobalTx, digest []byte) (public.TeamInvitation, error) {
	conn := raw.UnwrapGlobalTx(tx)
	if err := s.SetInviteTokenSHA256(ctx, tx, digest); err != nil {
		return public.TeamInvitation{}, err
	}
	row, err := s.q.DiscoverTeamInvitationByHash(ctx, conn, digest)
	outErr := clearPrivateGUC(ctx, invitationError(err, "failed to discover team invitation"), func(clearCtx context.Context) error {
		return s.q.SetInviteTokenSHA256(clearCtx, conn, []byte{})
	}, "failed to clear invitation scope")
	return toDomainInvitation(sqlcgen.InsertTeamInvitationRow(row)), outErr
}

// HasActivePendingTeamInvitation reports whether an unexpired PENDING invitation already exists for (teamID, normalizedEmail).
func (s *Store) HasActivePendingTeamInvitation(ctx context.Context, r db.Reader, teamID public.TeamID, normalizedEmail string, now time.Time) (bool, error) {
	exists, err := s.q.HasActivePendingTeamInvitation(ctx, raw.UnwrapReader(r), sqlcgen.HasActivePendingTeamInvitationParams{
		TeamID:          teamID.UUID(),
		EmailNormalized: normalizedEmail,
		Now:             now,
	})
	return exists, storeError(err, "failed to check pending team invitations")
}

// InsertTeamInvitation creates a pending invitation inside its own team's transaction.
func (s *Store) InsertTeamInvitation(ctx context.Context, tx db.Tx, invite public.TeamInvitation, digest []byte) (public.TeamInvitation, error) {
	row, err := s.q.InsertTeamInvitation(ctx, raw.UnwrapTx(tx), sqlcgen.InsertTeamInvitationParams{
		ID: invite.ID.UUID(), TeamID: invite.TeamID.UUID(), EmailNormalized: invite.EmailNormalized, Role: string(invite.Role),
		TokenSha256: digest, InvitedByUserID: invite.InvitedByUserID.UUID(), ExpiresAt: invite.ExpiresAt, CreatedAt: invite.CreatedAt,
	})
	return toDomainInvitation(row), storeError(err, "failed to insert team invitation")
}

// GetTeamInvitationForUpdate locks the invitation in its own team's transaction.
func (s *Store) GetTeamInvitationForUpdate(ctx context.Context, tx db.Tx, teamID public.TeamID, digest []byte) (public.TeamInvitation, error) {
	row, err := s.q.GetTeamInvitationForUpdate(ctx, raw.UnwrapTx(tx), sqlcgen.GetTeamInvitationForUpdateParams{
		TeamID: teamID.UUID(), TokenSha256: digest,
	})
	return toDomainInvitation(sqlcgen.InsertTeamInvitationRow(row)), invitationError(err, "failed to lock team invitation")
}

// GetTeamInvitationByIDForUpdate locks an invitation by ID inside its owning team's transaction.
func (s *Store) GetTeamInvitationByIDForUpdate(ctx context.Context, tx db.Tx, teamID public.TeamID, id public.TeamInvitationID) (public.TeamInvitation, error) {
	row, err := s.q.GetTeamInvitationByIDForUpdate(ctx, raw.UnwrapTx(tx), sqlcgen.GetTeamInvitationByIDForUpdateParams{
		TeamID: teamID.UUID(), ID: id.UUID(),
	})
	return toDomainInvitation(sqlcgen.InsertTeamInvitationRow(row)), invitationError(err, "failed to lock team invitation")
}

// RotatePendingTeamInvitation atomically replaces the token digest, expiry, and updated_at of a locked PENDING invitation.
func (s *Store) RotatePendingTeamInvitation(
	ctx context.Context,
	tx db.Tx,
	teamID public.TeamID,
	id public.TeamInvitationID,
	newDigest []byte,
	newExpiresAt, at time.Time,
) (public.TeamInvitation, error) {
	row, err := s.q.RotatePendingTeamInvitation(ctx, raw.UnwrapTx(tx), sqlcgen.RotatePendingTeamInvitationParams{
		TokenSha256: newDigest,
		ExpiresAt:   newExpiresAt,
		UpdatedAt:   at,
		ID:          id.UUID(),
		TeamID:      teamID.UUID(),
	})
	return toDomainInvitation(sqlcgen.InsertTeamInvitationRow(row)), invitationError(err, "failed to rotate team invitation")
}

// RespondTeamInvitation accepts or declines a pending invitation for its targeted active user.
func (s *Store) RespondTeamInvitation(ctx context.Context, tx db.Tx, teamID public.TeamID, id public.TeamInvitationID, userID public.UserID, at time.Time, accept bool) (public.TeamInvitation, error) {
	row, err := s.q.RespondTeamInvitation(ctx, raw.UnwrapTx(tx), sqlcgen.RespondTeamInvitationParams{
		TeamID: teamID.UUID(), ID: id.UUID(), UserID: userID.UUID(), At: at, Accept: accept,
	})
	return toDomainInvitation(sqlcgen.InsertTeamInvitationRow(row)), invitationError(err, "failed to respond to team invitation")
}

// RevokeTeamInvitation cancels a pending invitation in the selected team.
func (s *Store) RevokeTeamInvitation(ctx context.Context, tx db.Tx, teamID public.TeamID, id public.TeamInvitationID) (public.TeamInvitation, error) {
	row, err := s.q.RevokeTeamInvitation(ctx, raw.UnwrapTx(tx), sqlcgen.RevokeTeamInvitationParams{TeamID: teamID.UUID(), ID: id.UUID()})
	return toDomainInvitation(sqlcgen.InsertTeamInvitationRow(row)), invitationError(err, "failed to revoke team invitation")
}

// ListTeamInvitations returns filtered, keyset-paginated invitations for the selected team.
func (s *Store) ListTeamInvitations(ctx context.Context, r db.Reader, filter ports.ListTeamInvitationsFilter) ([]public.TeamInvitation, error) {
	conn := raw.UnwrapReader(r)
	switch {
	case filter.CursorTs == nil || filter.CursorID == nil:
		rows, err := s.q.ListTeamInvitationsFirst(ctx, conn, sqlcgen.ListTeamInvitationsFirstParams{
			TeamID:    filter.TeamID.UUID(),
			Statuses:  filter.Statuses,
			Now:       filter.Now,
			QueryLike: filter.QueryLike,
			PageLimit: filter.Limit,
		})
		if err != nil {
			return nil, storeError(err, "failed to list team invitations")
		}
		out := make([]public.TeamInvitation, 0, len(rows))
		for _, row := range rows {
			out = append(out, toDomainInvitation(sqlcgen.InsertTeamInvitationRow(row)))
		}
		return out, nil
	case filter.Backward:
		rows, err := s.q.ListTeamInvitationsAscSeek(ctx, conn, sqlcgen.ListTeamInvitationsAscSeekParams{
			TeamID:    filter.TeamID.UUID(),
			Statuses:  filter.Statuses,
			Now:       filter.Now,
			QueryLike: filter.QueryLike,
			CursorTs:  filter.CursorTs.UTC(),
			CursorID:  *filter.CursorID,
			PageLimit: filter.Limit,
		})
		if err != nil {
			return nil, storeError(err, "failed to list team invitations")
		}
		out := make([]public.TeamInvitation, 0, len(rows))
		for _, row := range rows {
			out = append(out, toDomainInvitation(sqlcgen.InsertTeamInvitationRow(row)))
		}
		return out, nil
	default:
		rows, err := s.q.ListTeamInvitationsDescSeek(ctx, conn, sqlcgen.ListTeamInvitationsDescSeekParams{
			TeamID:    filter.TeamID.UUID(),
			Statuses:  filter.Statuses,
			Now:       filter.Now,
			QueryLike: filter.QueryLike,
			CursorTs:  filter.CursorTs.UTC(),
			CursorID:  *filter.CursorID,
			PageLimit: filter.Limit,
		})
		if err != nil {
			return nil, storeError(err, "failed to list team invitations")
		}
		out := make([]public.TeamInvitation, 0, len(rows))
		for _, row := range rows {
			out = append(out, toDomainInvitation(sqlcgen.InsertTeamInvitationRow(row)))
		}
		return out, nil
	}
}

func toDomainInvitation(row sqlcgen.InsertTeamInvitationRow) public.TeamInvitation {
	var acceptedBy *public.UserID
	if row.AcceptedByUserID != nil {
		id := public.UserIDFromUUID(*row.AcceptedByUserID)
		acceptedBy = &id
	}
	return public.TeamInvitation{
		ID: public.TeamInvitationIDFromUUID(row.ID), TeamID: public.TeamIDFromUUID(row.TeamID), EmailNormalized: row.EmailNormalized, Role: public.Role(row.Role),
		InvitedByUserID: public.UserIDFromUUID(row.InvitedByUserID), Status: public.TeamInvitationStatus(row.Status),
		ExpiresAt: row.ExpiresAt, AcceptedByUserID: acceptedBy, AcceptedAt: row.AcceptedAt, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}

func invitationError(err error, operation string) error {
	return notFoundOrStoreError(err, public.CodeTeamInvitationNotFound, "team invitation not found or no longer eligible", operation)
}
