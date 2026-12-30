package integration_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	operator "github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sweep"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
)

type parkFailOnceScheduler struct {
	runner.AwaitTimeoutScheduler
	failed atomic.Bool
}

func (s *parkFailOnceScheduler) EnqueueTx(ctx context.Context, tx db.WriteTx, req domain.AwaitTimeoutRequest) (kerneljobs.InsertResult, error) {
	if s.failed.CompareAndSwap(false, true) {
		return kerneljobs.InsertResult{}, errors.New("park interrupted before commit")
	}
	return s.AwaitTimeoutScheduler.EnqueueTx(ctx, tx, req)
}

// holdWork runs admit but keeps the worker asleep, so the admitted work stays
// queued. The returned function delivers the withheld wakeup.
func (c *liveCompletionCase) holdWork(admit func()) func() {
	c.t.Helper()
	h := c.h
	var held []domain.WakeupRequest
	hold := func(_ context.Context, req domain.WakeupRequest) error {
		held = append(held, req)
		return nil
	}
	customer, delivery := h.operator, h.delivery
	h.operator, h.delivery = operator.New(h.env.PrimaryPools.App, h.env.Store, h.turns, hold, nil), turncontrol.NewSystemDeliverer(h.turns, hold)
	admit()
	h.operator, h.delivery = customer, delivery
	view, err := h.turns.Inspect(c.t.Context(), c.key())
	if err != nil || len(view.Pending) != 1 {
		c.t.Fatalf("queued work = %+v, %v", view, err)
	}
	return func() {
		c.t.Helper()
		if len(held) != 1 {
			c.t.Fatalf("admission sent %d wakeups, want one", len(held))
		}
		if err := h.dispatch(c.t.Context(), held[0]); err != nil {
			c.t.Fatal(err)
		}
	}
}

// expireWaiter settles the parked wait at its deadline, which must not fall back to the old completion.
func (c *liveCompletionCase) expireWaiter() {
	c.t.Helper()
	parked, state := c.h.waitClosed(c.a, "expiring wait", domain.StateStageAwaitPending)
	call := state.PendingCalls[0]
	c.h.timeouts.clock.Store(call.TimeoutAt)
	c.h.deliverTimeout(c.t.Context(), parked.ID, call.InstanceID, true)
	c.h.settlement(c.a, "timed_out")
}

// notifyParent creates a child of conv, brings it to the state that kind reports and delivers that notification.
func (h *testAwaitHarness) notifyParent(conv string, kind domain.SubagentNotificationKind) {
	h.t.Helper()
	ctx, parent, child, st := h.t.Context(), h.sessionID(conv), uuid.NewV7(), h.env.Store
	id := h.sessionID(child.String())
	if err := h.env.PrimaryPools.Worker.WithinTenantTx(ctx, h.tenantID, nil, func(ctx context.Context, tx db.Tx) error {
		_, err := st.CreateSubagentSession(ctx, tx, store.CreateSubagentSessionParams{
			TenantID: h.tenantID, ActorID: h.actorID, ParentSessionID: parent, RootSessionID: parent,
			ChildSessionID: id, ChildConversation: child, ChildName: "child", Prompt: "work", SourceEventID: uuid.NewV7().String(),
			Settings: domain.LlmSettingsSnapshotPayload{ProviderID: h.providerID, Protocol: llm.ProtocolResponses, Model: "mock-model"},
		})
		if err != nil || kind == domain.SubagentNotificationKindCreated {
			return err
		}
		session, err := st.BeginTurn(ctx, tx, store.BeginTurnParams{TenantID: h.tenantID, SessionID: id})
		if err != nil {
			return err
		}
		if kind == domain.SubagentNotificationKindAsk {
			return st.CreateAskLocked(ctx, tx, session, uuid.NewV7().String(), &op.CreateAskCommand{
				Form: op.AskForm{Questions: []op.AskQuestion{{ID: "q", Question: "Which?"}}},
			})
		}
		_, err = st.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: h.tenantID, SessionID: id, Fence: session.Fence(), CloseTurn: true,
			Commits: []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}},
		})
		return err
	}); err != nil {
		h.t.Fatal(err)
	}
	var source string
	if err := withRawTenantTx(ctx, h.env.PrimaryPools.Worker, h.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT source_event_id FROM public.agent_session_subagent_notifications
			WHERE child_session_id = $1 AND kind = $2`, id.UUID(), string(kind)).Scan(&source)
	}); err != nil {
		h.t.Fatal(err)
	}
	if err := h.delivery.DeliverSubagentNotification(ctx, store.TurnKey{TenantID: h.tenantID, SessionID: parent},
		turncontrol.SubagentNotificationControl{SourceEventID: source, Kind: string(kind)}); err != nil {
		h.t.Fatal(err)
	}
}

// A wait registered behind queued work returns the result of that work, not the earlier completion.
func TestCompletionWaitCoversQueuedWork(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		queue func(*liveCompletionCase)
	}{
		{name: "message", queue: func(c *liveCompletionCase) { c.askX() }},
		{name: "resume", queue: func(c *liveCompletionCase) { c.submit(1, &op.ResumeCommand{}) }},
		{name: "schedule", queue: func(c *liveCompletionCase) { c.fireSchedule() }},
		{name: "subagent completed", queue: func(c *liveCompletionCase) { c.h.notifyParent(c.b, domain.SubagentNotificationKindCompleted) }},
		{name: "subagent ask", queue: func(c *liveCompletionCase) { c.h.notifyParent(c.b, domain.SubagentNotificationKindAsk) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newLiveCompletionCase(t, []scriptedModelStep{stepFinalText("handled")}, []scriptedModelStep{stepFinalText("new answer")})
			wake := c.holdWork(func() { tc.queue(c) })
			c.startWaiter()
			c.waitWaiterParked("queued work")
			wake()
			got := c.waitResult()
			answers := c.h.recordsOfType(c.b, domain.CommitTypeCompletedSuccess)
			if len(answers) != 2 || got.CommitIndex != answers[1].CommitIndex || got.CommitIndex <= c.old {
				t.Fatalf("wait returned %+v, want the answer after %d in %+v", got, c.old, answers)
			}
		})
	}
}

// Queued work that will not open a turn cannot produce another completion, so the wait takes the current one.
func TestCompletionWaitIgnoresQueuedWorkWithoutTurn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		queue func(*liveCompletionCase)
	}{
		{name: "progress note", queue: func(c *liveCompletionCase) { c.submit(1, &op.ProgressCommand{Text: "still waiting"}) }},
		{name: "settings", queue: func(c *liveCompletionCase) { c.submit(1, &op.ConfigCommand{Model: "mock-model"}) }},
		{name: "subagent created", queue: func(c *liveCompletionCase) { c.h.notifyParent(c.b, domain.SubagentNotificationKindCreated) }},
		{
			// The old turn recorded this input, but Redis lost the receipt and still holds the input.
			name: "recorded message",
			queue: func(c *liveCompletionCase) {
				rows := c.h.recordsOfType(c.b, domain.CommitTypeIndexEventSteer)
				if len(rows) != 1 {
					c.t.Fatalf("recorded messages = %+v", rows)
				}
				id := rows[0].SourceEventID
				c.h.dropRedis(c.key(), ":receipt:"+id)
				if _, err := c.h.turns.AdmitControl(c.t.Context(), c.key(), "", store.TurnControl{
					MessageID: id, ExpectedTurnClock: 1, Payload: `{"text":"recorded"}`,
				}); err != nil {
					c.t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newLiveCompletionCase(t, []scriptedModelStep{stepFinalText("handled")}, nil)
			c.holdWork(func() { tc.queue(c) })
			c.startWaiter()
			if got := c.readResult(); got.CommitIndex != c.old {
				t.Fatalf("wait returned %+v, want the completion at %d", got, c.old)
			}
		})
	}
}

// A follow-up admitted while the previous worker still owned an open turn has no completion of its own yet.
func TestCompletionWaitQueuedFollowUpBehindOpenTurnParks(t *testing.T) {
	t.Parallel()
	c := newLiveCompletionCase(t, []scriptedModelStep{stepFinalText("handled")}, nil)
	ctx, current := t.Context(), c.session(c.b)
	if err := c.h.env.PrimaryPools.Worker.WithinTenantTx(ctx, c.h.tenantID, nil, func(ctx context.Context, tx db.Tx) error {
		_, err := c.h.env.Store.BeginTurn(ctx, tx, store.BeginTurnParams{TenantID: c.h.tenantID, SessionID: current.ID, ExpectedTurnClock: &current.TurnClock})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	c.holdWork(func() {
		if _, err := c.h.turns.AdmitControl(ctx, c.key(), "", store.TurnControl{
			MessageID: uuid.NewV7().String(), ExpectedTurnClock: 1, Payload: `{"text":"follow up","predecessor":"owner"}`,
		}); err != nil {
			t.Fatal(err)
		}
	})
	c.startWaiter()
	c.waitWaiterParked("queued follow-up")
	c.expireWaiter()
}

// A resume opens its turn before it records the decision that resets the old completion.
func TestCompletionWaitSeesResumeBeforeDecision(t *testing.T) {
	t.Parallel()
	c := newLiveCompletionCase(t, []scriptedModelStep{stepFinalText("handled")}, []scriptedModelStep{stepFinalText("answer after resume")})
	wake := c.holdWork(func() { c.submit(1, &op.ResumeCommand{}) })
	policy := &pauseAfterCommit{TenantTransactor: c.h.runnerTx}
	c.h.runnerTx = policy
	c.restart()
	opened, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	policy.gate.Store(new(func() { close(opened); <-release }))
	wake()
	awaitBarrier(t, opened)
	if live := c.session(c.b); !live.TurnOpen || live.TurnClock != 2 || live.HeadCommitIndex != c.old {
		t.Fatalf("resume did not stop between opening and deciding: %+v", live)
	}
	c.startWaiter()
	c.waitWaiterParked("resume without a decision")
	unblock()
	if got := c.waitResult(); got.CommitIndex <= c.old || got.Outcome != domain.CompletionOutcomeSuccess {
		t.Fatalf("resume completion = %+v, want success after %d", got, c.old)
	}
}

// A worker can register the wait and die before it parks. Its successor registers again and must keep
// skipping the completion that the first registration excluded, even if the queue has moved on.
func TestCompletionWaitSurvivesTakeoverBeforePark(t *testing.T) {
	t.Parallel()
	c := newLiveCompletionCase(t, []scriptedModelStep{stepFinalText("handled")}, []scriptedModelStep{stepFinalText("new answer")})
	h, ctx := c.h, t.Context()
	wake := c.holdWork(func() { c.askX() })
	fault := &parkFailOnceScheduler{AwaitTimeoutScheduler: h.timeouts}
	dispatch := h.dispatch
	h.dispatch = ignoreWakeup
	h.startRunner(ctx, c.models, runner.WithAwaitSupport(h.bus, fault, h.timeouts.now), runner.WithAwaitAuthorizer(c.authorizer))
	c.startWaiter()

	first, state := h.waitState(c.a, "failed park", func(s domain.Session, st domain.AgentState) bool {
		return fault.failed.Load() && s.TurnOpen && len(st.PendingCalls) == 1
	})
	wait := domain.EventWaitKey{TenantID: h.tenantID, SessionID: first.ID, InstanceID: state.PendingCalls[0].InstanceID}
	if countWaitListeners(ctx, t, h.env.EventPool, wait) != 1 {
		t.Fatal("the failed park did not leave its listener")
	}
	key := store.TurnKey{TenantID: h.tenantID, SessionID: first.ID}
	if !pollUntil(10*time.Second, 20*time.Millisecond, func() bool {
		view, err := h.turns.Inspect(ctx, key)
		return err == nil && !view.Running
	}) {
		t.Fatal("the failed worker kept its lease")
	}

	h.dispatch = dispatch
	c.restart()
	if err := dispatch(ctx, domain.WakeupRequest{TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonHandoff}); err != nil {
		t.Fatal(err)
	}
	c.waitWaiterParked("takeover")
	if _, parked := h.waitClosed(c.a, "takeover", domain.StateStageAwaitPending); !slices.EqualFunc(state.PendingCalls, parked.PendingCalls, domain.PendingToolCall.Equal) {
		t.Fatalf("takeover changed the wait: %+v -> %+v", state.PendingCalls, parked.PendingCalls)
	}
	wake()
	if got := c.waitResult(); got.CommitIndex <= c.old {
		t.Fatalf("wait returned %+v, want a completion after %d", got, c.old)
	}
}

// LoadCompletionWatermarks publishes what it can for every target. An open one, wherever it sorts,
// neither rolls back nor hides the others.
func TestCompletionWatermarksReconcileEachTarget(t *testing.T) {
	t.Parallel()
	first := newCompletionFixture(t)
	targets, ids := make([]*completionFixture, 1, 3), make([]string, 0, 3)
	targets[0] = first
	for range 2 {
		f := *first
		f.session.ID = public.NewSessionID()
		f.tx(func(ctx context.Context, tx db.Tx) error {
			_, err := f.st.CreateSession(ctx, tx, store.CreateSessionParams{TenantID: f.session.TenantID, ID: f.session.ID})
			return err
		})
		f.begin()
		f.append(false, domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test"}, textMessage("hi"))
		targets = append(targets, &f)
	}
	slices.SortFunc(targets, func(a, b *completionFixture) int { return a.session.ID.UUID().Compare(b.session.ID.UUID()) })
	open, disabled := targets[1], first.st.WithCompletionIntentsEnabled(false)
	for _, f := range targets {
		params := store.AppendCommitGroupParams{CloseTurn: f != open, Commits: []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}}}
		f.write(disabled, params)
		ids = append(ids, mustCompletionEventID(t, f.session.ID).String())
	}
	load := func(st *store.Store) (eventbus.CompletionWatermarks, error) {
		return eventbus.LoadCompletionWatermarks(t.Context(), first.worker, st, first.session.TenantID, ids, nil)
	}

	if _, err := load(disabled); err == nil || errors.Is(err, store.ErrProjectionBehind) {
		t.Fatalf("a store that cannot publish asked for a retry: %v", err)
	}
	if _, err := load(first.st); !errors.Is(err, store.ErrProjectionBehind) {
		t.Fatalf("load with unpublished completions: %v, want ErrProjectionBehind", err)
	}
	open.requireDeferred(0)
	for _, f := range []*completionFixture{targets[0], targets[2]} {
		if got := f.baseline(); got.CompletionSeq != 1 || got.CompletionResetPending {
			t.Fatalf("closed target = %+v, want its completion published", got)
		}
	}
	// The closed targets are readable now, and only the open one still lags.
	want := eventbus.CompletionWatermarks{
		MinSeq: map[string]int64{ids[0]: 1, ids[2]: 1}, AfterSeq: map[string]int64{}, Lagging: map[string]public.SessionID{ids[1]: open.session.ID},
	}
	if marks, err := load(first.st); !errors.Is(err, store.ErrProjectionBehind) || !reflect.DeepEqual(marks, want) {
		t.Fatalf("watermarks beside an open target = (%+v, %v), want %+v", marks, err, want)
	}
	open.stop(open.st)
	want.MinSeq[ids[1]], want.Lagging = 1, map[string]public.SessionID{}
	if marks, err := load(first.st); err != nil || !reflect.DeepEqual(marks, want) {
		t.Fatalf("watermarks = (%+v, %v), want %+v", marks, err, want)
	}
}

// A waiter that starts after the follow-up must not bind the cancellation
// of the earlier answer. A waiter registered before the follow-up still can.
func TestCompletionWaitAfterFollowUpSurvivesStop(t *testing.T) {
	t.Parallel()
	first, entered, release := pausedOutput(t, stepFinalText("answer to X"))
	defer release()
	c := newLiveCompletionCase(t, []scriptedModelStep{stepFinalText("handled")}, []scriptedModelStep{first, stepFinalText("answer to Y")})
	c.askX()
	awaitBarrier(t, entered)
	before := c.session(c.b)
	message := c.h.submitUser(c.b, before.TurnClock, "question Y")
	c.startWaiter()
	c.h.waitState(c.a, "waiter on queued follow-up", func(_ domain.Session, st domain.AgentState) bool {
		return st.Stage == domain.StateStageAwaitPending && len(st.PendingCalls) == 1
	})
	ids := []string{c.address}
	queues, err := eventbus.InspectCompletionQueues(t.Context(), c.h.turns, c.h.tenantID, ids)
	if err != nil {
		t.Fatal(err)
	}
	marks, err := eventbus.LoadCompletionWatermarks(t.Context(), c.h.env.PrimaryPools.Worker, c.h.env.Store, c.h.tenantID, ids, queues)
	if !errors.Is(err, store.ErrProjectionBehind) || !marks.Blocked[c.address] {
		t.Fatalf("registration can bind the preceding turn: %+v, %v", marks, err)
	}
	target := op.TurnTarget{RevertClock: before.RevertClock, TurnClock: before.TurnClock}
	if err = c.h.operator.StopTurnTarget(c.h.customerCtx, c.h.tenantID, c.h.actorID, c.b, target, nil); err != nil {
		t.Fatal(err)
	}
	release()
	got := c.waitResult()
	if asked := c.commitOf(domain.CommitTypeIndexEventSteer, message); asked <= before.HeadCommitIndex || got.CommitIndex <= asked || got.Outcome != domain.CompletionOutcomeSuccess {
		t.Fatalf("completion %+v does not cover queued follow-up %d", got, asked)
	}
}

// The first target cannot publish an answer covering its follow-up while
// its model is paused. The waiter must finish before that model resumes.
func TestCompletionWaitUsesReadyTargetBesideQueuedFollowUp(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	models := newScriptedModelResolver()
	h := newTestAwaitHarness(t, models, nil, runner.WithAwaitAuthorizer(func(context.Context, uuid.UUID, public.SessionID, []eventbuspub.DynamicEventID) error {
		return nil
	}))
	waiter, busy, ready := uuid.NewV7().String(), uuid.NewV7().String(), uuid.NewV7().String()
	busyID := mustCompletionEventID(t, h.sessionID(busy)).String()
	readyID := mustCompletionEventID(t, h.sessionID(ready)).String()
	paused, entered, release := pausedOutput(t, stepFinalText("busy"))
	defer release()
	models.steps = []scriptedModelStep{
		stepFinalText("ready"), paused,
		stepAwaitCall("check", fmt.Sprintf(`{"events":[%q,%q],"timeout":60,"message":"watch"}`, busyID, readyID)),
		stepFinalText("handled"), stepFinalText("follow-up handled"),
	}
	h.submitUser(ready, 0, "answer now")
	h.waitClosed(ready, "ready answer", domain.StateStageCompletedSuccess)
	relay := eventbus.NewCompletionRelay(h.env.PrimaryPools.Worker, h.env.Store, h.bus, eventbus.RelayConfig{})
	if stats, err := relay.RelaySession(ctx, h.tenantID, h.sessionID(ready)); err != nil || stats.Acked != 1 {
		t.Fatalf("publish ready answer: %+v, %v", stats, err)
	}
	h.submitUser(busy, 0, "wait for a follow-up")
	awaitBarrier(t, entered)
	h.submitUser(busy, 1, "follow-up")
	ids := []string{busyID, readyID}
	queues, err := eventbus.InspectCompletionQueues(ctx, h.turns, h.tenantID, ids)
	if err != nil {
		t.Fatal(err)
	}
	marks, err := eventbus.ReadCompletionWatermarks(ctx, h.env.PrimaryPools.Worker, h.env.Store, h.tenantID, ids, queues)
	if err != nil || !marks.Blocked[busyID] || marks.Blocked[readyID] {
		t.Fatalf("expected only the first target blocked: %+v, %v", marks, err)
	}
	h.submitUser(waiter, 0, "observe both")
	got := h.settlement(waiter, "event_occurred")[0]
	if got.EventID != readyID || !slices.Equal(got.Events, ids) {
		t.Fatalf("waiter did not receive the ready answer: %+v", got)
	}
}

func TestCompletionWaitClosedTurnQueueGuards(t *testing.T) {
	t.Parallel()
	silentDelivery := func(c *liveCompletionCase) turncontrol.SystemDelivery {
		return turncontrol.NewSystemDeliverer(c.h.turns, ignoreWakeup)
	}
	readMarks := func(t *testing.T, c *liveCompletionCase) eventbus.CompletionWatermarks {
		t.Helper()
		ids := []string{c.address}
		queues, err := eventbus.InspectCompletionQueues(t.Context(), c.h.turns, c.h.tenantID, ids)
		if err != nil {
			t.Fatal(err)
		}
		marks, err := eventbus.ReadCompletionWatermarks(t.Context(), c.h.env.PrimaryPools.Worker, c.h.env.Store, c.h.tenantID, ids, queues)
		if err != nil {
			t.Fatal(err)
		}
		seq := c.session(c.b).CompletionSeq
		if seq <= 0 || marks.MinSeq[c.address] != seq || marks.AfterSeq[c.address] != seq {
			t.Fatalf("queued input must exclude the previous completion %d, got %+v", seq, marks)
		}
		return marks
	}

	queueBehindOwner := func(t *testing.T, c *liveCompletionCase) string {
		t.Helper()
		ownerID := uuid.NewV7().String()
		if _, err := c.h.turns.AdmitControl(t.Context(), c.key(), "", store.TurnControl{
			MessageID: ownerID, ExpectedTurnClock: 1, Payload: `{"text":"owner"}`,
		}); err != nil {
			t.Fatal(err)
		}
		lease, ok, err := c.h.turns.Acquire(t.Context(), c.key())
		if err != nil || !ok {
			t.Fatalf("acquire closed target: ok=%t err=%v", ok, err)
		}
		view, err := c.h.turns.Inspect(t.Context(), c.key())
		if err != nil || len(view.Pending) != 1 {
			t.Fatalf("inspect owner queue: %+v, %v", view, err)
		}
		if _, err = c.h.turns.AckAndInspect(t.Context(), lease, view.Pending[0], 1); err != nil {
			t.Fatal(err)
		}
		if _, err = c.h.turns.AdmitControl(t.Context(), c.key(), ownerID, store.TurnControl{
			MessageID: uuid.NewV7().String(), ExpectedTurnClock: 1, Payload: `{"text":"next"}`,
		}); err != nil {
			t.Fatal(err)
		}
		return ownerID
	}

	t.Run("stale owner blocks", func(t *testing.T) {
		c := newLiveCompletionCase(t, []scriptedModelStep{stepFinalText("handled")}, nil)
		queueBehindOwner(t, c)
		marks := readMarks(t, c)
		if !marks.Blocked[c.address] {
			t.Fatalf("stale owner on closed turn must block: %+v", marks)
		}
	})

	t.Run("non-starter head blocks", func(t *testing.T) {
		c := newLiveCompletionCase(t, []scriptedModelStep{stepFinalText("handled")}, nil)
		cmd := turncontrol.Command{Kind: turncontrol.CommandCompact, Resume: new(false)}
		raw, err := json.Marshal(turncontrol.Input{Command: &cmd})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = c.h.turns.AdmitControl(t.Context(), c.key(), "", store.TurnControl{
			MessageID: uuid.NewV7().String(), ExpectedTurnClock: 1, Payload: string(raw),
		}); err != nil {
			t.Fatal(err)
		}
		if err = silentDelivery(c).DeliverScheduleDelivery(t.Context(), c.key(), turncontrol.ScheduleDeliveryControl{
			ScheduleID: uuid.NewV7(), FireSeq: 1,
		}); err != nil {
			t.Fatal(err)
		}
		marks := readMarks(t, c)
		if !marks.Blocked[c.address] {
			t.Fatalf("compact ahead of schedule must block: %+v", marks)
		}
	})

	t.Run("cancel targeting client head allows registration", func(t *testing.T) {
		c := newLiveCompletionCase(t, []scriptedModelStep{stepFinalText("handled")}, nil)
		msgID := uuid.NewV7().String()
		if _, err := c.h.turns.AdmitControl(t.Context(), c.key(), "", store.TurnControl{
			MessageID: msgID, ExpectedTurnClock: 1, Payload: `{"text":"next"}`,
		}); err != nil {
			t.Fatal(err)
		}
		// A turn-scoped cancellation cannot jump ahead of a client entry.
		sess := c.session(c.b)
		if err := c.h.turns.CancelTurn(t.Context(), c.key(), store.TurnTarget{RevertClock: sess.RevertClock, TurnClock: sess.TurnClock}, store.TurnCancelAuth{
			TurnOpen: false, OriginTurnClock: sess.TurnClock, CurrentTurnClock: sess.TurnClock,
		}, "stop-nonhead", domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); !errors.Is(err, store.ErrTurnConflict) {
			t.Fatalf("turn cancellation ahead of client entry: %v, want conflict", err)
		}
		if err := c.h.turns.Cancel(t.Context(), c.key(), msgID, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
			t.Fatal(err)
		}
		view, err := c.h.turns.Inspect(t.Context(), c.key())
		if err != nil || !turncontrol.CancelTargetsQueuedHead(view.Cancel, view.Pending) {
			t.Fatalf("expected cancellation targeting client head: %+v, %v", view, err)
		}
		marks := readMarks(t, c)
		if marks.Blocked[c.address] {
			t.Fatalf("client head cancellation should allow registration with AfterSeq: %+v", marks)
		}
	})

	t.Run("non-head cancel blocks", func(t *testing.T) {
		c := newLiveCompletionCase(t, []scriptedModelStep{stepFinalText("handled")}, nil)
		ownerID := queueBehindOwner(t, c)
		if err := c.h.turns.Cancel(t.Context(), c.key(), ownerID, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
			t.Fatal(err)
		}
		view, err := c.h.turns.Inspect(t.Context(), c.key())
		if err != nil || len(view.Pending) != 1 || view.Cancel == nil || view.Cancel.TargetMessageID != ownerID ||
			turncontrol.CancelTargetsQueuedHead(view.Cancel, view.Pending) {
			t.Fatalf("expected a stop on the owner with a different input queued: %+v, %v", view, err)
		}
		marks := readMarks(t, c)
		if !marks.Blocked[c.address] {
			t.Fatalf("non-head cancel on closed turn must block: %+v", marks)
		}
	})

	t.Run("system head does not inherit cancel", func(t *testing.T) {
		c := newLiveCompletionCase(t, []scriptedModelStep{stepFinalText("handled")}, nil)
		if err := silentDelivery(c).DeliverScheduleDelivery(t.Context(), c.key(), turncontrol.ScheduleDeliveryControl{
			ScheduleID: uuid.NewV7(), FireSeq: 1,
		}); err != nil {
			t.Fatal(err)
		}
		sess := c.session(c.b)
		if err := c.h.turns.CancelTurn(t.Context(), c.key(), store.TurnTarget{RevertClock: sess.RevertClock, TurnClock: sess.TurnClock}, store.TurnCancelAuth{
			TurnOpen: false, OriginTurnClock: sess.TurnClock, CurrentTurnClock: sess.TurnClock,
		}, "stop-system-head", domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
			t.Fatal(err)
		}
		marks := readMarks(t, c)
		if !marks.Blocked[c.address] {
			t.Fatalf("system head with cancellation must block: %+v", marks)
		}
	})
}

func TestCompletionWaitParkedAwaitBlocksSystemStarterUntilProcessed(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	waiterConv, targetConv := uuid.NewV7().String(), uuid.NewV7().String()
	scheduleStep, entered, release := pausedOutput(t, stepFinalText("schedule answer"))
	defer release()
	var (
		h           *testAwaitHarness
		targetID    public.SessionID
		waiterID    public.SessionID
		targetAddr  string
		waiterSteps *scriptedModelResolver
		targetSteps *scriptedModelResolver
	)
	route := func(ctx context.Context, req llm.StreamRequest, emit func(llm.StreamEvent) error) (llm.StreamResult, error) {
		if strings.Contains(liveModelInput(req), "WAITER_OBSERVE") {
			return waiterSteps.Stream(ctx, req, emit)
		}
		return targetSteps.Stream(ctx, req, emit)
	}
	models := newScriptedModelResolver(route, route, route, route)
	h = newTestAwaitHarness(t, models, nil, runner.WithAwaitAuthorizer(func(_ context.Context, tenant uuid.UUID, from public.SessionID, events []eventbuspub.DynamicEventID) error {
		if tenant == h.tenantID && from == waiterID && len(events) == 1 && events[0].String() == targetAddr {
			return nil
		}
		return domain.DefaultAuthorizeAwaitEvents(from, events)
	}))
	targetID, waiterID = h.sessionID(targetConv), h.sessionID(waiterConv)
	targetAddr = mustCompletionEventID(t, targetID).String()
	waiterSteps = newScriptedModelResolver(
		stepAwaitCall("watch", fmt.Sprintf(`{"events":[%q],"timeout":60,"message":"watch"}`, targetAddr)),
		stepFinalText("observed"),
	)
	targetSteps = newScriptedModelResolver(
		stepAwaitCall("park", `{"timeout":60,"message":"park"}`),
		scheduleStep,
	)
	relay := eventbus.NewCompletionRelay(h.env.PrimaryPools.Worker, h.env.Store, h.bus, eventbus.RelayConfig{})
	delivery := eventbus.NewDeliveryWorker(h.env.EventPool, nil, h.delivery,
		eventbus.NewPrimaryWaitChecker(h.env.PrimaryPools.Worker, h.env.Store), eventbus.DeliveryWorkerConfig{})
	var pump sync.WaitGroup
	pump.Go(func() {
		var listeners sweep.Cursor[store.EventListenerCursor]
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				_, _ = relay.RelaySession(ctx, h.tenantID, targetID)
				_, _ = delivery.SweepListeners(ctx, &listeners)
			}
		}
	})
	t.Cleanup(pump.Wait)

	h.submitUser(targetConv, 0, "park")
	parked, _ := h.waitClosed(targetConv, "parked target", domain.StateStageAwaitPending)
	h.waitRedisIdle(targetConv, "parked target")
	scheduleID := uuid.NewV7()
	conn := h.env.PrimaryDB.OpenSuperuser(t)
	if _, err := conn.Exec(ctx, `INSERT INTO public.agent_session_schedule_deliveries
		(tenant_id, agent_session_id, schedule_id, fire_seq, target_revert_clock, due_at, description, message)
		VALUES ($1, $2, $3, 1, 0, now(), 'schedule', 'scheduled prompt')`, h.tenantID, targetID.UUID(), scheduleID); err != nil {
		t.Fatal(err)
	}
	if err := turncontrol.NewSystemDeliverer(h.turns, ignoreWakeup).DeliverScheduleDelivery(ctx, store.TurnKey{
		TenantID: h.tenantID, SessionID: targetID,
	}, turncontrol.ScheduleDeliveryControl{ScheduleID: scheduleID, FireSeq: 1}); err != nil {
		t.Fatal(err)
	}
	queues, err := eventbus.InspectCompletionQueues(ctx, h.turns, h.tenantID, []string{targetAddr})
	if err != nil {
		t.Fatal(err)
	}
	marks, err := eventbus.ReadCompletionWatermarks(ctx, h.env.PrimaryPools.Worker, h.env.Store, h.tenantID, []string{targetAddr}, queues)
	if err != nil || !marks.Blocked[targetAddr] {
		t.Fatalf("system starter behind parked await must block: %+v, %v", marks, err)
	}

	h.submitUser(waiterConv, 0, "WAITER_OBSERVE")
	waiterSession, waiterState := h.waitState(waiterConv, "waiter observing parked target", func(_ domain.Session, st domain.AgentState) bool {
		return st.Stage == domain.StateStageAwaitPending && len(st.PendingCalls) == 1
	})
	waitKey := domain.EventWaitKey{TenantID: h.tenantID, SessionID: waiterSession.ID, InstanceID: waiterState.PendingCalls[0].InstanceID}
	if countWaitListeners(ctx, t, h.env.EventPool, waitKey) != 0 {
		t.Fatal("waiter registered before stop and schedule resolved")
	}

	if err = h.operator.StopTurnTarget(h.customerCtx, h.tenantID, h.actorID, targetConv, op.TurnTarget{
		RevertClock: parked.RevertClock, TurnClock: parked.TurnClock,
	}, nil); err != nil {
		t.Fatal(err)
	}
	awaitBarrier(t, entered)
	failures := h.recordsOfType(targetConv, domain.CommitTypeCompletedFailure)
	if len(failures) != 1 {
		t.Fatalf("expected one stop failure commit, got %+v", failures)
	}
	release()

	var got domain.CompletionImmutableResult
	if err = json.Unmarshal(h.settlement(waiterConv, "event_occurred")[0].Payload, &got); err != nil {
		t.Fatal(err)
	}
	if got.Outcome != domain.CompletionOutcomeSuccess || got.CommitIndex <= failures[0].CommitIndex {
		t.Fatalf("waiter bound stop completion instead of schedule completion: got=%+v stop=%+v", got, failures[0])
	}
}

func TestPartialResolutionKeepsBoundResultAndAwaitTimeoutBehavior(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	models := newScriptedModelResolver()
	h := newTestAwaitHarness(t, models, nil)
	now := time.Now().UTC().Truncate(time.Microsecond)
	waiter := public.NewSessionID()
	createTarget := func() public.SessionID {
		sid := public.NewSessionID()
		if err := h.env.PrimaryPools.Worker.WithinTenantTx(ctx, h.tenantID, nil, func(c context.Context, tx db.Tx) error {
			_, err := h.env.Store.CreateSession(c, tx, store.CreateSessionParams{TenantID: h.tenantID, ID: sid})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return sid
	}
	laggingID, readyID := createTarget(), createTarget()
	laggingAddr := mustCompletionEventID(t, laggingID).String()
	readyAddr := mustCompletionEventID(t, readyID).String()

	// Record an open turn with a deferred completion so laggingID stays lagging.
	if err := h.env.PrimaryPools.Worker.WithinTenantTx(ctx, h.tenantID, nil, func(c context.Context, tx db.Tx) error {
		st := h.env.Store.WithCompletionIntentsEnabled(true)
		sess, err := st.BeginTurn(c, tx, store.BeginTurnParams{TenantID: h.tenantID, SessionID: laggingID})
		if err != nil {
			return err
		}
		res, err := st.AppendCommitGroup(c, tx, store.AppendCommitGroupParams{
			TenantID: h.tenantID, SessionID: laggingID, Fence: sess.Fence(), CloseTurn: false,
			Commits: []store.CommitInput{
				{Payload: domain.LlmSettingsSnapshotPayload{ProviderID: h.providerID, Protocol: llm.ProtocolResponses, Model: "mock-model"}},
				{Payload: textMessage("open")},
			},
		})
		if err != nil {
			return err
		}
		sess.HeadCommitIndex = res.CommitIndex
		_, err = st.AppendCommitGroup(c, tx, store.AppendCommitGroupParams{
			TenantID: h.tenantID, SessionID: laggingID, Fence: sess.Fence(), CloseTurn: false,
			Commits: []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	t.Run("bound result beats deferred and lagging markers", func(t *testing.T) {
		boundTarget := createTarget()
		boundAddr := mustCompletionEventID(t, boundTarget).String()
		localWait := domain.EventWaitKey{TenantID: h.tenantID, SessionID: waiter, InstanceID: "bound-over-lag"}
		if _, err := h.bus.RegisterAndRead(ctx, eventbus.RegisterAndReadRequest{
			Wait: localWait, EventIDs: []string{boundAddr, laggingAddr}, TimeoutAt: now.Add(time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.bus.OccurCompletion(ctx, eventbus.OccurCompletionRequest{
			TenantID: h.tenantID, SessionID: boundTarget, Seq: 1,
			SourceEventID: "src-bound", Payload: []byte(`{"outcome":"success"}`),
		}); err != nil {
			t.Fatal(err)
		}
		res, err := h.bus.InspectForTimeout(ctx, eventbus.InspectForTimeoutRequest{
			Wait: localWait, EventIDs: []string{boundAddr, laggingAddr},
			AllowPartial: true, RequireListeners: true,
			DeferredCompletions: map[string]bool{boundAddr: true, laggingAddr: true},
			CompletionMinSeq:    map[string]int64{boundAddr: 99, laggingAddr: 99},
		})
		if err != nil || !res.Occurred || res.Unconfirmed || res.Event == nil || res.Event.EventID != boundAddr || res.Event.CompletionSourceID != "src-bound" {
			t.Fatalf("bound result must not be masked by deferred or lagging targets: %+v, %v", res, err)
		}
	})

	parkWait := func(instance string, events []string) (domain.Session, domain.PendingToolCall) {
		t.Helper()
		sid := public.NewSessionID()
		argsJSON, err := json.Marshal(struct {
			Events  []string `json:"events"`
			Message string   `json:"message"`
			Timeout int64    `json:"timeout"`
		}{Events: events, Message: "watch", Timeout: 1})
		if err != nil {
			t.Fatal(err)
		}
		meta, err := domain.EncodeAwaitMeta(domain.AwaitMeta{EventIDs: events, Message: "watch"})
		if err != nil {
			t.Fatal(err)
		}
		due := now.Add(-time.Second)
		call := domain.PendingToolCall{
			Kind: domain.PendingCallKindAwaitEvent, InstanceID: instance,
			CallID: "call_" + instance, Name: domain.AwaitEventToolName,
			Arguments: argsJSON, TimeoutAt: &due, AwaitMeta: meta,
		}
		seedStoppedTurn(ctx, t, h.env.PrimaryPools.Worker, h.env.Store, h.tenantID, sid, due.Add(-time.Second), "mock-model", "wait",
			store.CommitInput{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}})
		if _, err = h.bus.RegisterAndRead(ctx, eventbus.RegisterAndReadRequest{
			Wait: domain.EventWaitKey{TenantID: h.tenantID, SessionID: sid, InstanceID: instance}, EventIDs: events, TimeoutAt: due,
		}); err != nil {
			t.Fatal(err)
		}
		return domain.Session{TenantID: h.tenantID, ID: sid}, call
	}

	if _, err := h.bus.OccurCompletion(ctx, eventbus.OccurCompletionRequest{
		TenantID: h.tenantID, SessionID: readyID, Seq: 1,
		SourceEventID: "src-ready", Payload: []byte(`{"outcome":"success"}`),
	}); err != nil {
		t.Fatal(err)
	}
	unreadyID := createTarget()
	unreadyAddr := mustCompletionEventID(t, unreadyID).String()

	t.Run("await timeout delivers ready sibling beside lagging target", func(t *testing.T) {
		parked, call := parkWait("timeout-ready", []string{laggingAddr, readyAddr})
		localTurns := store.NewTurnStore(h.redis)
		delivery := turncontrol.NewSystemDeliverer(localTurns, ignoreWakeup)
		if err := h.riverTimeout(parked, call, delivery); err != nil {
			t.Fatalf("expected EventReady delivery instead of error: %v", err)
		}
		requireReady(t, localTurns, domain.EventWaitKey{TenantID: h.tenantID, SessionID: parked.ID, InstanceID: call.InstanceID},
			turncontrol.EventReadyControl{InstanceID: call.InstanceID, EventID: readyAddr, CompletionSourceID: "src-ready"})
	})

	t.Run("await timeout defers without fake timeout when lagging and sibling not ready", func(t *testing.T) {
		parked, call := parkWait("timeout-unready", []string{laggingAddr, unreadyAddr})
		localTurns := store.NewTurnStore(h.redis)
		delivery := turncontrol.NewSystemDeliverer(localTurns, ignoreWakeup)
		err := h.riverTimeout(parked, call, delivery)
		if !errors.Is(err, store.ErrProjectionBehind) {
			t.Fatalf("expected ErrProjectionBehind, got %v", err)
		}
		snap, inspectErr := localTurns.Inspect(t.Context(), store.TurnKey{TenantID: h.tenantID, SessionID: parked.ID})
		if inspectErr != nil || len(snap.Pending) != 0 {
			t.Fatalf("must not deliver AwaitTimeout while lagging: %+v, %v", snap, inspectErr)
		}
	})
}
