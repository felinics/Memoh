package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// CheckDaemonInstance accepts a new or current instance without allocating a
// boot or epoch. Read the history after waiting for any concurrent takeover.
func (s *Store) CheckDaemonInstance(ctx context.Context, tx db.Tx, in AllocateDaemonInput) error {
	conn := raw.UnwrapTx(tx)
	current, err := s.q.ShareLockCurrentInstance(ctx, conn, sqlcgen.ShareLockCurrentInstanceParams{
		TenantID: in.TenantID, WorkspaceID: in.WorkspaceID.UUID(),
	})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && current != nil && *current == in.InstanceID) {
		return nil
	}
	if err != nil {
		return translateError(err)
	}
	_, err = s.q.GetDaemonBootSequence(ctx, conn, sqlcgen.GetDaemonBootSequenceParams{
		TenantID: in.TenantID, WorkspaceID: in.WorkspaceID.UUID(), InstanceID: in.InstanceID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return translateError(err)
	}
	return public.ErrSuperseded()
}
