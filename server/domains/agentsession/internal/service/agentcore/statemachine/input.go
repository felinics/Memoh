package statemachine

import (
	"context"
	"encoding/json/jsontext"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var awaitInterruptedByUserOutput = jsontext.Value(`"Await interrupted by new user message."`)

// UserMessageCommits constructs the commit inputs for an opening or follow-up user message.
func UserMessageCommits(id, text string, settings *domain.LlmSettingsSnapshotPayload) []store.CommitInput {
	var commits []store.CommitInput
	if settings != nil {
		commits = append(commits, store.CommitInput{SourceEventID: "settings:" + id, Payload: *settings})
	}
	return append(commits, store.CommitInput{SourceEventID: id, Payload: domain.UserMessagePayload{
		Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: text}},
	}})
}

// AppendUserTx keeps the first settings snapshot and message in the opening
// transaction. Later messages use the same identity and main-history fence.
// When the session is in AwaitPending with open wait calls, all pending waits are
// atomically settled with SettlementInterrupted in the same commit group as the
// new user message.
func AppendUserTx(
	ctx context.Context,
	tx db.Tx,
	st *store.Store,
	current domain.Session,
	id, text string,
	settings *domain.LlmSettingsSnapshotPayload,
) ([]domain.PendingToolCall, int64, error) {
	commits := UserMessageCommits(id, text, settings)
	if current.HeadCommitIndex > 0 {
		settled, idx, handled, err := settleAwaitOnUserTx(ctx, tx, st, current, commits)
		if err != nil || handled {
			return settled, idx, err
		}
	}
	res, err := st.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
		TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
		ExpectedMainTrackIndex: &current.MainTrackCommitIndex, Commits: commits,
	})
	if err != nil {
		return nil, 0, err
	}
	return nil, res.CommitIndex, nil
}

func settleAwaitOnUserTx(
	ctx context.Context,
	tx db.Tx,
	st *store.Store,
	current domain.Session,
	commits []store.CommitInput,
) ([]domain.PendingToolCall, int64, bool, error) {
	state, err := st.GetStateAt(ctx, tx, store.GetStateAtParams{
		TenantID:            current.TenantID,
		SessionID:           current.ID,
		UpToCommitIndex:     &current.HeadCommitIndex,
		ExpectedRevertClock: &current.RevertClock,
	})
	if err != nil {
		return nil, 0, false, err
	}
	if state.Stage != domain.StateStageAwaitPending || len(state.PendingCalls) == 0 {
		return nil, 0, false, nil
	}
	settlements := make([]store.PendingToolSettlement, len(state.PendingCalls))
	for i, call := range state.PendingCalls {
		settlements[i] = store.PendingToolSettlement{
			ExpectedCall: call,
			Result: domain.ToolResult{
				IsError: true,
				Output:  awaitInterruptedByUserOutput,
			},
			SettlementKind: domain.SettlementInterrupted,
		}
	}
	res, err := st.SettlePendingTools(ctx, tx, store.SettlePendingToolsParams{
		TenantID:               current.TenantID,
		SessionID:              current.ID,
		Fence:                  current.Fence(),
		ExpectedMainTrackIndex: &current.MainTrackCommitIndex,
		Settlements:            settlements,
		TrailingCommits:        commits,
	})
	if err != nil {
		return nil, 0, false, err
	}
	if res.AlreadyCommitted {
		return nil, res.CommitIndex, true, nil
	}
	return state.PendingCalls, res.CommitIndex, true, nil
}

// AppendProgressTx records a non-steering note without advancing the main history.
func AppendProgressTx(ctx context.Context, tx db.Tx, st *store.Store, current domain.Session, id string, note domain.ProgressNotePayload) error {
	note.Message = domain.SanitizeTextForPostgres(note.Message)
	group, err := st.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
		TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
		Commits: []store.CommitInput{{Payload: note, SourceEventID: domain.ProgressSourceID(id)}},
	})
	if err == nil && group.AlreadyCommitted && (len(group.Records) != 1 || group.Records[0].Payload != note) {
		return apperr.FieldError(public.CodeInvalidInput, "invalid chat request", "message_id", apperr.ViolationConflict, "progress command already used for another note")
	}
	return err
}
