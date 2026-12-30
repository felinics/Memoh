package store

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestNewAskBudgetCountsAnsweredFormsButAllowsAnswersAndRetries(t *testing.T) {
	t.Parallel()
	form := op.AskForm{Questions: []op.AskQuestion{{ID: "q", Question: "Continue?"}}}
	raw, err := json.Marshal(form)
	if err != nil {
		t.Fatal(err)
	}
	snap := domain.AskUserSnapshotPayload{Entries: make([]domain.AskUserEntry, 127)}
	for i := range snap.Entries {
		snap.Entries[i] = domain.AskUserEntry{
			AskID: int64(i + 1), Source: domain.AskUserSourceBuiltin, DeliveryMode: domain.AskUserDeliverySteerTurn,
			Status: domain.AskUserStatusPending, Questions: raw,
		}
	}
	form.Questions[0].Question += strings.Repeat("x", (32<<10)-len(raw))
	last, err := encodeNewAsk(snap, form)
	if err != nil || len(last) != 32<<10 {
		t.Fatalf("last form at byte limit: %d bytes, %v", len(last), err)
	}
	form.Questions[0].Question += "x"
	_, err = encodeNewAsk(snap, form)
	_ = apperrtest.RequireError(t, err, apperr.KindResourceExhausted, public.CodeToolLimit)

	// Reverts can leave gaps. The count, not the next form ID, is bounded.
	snap.Entries = append(snap.Entries, domain.AskUserEntry{
		AskID: 200, Source: domain.AskUserSourceBuiltin, DeliveryMode: domain.AskUserDeliverySteerTurn,
		Status: domain.AskUserStatusPending, Questions: last,
	})
	form.Questions[0].Question = strings.TrimSuffix(form.Questions[0].Question, "x")
	creation := &domain.CommitRecord{CommitIndex: 200, Payload: snap}
	if id, lookupErr := createdAskID(creation, &op.CreateAskCommand{Form: form}); lookupErr != nil || id != 200 {
		t.Fatalf("full snapshot lost creation receipt: %d, %v", id, lookupErr)
	}
	cmd := op.AnswerCommand{AskID: 200, ExpectedTurnClock: 8, Response: op.AskResponse{
		Answers: map[string]op.QuestionAnswer{"q": {Skipped: true}},
	}}
	event, err := snap.Answer(cmd, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	form.Questions[0].Question = "Another?"
	_, err = encodeNewAsk(snap, form)
	_ = apperrtest.RequireError(t, err, apperr.KindResourceExhausted, public.CodeToolLimit)
	if !matchesAnswerSource(&domain.CommitRecord{CommitIndex: 201, Payload: event},
		&domain.CommitRecord{CommitIndex: 201, Payload: snap}, &cmd, true) {
		t.Fatal("a full snapshot must still identify the accepted answer")
	}
}

func TestAnswerSourceRequiresPairedSnapshotAndOriginalClocks(t *testing.T) {
	t.Parallel()
	cmd := op.AnswerCommand{
		AskID: 7, ExpectedRevertClock: 2, ExpectedTurnClock: 3,
		Response: op.AskResponse{Answers: map[string]op.QuestionAnswer{"q": {Skipped: true}}},
	}
	snap := domain.AskUserSnapshotPayload{Entries: []domain.AskUserEntry{{
		AskID: 7, CreatedEpoch: 1, Status: domain.AskUserStatusPending, Source: domain.AskUserSourceBuiltin,
		DeliveryMode: domain.AskUserDeliverySteerTurn,
		Questions:    jsontext.Value(`{"questions":[{"id":"q","question":"Continue?"}]}`),
	}}}
	event, err := snap.Answer(cmd, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	kind, raw, err := domain.MarshalCommitPayload(snap)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := domain.UnmarshalCommitPayload(kind, raw)
	decoded, ok := stored.(domain.AskUserSnapshotPayload)
	if err != nil || !ok || len(decoded.Entries) != 1 || decoded.Entries[0].CreatedEpoch != 1 {
		t.Fatalf("lost the original creation revision: %v", err)
	}
	input := &domain.CommitRecord{CommitIndex: 8, PartIndex: 1, Payload: event}
	snapshot := &domain.CommitRecord{CommitIndex: 8, Payload: stored}
	if !matchesAnswerSource(input, snapshot, &cmd, true) {
		t.Fatal("original answer did not match its snapshot")
	}
	laterClock := cmd
	laterClock.ExpectedTurnClock++
	if !matchesAnswerSource(input, snapshot, &laterClock, false) {
		t.Fatal("implicit-clock retry did not match its committed snapshot")
	}
	for _, change := range []func(*op.AnswerCommand){
		func(c *op.AnswerCommand) { c.ExpectedTurnClock++ },
		func(c *op.AnswerCommand) { c.ExpectedRevertClock++ },
		func(c *op.AnswerCommand) { c.AskID++ },
		func(c *op.AnswerCommand) { c.Response = op.AskResponse{} },
	} {
		other := cmd
		change(&other)
		if matchesAnswerSource(input, snapshot, &other, true) {
			t.Fatalf("changed submission matched: %+v", other)
		}
	}
	for _, change := range []func(*op.AnswerCommand){
		func(c *op.AnswerCommand) { c.ExpectedRevertClock++ },
		func(c *op.AnswerCommand) { c.AskID++ },
		func(c *op.AnswerCommand) { c.Response = op.AskResponse{} },
	} {
		other := laterClock
		change(&other)
		if matchesAnswerSource(input, snapshot, &other, false) {
			t.Fatalf("changed implicit-clock retry matched: %+v", other)
		}
	}
	snapshot.CommitIndex++
	if matchesAnswerSource(input, snapshot, &cmd, true) || matchesAnswerSource(input, snapshot, &laterClock, false) {
		t.Fatal("a later snapshot cannot prove the original answer's identity")
	}
}
