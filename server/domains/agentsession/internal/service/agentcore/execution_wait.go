package agentcore

import (
	"context"
	"slices"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// RecoverExecutionWaitTx runs under the original session lock with the empty
// coordination slot reserved. Never infer the opening message from the latest
// steer: a follow-up can have identical text and a different receipt.
func RecoverExecutionWaitTx(ctx context.Context, tx db.Tx, st *store.Store, locked store.LockedSession, expected domain.PendingToolCall) (string, error) {
	session := locked.Session
	state, err := st.GetStateAt(ctx, tx, store.GetStateAtParams{
		TenantID: session.TenantID, SessionID: session.ID, UpToCommitIndex: &session.HeadCommitIndex,
	})
	if err != nil {
		return "", err
	}
	if !session.TurnOpen || !expected.IsAwaitCall() || !slices.ContainsFunc(state.PendingCalls, expected.Equal) {
		return "", store.ErrTurnLeaseLost
	}
	messageID, err := st.ExecutionWaitMessage(ctx, tx, session, expected)
	if err != nil || messageID != "" {
		return messageID, err
	}
	return "", failExecutionWait(ctx, tx, st, session, expected, len(state.PendingCalls) == 1)
}

// A signal can fail only its own invocation. Siblings retain their deadlines
// and evidence; only the last failure seals the turn for new input.
func failExecutionWait(ctx context.Context, tx db.Tx, st *store.Store, session domain.Session, expected domain.PendingToolCall, last bool) error {
	const notice = "The turn lost its original input. The execution outcome is unknown."
	var tail []store.CommitInput
	if last {
		tail = []store.CommitInput{
			{Payload: domain.TurnAbortedPayload{AbortReason: domain.AbortReasonInterrupted, Message: notice}},
			{Payload: domain.FailureNoticePayload{Message: notice}},
			{Payload: domain.CompletedFailurePayload{Kind: domain.FailureKindFailed, AbortReason: domain.AbortReasonInterrupted, Message: notice}},
		}
	}
	result := domain.ToolResult{IsError: true, Output: []byte(`{"error":"Execution wait interrupted; outcome unknown."}`)}
	if expected.ExecutionID != "" {
		result = domain.ToolResult{IsError: true, Output: []byte(`{"execution_id":"` + expected.ExecutionID + `","error":"Execution wait interrupted; outcome unknown."}`)}
	}
	_, err := st.SettlePendingTools(ctx, tx, store.SettlePendingToolsParams{
		TenantID: session.TenantID, SessionID: session.ID, Fence: session.Fence(),
		ExpectedMainTrackIndex: &session.MainTrackCommitIndex, TrailingCommits: tail,
		Settlements: []store.PendingToolSettlement{{
			ExpectedCall:   expected,
			Result:         result,
			SettlementKind: domain.SettlementInterrupted,
		}},
	})
	if err != nil || !last {
		return err
	}
	_, err = st.StopTurnLocked(ctx, tx, session, time.Time{})
	return err
}
