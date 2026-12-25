package store

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// LockSpawnTarget checks both the active connection and the current run. A
// newer run can take ownership before it has sent a Hello on its connection.
func (s *Store) LockSpawnTarget(ctx context.Context, tx db.Tx, tenantID uuid.UUID, workspace public.WorkspaceID, start, epoch uint64) (bool, error) {
	conn := raw.UnwrapTx(tx)
	row, err := s.q.LockWorkspaceRuntime(ctx, conn, sqlcgen.LockWorkspaceRuntimeParams{TenantID: tenantID, WorkspaceID: workspace.UUID()})
	if err != nil {
		return false, translateError(err)
	}
	if row.CurrentInstanceID == nil || row.ConnectionGeneration <= 0 || uint64(row.ConnectionGeneration) != epoch {
		return false, nil
	}
	boot, err := s.q.GetDaemonBootSequence(ctx, conn, sqlcgen.GetDaemonBootSequenceParams{TenantID: tenantID, WorkspaceID: workspace.UUID(), InstanceID: *row.CurrentInstanceID})
	if err != nil {
		return false, translateError(err)
	}
	return boot > 0 && uint64(boot) == start, nil
}
