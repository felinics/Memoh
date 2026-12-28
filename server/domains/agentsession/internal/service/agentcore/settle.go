package agentcore

import (
	"context"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// Cancel settles the caller's selection and any trailing decision as one group.
func (s *Snapshot) Cancel(ctx context.Context, calls []domain.PendingToolCall, tail []store.CommitInput) (int64, error) {
	if len(calls) == 0 && len(tail) == 0 {
		return s.Session.HeadCommitIndex, nil
	}
	var index int64
	err := s.Owner.Tx.WithinTenantTx(ctx, s.Session.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		var txErr error
		index, txErr = CancelTx(ctx, tx, s.Owner.Store, s.Session, calls, tail)
		return txErr
	})
	if err != nil {
		return 0, err
	}
	return index, nil
}

// CancelTx preserves the owner's transaction when a turn must also be closed.
func CancelTx(ctx context.Context, tx db.Tx, owned *store.Store, session domain.Session, calls []domain.PendingToolCall, tail []store.CommitInput) (int64, error) {
	if len(calls) == 0 {
		result, err := owned.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: session.TenantID, SessionID: session.ID, Fence: session.Fence(),
			ExpectedMainTrackIndex: &session.MainTrackCommitIndex, Commits: tail,
		})
		return result.CommitIndex, err
	}
	settlements := make([]store.PendingToolSettlement, len(calls))
	for i, call := range calls {
		settlements[i] = store.PendingToolSettlement{
			ExpectedCall:   call,
			Result:         domain.ToolResult{IsError: true, Output: []byte(`"Tool execution cancelled."`)},
			SettlementKind: domain.SettlementCancelled,
		}
	}
	result, err := owned.SettlePendingTools(ctx, tx, store.SettlePendingToolsParams{
		TenantID: session.TenantID, SessionID: session.ID, Fence: session.Fence(),
		ExpectedMainTrackIndex: &session.MainTrackCommitIndex, TrailingCommits: tail,
		Settlements: settlements,
	})
	return result.CommitIndex, err
}
