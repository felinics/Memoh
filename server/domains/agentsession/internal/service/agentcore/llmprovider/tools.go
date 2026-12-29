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
	return r.CompleteToolCalls(ctx, []store.PendingToolSettlement{{
		ExpectedCall:   expected,
		Result:         result,
		SettlementKind: domain.SettlementExecuted,
	}})
}

// CompleteToolCalls atomically settles one or more exact pending invocations in a single
// PostgreSQL transaction and records the projected post-commit state for the runner.
func (r *Provider) CompleteToolCalls(ctx context.Context, settlements []store.PendingToolSettlement) (int64, error) {
	params := store.SettlePendingToolsParams{
		TenantID:    r.Spec.TenantID,
		SessionID:   r.Spec.SessionID,
		Fence:       r.Spec.Fence,
		Settlements: settlements,
	}
	if head, commitSeq, pendingCalls, ok := r.CachedPendingFence(); ok {
		params.ExpectedHeadIndex = &head
		params.ExpectedCommitSeq = &commitSeq
		params.ExpectedPendingCalls = pendingCalls
	}
	var group store.AppendCommitGroupResult
	err := r.Tx.WithinTenantTx(ctx, r.Spec.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		var txErr error
		group, txErr = r.Store.SettlePendingTools(ctx, tx, params)
		return txErr
	})
	if err != nil {
		r.InvalidateCache()
		return 0, err
	}
	r.RecordCommittedGroup(group, false)
	return group.CommitIndex, nil
}

func (r *Provider) ClearPending(ctx context.Context) (int64, error) {
	r.InvalidateCache()
	s, err := r.ReadSnapshot(ctx, false)
	if err != nil {
		return 0, err
	}
	return s.Cancel(ctx, s.State.PendingCalls, nil)
}
