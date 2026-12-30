package statemachine

import (
	"context"
	"encoding/json/v2"
	"slices"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const executionSource = "execution"

// InputCommits constructs the commit inputs for an opening or follow-up input.
// Input from a process is an external event that carries its execution ID.
func InputCommits(id, text, executionID string, attachments []op.Attachment, settings *domain.LlmSettingsSnapshotPayload) []store.CommitInput {
	var commits []store.CommitInput
	if settings != nil {
		commits = append(commits, store.CommitInput{SourceEventID: "settings:" + id, Payload: *settings})
	}
	parts := make([]domain.MessagePart, 0, len(attachments)+1)
	if text != "" {
		parts = append(parts, domain.MessagePart{Type: domain.MessagePartTypeText, Text: text})
	}
	for _, att := range attachments {
		partType := domain.MessagePartTypeFile
		if att.Kind == "image" {
			partType = domain.MessagePartTypeImage
		}
		var meta []byte
		if att.SizeBytes > 0 || att.Detail != "" {
			meta, _ = json.Marshal(struct {
				SizeBytes int64  `json:"size_bytes,omitzero"`
				Detail    string `json:"detail,omitzero"`
			}{SizeBytes: att.SizeBytes, Detail: att.Detail})
		}
		parts = append(parts, domain.MessagePart{
			Type:       partType,
			MIMEType:   att.MIMEType,
			StorageKey: att.StorageKey,
			URL:        att.URL,
			Name:       att.Name,
			Metadata:   meta,
		})
	}
	var payload domain.CommitPayload = domain.UserMessagePayload{Parts: parts}
	if executionID != "" {
		payload = domain.ImEventPayload{Source: executionSource, EventID: executionID, Parts: parts}
	}
	return append(commits, store.CommitInput{SourceEventID: id, Payload: payload})
}

// AppendUserTx keeps the first settings snapshot and message in the opening
// transaction. Later messages use the same identity and main-history fence.
// A ToolPending batch can also contain waits. Settle only those waits in the
// input group and return them for post-commit listener cleanup.
func AppendUserTx(
	ctx context.Context,
	tx db.Tx,
	st *store.Store,
	current domain.Session,
	id, text string,
	settings *domain.LlmSettingsSnapshotPayload,
) ([]domain.PendingToolCall, int64, error) {
	return AppendInputTx(ctx, tx, st, current, InputCommits(id, text, "", nil, settings))
}

// AppendInputTx keeps the input, its snapshots and interrupted waits in one group.
func AppendInputTx(ctx context.Context, tx db.Tx, st *store.Store, current domain.Session, commits []store.CommitInput) ([]domain.PendingToolCall, int64, error) {
	if current.HeadCommitIndex > 0 {
		settled, idx, handled, err := settleAwaitOnInputTx(ctx, tx, st, current, commits)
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

func settleAwaitOnInputTx(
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
	var waits []domain.PendingToolCall
	for _, call := range state.PendingCalls {
		if call.IsAwaitCall() {
			waits = append(waits, call)
		}
	}
	if len(waits) == 0 {
		return nil, 0, false, nil
	}
	settledAt, err := st.AwaitClock(ctx, tx)
	if err != nil {
		return nil, 0, false, err
	}
	fromExecution := slices.ContainsFunc(commits, func(commit store.CommitInput) bool {
		event, ok := commit.Payload.(domain.ImEventPayload)
		return ok && event.Source == executionSource
	})
	settlements := make([]store.PendingToolSettlement, len(waits))
	for i, call := range waits {
		settlements[i] = store.PendingToolSettlement{
			ExpectedCall:   call,
			Result:         domain.AwaitInterruptedByInputResult(call, fromExecution, settledAt),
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
		Now:                    settledAt,
	})
	if err != nil {
		return nil, 0, false, err
	}
	if res.AlreadyCommitted {
		return nil, res.CommitIndex, true, nil
	}
	return waits, res.CommitIndex, true, nil
}

// AppendProgressTx records a non-steering note without advancing the main history.
func AppendProgressTx(ctx context.Context, tx db.Tx, st *store.Store, current domain.Session, id string, note domain.ProgressNotePayload) error {
	note.Message = domain.SanitizeTextForPostgres(note.Message)
	group, err := st.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
		TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
		AllowClosedTurn: !current.TurnOpen,
		Commits:         []store.CommitInput{{Payload: note, SourceEventID: domain.ProgressSourceID(id)}},
	})
	if err == nil && group.AlreadyCommitted && (len(group.Records) != 1 || group.Records[0].Payload != note) {
		return apperr.FieldError(public.CodeInvalidInput, "invalid chat request", "message_id", apperr.ViolationConflict, "progress command already used for another note")
	}
	return err
}
