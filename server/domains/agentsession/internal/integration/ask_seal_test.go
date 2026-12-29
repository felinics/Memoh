package integration_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

func TestIdleAskSealSurvivesHandoffBeforeFinish(t *testing.T) {
	t.Parallel()
	tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	ac := authctxtest.Customer(actor, tenant, public.PermChatUse, public.PermProvidersRead)
	stack := openKodexStack(t, ac, true)
	chat := stack.api.Operator()
	ctx, cancel := context.WithTimeout(authctx.WithContext(t.Context(), ac), 20*time.Second)
	defer cancel()
	seedClosedKodexSession(ctx, t, stack, tenant, actor, conv, stack.appendSuccess)
	read := func() op.Conversation {
		t.Helper()
		page, err := chat.GetConversation(ctx, tenant, actor, op.ConversationRequest{ConversationID: conv.String()})
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	before := read().State
	form := op.AskForm{Questions: []op.AskQuestion{{ID: "q", Question: "Which region?"}}}
	req := op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: conv.String(), MessageID: uuid.NewV7().String(),
		Action: &op.CreateAskCommand{Form: form, ExpectedRevertClock: before.RevertClock},
	}
	if _, err := chat.SubmitControl(ctx, req); err != nil {
		t.Fatal(err)
	}
	requireSealed := func() {
		t.Helper()
		if err := chat.StopTurn(ctx, tenant, actor, req.ConversationID, req.MessageID, nil); !hasErrCode(err, public.CodeClockConflict) {
			t.Fatalf("stop after seal: %v, want %s", err, public.CodeClockConflict)
		}
	}

	stopWorker := stack.start()
	stack.gate.waitForCommit(ctx, t)
	committed := read()
	if committed.State.ActiveMessageID != req.MessageID || committed.State.HeadCommitIndex != before.HeadCommitIndex+1 ||
		!reflect.DeepEqual(committed.PendingAsks, []op.PendingAsk{{AskID: 1, Form: form}}) {
		t.Fatalf("expected one committed form awaiting its receipt: %+v", committed)
	}
	requireSealed()
	// Stop the first owner while its transaction has committed but Finish cannot run.
	if err := stopWorker(ctx); err != nil {
		t.Fatal(err)
	}
	requireSealed()
	close(stack.gate.advance)
	stack.start()
	settled, err := chat.WatchTurn(ctx, tenant, actor, req.ConversationID, req.MessageID, "", func(op.Event) error {
		return errors.New("unexpected event for standalone form creation")
	})
	if err != nil || settled.CompletedTurnClock != nil {
		t.Fatalf("expected an independent creation receipt: %+v, %v", settled, err)
	}
	after := read()
	if after.State.TurnOpen || after.State.TurnClock != before.TurnClock || after.State.Outcome != op.OutcomeSuccess ||
		after.State.HistoryHead != committed.State.HistoryHead || !reflect.DeepEqual(after.PendingAsks, committed.PendingAsks) {
		t.Fatalf("handoff changed the form or turn: %+v", after)
	}
	if hits := stack.upstreamHits.Load(); hits != 0 {
		t.Fatalf("form creation invoked the model %d times", hits)
	}
}
