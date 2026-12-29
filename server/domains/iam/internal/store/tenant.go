package store

import (
	"context"
	"time"
	"uuid"

	"github.com/jackc/pgerrcode"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

// LockTenantOwner serializes tenant creation and ownership changes for ownerID within the active transaction.
func (s *Store) LockTenantOwner(ctx context.Context, tx db.WriteTx, ownerID public.UserID) error {
	return storeError(s.q.LockTenantOwner(ctx, raw.UnwrapWriteTx(tx), ownerID.UUID().String()), "failed to lock tenant owner")
}

// LockTenantLifecycle serializes tenant lifecycle mutations for tenantID within the active transaction.
func (s *Store) LockTenantLifecycle(ctx context.Context, tx db.WriteTx, tenantID public.TenantID) error {
	return storeError(s.q.LockTenantLifecycle(ctx, raw.UnwrapWriteTx(tx), tenantID.UUID().String()), "failed to lock tenant lifecycle")
}

// ListUserMemberships joins memberships to tenants for the user established in app.actor_id,
// optionally narrowed by tenant statuses, visibility rules, and keyset cursor.
func (s *Store) ListUserMemberships(ctx context.Context, r db.GlobalReader, f ListUserMembershipsFilter) ([]public.Membership, error) {
	conn := raw.UnwrapGlobalReader(r)
	out, err := pagination.DispatchFixedByFlag(
		pagination.SortAsc,
		f.CursorTs != nil && f.CursorID != nil,
		f.Backward,
		pagination.FixedFlagQueries[public.Membership]{
			First:    bindQuery(ctx, conn, f, s.q.ListUserMembershipsFirst, membershipFirstParams, mapMembershipFirstRow),
			AscSeek:  bindQuery(ctx, conn, f, s.q.ListUserMembershipsAscSeek, membershipAscParams, mapMembershipAscRow),
			DescSeek: bindQuery(ctx, conn, f, s.q.ListUserMembershipsDescSeek, membershipDescParams, mapMembershipDescRow),
		},
	)
	return out, storeError(err, "failed to list user memberships")
}

func membershipFirstParams(f ListUserMembershipsFilter) sqlcgen.ListUserMembershipsFirstParams {
	return sqlcgen.ListUserMembershipsFirstParams{
		UserID: f.UserID.UUID(), Statuses: f.Statuses, VisibleOnly: f.VisibleOnly, PageLimit: f.Limit,
	}
}

func membershipAscParams(f ListUserMembershipsFilter) sqlcgen.ListUserMembershipsAscSeekParams {
	return sqlcgen.ListUserMembershipsAscSeekParams{
		UserID: f.UserID.UUID(), Statuses: f.Statuses, VisibleOnly: f.VisibleOnly,
		CursorTs: f.CursorTs.UTC(), CursorID: *f.CursorID, PageLimit: f.Limit,
	}
}

func membershipDescParams(f ListUserMembershipsFilter) sqlcgen.ListUserMembershipsDescSeekParams {
	return sqlcgen.ListUserMembershipsDescSeekParams(membershipAscParams(f))
}

func mapMembershipFirstRow(row sqlcgen.ListUserMembershipsFirstRow) public.Membership {
	return toDomainMembership(row.IamTenantMember, row.IamTenant, row.UserEmail, row.UserDisplayName, row.UserHandle, row.UserAvatarObjectKey, row.UserStatus)
}

func mapMembershipAscRow(row sqlcgen.ListUserMembershipsAscSeekRow) public.Membership {
	return toDomainMembership(row.IamTenantMember, row.IamTenant, row.UserEmail, row.UserDisplayName, row.UserHandle, row.UserAvatarObjectKey, row.UserStatus)
}

func mapMembershipDescRow(row sqlcgen.ListUserMembershipsDescSeekRow) public.Membership {
	return toDomainMembership(row.IamTenantMember, row.IamTenant, row.UserEmail, row.UserDisplayName, row.UserHandle, row.UserAvatarObjectKey, row.UserStatus)
}

func toDomainMembership(m sqlcgen.IamTenantMember, t sqlcgen.IamTenant, email, displayName string, handle *string, avatarObjectKey, status string) public.Membership {
	member := toDomainHydratedMember(m.TenantID, m.UserID, m.Role, m.JoinedAt, email, displayName, handle, avatarObjectKey, status)
	return public.Membership{Tenant: toDomainTenant(t), Member: member}
}

// ListOwnedActiveTenantIDsInTx returns all non-deleted tenant IDs owned by userID inside an active
// transaction whose caller has established app.actor_id via db.WithActorScope.
func (s *Store) ListOwnedActiveTenantIDsInTx(
	ctx context.Context,
	r db.Reader,
	userID public.UserID,
	ownerRoles []string,
) ([]public.TenantID, error) {
	if len(ownerRoles) == 0 {
		return nil, nil
	}
	rows, err := s.q.ListOwnedActiveTenantIDsInTx(ctx, raw.UnwrapReader(r), sqlcgen.ListOwnedActiveTenantIDsInTxParams{
		UserID:     userID.UUID(),
		OwnerRoles: ownerRoles,
	})
	if err != nil {
		return nil, storeError(err, "failed to list owned active tenants")
	}
	out := make([]public.TenantID, 0, len(rows))
	for _, id := range rows {
		out = append(out, public.TenantIDFromUUID(id))
	}
	return out, nil
}

// ListTenantMembersPaginated returns a keyset-paginated, filtered page of tenant members inside a FORCE RLS read tx.
func (s *Store) ListTenantMembersPaginated(ctx context.Context, r db.Reader, filter ListTenantMembersFilter) ([]public.TenantMember, error) {
	return s.listTenantMembersPaginated(ctx, raw.UnwrapReader(r), filter)
}

func (s *Store) listTenantMembersPaginated(ctx context.Context, dbtx sqlcgen.DBTX, filter ListTenantMembersFilter) ([]public.TenantMember, error) {
	out, err := pagination.DispatchFixedByFlag(
		pagination.SortAsc,
		filter.CursorTs != nil && filter.CursorUserID != nil,
		filter.Backward,
		pagination.FixedFlagQueries[public.TenantMember]{
			First:    bindQuery(ctx, dbtx, filter, s.q.ListTenantMembersPaginatedFirst, tenantMemberFirstParams, mapTenantMemberFirstRow),
			AscSeek:  bindQuery(ctx, dbtx, filter, s.q.ListTenantMembersPaginatedAscSeek, tenantMemberAscParams, mapTenantMemberAscRow),
			DescSeek: bindQuery(ctx, dbtx, filter, s.q.ListTenantMembersPaginatedDescSeek, tenantMemberDescParams, mapTenantMemberDescRow),
		},
	)
	return out, storeError(err, "failed to list tenant members")
}

func tenantMemberFirstParams(filter ListTenantMembersFilter) sqlcgen.ListTenantMembersPaginatedFirstParams {
	return sqlcgen.ListTenantMembersPaginatedFirstParams{
		TenantID: filter.TenantID.UUID(), Roles: filter.Roles, QueryLike: filter.QueryLike, HandleLike: filter.HandleLike, PageLimit: filter.Limit,
	}
}

func tenantMemberAscParams(filter ListTenantMembersFilter) sqlcgen.ListTenantMembersPaginatedAscSeekParams {
	return sqlcgen.ListTenantMembersPaginatedAscSeekParams{
		TenantID: filter.TenantID.UUID(), Roles: filter.Roles, QueryLike: filter.QueryLike, HandleLike: filter.HandleLike,
		CursorTs: filter.CursorTs.UTC(), CursorUserID: *filter.CursorUserID, PageLimit: filter.Limit,
	}
}

func tenantMemberDescParams(filter ListTenantMembersFilter) sqlcgen.ListTenantMembersPaginatedDescSeekParams {
	return sqlcgen.ListTenantMembersPaginatedDescSeekParams(tenantMemberAscParams(filter))
}

func mapTenantMemberFirstRow(row sqlcgen.ListTenantMembersPaginatedFirstRow) public.TenantMember {
	return toDomainHydratedMember(row.TenantID, row.UserID, row.Role, row.JoinedAt, row.Email, row.DisplayName, row.Handle, row.AvatarObjectKey, row.UserStatus)
}

func mapTenantMemberAscRow(row sqlcgen.ListTenantMembersPaginatedAscSeekRow) public.TenantMember {
	return mapTenantMemberFirstRow(sqlcgen.ListTenantMembersPaginatedFirstRow(row))
}

func mapTenantMemberDescRow(row sqlcgen.ListTenantMembersPaginatedDescSeekRow) public.TenantMember {
	return mapTenantMemberFirstRow(sqlcgen.ListTenantMembersPaginatedFirstRow(row))
}

// GetTenantForUpdate locks the specified tenant before checking tenant-level mutation invariants.
func (s *Store) GetTenantForUpdate(ctx context.Context, tx db.Tx, tenantID public.TenantID) (public.Tenant, error) {
	row, err := s.q.GetTenantForUpdate(ctx, raw.UnwrapTx(tx), tenantID.UUID())
	return toDomainTenant(row), notFoundOrStoreError(err, public.CodeTenantNotFound, "tenant not found", "failed to lock tenant")
}

// UpdateTenantStatus sets a tenant's lifecycle state and optional scheduled deletion time.
func (s *Store) UpdateTenantStatus(ctx context.Context, tx db.Tx, tenantID public.TenantID, status public.TenantStatus, deleteAfter *time.Time, at time.Time) (public.Tenant, error) {
	row, err := s.q.UpdateTenantStatus(ctx, raw.UnwrapTx(tx), sqlcgen.UpdateTenantStatusParams{
		ID: tenantID.UUID(), Status: string(status), DeleteAfter: deleteAfter, UpdatedAt: at,
	})
	return toDomainTenant(row), notFoundOrStoreError(err, public.CodeTenantNotFound, "tenant not found", "failed to update tenant status")
}

// UpdateTenantSuspension sets or clears a tenant's orthogonal administrative suspension timestamp.
func (s *Store) UpdateTenantSuspension(ctx context.Context, tx db.Tx, tenantID public.TenantID, suspendedAt *time.Time, at time.Time) (public.Tenant, error) {
	row, err := s.q.UpdateTenantSuspension(ctx, raw.UnwrapTx(tx), sqlcgen.UpdateTenantSuspensionParams{
		SuspendedAt: suspendedAt,
		UpdatedAt:   at,
		ID:          tenantID.UUID(),
	})
	return toDomainTenant(row), notFoundOrStoreError(err, public.CodeTenantNotFound, "tenant not found", "failed to update tenant suspension")
}

// UpdateTenantProfile updates a tenant's display_name and slug inside a tenant-scoped RLS transaction.
func (s *Store) UpdateTenantProfile(ctx context.Context, tx db.Tx, tenantID public.TenantID, displayName, slug string, at time.Time) (public.Tenant, error) {
	row, err := s.q.UpdateTenantProfile(ctx, raw.UnwrapTx(tx), sqlcgen.UpdateTenantProfileParams{
		ID:          tenantID.UUID(),
		DisplayName: displayName,
		Slug:        slug,
		UpdatedAt:   at,
	})
	if err != nil {
		if isPgCode(err, pgerrcode.UniqueViolation) {
			return public.Tenant{}, apperr.Wrap(err, apperr.KindConflict, public.CodeTenantSlugTaken, "tenant slug is already taken")
		}
		return public.Tenant{}, notFoundOrStoreError(err, public.CodeTenantNotFound, "tenant not found", "failed to update tenant profile")
	}
	return toDomainTenant(row), nil
}

// UpdateTenantAvatar updates a tenant's avatar_object_key inside a tenant-scoped RLS transaction.
func (s *Store) UpdateTenantAvatar(ctx context.Context, tx db.Tx, tenantID public.TenantID, avatarObjectKey string, at time.Time) (public.Tenant, error) {
	row, err := s.q.UpdateTenantAvatar(ctx, raw.UnwrapTx(tx), sqlcgen.UpdateTenantAvatarParams{
		ID:              tenantID.UUID(),
		AvatarObjectKey: avatarObjectKey,
		UpdatedAt:       at,
	})
	if err != nil {
		return public.Tenant{}, notFoundOrStoreError(err, public.CodeTenantNotFound, "tenant not found", "failed to update tenant avatar")
	}
	return toDomainTenant(row), nil
}

// GetTenantMember finds one membership in the selected tenant.
func (s *Store) GetTenantMember(ctx context.Context, r db.Reader, tenantID public.TenantID, userID public.UserID) (public.TenantMember, error) {
	row, err := s.q.GetTenantMember(ctx, raw.UnwrapReader(r), sqlcgen.GetTenantMemberParams{TenantID: tenantID.UUID(), UserID: userID.UUID()})
	return toDomainHydratedMember(row.TenantID, row.UserID, row.Role, row.JoinedAt, row.Email, row.DisplayName, row.Handle, row.AvatarObjectKey, row.UserStatus), memberError(err, "failed to query tenant member")
}

// ListActiveTenantMemberIDs returns the subset of userIDs that are active users holding a membership in an ACTIVE tenantID.
func (s *Store) ListActiveTenantMemberIDs(ctx context.Context, r db.Reader, tenantID public.TenantID, userIDs []public.UserID) ([]public.UserID, error) {
	ids := make([]uuid.UUID, len(userIDs))
	for i, id := range userIDs {
		ids[i] = id.UUID()
	}
	rows, err := s.q.ListActiveTenantMemberIDs(ctx, raw.UnwrapReader(r), sqlcgen.ListActiveTenantMemberIDsParams{TenantID: tenantID.UUID(), UserIds: ids})
	if err != nil {
		return nil, storeError(err, "failed to filter active tenant members")
	}
	out := make([]public.UserID, len(rows))
	for i, id := range rows {
		out[i] = public.UserIDFromUUID(id)
	}
	return out, nil
}

// CountTenantMembersByRole counts members of a role, e.g. owners before transfer or removal.
func (s *Store) CountTenantMembersByRole(ctx context.Context, r db.Reader, tenantID public.TenantID, role public.Role) (int64, error) {
	n, err := s.q.CountTenantMembersByRole(ctx, raw.UnwrapReader(r), sqlcgen.CountTenantMembersByRoleParams{
		TenantID: tenantID.UUID(), Role: string(role),
	})
	return n, storeError(err, "failed to count tenant members")
}

// UpdateTenantMemberRole changes only the role on the specified tenant/user membership.
func (s *Store) UpdateTenantMemberRole(ctx context.Context, tx db.Tx, tenantID public.TenantID, userID public.UserID, role public.Role) (public.TenantMember, error) {
	row, err := s.q.UpdateTenantMemberRole(ctx, raw.UnwrapTx(tx), sqlcgen.UpdateTenantMemberRoleParams{
		TenantID: tenantID.UUID(), UserID: userID.UUID(), Role: string(role),
	})
	return toDomainHydratedMember(row.TenantID, row.UserID, row.Role, row.JoinedAt, row.Email, row.DisplayName, row.Handle, row.AvatarObjectKey, row.UserStatus), memberError(err, "failed to update tenant member role")
}

// DeleteTenantMember removes only the specified tenant/user membership.
func (s *Store) DeleteTenantMember(ctx context.Context, tx db.Tx, tenantID public.TenantID, userID public.UserID) (public.TenantMember, error) {
	row, err := s.q.DeleteTenantMember(ctx, raw.UnwrapTx(tx), sqlcgen.DeleteTenantMemberParams{TenantID: tenantID.UUID(), UserID: userID.UUID()})
	return toDomainMember(row), memberError(err, "failed to delete tenant member")
}

// ListExpiredPendingDeletionTenants scans keyset-paginated PENDING_DELETION tenants whose delete_after deadline has elapsed.
func (s *Store) ListExpiredPendingDeletionTenants(
	ctx context.Context,
	r db.GlobalReader,
	now time.Time,
	cursor *domain.TenantPurgeCursor,
	limit int32,
) ([]domain.ExpiredPendingDeletionTenant, error) {
	conn := raw.UnwrapGlobalReader(r)
	if cursor == nil || cursor.DeleteAfter.IsZero() || cursor.TenantID == uuid.Nil() {
		rows, err := s.q.ListExpiredPendingDeletionTenantsFirst(ctx, conn, sqlcgen.ListExpiredPendingDeletionTenantsFirstParams{
			NowAt:     now.UTC(),
			PageLimit: limit,
		})
		if err != nil {
			return nil, storeError(err, "failed to scan expired pending-deletion tenants")
		}
		out := make([]domain.ExpiredPendingDeletionTenant, 0, len(rows))
		for _, row := range rows {
			if row.DeleteAfter == nil {
				continue
			}
			out = append(out, domain.ExpiredPendingDeletionTenant{
				TenantID:    public.TenantIDFromUUID(row.ID),
				DeleteAfter: row.DeleteAfter.UTC(),
			})
		}
		return out, nil
	}
	rows, err := s.q.ListExpiredPendingDeletionTenantsSeek(ctx, conn, sqlcgen.ListExpiredPendingDeletionTenantsSeekParams{
		NowAt:             now.UTC(),
		CursorDeleteAfter: cursor.DeleteAfter.UTC(),
		CursorTenantID:    cursor.TenantID,
		PageLimit:         limit,
	})
	if err != nil {
		return nil, storeError(err, "failed to scan expired pending-deletion tenants")
	}
	out := make([]domain.ExpiredPendingDeletionTenant, 0, len(rows))
	for _, row := range rows {
		if row.DeleteAfter == nil {
			continue
		}
		out = append(out, domain.ExpiredPendingDeletionTenant{
			TenantID:    public.TenantIDFromUUID(row.ID),
			DeleteAfter: row.DeleteAfter.UTC(),
		})
	}
	return out, nil
}

func memberError(err error, operation string) error {
	return notFoundOrStoreError(err, public.CodeMemberNotFound, "tenant member not found", operation)
}
