package store

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// RouteSource is the database evidence for an accepted user machine connection.
type RouteSource struct {
	NativeSessionID *uuid.UUID
	CreatedBy       uuid.UUID
	OwnerScope      domain.OwnerScope
	OwnerUserID     *uuid.UUID
	CredentialID    domain.CredentialID
	StartSequence   uint64
	Epoch           uint64
}

// LockedCredential describes an active credential locked with FOR SHARE in the current transaction.
type LockedCredential struct {
	WorkspaceID     public.WorkspaceID
	NativeSessionID *uuid.UUID
	CreatedBy       uuid.UUID
}

// Matches checks that the candidate route matches the active credential,
// current daemon boot sequence, and accepted Hello generation.
func (s RouteSource) Matches(credential domain.CredentialID, startSequence, epoch uint64) bool {
	return !s.CredentialID.IsZero() && s.StartSequence > 0 && s.Epoch > 0 &&
		s.CredentialID == credential && s.StartSequence == startSequence && s.Epoch == epoch
}

// LockSource verifies an active credential for the target workspace before
// locking the runtime. It cannot authenticate an incoming connection.
func (s *Store) LockSource(ctx context.Context, tx db.Tx, tenant uuid.UUID, id public.WorkspaceID, credential domain.CredentialID) error {
	_, err := s.LockSourceDetail(ctx, tx, tenant, id, credential)
	return err
}

// LockSourceDetail locks an active credential for the target workspace with FOR SHARE
// and returns its binding metadata (including any parent native session ID).
func (s *Store) LockSourceDetail(ctx context.Context, tx db.Tx, tenant uuid.UUID, id public.WorkspaceID, credential domain.CredentialID) (LockedCredential, error) {
	if credential.IsZero() {
		return LockedCredential{}, public.ErrWorkspaceOffline
	}
	locked, err := s.LockCredentialDetail(ctx, tx, tenant, credential)
	if err != nil {
		return LockedCredential{}, err
	}
	if locked.WorkspaceID != id {
		return LockedCredential{}, apperr.New(apperr.KindPermissionDenied, public.CodeWorkspaceMismatch, "credential is not bound to this Workspace")
	}
	return locked, nil
}

// ActiveSource reads the same route evidence as a single entry in a visible page.
func (s *Store) ActiveSource(ctx context.Context, r db.Reader, tenant uuid.UUID, id public.WorkspaceID) (RouteSource, error) {
	routes, err := s.ListActiveSources(ctx, r, tenant, []uuid.UUID{id.UUID()})
	if err != nil {
		return RouteSource{}, err
	}
	source, ok := routes[id]
	if !ok {
		return RouteSource{}, public.ErrNotFound()
	}
	return source, nil
}

// InsertNativeBindingCredential requires a parent and one free slot on each side.
func (s *Store) InsertNativeBindingCredential(
	ctx context.Context,
	tx db.Tx,
	credential domain.WorkspaceCredential,
	nativeSessionID uuid.UUID,
) (domain.WorkspaceCredential, error) {
	if nativeSessionID == uuid.Nil() || (credential.NativeSessionID != nil && *credential.NativeSessionID != nativeSessionID) {
		return domain.WorkspaceCredential{}, apperr.FieldError(
			public.CodeInvalidInput, "invalid native_session_id", "native_session_id",
			apperr.ViolationRequired, "native_session_id must not be nil",
		)
	}
	sessionUUID := nativeSessionID
	row, err := s.q.InsertNativeBindingCredential(ctx, raw.UnwrapTx(tx), sqlcgen.InsertNativeBindingCredentialParams{
		ID: credential.ID.UUID(), TenantID: credential.TenantID, WorkspaceID: credential.WorkspaceID.UUID(),
		Environment:      credential.Environment,
		CreatedByActorID: credential.CreatedBy, CreatedAt: credential.CreatedAt,
		NativeSessionID: &sessionUUID,
	})
	if err != nil {
		return domain.WorkspaceCredential{}, translateError(err)
	}
	return toCredential(sqlcgen.GetCredentialRow(row))
}

// GetCredential returns a credential record by ID within tenant, active or revoked.
func (s *Store) GetCredential(ctx context.Context, r db.Reader, tenantID uuid.UUID, id domain.CredentialID) (domain.WorkspaceCredential, error) {
	row, err := s.q.GetCredential(ctx, raw.UnwrapReader(r), sqlcgen.GetCredentialParams{TenantID: tenantID, ID: id.UUID()})
	if err != nil {
		return domain.WorkspaceCredential{}, translateError(err)
	}
	return toCredential(row)
}

// GetActiveCredential returns the credential of a Workspace that is not revoked.
func (s *Store) GetActiveCredential(ctx context.Context, r db.Reader, tenantID uuid.UUID, workspaceID public.WorkspaceID) (domain.WorkspaceCredential, error) {
	row, err := s.q.GetActiveCredential(ctx, raw.UnwrapReader(r), sqlcgen.GetActiveCredentialParams{TenantID: tenantID, WorkspaceID: workspaceID.UUID()})
	if err != nil {
		return domain.WorkspaceCredential{}, translateError(err)
	}
	return toCredential(sqlcgen.GetCredentialRow(row))
}

// GetActiveCredentialByNativeSession returns the active native binding credential for (tenantID, nativeSessionID).
func (s *Store) GetActiveCredentialByNativeSession(ctx context.Context, r db.Reader, tenantID, nativeSessionID uuid.UUID) (domain.WorkspaceCredential, error) {
	if nativeSessionID == uuid.Nil() {
		return domain.WorkspaceCredential{}, public.ErrNotFound()
	}
	sessionUUID := nativeSessionID
	row, err := s.q.GetActiveCredentialByNativeSession(ctx, raw.UnwrapReader(r), sqlcgen.GetActiveCredentialByNativeSessionParams{
		TenantID:        tenantID,
		NativeSessionID: &sessionUUID,
	})
	if err != nil {
		return domain.WorkspaceCredential{}, translateError(err)
	}
	return toCredential(sqlcgen.GetCredentialRow(row))
}

// RevokeActiveCredentialByNativeSession revokes the active native binding credential matching
// (tenantID, nativeSessionID) in tx. When no active native binding exists, it returns changed=false
// and a nil error.
func (s *Store) RevokeActiveCredentialByNativeSession(
	ctx context.Context,
	tx db.Tx,
	tenantID, nativeSessionID uuid.UUID,
	revokedAt time.Time,
) (domain.WorkspaceCredential, bool, error) {
	if tenantID == uuid.Nil() || nativeSessionID == uuid.Nil() {
		return domain.WorkspaceCredential{}, false, nil
	}
	sessionUUID := nativeSessionID
	ts := revokedAt.UTC()
	row, err := s.q.RevokeActiveCredentialByNativeSession(ctx, raw.UnwrapTx(tx), sqlcgen.RevokeActiveCredentialByNativeSessionParams{
		TenantID:        tenantID,
		NativeSessionID: &sessionUUID,
		RevokedAt:       &ts,
	})
	return revokedCredential(sqlcgen.GetCredentialRow(row), err)
}

func (s *Store) RevokeActiveCredentialByWorkspace(ctx context.Context, tx db.Tx, tenantID uuid.UUID, workspaceID public.WorkspaceID, revokedAt time.Time) (domain.WorkspaceCredential, bool, error) {
	row, err := s.q.RevokeActiveCredentialByWorkspace(ctx, raw.UnwrapTx(tx), sqlcgen.RevokeActiveCredentialByWorkspaceParams{
		TenantID: tenantID, WorkspaceID: workspaceID.UUID(), RevokedAt: &revokedAt,
	})
	return revokedCredential(sqlcgen.GetCredentialRow(row), err)
}

func (s *Store) RevokeLegacyStaticActiveCredentialByWorkspace(ctx context.Context, tx db.Tx, tenantID uuid.UUID, workspaceID public.WorkspaceID, revokedAt time.Time) error {
	_, err := s.q.RevokeLegacyStaticActiveCredentialByWorkspace(ctx, raw.UnwrapTx(tx), sqlcgen.RevokeLegacyStaticActiveCredentialByWorkspaceParams{
		TenantID: tenantID, WorkspaceID: workspaceID.UUID(), RevokedAt: &revokedAt,
	})
	return translateError(err)
}

func (s *Store) RevokeActiveCredentialsByCreator(ctx context.Context, tx db.Tx, tenantID, creator uuid.UUID, sharedOnly bool, revokedAt time.Time) ([]domain.WorkspaceCredential, error) {
	rows, err := s.q.RevokeActiveCredentialsByCreator(ctx, raw.UnwrapTx(tx), sqlcgen.RevokeActiveCredentialsByCreatorParams{
		TenantID: tenantID, CreatedByActorID: creator, SharedOnly: sharedOnly, RevokedAt: &revokedAt,
	})
	if err != nil {
		return nil, translateError(err)
	}
	revoked := make([]domain.WorkspaceCredential, len(rows))
	for i, row := range rows {
		revoked[i], err = toCredential(sqlcgen.GetCredentialRow(row))
		if err != nil {
			return nil, err
		}
	}
	return revoked, nil
}

func revokedCredential(row sqlcgen.GetCredentialRow, err error) (domain.WorkspaceCredential, bool, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.WorkspaceCredential{}, false, nil
	}
	if err != nil {
		return domain.WorkspaceCredential{}, false, translateError(err)
	}
	cred, err := toCredential(row)
	return cred, err == nil, err
}

// CredentialRevoked requires explicit evidence for this exact credential.
// A missing credential or a different active one is not proof of revocation.
func (s *Store) CredentialRevoked(ctx context.Context, r db.Reader, tenant uuid.UUID, workspace public.WorkspaceID, id domain.CredentialID) (bool, error) {
	at, err := s.CredentialRevokedAt(ctx, r, tenant, workspace, id)
	return !at.IsZero(), err
}

// CredentialRevokedAt returns the original revocation time, never the time of observation.
func (s *Store) CredentialRevokedAt(ctx context.Context, r db.Reader, tenant uuid.UUID, workspace public.WorkspaceID, id domain.CredentialID) (time.Time, error) {
	row, err := s.q.GetCredential(ctx, raw.UnwrapReader(r), sqlcgen.GetCredentialParams{TenantID: tenant, ID: id.UUID()})
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, translateError(err)
	}
	if derefUUID(row.NativeSessionID) == uuid.Nil() {
		return time.Time{}, invalidParent()
	}
	if row.WorkspaceID != workspace.UUID() || row.RevokedAt == nil {
		return time.Time{}, nil
	}
	return *row.RevokedAt, nil
}

// LockCredential returns the Workspace an active credential is bound to and
// keeps the credential active until tx ends. A revocation either commits first,
// and LockCredential fails, or waits for tx and then sees what it wrote.
func (s *Store) LockCredential(ctx context.Context, tx db.Tx, tenantID uuid.UUID, id domain.CredentialID) (public.WorkspaceID, error) {
	locked, err := s.LockCredentialDetail(ctx, tx, tenantID, id)
	if err != nil {
		return public.WorkspaceID{}, err
	}
	return locked.WorkspaceID, nil
}

// LockCredentialDetail share-locks an active binding.
func (s *Store) LockCredentialDetail(ctx context.Context, tx db.Tx, tenantID uuid.UUID, id domain.CredentialID) (LockedCredential, error) {
	row, err := s.q.ShareLockCredential(ctx, raw.UnwrapTx(tx), sqlcgen.ShareLockCredentialParams{TenantID: tenantID, ID: id.UUID()})
	if errors.Is(err, pgx.ErrNoRows) {
		return LockedCredential{}, public.ErrCredentialRevoked()
	}
	if err != nil {
		return LockedCredential{}, translateError(err)
	}
	if derefUUID(row.NativeSessionID) == uuid.Nil() {
		return LockedCredential{}, invalidParent()
	}
	return LockedCredential{
		WorkspaceID:     public.WorkspaceIDFromUUID(row.WorkspaceID),
		NativeSessionID: row.NativeSessionID,
		CreatedBy:       row.CreatedByActorID,
	}, nil
}

// RevokeCredential marks a credential revoked. For a credential that is already
// revoked it returns the stored record and false.
func (s *Store) RevokeCredential(ctx context.Context, tx db.Tx, tenantID uuid.UUID, id domain.CredentialID, now time.Time) (domain.WorkspaceCredential, bool, error) {
	conn := raw.UnwrapTx(tx)
	row, err := s.q.RevokeCredential(ctx, conn, sqlcgen.RevokeCredentialParams{TenantID: tenantID, ID: id.UUID(), RevokedAt: &now})
	if err == nil {
		return revokedCredential(sqlcgen.GetCredentialRow(row), nil)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return domain.WorkspaceCredential{}, false, translateError(err)
	}
	existing, err := s.q.GetCredential(ctx, conn, sqlcgen.GetCredentialParams{TenantID: tenantID, ID: id.UUID()})
	if err != nil {
		return domain.WorkspaceCredential{}, false, translateError(err)
	}
	cred, err := toCredential(existing)
	return cred, false, err
}

func invalidParent() error {
	return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace binding has no parent session")
}

func toCredential(row sqlcgen.GetCredentialRow) (domain.WorkspaceCredential, error) {
	if derefUUID(row.NativeSessionID) == uuid.Nil() {
		return domain.WorkspaceCredential{}, invalidParent()
	}
	return domain.WorkspaceCredential{
		ID: domain.CredentialIDFromUUID(row.ID), TenantID: row.TenantID, WorkspaceID: public.WorkspaceIDFromUUID(row.WorkspaceID),
		Environment: row.Environment, CreatedBy: row.CreatedByActorID,
		CreatedAt: row.CreatedAt, RevokedAt: row.RevokedAt, NativeSessionID: row.NativeSessionID,
	}, nil
}

func (s *Store) CredentialWorkspace(ctx context.Context, tx db.Tx, tenant uuid.UUID, id domain.CredentialID) (public.WorkspaceID, error) {
	cred, err := s.GetCredential(ctx, tx, tenant, id)
	return cred.WorkspaceID, err
}

// ListActiveSources returns candidates; callers still need to verify IAM authorization.
func (s *Store) ListActiveSources(ctx context.Context, r db.Reader, tenant uuid.UUID, ids []uuid.UUID) (map[public.WorkspaceID]RouteSource, error) {
	rows, err := s.q.ListActiveSources(ctx, raw.UnwrapReader(r), sqlcgen.ListActiveSourcesParams{TenantID: tenant, WorkspaceIds: ids})
	if err != nil {
		return nil, translateError(err)
	}
	active := make(map[public.WorkspaceID]RouteSource, len(rows))
	for _, row := range rows {
		if derefUUID(row.NativeSessionID) == uuid.Nil() {
			return nil, invalidParent()
		}
		cred := domain.CredentialIDFromUUID(row.CredentialID)
		if cred.IsZero() || row.BootSequence <= 0 || row.ConnectionGeneration <= 0 {
			continue
		}
		active[public.WorkspaceIDFromUUID(row.WorkspaceID)] = RouteSource{
			NativeSessionID: row.NativeSessionID, CreatedBy: row.CreatedByActorID,
			OwnerScope: domain.OwnerScope(row.OwnerScope), OwnerUserID: row.OwnerUserID,
			CredentialID:  cred,
			StartSequence: uint64(row.BootSequence),
			Epoch:         uint64(row.ConnectionGeneration),
		}
	}
	return active, nil
}
