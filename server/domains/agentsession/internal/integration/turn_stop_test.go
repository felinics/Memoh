package integration_test

import (
	"context"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	operator "github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	pub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

func TestTurnStopSurvivesRelayReopenAndReconnect(t *testing.T) {
	h := newTestAwaitHarness(t, newScriptedModelResolver(stepAwaitCall("timer", `{"message":"wait","timeout":3600}`), stepFinalText("done")), nil)
	conv := uuid.NewV7().String()
	parked, _ := h.park(conv, "first", "turn stop")
	svc := operator.New(h.env.PrimaryPools.App, h.env.Store, h.turns, h.dispatch, nil).
		WithEventAwait(h.bus, func(_ context.Context, tenant uuid.UUID, id public.SessionID, ids []pub.DynamicEventID) error {
			if tenant != h.tenantID || id != parked.ID || len(ids) != 1 || ids[0].Kind() != pub.KindTurnStopped {
				t.Fatal("unexpected wait scope")
			}
			return nil
		}, nil)
	owner, err := svc.Observer(h.customerCtx, h.tenantID, h.actorID)
	if err != nil {
		t.Fatal(err)
	}
	state, err := owner.State(h.customerCtx, conv)
	if err != nil {
		t.Fatal(err)
	}
	events := state.TurnEvents
	if events.Current != "" || events.Last == "" || events.Next == "" || events.Last == events.Next || events.Last == events.Completion {
		t.Fatalf("parked events = %+v", events)
	}
	check := func(id, want string) {
		t.Helper()
		reconnected, reconnectErr := svc.Observer(h.customerCtx, h.tenantID, h.actorID)
		if reconnectErr != nil {
			t.Fatal(reconnectErr)
		}
		result, waitErr := reconnected.AwaitEvent(h.customerCtx, "", []string{id}, new(int64(1)))
		if waitErr != nil || result.Status != want || result.EventID != id || result.OccurredAt == nil {
			t.Fatalf("await %s: %+v %v", id, result, waitErr)
		}
	}
	check(events.Last, "parked")
	relay := eventbus.NewDynamicEventRelay(nil, h.runnerTx, h.env.Store, h.bus, h.delivery, eventbus.DynamicRelayConfig{})
	if err = relay.RelayEvent(t.Context(), h.tenantID, events.Last); err != nil {
		t.Fatal(err)
	}
	h.submitUser(conv, parked.TurnClock, "resume")
	h.waitClosed(conv, "second", domain.StateStageCompletedSuccess)
	check(events.Last, "parked")
	check(events.Next, "completed")
	for _, scope := range [][2]uuid.UUID{{h.tenantID, uuid.NewV7()}, {uuid.NewV7(), h.actorID}} {
		ctx := authctx.WithContext(t.Context(), authctxtest.Customer(scope[1], scope[0], public.PermChatUse))
		other, err := svc.Observer(ctx, scope[0], scope[1])
		if err != nil {
			t.Fatal(err)
		}
		result, err := other.AwaitEvent(ctx, "", []string{events.Last}, nil)
		if err != nil || result.Status != "not_found" || result.EventID != "" || result.OccurredAt != nil {
			t.Fatalf("foreign stop exposed: %+v %v", result, err)
		}
	}
}
