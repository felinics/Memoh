package domain

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"strings"
	"testing"
	"time"

	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

func TestAskFormIdentityAndAnswerShape(t *testing.T) {
	t.Parallel()
	q := op.AskQuestion{ID: "pick", Question: "Pick", Options: []op.AskOption{{Label: "A"}, {Label: "B"}}}
	for _, bad := range []op.AskForm{
		{},
		{Questions: []op.AskQuestion{q, q}},
		{Questions: []op.AskQuestion{{ID: "x", Question: "a\x00b"}}},
		{Questions: []op.AskQuestion{{ID: "x", Question: "?", Options: []op.AskOption{{Label: "a"}, {Label: "a"}}}}},
	} {
		if ValidateAsk(bad) == nil {
			t.Fatal("invalid question accepted")
		}
	}
	note := "other"
	for _, bad := range []op.QuestionAnswer{
		{},
		{Skipped: true, UserNote: &note},
		{Answers: []string{"A"}, Skipped: true},
		{Answers: []string{"C"}},
		{Answers: []string{"B", "A"}},
		{Answers: []string{"A", "B"}},
		{UserNote: new(" ")},
	} {
		if validAnswer(q, bad) {
			t.Fatalf("invalid single selection accepted: %+v", bad)
		}
	}
	if !validAnswer(q, op.QuestionAnswer{Answers: []string{"A"}, UserNote: &note}) {
		t.Fatal("single selection with user_note should be accepted")
	}
	q.IsMultiSelect = true
	if !validAnswer(q, op.QuestionAnswer{Answers: []string{"A", "B"}, UserNote: &note}) ||
		validAnswer(q, op.QuestionAnswer{Answers: []string{"B", "B"}}) {
		t.Fatal("invalid multi-selection handling")
	}
}

func TestAskSnapshotSingleWinner(t *testing.T) {
	t.Parallel()
	form := op.AskForm{Questions: []op.AskQuestion{
		{ID: "a", Question: "first", IsSecret: true}, {ID: "b", Question: "second", IsSecret: true},
	}}
	raw, err := json.Marshal(form)
	if err != nil {
		t.Fatal(err)
	}
	snap := AskUserSnapshotPayload{Entries: []AskUserEntry{{
		AskID: 2, Status: AskUserStatusPending, Source: AskUserSourceBuiltin,
		DeliveryMode: AskUserDeliverySteerTurn, Questions: raw,
	}}}
	answers := map[string]op.QuestionAnswer{"a": {UserNote: new("private")}, "other": {Skipped: true}}
	cmd := op.AnswerCommand{AskID: 2, ExpectedRevertClock: 3, ExpectedTurnClock: 5, Response: op.AskResponse{Answers: answers}}
	now := time.Now()
	if _, err = snap.Answer(cmd, now); !errors.Is(err, ErrInvalidAnswer) || snap.Entries[0].Answer != nil {
		t.Fatal("unexpected ID changed snapshot")
	}
	delete(answers, "other")
	answers["b"] = op.QuestionAnswer{Skipped: true}
	event, err := snap.Answer(cmd, now)
	if err != nil || snap.Entries[0].Answer.ResolvedEpoch != 3 || snap.Entries[0].Answer.ExpectedTurnClock != 5 ||
		snap.Entries[0].Status != AskUserStatusAnswered {
		t.Fatalf("answer: %v", err)
	}
	_, input, err := MarshalCommitPayload(event)
	if err != nil || bytes.Contains(input, []byte("expected_turn_clock")) || bytes.Contains(input, []byte("resolved_epoch")) {
		t.Fatal("submission clocks must stay out of the model input")
	}
	read, ok := event.HistoryAnswer("id")
	if !ok || read.Response.Answers["a"].UserNote != nil || !read.Response.Answers["b"].Skipped {
		t.Fatal("secret masking must preserve explicit skip")
	}
	if _, err := snap.Answer(cmd, now); !errors.Is(err, ErrAskUnavailable) {
		t.Fatal("second submission was not rejected")
	}
}

func TestAskResponseByteLimitOnlyAppliesToNewWrites(t *testing.T) {
	t.Parallel()
	// A previously persisted form larger than the new creation limit stays readable.
	form := op.AskForm{Questions: []op.AskQuestion{{ID: "q", Question: strings.Repeat("x", 32<<10)}}}
	questions, err := json.Marshal(form)
	if err != nil {
		t.Fatal(err)
	}
	snap := AskUserSnapshotPayload{Entries: []AskUserEntry{{
		AskID: 1, Status: AskUserStatusPending, Source: AskUserSourceBuiltin,
		DeliveryMode: AskUserDeliverySteerTurn, Questions: questions,
	}}}
	note := "a"
	cmd := op.AnswerCommand{AskID: 1, ExpectedTurnClock: 2, Response: op.AskResponse{
		Answers: map[string]op.QuestionAnswer{"q": {UserNote: &note}},
	}}
	base, err := json.Marshal(cmd.Response)
	if err != nil {
		t.Fatal(err)
	}
	note += strings.Repeat("x", (64<<10)-len(base)+1)
	if _, err = snap.Answer(cmd, time.Now()); !errors.Is(err, ErrAskResponseTooLarge) ||
		snap.Entries[0].Status != AskUserStatusPending || snap.Entries[0].Answer != nil {
		t.Fatalf("oversized response changed the pending form: %v", err)
	}
	legacy, err := json.Marshal(cmd.Response)
	if err != nil {
		t.Fatal(err)
	}
	old := AskUserAnsweredPayload{AskID: 1, Questions: questions, Answer: legacy}
	if item, ok := old.HistoryAnswer("old"); !ok || item.Response.Answers["q"].UserNote == nil || *item.Response.Answers["q"].UserNote != note {
		t.Fatal("write limits changed the historical answer")
	}
	note = note[:len(note)-1]
	event, err := snap.Answer(cmd, time.Now())
	if err != nil || len(event.Answer) != 64<<10 || snap.Entries[0].Status != AskUserStatusAnswered {
		t.Fatalf("valid response at byte limit: %d bytes, %v", len(event.Answer), err)
	}
}
