package llmprovider

import (
	"context"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// CompleteToolCall checks the exact invocation under lock. Sibling results
// can advance the main track without invalidating this completion.
func (r *Provider) CompleteToolCall(ctx context.Context, expected domain.PendingToolCall, result domain.ToolResult) (int64, error) {
	var group store.AppendCommitGroupResult
	err := r.Tx.WithinTenantTx(ctx, r.Spec.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		var txErr error
		group, txErr = r.Store.CompleteToolCall(ctx, tx, store.CompleteToolCallParams{
			TenantID: r.Spec.TenantID, SessionID: r.Spec.SessionID, Fence: r.Spec.Fence,
			ExpectedCall: expected, Result: result,
		})
		return txErr
	})
	if err != nil {
		return 0, err
	}
	return group.CommitIndex, nil
}

func (r *Provider) ClearPending(ctx context.Context) (int64, error) {
	s, err := r.ReadSnapshot(ctx, false)
	if err != nil {
		return 0, err
	}
	return s.Cancel(ctx, s.State.PendingCalls, nil)
}
