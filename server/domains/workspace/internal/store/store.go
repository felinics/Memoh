// Package store persists workspaces, credentials, and daemon runtime metadata in PostgreSQL.
package store

import (
	"context"
	"errors"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// Store runs queries in the caller's database scope.
type Store struct{ q *sqlcgen.Queries }

func New() *Store { return &Store{q: sqlcgen.New()} }

func (s *Store) InsertWorkspace(ctx context.Context, tx db.Tx, workspace domain.Registration) (domain.Registration, error) {
	row, err := s.q.InsertWorkspace(ctx, raw.UnwrapTx(tx), sqlcgen.InsertWorkspaceParams{
		ID: workspace.ID.UUID(), TenantID: workspace.TenantID, Name: workspace.Name,
		RegisteredAt: workspace.CreatedAt, OwnerScope: string(workspace.OwnerScope),
		OwnerUserID:           nullableUUID(workspace.OwnerUserID),
		RegistrationAttemptID: workspace.RegistrationAttemptID,
	})
	if err != nil {
		return domain.Registration{}, translateError(err)
	}
	return toRegistration(row), nil
}

func (s *Store) GetWorkspaceByRegistrationAttempt(ctx context.Context, r db.Reader, tenant, attemptID uuid.UUID) (domain.Registration, error) {
	row, err := s.q.GetWorkspaceByRegistrationAttempt(ctx, raw.UnwrapReader(r), sqlcgen.GetWorkspaceByRegistrationAttemptParams{
		TenantID: tenant, RegistrationAttemptID: &attemptID,
	})
	if err != nil {
		return domain.Registration{}, translateError(err)
	}
	return toRegistration(row), nil
}

func (s *Store) GetWorkspace(ctx context.Context, r db.Reader, tenantID uuid.UUID, id public.WorkspaceID) (domain.Registration, error) {
	row, err := s.q.GetWorkspace(ctx, raw.UnwrapReader(r), sqlcgen.GetWorkspaceParams{TenantID: tenantID, ID: id.UUID()})
	if err != nil {
		return domain.Registration{}, translateError(err)
	}
	return toRegistration(row), nil
}

// LockRegistration serializes management writes without blocking the key
// share locks taken by credential inserts on their parent registration.
func (s *Store) LockRegistration(ctx context.Context, tx db.Tx, tenant uuid.UUID, id public.WorkspaceID) (domain.Registration, error) {
	row, err := s.q.LockRegistration(ctx, raw.UnwrapTx(tx), sqlcgen.LockRegistrationParams{TenantID: tenant, ID: id.UUID()})
	if err != nil {
		return domain.Registration{}, translateError(err)
	}
	return toRegistration(row), nil
}

// UpdateRegistration writes a change under the registration lock.
func (s *Store) UpdateRegistration(ctx context.Context, tx db.Tx, w domain.Registration) (domain.Registration, error) {
	row, err := s.q.UpdateRegistration(ctx, raw.UnwrapTx(tx), sqlcgen.UpdateRegistrationParams{
		ID: w.ID.UUID(), TenantID: w.TenantID, Name: w.Name,
		Lifecycle: string(w.Lifecycle), AccessRevision: w.AccessRevision,
		OwnerScope: string(w.OwnerScope), OwnerUserID: nullableUUID(w.OwnerUserID),
	})
	if err != nil {
		return domain.Registration{}, translateError(err)
	}
	return toRegistration(row), nil
}

func (s *Store) ListWorkspaces(ctx context.Context, r db.Reader, tenantID uuid.UUID, caller domain.Caller, cursor *uuid.UUID, backward bool, limit int32) ([]domain.Registration, error) {
	conn := raw.UnwrapReader(r)
	if caller.TenantKey || caller.MemberID == uuid.Nil() {
		switch {
		case cursor == nil:
			return workspacePage(s.q.ListTenantWorkspacesFirst(ctx, conn, sqlcgen.ListTenantWorkspacesFirstParams{TenantID: tenantID, PageLimit: limit}))
		case backward:
			return workspacePage(s.q.ListTenantWorkspacesAscSeek(ctx, conn, sqlcgen.ListTenantWorkspacesAscSeekParams{TenantID: tenantID, CursorID: *cursor, PageLimit: limit}))
		default:
			return workspacePage(s.q.ListTenantWorkspacesDescSeek(ctx, conn, sqlcgen.ListTenantWorkspacesDescSeekParams{TenantID: tenantID, CursorID: *cursor, PageLimit: limit}))
		}
	}
	memberID := caller.MemberID
	switch {
	case cursor == nil:
		return workspacePage(s.q.ListWorkspacesFirst(ctx, conn, sqlcgen.ListWorkspacesFirstParams{TenantID: tenantID, OwnerUserID: &memberID, PageLimit: limit}))
	case backward:
		return workspacePage(s.q.ListWorkspacesAscSeek(ctx, conn, sqlcgen.ListWorkspacesAscSeekParams{TenantID: tenantID, OwnerUserID: &memberID, CursorID: *cursor, PageLimit: limit}))
	default:
		return workspacePage(s.q.ListWorkspacesDescSeek(ctx, conn, sqlcgen.ListWorkspacesDescSeekParams{TenantID: tenantID, OwnerUserID: &memberID, CursorID: *cursor, PageLimit: limit}))
	}
}

func workspacePage[R interface {
	sqlcgen.ListWorkspacesFirstRow | sqlcgen.ListWorkspacesAscSeekRow | sqlcgen.ListWorkspacesDescSeekRow |
		sqlcgen.ListTenantWorkspacesFirstRow | sqlcgen.ListTenantWorkspacesAscSeekRow | sqlcgen.ListTenantWorkspacesDescSeekRow
}](rows []R, err error) ([]domain.Registration, error) {
	if err != nil {
		return nil, translateError(err)
	}
	items := make([]domain.Registration, len(rows))
	for i, result := range rows {
		row := sqlcgen.ListWorkspacesFirstRow(result)
		items[i] = toRegistration(sqlcgen.WsWorkspace{
			ID: row.ID, TenantID: row.TenantID, Name: row.Name, RegisteredAt: row.RegisteredAt,
			Lifecycle: row.Lifecycle, AccessRevision: row.AccessRevision,
			OwnerScope: row.OwnerScope, OwnerUserID: row.OwnerUserID,
		})
	}
	return items, nil
}

// RecheckWorkspacePage reloads the original IDs after route discovery.
// Deleted registrations are omitted from the returned map.
func (s *Store) RecheckWorkspacePage(ctx context.Context, r db.Reader, tenant uuid.UUID, ids []uuid.UUID) (map[public.WorkspaceID]domain.Registration, error) {
	rows, err := s.q.RecheckWorkspacePage(ctx, raw.UnwrapReader(r), sqlcgen.RecheckWorkspacePageParams{
		TenantID: tenant, WorkspaceIds: ids,
	})
	if err != nil {
		return nil, translateError(err)
	}
	page := make(map[public.WorkspaceID]domain.Registration, len(rows))
	for _, row := range rows {
		w := toRegistration(row)
		page[w.ID] = w
	}
	return page, nil
}

func toRegistration(row sqlcgen.WsWorkspace) domain.Registration {
	return domain.Registration{
		ID: public.WorkspaceIDFromUUID(row.ID), TenantID: row.TenantID, Name: row.Name, CreatedAt: row.RegisteredAt,
		Lifecycle: domain.Lifecycle(row.Lifecycle), AccessRevision: row.AccessRevision,
		OwnerScope: domain.OwnerScope(row.OwnerScope), OwnerUserID: derefUUID(row.OwnerUserID),
		RegistrationAttemptID: row.RegistrationAttemptID,
	}
}

func nullableUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil() {
		return nil
	}
	v := id
	return &v
}

func derefUUID(id *uuid.UUID) uuid.UUID {
	if id == nil {
		return uuid.Nil()
	}
	return *id
}

func translateError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return public.ErrNotFound()
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == pgerrcode.UniqueViolation {
		return apperr.Wrap(err, apperr.KindConflict, public.CodeConflict, "workspace resource already exists")
	}
	return apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "workspace database operation failed")
}
