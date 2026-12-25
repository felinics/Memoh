package store

import (
	"context"
	"encoding/hex"
	"errors"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const gucCredentialDigest = "app.workspace_credential_sha256" //nolint:gosec // G101: transaction setting name, not secret material.

// InsertCredential stores a credential with its token digest. A Workspace that
// already has an active credential is a conflict.
func (s *Store) InsertCredential(ctx context.Context, tx db.Tx, credential domain.WorkspaceCredential, digest []byte) (domain.WorkspaceCredential, error) {
	row, err := s.q.InsertCredential(ctx, raw.UnwrapTx(tx), sqlcgen.InsertCredentialParams{
		ID: credential.ID.UUID(), TenantID: credential.TenantID, WorkspaceID: credential.WorkspaceID.UUID(),
		TokenPrefix: credential.TokenPrefix, TokenSha256: digest, Environment: credential.Environment,
		CreatedByActorID: credential.CreatedBy, CreatedAt: credential.CreatedAt,
	})
	if err != nil {
		return domain.WorkspaceCredential{}, translateError(err)
	}
	return toCredential(row), nil
}

// FindCredential returns the credential with the given token digest, active or
// revoked, without knowing its tenant.
func (s *Store) FindCredential(ctx context.Context, r db.GlobalReader, digest []byte) (domain.WorkspaceCredential, error) {
	var credential domain.WorkspaceCredential
	err := db.WithScopedGUC(ctx, r, gucCredentialDigest, hex.EncodeToString(digest), func(scopeCtx context.Context) error {
		row, err := s.q.GetCredentialByDigest(scopeCtx, raw.UnwrapActiveGlobalTx(r), digest)
		if err != nil {
			return translateError(err)
		}
		credential = toCredential(sqlcgen.InsertCredentialRow(row))
		return nil
	})
	return credential, err
}

// GetActiveCredential returns the credential of a Workspace that is not revoked.
func (s *Store) GetActiveCredential(ctx context.Context, r db.Reader, tenantID uuid.UUID, workspaceID public.WorkspaceID) (domain.WorkspaceCredential, error) {
	row, err := s.q.GetActiveCredential(ctx, raw.UnwrapReader(r), sqlcgen.GetActiveCredentialParams{TenantID: tenantID, WorkspaceID: workspaceID.UUID()})
	if err != nil {
		return domain.WorkspaceCredential{}, translateError(err)
	}
	return toCredential(sqlcgen.InsertCredentialRow(row)), nil
}

// CredentialRevoked requires explicit evidence for this exact credential.
// A missing credential or a different active one is not proof of revocation.
func (s *Store) CredentialRevoked(ctx context.Context, r db.Reader, tenant uuid.UUID, workspace public.WorkspaceID, id domain.CredentialID) (bool, error) {
	row, err := s.q.GetCredential(ctx, raw.UnwrapReader(r), sqlcgen.GetCredentialParams{TenantID: tenant, ID: id.UUID()})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, translateError(err)
	}
	return row.WorkspaceID == workspace.UUID() && row.RevokedAt != nil, nil
}

// LockCredential returns the Workspace an active credential is bound to and
// keeps the credential active until tx ends. A revocation either commits first,
// and LockCredential fails, or waits for tx and then sees what it wrote.
func (s *Store) LockCredential(ctx context.Context, tx db.Tx, tenantID uuid.UUID, id domain.CredentialID) (public.WorkspaceID, error) {
	workspaceID, err := s.q.ShareLockCredential(ctx, raw.UnwrapTx(tx), sqlcgen.ShareLockCredentialParams{TenantID: tenantID, ID: id.UUID()})
	if errors.Is(err, pgx.ErrNoRows) {
		return public.WorkspaceID{}, public.ErrCredentialRevoked()
	}
	if err != nil {
		return public.WorkspaceID{}, translateError(err)
	}
	return public.WorkspaceIDFromUUID(workspaceID), nil
}

// RevokeCredential marks a credential revoked. For a credential that is already
// revoked it returns the stored record and false.
func (s *Store) RevokeCredential(ctx context.Context, tx db.Tx, tenantID uuid.UUID, id domain.CredentialID, now time.Time) (domain.WorkspaceCredential, bool, error) {
	conn := raw.UnwrapTx(tx)
	row, err := s.q.RevokeCredential(ctx, conn, sqlcgen.RevokeCredentialParams{TenantID: tenantID, ID: id.UUID(), RevokedAt: &now})
	if err == nil {
		return toCredential(sqlcgen.InsertCredentialRow(row)), true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return domain.WorkspaceCredential{}, false, translateError(err)
	}
	existing, err := s.q.GetCredential(ctx, conn, sqlcgen.GetCredentialParams{TenantID: tenantID, ID: id.UUID()})
	if err != nil {
		return domain.WorkspaceCredential{}, false, translateError(err)
	}
	return toCredential(sqlcgen.InsertCredentialRow(existing)), false, nil
}

// RevokeProcessAccess closes observation and records a stop request, without
// claiming the process exited. The transaction already holds the credential.
func (s *Store) RevokeProcessAccess(ctx context.Context, tx db.Tx, tenantID uuid.UUID, workspaceID public.WorkspaceID, now time.Time) (int64, error) {
	n, err := s.q.RevokeProcessAccess(ctx, raw.UnwrapTx(tx), sqlcgen.RevokeProcessAccessParams{TenantID: tenantID, WorkspaceID: workspaceID.UUID(), AccessRevokedAt: &now})
	if err != nil {
		return 0, translateError(err)
	}
	return n, nil
}

func toCredential(row sqlcgen.InsertCredentialRow) domain.WorkspaceCredential {
	return domain.WorkspaceCredential{
		ID: domain.CredentialIDFromUUID(row.ID), TenantID: row.TenantID, WorkspaceID: public.WorkspaceIDFromUUID(row.WorkspaceID),
		TokenPrefix: row.TokenPrefix, Environment: row.Environment, CreatedBy: row.CreatedByActorID,
		CreatedAt: row.CreatedAt, RevokedAt: row.RevokedAt,
	}
}

func (s *Store) CredentialWorkspace(ctx context.Context, tx db.Tx, tenant uuid.UUID, id domain.CredentialID) (public.WorkspaceID, error) {
	row, err := s.q.GetCredential(ctx, raw.UnwrapTx(tx), sqlcgen.GetCredentialParams{TenantID: tenant, ID: id.UUID()})
	if err != nil {
		return public.WorkspaceID{}, translateError(err)
	}
	return public.WorkspaceIDFromUUID(row.WorkspaceID), nil
}

// RemoveMemberAccess clears received team grants and returns only
// registrations whose active credential was revoked in this transaction.
func (s *Store) RemoveMemberAccess(ctx context.Context, tx db.Tx, tenant, user uuid.UUID, now time.Time) ([]uuid.UUID, error) {
	conn := raw.UnwrapTx(tx)
	if err := s.q.DeleteReceivedGrants(ctx, conn, sqlcgen.DeleteReceivedGrantsParams{TenantID: tenant, UserID: user}); err != nil {
		return nil, translateError(err)
	}
	ids, err := s.q.RevokePersonalCredentials(ctx, conn, sqlcgen.RevokePersonalCredentialsParams{TenantID: tenant, OwnerID: user, RevokedAt: &now})
	return ids, translateError(err)
}

// ActiveRoutes verifies all local route identities for a visible page at once.
func (s *Store) ActiveRoutes(ctx context.Context, r db.Reader, tenant uuid.UUID, ids []uuid.UUID) (map[public.WorkspaceID]domain.CredentialID, error) {
	rows, err := s.q.ListActiveRoutes(ctx, raw.UnwrapReader(r), sqlcgen.ListActiveRoutesParams{TenantID: tenant, WorkspaceIds: ids})
	if err != nil {
		return nil, translateError(err)
	}
	active := make(map[public.WorkspaceID]domain.CredentialID, len(rows))
	for _, row := range rows {
		active[public.WorkspaceIDFromUUID(row.WorkspaceID)] = domain.CredentialIDFromUUID(row.ID)
	}
	return active, nil
}
