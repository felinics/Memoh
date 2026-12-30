package integration_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func TestSubagentCompletionOccurrenceIdentityAndFrozenListener(t *testing.T) {
	ctx := t.Context()
	env := openDualTestEnv(t)
	st := env.Store.WithCompletionIntentsEnabled(true)
	bus := eventbus.New(env.EventPool, store.NewEventStore(), nil, eventbus.Config{})
	relay := eventbus.NewCompletionRelay(env.PrimaryPools.Worker, st, bus, eventbus.RelayConfig{})
	now := time.Now().UTC().Truncate(time.Microsecond)
	tenantID := uuid.NewV7()
	parentID, childID := seedParentAndChildSessions(t, env.PrimaryPools.Worker, st, tenantID, now)

	evID, err := eventbuspub.SessionCompleted(childID)
	if err != nil {
		t.Fatal(err)
	}
	waitOld := domain.EventWaitKey{TenantID: tenantID, SessionID: parentID, InstanceID: "wait-old"}
	waitNew := domain.EventWaitKey{TenantID: tenantID, SessionID: parentID, InstanceID: "wait-new"}

	// Register old wait before child completes turn 1.
	if _, regErr := bus.RegisterAndRead(ctx, eventbus.RegisterAndReadRequest{
		Wait:      waitOld,
		EventIDs:  []string{evID.String()},
		TimeoutAt: now.Add(time.Hour),
	}); regErr != nil {
		t.Fatal(regErr)
	}

	// Complete and close child turn 1 atomically.
	var term1 domain.CommitID
	if txErr := env.PrimaryPools.Worker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		open, openErr := st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenantID, SessionID: childID, Now: now})
		if openErr != nil {
			return openErr
		}
		if _, appErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenantID, SessionID: childID, Fence: open.Fence(), Now: now,
			Commits: []store.CommitInput{
				{SourceEventID: "u-1", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "first"}}}},
			},
		}); appErr != nil {
			return appErr
		}
		res, closeErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenantID, SessionID: childID, Fence: open.Fence(), CloseTurn: true, Now: now,
			Commits: []store.CommitInput{
				{SourceEventID: "done-1", Payload: domain.CompletedSuccessPayload{}},
			},
		})
		if closeErr != nil {
			return closeErr
		}
		term1 = res.Records[0].ID
		return nil
	}); txErr != nil {
		t.Fatal(txErr)
	}
	if _, relayErr := relay.RelaySession(ctx, tenantID, childID); relayErr != nil {
		t.Fatal(relayErr)
	}

	src1 := "completion:" + childID.String() + ":0:" + term1.String()
	notif1, ok := store.SubagentNotificationSourceIDFromCompletion(src1)
	if !ok {
		t.Fatal("failed to map completion source ID to parent notification key")
	}
	if roundTrip, valid := store.CompletionSourceIDFromSubagentNotification(notif1); !valid || roundTrip != src1 {
		t.Fatalf("round-trip source ID = (%q, %t), want %q", roundTrip, valid, src1)
	}

	// Reopen child for turn 2 (Reset seq=2), then verify old wait stays frozen to turn 1
	// while a new wait requires seq >= 2 and never observes turn 1.
	if reopenTxErr := env.PrimaryPools.Worker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		open, openErr := st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenantID, SessionID: childID, Now: now})
		if openErr != nil {
			return openErr
		}
		_, appErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenantID, SessionID: childID, Fence: open.Fence(), Now: now,
			Commits: []store.CommitInput{
				{SourceEventID: "u-2", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "second"}}}},
			},
		})
		return appErr
	}); reopenTxErr != nil {
		t.Fatal(reopenTxErr)
	}
	minSeq, err := eventbus.LoadCompletionMinSeq(ctx, env.PrimaryPools.Worker, st, tenantID, []string{evID.String()})
	if err != nil || minSeq[evID.String()] != 2 {
		t.Fatalf("LoadCompletionMinSeq = (%v, %v), want seq=2", minSeq, err)
	}
	if _, regErr := bus.RegisterAndRead(ctx, eventbus.RegisterAndReadRequest{
		Wait:             waitNew,
		EventIDs:         []string{evID.String()},
		CompletionMinSeq: minSeq,
		TimeoutAt:        now.Add(time.Hour),
	}); !errors.Is(regErr, store.ErrProjectionBehind) {
		t.Fatalf("new wait must see ErrProjectionBehind before Reset(2) relays, got %v", regErr)
	}
	if _, relayErr := relay.RelaySession(ctx, tenantID, childID); relayErr != nil {
		t.Fatal(relayErr)
	}
	// Frozen old wait still resolves strictly to occurrence 1.
	frozen, found, err := bus.ResolveWaitEvent(ctx, eventbus.ResolveWaitEventRequest{
		Wait:               waitOld,
		EventID:            evID.String(),
		CompletionSourceID: src1,
	})
	if err != nil || !found || frozen.CompletionSourceID != src1 {
		t.Fatalf("frozen old listener = (%+v, found=%t, err=%v), want %s", frozen, found, err, src1)
	}
	var payload domain.CompletionImmutableResult
	if err := json.Unmarshal(frozen.Payload, &payload); err != nil || payload.Outcome != domain.CompletionOutcomeSuccess {
		t.Fatalf("unexpected frozen payload: %s, err=%v", frozen.Payload, err)
	}
	// Child is no longer effectively at term1.
	if err := env.PrimaryPools.Worker.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
		isCurrent, reverted, checkErr := st.IsEffectiveCompletion(rCtx, r, tenantID, childID, 0, term1)
		if checkErr != nil || isCurrent || reverted {
			t.Fatalf("IsEffectiveCompletion after reopen = (current=%t, reverted=%t, err=%v), want (false, false, nil)", isCurrent, reverted, checkErr)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func createChildSessionForAwait(
	t *testing.T,
	h *testAwaitHarness,
	parentID public.SessionID,
	name string,
	now time.Time,
) public.SessionID {
	t.Helper()
	childConv := uuid.NewV7()
	childID := h.sessionID(childConv.String())
	if err := h.env.PrimaryPools.Worker.WithinTenantTx(t.Context(), h.tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		_, err := h.env.Store.CreateSubagentSession(txCtx, tx, store.CreateSubagentSessionParams{
			TenantID:          h.tenantID,
			ActorID:           h.actorID,
			ParentSessionID:   parentID,
			RootSessionID:     parentID,
			ChildSessionID:    childID,
			ChildConversation: childConv,
			ChildName:         name,
			Role:              "worker",
			Prompt:            "run task",
			Settings:          domain.LlmSettingsSnapshotPayload{ProviderID: h.providerID, Protocol: llm.ProtocolResponses, Model: "mock-model"},
			SourceEventID:     "subagent_created:" + childID.String(),
			Now:               now,
		})
		return err
	}); err != nil {
		t.Fatalf("create child %s: %v", name, err)
	}
	return childID
}

func completeSubagentTurnForTest(
	t *testing.T,
	h *testAwaitHarness,
	childID public.SessionID,
	now time.Time,
) (int64, string, string) {
	t.Helper()
	var (
		termID  domain.CommitID
		termIdx int64
	)
	if err := h.env.PrimaryPools.Worker.WithinTenantTx(t.Context(), h.tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		open, openErr := h.env.Store.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: h.tenantID, SessionID: childID, Now: now})
		if openErr != nil {
			return openErr
		}
		if _, appErr := h.env.Store.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: h.tenantID, SessionID: childID, Fence: open.Fence(), Now: now,
			Commits: []store.CommitInput{
				{SourceEventID: uuid.NewV7().String(), Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "task"}}}},
			},
		}); appErr != nil {
			return appErr
		}
		res, closeErr := h.env.Store.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: h.tenantID, SessionID: childID, Fence: open.Fence(), CloseTurn: true, Now: now,
			Commits: []store.CommitInput{
				{SourceEventID: uuid.NewV7().String(), Payload: domain.CompletedSuccessPayload{}},
			},
		})
		if closeErr != nil {
			return closeErr
		}
		termID = res.Records[0].ID
		termIdx = res.Records[0].CommitIndex
		return nil
	}); err != nil {
		t.Fatalf("complete child turn: %v", err)
	}
	src := fmt.Sprintf("completion:%s:0:%s", childID.String(), termID.String())
	notifID, ok := store.SubagentNotificationSourceIDFromCompletion(src)
	if !ok {
		t.Fatalf("invalid completion source %q", src)
	}
	return termIdx, src, notifID
}

func reopenSubagentTurnForTest(t *testing.T, h *testAwaitHarness, childID public.SessionID, now time.Time) {
	t.Helper()
	if err := h.env.PrimaryPools.Worker.WithinTenantTx(t.Context(), h.tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		open, openErr := h.env.Store.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: h.tenantID, SessionID: childID, Now: now})
		if openErr != nil {
			return openErr
		}
		_, appErr := h.env.Store.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: h.tenantID, SessionID: childID, Fence: open.Fence(), Now: now,
			Commits: []store.CommitInput{
				{SourceEventID: uuid.NewV7().String(), Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "follow-up"}}}},
			},
		})
		return appErr
	}); err != nil {
		t.Fatalf("reopen child turn: %v", err)
	}
}

func hasSubagentNotification(t *testing.T, h *testAwaitHarness, parentID public.SessionID, sourceID string) bool {
	t.Helper()
	var found bool
	if err := h.env.PrimaryPools.Worker.WithinTenantRead(t.Context(), h.tenantID, func(rCtx context.Context, r db.Reader) error {
		var getErr error
		_, found, getErr = h.env.Store.GetSubagentNotification(rCtx, r, h.tenantID, parentID, sourceID)
		return getErr
	}); err != nil {
		t.Fatalf("read subagent notification %q: %v", sourceID, err)
	}
	return found
}

func TestSubagentCompletionDeferredUntilRelayCatchesUp(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Microsecond)
	models := newScriptedModelResolver()
	h := newTestAwaitHarness(t, models, nil, runner.WithAwaitAuthorizer(func(context.Context, uuid.UUID, public.SessionID, []eventbuspub.DynamicEventID) error {
		return nil
	}))
	parentConv := uuid.NewV7().String()
	parentID := h.sessionID(parentConv)
	models.steps = []scriptedModelStep{stepFinalText("parent ready")}
	h.submitUser(parentConv, 0, "init")
	h.waitClosed(parentConv, "parent init", domain.StateStageCompletedSuccess)

	childID := createChildSessionForAwait(t, h, parentID, "worker-x", now)
	childEvID := mustCompletionEventID(t, childID)
	models.steps = []scriptedModelStep{
		stepAwaitCall("wait_child", fmt.Sprintf(`{"events":[%q],"timeout":60,"message":"watch child"}`, childEvID.String())),
		stepFinalText("child done"),
	}
	h.submitUser(parentConv, 1, "watch child")
	_, parkedState := h.waitClosed(parentConv, "parent parked on child", domain.StateStageAwaitPending)
	h.waitRedisIdle(parentConv, "parent parked on child")
	waitKey := domain.EventWaitKey{TenantID: h.tenantID, SessionID: parentID, InstanceID: parkedState.PendingCalls[0].InstanceID}
	if got := countWaitListeners(ctx, t, h.env.EventPool, waitKey); got != 1 {
		t.Fatalf("registered listeners = %d, want 1", got)
	}

	// Child closes with X and immediately reopens with Y before completion relay runs.
	termXIdx, srcX, notifX := completeSubagentTurnForTest(t, h, childID, now)
	reopenSubagentTurnForTest(t, h, childID, now.Add(time.Second))
	if !hasSubagentNotification(t, h, parentID, notifX) {
		t.Fatalf("expected parent notification %q before delivery", notifX)
	}

	parentKey := store.TurnKey{TenantID: h.tenantID, SessionID: parentID}
	ctrl := turncontrol.SubagentNotificationControl{SourceEventID: notifX, Kind: string(domain.SubagentNotificationKindCompleted)}
	if err := h.delivery.DeliverSubagentNotification(ctx, parentKey, ctrl); err != nil {
		t.Fatal(err)
	}
	h.waitRedisIdle(parentConv, "parent deferred stale notification while relay lags")
	if !hasSubagentNotification(t, h, parentID, notifX) {
		t.Fatalf("parent notification %q was retired before completion relay caught up", notifX)
	}
	if recs := h.recordsOfType(parentConv, domain.CommitTypeIndexEventSteerSubagentCompleted); len(recs) != 0 {
		t.Fatalf("unexpected early SubagentCompleted commits: %+v", recs)
	}
	_, stillParked := h.waitClosed(parentConv, "parent remains parked", domain.StateStageAwaitPending)
	if !slices.EqualFunc(stillParked.PendingCalls, parkedState.PendingCalls, domain.PendingToolCall.Equal) {
		t.Fatalf("parked wait changed during defer: %+v -> %+v", parkedState.PendingCalls, stillParked.PendingCalls)
	}

	// Apply Complete(1) and Reset(2) silently so only the redelivered parent notification wakes the parent.
	silentBus := eventbus.New(h.env.EventPool, store.NewEventStore(), nil, eventbus.Config{})
	relay := eventbus.NewCompletionRelay(h.env.PrimaryPools.Worker, h.env.Store, silentBus, eventbus.RelayConfig{})
	if stats, err := relay.RelaySession(ctx, h.tenantID, childID); err != nil || stats.Acked != 2 {
		t.Fatalf("RelaySession = (%+v, %v), want 2 acked intents", stats, err)
	}
	if err := h.delivery.DeliverSubagentNotification(ctx, parentKey, ctrl); err != nil {
		t.Fatal(err)
	}
	got := h.settlement(parentConv, "event_occurred")[0]
	var res domain.CompletionImmutableResult
	if err := json.Unmarshal(got.Payload, &res); err != nil {
		t.Fatal(err)
	}
	if got.EventID != childEvID.String() || res.Outcome != domain.CompletionOutcomeSuccess || res.CommitIndex != termXIdx {
		t.Fatalf("settled event = (%+v, payload=%+v), want X at index %d", got, res, termXIdx)
	}
	if hasSubagentNotification(t, h, parentID, notifX) {
		t.Fatalf("parent notification %q was not deleted after settlement", notifX)
	}
	completed := h.recordsOfType(parentConv, domain.CommitTypeIndexEventSteerSubagentCompleted)
	if len(completed) != 1 {
		t.Fatalf("SubagentCompleted count = %d, want 1", len(completed))
	}
	comp := awaitCommitPayload[domain.SubagentCompletedPayload](t, completed[0])
	meta, ok := comp.ParseCompletionOccurrenceMeta()
	if !ok || meta.CompletionSourceID != srcX {
		t.Fatalf("unexpected SubagentCompleted metadata: %+v ok=%t", meta, ok)
	}
}

func TestMultiTargetAwaitConsumesNonWinningSubagentNotification(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Microsecond)
	models := newScriptedModelResolver()
	h := newTestAwaitHarness(t, models, nil, runner.WithAwaitAuthorizer(func(context.Context, uuid.UUID, public.SessionID, []eventbuspub.DynamicEventID) error {
		return nil
	}))
	parentConv := uuid.NewV7().String()
	parentID := h.sessionID(parentConv)
	models.steps = []scriptedModelStep{stepFinalText("parent ready")}
	h.submitUser(parentConv, 0, "init")
	h.waitClosed(parentConv, "parent init", domain.StateStageCompletedSuccess)

	childA := createChildSessionForAwait(t, h, parentID, "worker-a", now)
	childB := createChildSessionForAwait(t, h, parentID, "worker-b", now)
	evA := mustCompletionEventID(t, childA).String()
	evB := mustCompletionEventID(t, childB).String()
	models.steps = []scriptedModelStep{
		stepAwaitCall("wait_both", fmt.Sprintf(`{"events":[%q,%q],"timeout":60,"message":"watch both"}`, evA, evB)),
		stepFinalText("both handled"),
	}
	h.submitUser(parentConv, 1, "watch both")
	_, parkedState := h.waitClosed(parentConv, "parent parked on A and B", domain.StateStageAwaitPending)
	h.waitRedisIdle(parentConv, "parent parked on A and B")
	waitKey := domain.EventWaitKey{TenantID: h.tenantID, SessionID: parentID, InstanceID: parkedState.PendingCalls[0].InstanceID}
	if got := countWaitListeners(ctx, t, h.env.EventPool, waitKey); got != 2 {
		t.Fatalf("registered listeners = %d, want 2", got)
	}

	_, srcA, notifA := completeSubagentTurnForTest(t, h, childA, now)
	_, srcB, notifB := completeSubagentTurnForTest(t, h, childB, now)
	silentBus := eventbus.New(h.env.EventPool, store.NewEventStore(), nil, eventbus.Config{})
	relay := eventbus.NewCompletionRelay(h.env.PrimaryPools.Worker, h.env.Store, silentBus, eventbus.RelayConfig{})
	if _, err := relay.RelaySession(ctx, h.tenantID, childA); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RelaySession(ctx, h.tenantID, childB); err != nil {
		t.Fatal(err)
	}

	// Deliver B's notification first; wait must settle with A in caller order and consume B in the same tx.
	if err := h.delivery.DeliverSubagentNotification(ctx, store.TurnKey{TenantID: h.tenantID, SessionID: parentID}, turncontrol.SubagentNotificationControl{
		SourceEventID: notifB,
		Kind:          string(domain.SubagentNotificationKindCompleted),
	}); err != nil {
		t.Fatal(err)
	}
	got := h.settlement(parentConv, "event_occurred")[0]
	if got.EventID != evA || !slices.Equal(got.Events, []string{evA, evB}) {
		t.Fatalf("multi-target await settled with %+v, want winner %s", got, evA)
	}
	if hasSubagentNotification(t, h, parentID, notifA) {
		t.Fatalf("winning notification %q still exists", notifA)
	}
	if hasSubagentNotification(t, h, parentID, notifB) {
		t.Fatalf("triggering non-winning notification %q still exists", notifB)
	}
	completed := h.recordsOfType(parentConv, domain.CommitTypeIndexEventSteerSubagentCompleted)
	seen := make(map[string]bool, len(completed))
	for _, rec := range completed {
		comp := awaitCommitPayload[domain.SubagentCompletedPayload](t, rec)
		meta, ok := comp.ParseCompletionOccurrenceMeta()
		if ok {
			seen[meta.CompletionSourceID] = true
		}
	}
	if len(completed) != 2 || !seen[srcA] || !seen[srcB] {
		t.Fatalf("expected both %s and %s in parent history, got %+v", srcA, srcB, completed)
	}
}

func TestStaleSameRevisionCompletionRetiresWithoutInterruptingUnrelatedWait(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Microsecond)
	models := newScriptedModelResolver()
	h := newTestAwaitHarness(t, models, nil)
	parentConv := uuid.NewV7().String()
	parentID := h.sessionID(parentConv)
	models.steps = []scriptedModelStep{stepFinalText("parent ready")}
	h.submitUser(parentConv, 0, "init")
	h.waitClosed(parentConv, "parent init", domain.StateStageCompletedSuccess)

	childID := createChildSessionForAwait(t, h, parentID, "worker-stale", now)
	_, _, notifX := completeSubagentTurnForTest(t, h, childID, now)
	reopenSubagentTurnForTest(t, h, childID, now.Add(time.Second))

	models.steps = []scriptedModelStep{
		stepAwaitCall("timer_wait", `{"timeout":600,"message":"unrelated timer"}`),
		stepFinalText("unexpected wake"),
	}
	h.submitUser(parentConv, 1, "park on timer")
	parkedSess, parkedState := h.waitClosed(parentConv, "parent timer wait", domain.StateStageAwaitPending)
	h.waitRedisIdle(parentConv, "parent timer wait")

	if err := h.delivery.DeliverSubagentNotification(ctx, store.TurnKey{TenantID: h.tenantID, SessionID: parentID}, turncontrol.SubagentNotificationControl{
		SourceEventID: notifX,
		Kind:          string(domain.SubagentNotificationKindCompleted),
	}); err != nil {
		t.Fatal(err)
	}
	h.waitRedisIdle(parentConv, "after stale completion notification")
	if hasSubagentNotification(t, h, parentID, notifX) {
		t.Fatalf("stale notification %q was not retired", notifX)
	}
	afterSess, afterState := h.waitClosed(parentConv, "parent timer still parked", domain.StateStageAwaitPending)
	if afterSess.TurnClock != parkedSess.TurnClock || !slices.EqualFunc(afterState.PendingCalls, parkedState.PendingCalls, domain.PendingToolCall.Equal) {
		t.Fatalf("unrelated timer wait was disturbed: before=(clock=%d calls=%+v) after=(clock=%d calls=%+v)",
			parkedSess.TurnClock, parkedState.PendingCalls, afterSess.TurnClock, afterState.PendingCalls)
	}
	if recs := h.recordsOfType(parentConv, domain.CommitTypeIndexEventSteerSubagentCompleted); len(recs) != 0 {
		t.Fatalf("stale completion should not enter parent history: %+v", recs)
	}
	if recs := h.recordsOfType(parentConv, domain.CommitTypeWorkCompletedTool); len(recs) != 0 {
		t.Fatalf("unrelated timer wait should not be interrupted: %+v", recs)
	}
}
