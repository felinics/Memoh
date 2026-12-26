package turncontrol

import (
	"context"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func StateAtHead(ctx context.Context, st *store.Store, r db.Reader, session domain.Session) (domain.AgentState, error) {
	return st.GetStateAt(ctx, r, store.GetStateAtParams{
		TenantID: session.TenantID, SessionID: session.ID,
		UpToCommitIndex: &session.HeadCommitIndex, ExpectedRevertClock: &session.RevertClock,
	})
}

// StateAtHeadLocked projects AgentState without revert_clock sandwich reads.
// Callers must hold FOR UPDATE on the session row or execute inside a REPEATABLE READ snapshot.
func StateAtHeadLocked(ctx context.Context, st *store.Store, r db.Reader, session domain.Session) (domain.AgentState, error) {
	return st.GetStateAt(ctx, r, store.GetStateAtParams{
		TenantID: session.TenantID, SessionID: session.ID,
		UpToCommitIndex: &session.HeadCommitIndex,
	})
}

func Completed(state domain.AgentState) bool {
	return state.Stage == domain.StateStageCompletedSuccess || state.Stage == domain.StateStageCompletedFailure
}
