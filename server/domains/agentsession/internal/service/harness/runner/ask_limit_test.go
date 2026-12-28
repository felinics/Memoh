package runner

import (
	"context"
	"encoding/json/v2"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestAskLimitOnlyRejectsFormWrites(t *testing.T) {
	t.Parallel()
	limit := apperr.New(apperr.KindResourceExhausted, public.CodeToolLimit, "form too large")
	if code := controlErrorCode(t.Context(), nil, askWriteError(limit)); code != public.CodeToolLimit {
		t.Fatalf("answer rejection code = %q", code)
	}
	for _, err := range []error{
		limit,
		askWriteError(apperr.New(apperr.KindResourceExhausted, public.CodeTurnQueueFull, "busy")),
		askWriteError(apperr.New(apperr.KindDependency, public.CodeToolLimit, "unavailable")),
	} {
		if code := controlErrorCode(t.Context(), nil, err); code != "" {
			t.Fatalf("unexpected terminal receipt %q for %v", code, err)
		}
	}
}

func askLimitControl(t *testing.T, session domain.Session, in turncontrol.Input) store.TurnControl {
	t.Helper()
	payload, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	return store.TurnControl{
		MessageID: uuid.NewV7().String(), ExpectedTurnClock: session.TurnClock,
		SessionScoped: in.Command != nil, Payload: string(payload),
	}
}

func TestSealedAskCapacityReceipt(t *testing.T) {
	ctx := t.Context()
	pool, st, key, wait, parked := seedClosedAwait(t, nil)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	// With this one question, the rest of the encoded form occupies 52 bytes.
	for _, size := range []int{32717, 32716} {
		create := &op.CreateAskCommand{
			ExpectedRevertClock: parked.RevertClock,
			Form:                op.AskForm{Questions: []op.AskQuestion{{ID: "q", Question: strings.Repeat("x", size)}}},
		}
		entry := askLimitControl(t, parked, turncontrol.Input{Command: &turncontrol.Command{Kind: turncontrol.CommandCreateAsk, CreateAsk: create}})
		if _, err := turns.AdmitControl(ctx, key, "", entry); err != nil {
			t.Fatal(err)
		}
		w := acquireHandoffTurn(t, pool, st, turns, key)
		if err := w.execute(ctx, ctx); err != nil {
			t.Fatalf("creation handed off: %v", err)
		}
		page, err := turns.Read(ctx, key, entry.MessageID, "")
		if err != nil || page.StreamID != entry.MessageID || page.Result == nil || page.Result.Clock != 0 || len(page.Frames) != 0 {
			t.Fatalf("missing independent creation receipt: %+v, %v", page.Result, err)
		}
		baseline, current, pending, err := w.loadSystemControlBaseline(ctx)
		if err != nil || baseline.LeaseTokenHash != w.lease.WorkerFence() || current.TurnOpen || current.Fence() != parked.Fence() ||
			len(pending.PendingCalls) != 1 || !pending.PendingCalls[0].Equal(wait) {
			t.Fatalf("creation lost its lease claim or disturbed the parked turn: %v", err)
		}
		if size == 32717 {
			if page.Result.Code != public.CodeToolLimit || current.HeadCommitIndex != parked.HeadCommitIndex || current.CommitSeq != parked.CommitSeq {
				t.Fatalf("oversized form changed history or lost its rejection: %+v", page.Result)
			}
			continue
		}
		if page.Result.Code != "" || current.HeadCommitIndex != parked.HeadCommitIndex+1 {
			t.Fatalf("boundary form rejected or not persisted: %+v", page.Result)
		}
		if readErr := pool.WithinTenantRead(ctx, key.TenantID, func(c context.Context, r db.Reader) error {
			id, lookupErr := st.CreatedAskID(c, r, current, entry.MessageID, create)
			if lookupErr == nil && id != 1 {
				t.Fatalf("rejected form consumed an ID: first persisted ID = %d", id)
			}
			return lookupErr
		}); readErr != nil {
			t.Fatal(readErr)
		}
	}
}

func TestActiveAskLimitKeepsOwner(t *testing.T) {
	s := newWorkspaceSession(t)
	w, machine := s.open(t, nil)
	ctx := t.Context()
	consume := func(in turncontrol.Input, want string) {
		t.Helper()
		entry := askLimitControl(t, w.session, in)
		if _, err := s.turns.AdmitControl(ctx, s.key, w.messageID, entry); err != nil {
			t.Fatal(err)
		}
		queued, inspectErr := s.turns.Inspect(ctx, s.key)
		if inspectErr != nil || len(queued.Pending) != 1 || queued.Pending[0].Scope != store.ScopeClient || queued.Pending[0].MessageID != entry.MessageID {
			t.Fatalf("expected one queued client entry for %q: %v", entry.MessageID, inspectErr)
		}
		if consumeErr := w.consume(ctx, machine, queued.Pending[0], domain.AgentState{}); consumeErr != nil {
			t.Fatal(consumeErr)
		}
		page, err := s.turns.Read(ctx, s.key, entry.MessageID, "")
		if err != nil || page.StreamID != entry.MessageID || page.Result == nil || page.Result.Clock != 0 || page.Result.Code != want {
			t.Fatalf("expected independent receipt %q, got %+v, %v", want, page.Result, err)
		}
	}
	create := &op.CreateAskCommand{Form: op.AskForm{Questions: []op.AskQuestion{{ID: "q", Question: strings.Repeat("x", 32717)}}}}
	in := turncontrol.Input{Command: &turncontrol.Command{Kind: turncontrol.CommandCreateAsk, CreateAsk: create}}
	consume(in, public.CodeToolLimit)
	create.Form.Questions[0].Question = "Which region?"
	consume(in, "")
	w.requestIndex = 1
	consume(turncontrol.Input{Predecessor: w.messageID, Answer: &op.AnswerCommand{
		AskID: 1, ExpectedTurnClock: w.session.TurnClock,
		Response: op.AskResponse{Answers: map[string]op.QuestionAnswer{"q": {UserNote: new(strings.Repeat("x", 64<<10))}}},
	}}, public.CodeToolLimit)
	if view := w.controls(); view.MessageID != w.messageID || !view.Running || len(view.Pending) != 0 || w.requestIndex != 1 {
		t.Fatal("rejected answer joined, interrupted or reset the active turn")
	}
}
