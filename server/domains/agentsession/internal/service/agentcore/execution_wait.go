package agentcore

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// RecoverExecutionWaitTx runs under the original session lock with the empty
// coordination slot reserved. Never infer the opening message from the latest
// steer: a follow-up can have identical text and a different receipt.
// The bool result reports whether the session turn remains open and needs the
// caller to rotate lease_token_hash in the same transaction.
func RecoverExecutionWaitTx(ctx context.Context, tx db.Tx, st *store.Store, locked store.LockedSession, expected domain.PendingToolCall) (store.ExecutionWaitRecovery, bool, error) {
	session := locked.Session
	state, err := st.GetStateAt(ctx, tx, store.GetStateAtParams{
		TenantID: session.TenantID, SessionID: session.ID, UpToCommitIndex: &session.HeadCommitIndex,
	})
	if err != nil {
		return store.ExecutionWaitRecovery{}, false, err
	}
	index := slices.IndexFunc(state.PendingCalls, expected.Equal)
	if !session.TurnOpen || !expected.HasExecutionDeadline() || index < 0 {
		return store.ExecutionWaitRecovery{}, false, store.ErrTurnLeaseLost
	}
	if session.SystemOriginTurnClock != nil {
		rec, recErr := recoverSystemWaitOwner(session)
		return rec, recErr == nil, recErr
	}
	messageID, err := st.ExecutionWaitMessage(ctx, tx, session, expected)
	if err != nil {
		return store.ExecutionWaitRecovery{}, false, err
	}
	if messageID != "" {
		return store.ExecutionWaitRecovery{
			Owner: store.ExecutionWaitOwner{ClientMessageID: messageID},
		}, true, nil
	}
	last := len(state.PendingCalls) == 1
	if err := failExecutionWait(ctx, tx, st, session, expected, last); err != nil {
		return store.ExecutionWaitRecovery{}, false, err
	}
	return store.ExecutionWaitRecovery{KeepRecovery: shouldKeepRecoveryAfterFail(state.PendingCalls, index)}, !last, nil
}

func recoverSystemWaitOwner(session domain.Session) (store.ExecutionWaitRecovery, error) {
	origin := *session.SystemOriginTurnClock
	if session.RevertClock < 0 || origin <= 0 || origin > session.TurnClock {
		return store.ExecutionWaitRecovery{}, fmt.Errorf(
			"agentsession: inconsistent system origin turn clock: revert=%d origin=%d turn=%d",
			session.RevertClock, origin, session.TurnClock,
		)
	}
	return store.ExecutionWaitRecovery{
		Owner: store.ExecutionWaitOwner{
			SystemTarget: &store.InternalTurnTarget{
				RevertClock:     session.RevertClock,
				OriginTurnClock: origin,
				TurnClock:       session.TurnClock,
			},
		},
	}, nil
}

func shouldKeepRecoveryAfterFail(pending []domain.PendingToolCall, failedIndex int) bool {
	if len(pending) <= 1 {
		return false
	}
	for i, call := range pending {
		if i != failedIndex && call.HasExecutionDeadline() {
			return false
		}
	}
	return true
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
	res, err := st.SettlePendingTools(ctx, tx, store.SettlePendingToolsParams{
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
	session.HeadCommitIndex = res.CommitIndex
	session.MainTrackCommitIndex = res.CommitIndex
	_, err = st.StopTurnLocked(ctx, tx, session, time.Time{})
	return err
}
