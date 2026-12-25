package store

import (
	"context"
	"math"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// ListTerminalsFinishedBefore returns up to limit terminals of all tenants that finished before cutoff, the oldest
// first, by tenant.
func (s *Store) ListTerminalsFinishedBefore(ctx context.Context, r db.GlobalReader, cutoff time.Time, limit int32) (map[uuid.UUID][]domain.TerminalID, error) {
	rows, err := s.q.ListTerminalsFinishedBefore(ctx, raw.UnwrapGlobalReader(r), sqlcgen.ListTerminalsFinishedBeforeParams{Cutoff: &cutoff, PageSize: limit})
	if err != nil {
		return nil, translateError(err)
	}
	finished := make(map[uuid.UUID][]domain.TerminalID)
	for _, row := range rows {
		finished[row.TenantID] = append(finished[row.TenantID], domain.TerminalIDFromUUID(row.ID))
	}
	return finished, nil
}

// DeleteTerminalsFinishedBefore deletes those of ids that finished before cutoff and returns how many it deleted.
func (s *Store) DeleteTerminalsFinishedBefore(ctx context.Context, tx db.Tx, tenantID uuid.UUID, ids []domain.TerminalID, cutoff time.Time) (int64, error) {
	deleted, err := s.q.DeleteTerminalsFinishedBefore(ctx, raw.UnwrapTx(tx), sqlcgen.DeleteTerminalsFinishedBeforeParams{
		TenantID: tenantID, Ids: terminalUUIDs(ids), Cutoff: &cutoff, BatchSize: int32(min(len(ids), math.MaxInt32)), // #nosec G115 -- bounded by min.
	})
	return deleted, translateError(err)
}
