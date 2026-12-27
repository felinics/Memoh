package statemachine

import (
	"context"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// UserMessageCommits constructs the commit inputs for an opening or follow-up user message.
func UserMessageCommits(id, text string, settings *domain.LlmSettingsSnapshotPayload) []store.CommitInput {
	var commits []store.CommitInput
	if settings != nil {
		commits = append(commits, store.CommitInput{SourceEventID: "settings:" + id, Payload: *settings})
	}
	commits = append(commits, store.CommitInput{SourceEventID: id, Payload: domain.UserMessagePayload{
		Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: text}},
	}})
	return commits
}

// AppendUserTx keeps the first settings snapshot and message in the opening
// transaction. Later messages use the same identity and main-history fence.
func AppendUserTx(ctx context.Context, tx db.Tx, st *store.Store, current domain.Session, id, text string, settings *domain.LlmSettingsSnapshotPayload) error {
	_, err := st.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
		TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
		ExpectedMainTrackIndex: &current.MainTrackCommitIndex, Commits: UserMessageCommits(id, text, settings),
	})
	return err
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
