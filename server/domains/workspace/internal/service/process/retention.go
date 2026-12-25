package process

import (
	"context"
	"errors"
	"math"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// Retain completed records for result lookup independently of output caching.
const retention = 30 * 24 * time.Hour

// DeleteExpired deletes up to limit terminals of all tenants that finished longer ago than they are kept, and returns
// how many it deleted. An unfinished terminal is never deleted, however old it is.
func (s *Service) DeleteExpired(ctx context.Context, now time.Time, limit int) (int64, error) {
	cutoff := now.Add(-retention)
	var expired map[uuid.UUID][]domain.TerminalID
	if err := s.system.WithinSystemRead(ctx, func(readCtx context.Context, r db.GlobalReader) error {
		var err error
		expired, err = s.Store.ListTerminalsFinishedBefore(readCtx, r, cutoff, int32(min(limit, math.MaxInt32))) //nolint:gosec // G115: bounded by min(limit, math.MaxInt32).
		return err
	}); err != nil {
		return 0, err
	}
	var total int64
	var errs []error
	for tenantID, ids := range expired {
		var deleted int64
		if err := s.WriteTx(ctx, tenantID, func(txCtx context.Context, tx db.Tx) error {
			var err error
			deleted, err = s.Store.DeleteTerminalsFinishedBefore(txCtx, tx, tenantID, ids, cutoff)
			return err
		}); err != nil {
			errs = append(errs, err)
			continue
		}
		total += deleted
	}
	return total, errors.Join(errs...)
}
