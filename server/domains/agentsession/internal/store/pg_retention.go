package store

import (
	"context"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

func (s *Store) checkRetentionLocked(
	ctx context.Context,
	conn raw.DBTX,
	params AppendCommitGroupParams,
	head int64,
) error {
	if params.RetentionReadThrough == nil {
		return nil
	}
	through := *params.RetentionReadThrough
	if through < 0 {
		return invalidField("retention_read_through", apperr.ViolationMinValue, "retention_read_through must be non-negative")
	}
	if through > head {
		return invalidField("retention_read_through", apperr.ViolationMaxValue, "retention_read_through must not exceed current head_commit_index")
	}
	return s.scanCommitGroupsByTypes(ctx, conn, params.TenantID, params.SessionID, through, head,
		[]domain.CommitType{domain.CommitTypeIndexEventNoSteer}, "failed to inspect retained commits",
		func(rec domain.CommitRecord) (bool, error) {
			if domain.IsRetainedNoSteerEvent(rec.Payload) {
				return false, apperr.Wrap(ErrRetentionChanged, apperr.KindConflict, public.CodeClockConflict, "retained events changed since read-through index")
			}
			return false, nil
		})
}
