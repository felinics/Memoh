package store

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const (
	maxAskEntries   = 128
	maxAskFormBytes = 32 << 10
)

// AskSnapshot reads at the caller's locked or repeatable-read head.
func (s *Store) AskSnapshot(ctx context.Context, r db.Reader, current domain.Session) (domain.AskUserSnapshotPayload, error) {
	result, err := s.loadLatestCommitByType(ctx, raw.UnwrapReader(r), current.TenantID, current.ID,
		domain.CommitTypeSnapshotAskUser, &current.HeadCommitIndex)
	if err != nil || !result.found {
		return domain.AskUserSnapshotPayload{}, err
	}
	snap, ok := result.record.Payload.(domain.AskUserSnapshotPayload)
	if !ok {
		return domain.AskUserSnapshotPayload{}, apperr.New(apperr.KindInternal, public.CodeInvalidPayload, "invalid form snapshot")
	}
	return snap, nil
}

func askConflict() error {
	return apperr.New(apperr.KindConflict, public.CodeClockConflict, "form or conversation changed")
}

func askSnapshotSource(id string) string { return "ask_snapshot:" + id }

// CheckAskSource resolves the original request before any new ID or timestamp
// is allocated. PostgreSQL JSONB need not preserve the original object order.
func (s *Store) CheckAskSource(ctx context.Context, r db.Reader, current domain.Session, id string, action op.Command) (bool, error) {
	if create, ok := action.(*op.CreateAskCommand); ok {
		askID, err := s.CreatedAskID(ctx, r, current, id, create)
		return askID != 0, err
	}
	return s.checkAnswerSource(ctx, r, current, id, action, true)
}

// CheckManagedAnswerSource verifies a committed answer retry for a managed caller
// that never supplied an expected turn clock. It matches the original message ID,
// revision, ask ID, form snapshot, and response payload while requiring a positive
// committed turn clock on the paired snapshot.
func (s *Store) CheckManagedAnswerSource(ctx context.Context, r db.Reader, current domain.Session, id string, cmd *op.AnswerCommand) (bool, error) {
	return s.checkAnswerSource(ctx, r, current, id, cmd, false)
}

func (s *Store) checkAnswerSource(ctx context.Context, r db.Reader, current domain.Session, id string, action op.Command, matchTurnClock bool) (bool, error) {
	cmd, ok := action.(*op.AnswerCommand)
	if !ok || cmd == nil || current.RevertClock != cmd.ExpectedRevertClock {
		return false, askConflict()
	}
	record, found, err := s.FindInput(ctx, r, current.TenantID, current.ID, id)
	if err != nil || !found {
		return false, err
	}
	snapshot, exists, err := s.FindInput(ctx, r, current.TenantID, current.ID, askSnapshotSource(id))
	if err != nil {
		return false, err
	}
	if !exists || !matchesAnswerSource(record, snapshot, cmd, matchTurnClock) {
		return false, askConflict()
	}
	return true, nil
}

// CreatedAskID resolves the allocation in the command's own snapshot.
// Zero without an error means the source is not recorded.
func (s *Store) CreatedAskID(ctx context.Context, r db.Reader, current domain.Session, id string, cmd *op.CreateAskCommand) (int64, error) {
	if cmd == nil || current.RevertClock != cmd.ExpectedRevertClock {
		return 0, askConflict()
	}
	record, found, err := s.FindInput(ctx, r, current.TenantID, current.ID, domain.ControlSourceID(id))
	if err != nil || !found {
		return 0, err
	}
	return createdAskID(record, cmd)
}

func createdAskID(record *domain.CommitRecord, cmd *op.CreateAskCommand) (int64, error) {
	snapshot, ok := record.Payload.(domain.AskUserSnapshotPayload)
	if !ok || len(snapshot.Entries) == 0 {
		return 0, askConflict()
	}
	last := &snapshot.Entries[len(snapshot.Entries)-1]
	if last.CreatedEpoch != cmd.ExpectedRevertClock || !sameAskJSON(last.Questions, cmd.Form) {
		return 0, askConflict()
	}
	return last.AskID, nil
}

// Only the snapshot paired with this input preserves the submission clocks.
// A later snapshot can contain the same answer in a different revision.
func matchesAnswerSource(input, snapshot *domain.CommitRecord, cmd *op.AnswerCommand, matchTurnClock bool) bool {
	event, ok := input.Payload.(domain.AskUserAnsweredPayload)
	if !ok || event.AskID != cmd.AskID || input.CommitIndex != snapshot.CommitIndex || !sameAskJSON(event.Answer, cmd.Response) {
		return false
	}
	snap, ok := snapshot.Payload.(domain.AskUserSnapshotPayload)
	if !ok {
		return false
	}
	for _, entry := range snap.Entries {
		if entry.AskID == cmd.AskID {
			clockOK := entry.Answer != nil && entry.Answer.ExpectedTurnClock > 0
			if matchTurnClock {
				clockOK = entry.Answer != nil && entry.Answer.ExpectedTurnClock == cmd.ExpectedTurnClock
			}
			return entry.Status == domain.AskUserStatusAnswered && clockOK &&
				entry.Answer.ResolvedEpoch == cmd.ExpectedRevertClock &&
				sameAskJSON(entry.Questions, event.Questions) && sameAskJSON(entry.Answer.Response, cmd.Response)
		}
	}
	return false
}

func sameAskJSON(stored jsontext.Value, value any) bool {
	data, err := json.Marshal(value)
	left, right := stored.Clone(), jsontext.Value(data)
	return err == nil && left.Canonicalize() == nil && right.Canonicalize() == nil && bytes.Equal(left, right)
}

// Each write retains the full snapshot, including answered forms. Limit new
// entries independently of responses so a full snapshot can still be answered.
func encodeNewAsk(snap domain.AskUserSnapshotPayload, form op.AskForm) (jsontext.Value, error) {
	raw, err := json.Marshal(form)
	if err != nil {
		return nil, invalidField("questions", apperr.ViolationInvalidFormat, "invalid form")
	}
	if len(snap.Entries) >= maxAskEntries || len(raw) > maxAskFormBytes {
		return nil, apperr.New(apperr.KindResourceExhausted, public.CodeToolLimit, "form storage limit reached")
	}
	return raw, nil
}

// CreateAskLocked appends the new entry last, so the command's own snapshot
// identifies its result even after a subsequent answer or another creation.
func (s *Store) CreateAskLocked(ctx context.Context, tx db.Tx, current domain.Session, id string, cmd *op.CreateAskCommand) error {
	if done, err := s.CheckAskSource(ctx, tx, current, id, cmd); err != nil || done {
		return err
	}
	snap, err := s.AskSnapshot(ctx, tx, current)
	if err != nil {
		return err
	}
	rawForm, err := encodeNewAsk(snap, cmd.Form)
	if err != nil {
		return err
	}
	askID, err := s.q.AdvanceAskClock(ctx, raw.UnwrapTx(tx), sqlcgen.AdvanceAskClockParams{
		TenantID: current.TenantID, ID: current.ID.UUID(), Allocate: true,
	})
	if err != nil {
		return wrapStoreErr(ctx, err, "failed to allocate form ID")
	}
	snap.Entries = append(snap.Entries, domain.AskUserEntry{
		AskID: askID, Questions: rawForm, CreatedAt: time.Now().UTC(), CreatedEpoch: current.RevertClock,
		Status: domain.AskUserStatusPending, Source: domain.AskUserSourceBuiltin,
		DeliveryMode: domain.AskUserDeliverySteerTurn,
	})
	now := time.Now().UTC()
	res, err := s.AppendCommitGroup(ctx, tx, AppendCommitGroupParams{
		TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
		AllowClosedTurn:        !current.TurnOpen && s.leaseTokenHash != "",
		ExpectedMainTrackIndex: &current.MainTrackCommitIndex,
		Commits:                []CommitInput{{Payload: snap, SourceEventID: domain.ControlSourceID(id)}},
		Now:                    now,
	})
	if err != nil {
		return err
	}
	if !res.AlreadyCommitted {
		if err := s.recordSubagentAskTx(ctx, tx, current, askID, rawForm, now); err != nil {
			return err
		}
	}
	return nil
}

// AnswerCommits builds the input for either opening a turn or joining one.
// Callers must persist the entire group under the same session lock.
func (s *Store) AnswerCommits(ctx context.Context, r db.Reader, current domain.Session, id string, cmd *op.AnswerCommand) ([]CommitInput, error) {
	if current.RevertClock != cmd.ExpectedRevertClock {
		return nil, askConflict()
	}
	snap, err := s.AskSnapshot(ctx, r, current)
	if err != nil {
		return nil, err
	}
	event, err := snap.Answer(*cmd, time.Now().UTC())
	if errors.Is(err, domain.ErrAskUnavailable) {
		return nil, askConflict()
	}
	if errors.Is(err, domain.ErrAskResponseTooLarge) {
		return nil, apperr.New(apperr.KindResourceExhausted, public.CodeToolLimit, "form response size limit exceeded")
	}
	if err != nil {
		return nil, invalidField("answers", apperr.ViolationInvalidFormat, "invalid form response")
	}
	return []CommitInput{
		{SourceEventID: askSnapshotSource(id), Payload: snap},
		{SourceEventID: id, Payload: event},
	}, nil
}
