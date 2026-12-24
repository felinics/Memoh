package store

import (
	"context"
	"encoding/hex"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

// SetInviteTokenSHA256 enables digest-scoped invitation discovery on this transaction only.
func (s *Store) SetInviteTokenSHA256(ctx context.Context, tx db.GlobalTx, digest []byte) error {
	return storeError(s.q.SetInviteTokenSHA256(ctx, raw.UnwrapGlobalTx(tx), digest), "failed to set invitation scope")
}

// DiscoverTenantInvitationByHash sets the digest scope, resolves the invitation, and clears the private GUC before returning.
func (s *Store) DiscoverTenantInvitationByHash(ctx context.Context, tx db.GlobalTx, digest []byte) (public.TenantInvitation, error) {
	conn := raw.UnwrapGlobalTx(tx)
	var (
		row   sqlcgen.DiscoverTenantInvitationByHashRow
		fnErr error
	)
	err := db.WithScopedGUC(ctx, tx, gucInviteTokenSHA256, hex.EncodeToString(digest), func(scopeCtx context.Context) error {
		var queryErr error
		row, queryErr = s.q.DiscoverTenantInvitationByHash(scopeCtx, conn, digest)
		fnErr = invitationError(queryErr, "failed to discover tenant invitation")
		return fnErr
	})
	if err != nil {
		return public.TenantInvitation{}, wrapScopedGUCError(err, fnErr, "failed to manage invitation scope")
	}
	return toDomainInvitation(sqlcgen.InsertTenantInvitationRow(row)), nil
}

// HasActivePendingTenantInvitation reports whether an unexpired PENDING invitation already exists for (tenantID, normalizedEmail).
func (s *Store) HasActivePendingTenantInvitation(ctx context.Context, r db.Reader, tenantID public.TenantID, normalizedEmail string, now time.Time) (bool, error) {
	exists, err := s.q.HasActivePendingTenantInvitation(ctx, raw.UnwrapReader(r), sqlcgen.HasActivePendingTenantInvitationParams{
		TenantID:        tenantID.UUID(),
		EmailNormalized: normalizedEmail,
		Now:             now,
	})
	return exists, storeError(err, "failed to check pending tenant invitations")
}

// InsertTenantInvitation creates a pending invitation inside its own tenant's transaction.
func (s *Store) InsertTenantInvitation(ctx context.Context, tx db.Tx, invite public.TenantInvitation, digest []byte) (public.TenantInvitation, error) {
	row, err := s.q.InsertTenantInvitation(ctx, raw.UnwrapTx(tx), sqlcgen.InsertTenantInvitationParams{
		ID: invite.ID.UUID(), TenantID: invite.TenantID.UUID(), EmailNormalized: invite.EmailNormalized, Role: string(invite.Role),
		TokenSha256: digest, InvitedByUserID: invite.InvitedByUserID.UUID(), ExpiresAt: invite.ExpiresAt, CreatedAt: invite.CreatedAt,
	})
	return toDomainInvitation(row), storeError(err, "failed to insert tenant invitation")
}

// GetTenantInvitationForUpdate locks the invitation in its own tenant's transaction.
func (s *Store) GetTenantInvitationForUpdate(ctx context.Context, tx db.Tx, tenantID public.TenantID, digest []byte) (public.TenantInvitation, error) {
	row, err := s.q.GetTenantInvitationForUpdate(ctx, raw.UnwrapTx(tx), sqlcgen.GetTenantInvitationForUpdateParams{
		TenantID: tenantID.UUID(), TokenSha256: digest,
	})
	return toDomainInvitation(sqlcgen.InsertTenantInvitationRow(row)), invitationError(err, "failed to lock tenant invitation")
}

// GetTenantInvitationByIDForUpdate locks an invitation by ID inside its owning tenant's transaction.
func (s *Store) GetTenantInvitationByIDForUpdate(ctx context.Context, tx db.Tx, tenantID public.TenantID, id public.TenantInvitationID) (public.TenantInvitation, error) {
	row, err := s.q.GetTenantInvitationByIDForUpdate(ctx, raw.UnwrapTx(tx), sqlcgen.GetTenantInvitationByIDForUpdateParams{
		TenantID: tenantID.UUID(), ID: id.UUID(),
	})
	return toDomainInvitation(sqlcgen.InsertTenantInvitationRow(row)), invitationError(err, "failed to lock tenant invitation")
}

// RotatePendingTenantInvitation atomically replaces the token digest, expiry, and updated_at of a locked PENDING invitation.
func (s *Store) RotatePendingTenantInvitation(
	ctx context.Context,
	tx db.Tx,
	tenantID public.TenantID,
	id public.TenantInvitationID,
	newDigest []byte,
	newExpiresAt, at time.Time,
) (public.TenantInvitation, error) {
	row, err := s.q.RotatePendingTenantInvitation(ctx, raw.UnwrapTx(tx), sqlcgen.RotatePendingTenantInvitationParams{
		TokenSha256: newDigest,
		ExpiresAt:   newExpiresAt,
		UpdatedAt:   at,
		ID:          id.UUID(),
		TenantID:    tenantID.UUID(),
	})
	return toDomainInvitation(sqlcgen.InsertTenantInvitationRow(row)), invitationError(err, "failed to rotate tenant invitation")
}

// RespondTenantInvitation accepts or declines a pending invitation for its targeted active user.
func (s *Store) RespondTenantInvitation(ctx context.Context, tx db.Tx, tenantID public.TenantID, id public.TenantInvitationID, userID public.UserID, at time.Time, accept bool) (public.TenantInvitation, error) {
	row, err := s.q.RespondTenantInvitation(ctx, raw.UnwrapTx(tx), sqlcgen.RespondTenantInvitationParams{
		TenantID: tenantID.UUID(), ID: id.UUID(), UserID: userID.UUID(), At: at, Accept: accept,
	})
	return toDomainInvitation(sqlcgen.InsertTenantInvitationRow(row)), invitationError(err, "failed to respond to tenant invitation")
}

// RevokeTenantInvitation cancels a pending invitation in the selected tenant.
func (s *Store) RevokeTenantInvitation(ctx context.Context, tx db.Tx, tenantID public.TenantID, id public.TenantInvitationID) (public.TenantInvitation, error) {
	row, err := s.q.RevokeTenantInvitation(ctx, raw.UnwrapTx(tx), sqlcgen.RevokeTenantInvitationParams{TenantID: tenantID.UUID(), ID: id.UUID()})
	return toDomainInvitation(sqlcgen.InsertTenantInvitationRow(row)), invitationError(err, "failed to revoke tenant invitation")
}

// ListTenantInvitations returns filtered, keyset-paginated invitations for the selected tenant.
func (s *Store) ListTenantInvitations(ctx context.Context, r db.Reader, filter ListTenantInvitationsFilter) ([]public.TenantInvitation, error) {
	conn := raw.UnwrapReader(r)
	out, err := pagination.DispatchFixedByFlag(
		pagination.SortDesc,
		filter.CursorTs != nil && filter.CursorID != nil,
		filter.Backward,
		pagination.FixedFlagQueries[public.TenantInvitation]{
			First:    bindQuery(ctx, conn, filter, s.q.ListTenantInvitationsFirst, invitationFirstParams, mapInvitationFirstRow),
			AscSeek:  bindQuery(ctx, conn, filter, s.q.ListTenantInvitationsAscSeek, invitationAscParams, mapInvitationAscRow),
			DescSeek: bindQuery(ctx, conn, filter, s.q.ListTenantInvitationsDescSeek, invitationDescParams, mapInvitationDescRow),
		},
	)
	return out, storeError(err, "failed to list tenant invitations")
}

func invitationFirstParams(filter ListTenantInvitationsFilter) sqlcgen.ListTenantInvitationsFirstParams {
	return sqlcgen.ListTenantInvitationsFirstParams{
		TenantID: filter.TenantID.UUID(), Statuses: filter.Statuses, Now: filter.Now,
		QueryLike: filter.QueryLike, PageLimit: filter.Limit,
	}
}

func invitationAscParams(filter ListTenantInvitationsFilter) sqlcgen.ListTenantInvitationsAscSeekParams {
	return sqlcgen.ListTenantInvitationsAscSeekParams{
		TenantID: filter.TenantID.UUID(), Statuses: filter.Statuses, Now: filter.Now,
		QueryLike: filter.QueryLike, CursorTs: filter.CursorTs.UTC(),
		CursorID: *filter.CursorID, PageLimit: filter.Limit,
	}
}

func invitationDescParams(filter ListTenantInvitationsFilter) sqlcgen.ListTenantInvitationsDescSeekParams {
	return sqlcgen.ListTenantInvitationsDescSeekParams(invitationAscParams(filter))
}

func mapInvitationFirstRow(row sqlcgen.ListTenantInvitationsFirstRow) public.TenantInvitation {
	return toDomainInvitation(sqlcgen.InsertTenantInvitationRow(row))
}

func mapInvitationAscRow(row sqlcgen.ListTenantInvitationsAscSeekRow) public.TenantInvitation {
	return toDomainInvitation(sqlcgen.InsertTenantInvitationRow(row))
}

func mapInvitationDescRow(row sqlcgen.ListTenantInvitationsDescSeekRow) public.TenantInvitation {
	return toDomainInvitation(sqlcgen.InsertTenantInvitationRow(row))
}

func toDomainInvitation(row sqlcgen.InsertTenantInvitationRow) public.TenantInvitation {
	var acceptedBy *public.UserID
	if row.AcceptedByUserID != nil {
		id := public.UserIDFromUUID(*row.AcceptedByUserID)
		acceptedBy = &id
	}
	return public.TenantInvitation{
		ID: public.TenantInvitationIDFromUUID(row.ID), TenantID: public.TenantIDFromUUID(row.TenantID), EmailNormalized: row.EmailNormalized, Role: public.Role(row.Role),
		InvitedByUserID: public.UserIDFromUUID(row.InvitedByUserID), Status: public.TenantInvitationStatus(row.Status),
		ExpiresAt: row.ExpiresAt, AcceptedByUserID: acceptedBy, AcceptedAt: row.AcceptedAt, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}

func invitationError(err error, operation string) error {
	return notFoundOrStoreError(err, public.CodeTenantInvitationNotFound, "tenant invitation not found or no longer eligible", operation)
}
