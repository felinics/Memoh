package sessionoperator

import (
	"context"
	"encoding/json/v2"

	"github.com/felinics/memoh/v2/cli/clikit/readbody"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func (item *managedRecord) previewBody(conversation string, revision int64) {
	if conversation == "" {
		item.Text, item.Reasoning = truncateUTF8(item.Text), truncateUTF8(item.Reasoning)
		return
	}
	body := &item.Text
	if item.Reasoning != "" {
		body = &item.Reasoning
	}
	*body, item.NextBody = readbody.Preview(conversation, revision, item.Pos.CommitIndex, item.Pos.PartIndex, *body)
}

func (o *observer) managedBody(ctx context.Context, view managedAskView, req op.ManagedRequest) ([]byte, error) {
	cursor, err := readbody.Parse(req.Body)
	if err != nil || req.Count || req.From != nil || req.To != nil || req.First != 0 || req.Last != 0 || len(req.Types) != 0 {
		return nil, turncontrol.Invalid("body", apperr.ViolationInvalidFormat, "expected a commit index or body cursor without range options")
	}
	revision := view.session.RevertClock
	if cursor.Revision != nil && *cursor.Revision != revision {
		return nil, turncontrol.Conflict()
	}
	q := op.HistoryRange{RevertClock: &revision, After: cursor.Commit - 1, UpTo: &cursor.Commit}
	var parts []readbody.Part
	err = o.readRange(ctx, view.session.ID, q, func(ctx context.Context, r db.Reader, session domain.Session, span store.CommitRange) error {
		records, readErr := o.svc.store.ListCommitsRange(ctx, r, store.ListCommitsRangeParams{
			TenantID: o.tenant, SessionID: session.ID, Range: span, GroupLimit: 1,
		})
		if readErr != nil {
			return readErr
		}
		parts = managedBodyParts(records)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return managedBodyJSON(cursor, view.conversation.String(), revision, parts)
}

// Only the two message fields of the managed projection are addressable.
// A position is never a selector for raw payloads, tool calls or ask answers.
func managedBodyParts(records []domain.CommitRecord) []readbody.Part {
	var parts []readbody.Part
	for _, record := range records {
		item := managedCommitRecord(record)
		if item == nil {
			continue
		}
		switch {
		case item.Text != "":
			parts = append(parts, readbody.Part{Index: item.Pos.PartIndex, Field: "text", Text: item.Text})
		case item.Reasoning != "":
			parts = append(parts, readbody.Part{Index: item.Pos.PartIndex, Field: "reasoning", Text: item.Reasoning})
		}
	}
	return parts
}

func managedBodyJSON(cursor readbody.Cursor, conversation string, revision int64, parts []readbody.Part) ([]byte, error) {
	chunk, err := cursor.Read(conversation, revision, parts)
	if err != nil {
		return nil, turncontrol.Invalid("body", apperr.ViolationOutOfRange, "invalid body position")
	}
	return boundedManagedRead(json.Marshal(chunk))
}

func boundedManagedRead(data []byte, err error) ([]byte, error) {
	if err != nil {
		return nil, err
	}
	if len(data) > managedMaxReplyBytes {
		return nil, managedAskDenied()
	}
	return data, nil
}
