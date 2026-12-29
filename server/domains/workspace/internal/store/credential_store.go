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
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const gucCredentialDigest = "app.workspace_credential_sha256" //nolint:gosec // G101: transaction setting name, not secret material.

// RouteSource is the database evidence for an accepted user machine connection.
type RouteSource struct {
	CredentialID  domain.CredentialID
	StartSequence uint64
	Epoch         uint64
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
	if credential.IsZero() {
		return public.ErrWorkspaceOffline
	}
	bound, err := s.LockCredential(ctx, tx, tenant, credential)
	if err != nil {
		return err
	}
	if bound != id {
		return apperr.New(apperr.KindPermissionDenied, public.CodeWorkspaceMismatch, "credential is not bound to this Workspace")
	}
	return nil
}

// ActiveSource reads the same route evidence as a single entry in a visible page.
func (s *Store) ActiveSource(ctx context.Context, r db.Reader, tenant uuid.UUID, id public.WorkspaceID) (RouteSource, error) {
	routes, err := s.ActiveRoutes(ctx, r, tenant, []uuid.UUID{id.UUID()})
	if err != nil {
		return RouteSource{}, err
	}
	source, ok := routes[id]
	if !ok {
		return RouteSource{}, public.ErrNotFound()
	}
	return source, nil
}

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
	if row.WorkspaceID != workspace.UUID() || row.RevokedAt == nil {
		return time.Time{}, nil
	}
	return *row.RevokedAt, nil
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

// ActiveRoutes reads the sources for a visible page in one snapshot.
func (s *Store) ActiveRoutes(ctx context.Context, r db.Reader, tenant uuid.UUID, ids []uuid.UUID) (map[public.WorkspaceID]RouteSource, error) {
	rows, err := s.q.ListActiveSources(ctx, raw.UnwrapReader(r), sqlcgen.ListActiveSourcesParams{TenantID: tenant, WorkspaceIds: ids})
	if err != nil {
		return nil, translateError(err)
	}
	active := make(map[public.WorkspaceID]RouteSource, len(rows))
	for _, row := range rows {
		cred := domain.CredentialIDFromUUID(row.CredentialID)
		if cred.IsZero() || row.BootSequence <= 0 || row.ConnectionGeneration <= 0 {
			continue
		}
		active[public.WorkspaceIDFromUUID(row.WorkspaceID)] = RouteSource{
			CredentialID:  cred,
			StartSequence: uint64(row.BootSequence),
			Epoch:         uint64(row.ConnectionGeneration),
		}
	}
	return active, nil
}
