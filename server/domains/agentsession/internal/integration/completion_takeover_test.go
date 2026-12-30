package integration_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sweep"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/watchdog"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// liveCompletionCase parks a waiter in session a on the next completion of
// session b while the relay runs, so it observes the first one published.
type liveCompletionCase struct {
	t          *testing.T
	h          *testAwaitHarness
	a, b       string
	address    string
	old        int64
	models     *scriptedModelResolver
	authorizer runner.AwaitAuthorizer
}

func drainCompletionIntents(t *testing.T, worker *db.Pool, st *store.Store, tenant uuid.UUID, session public.SessionID) ([]domain.CompletionOperation, domain.CompletionImmutableResult) {
	t.Helper()
	var ops []domain.CompletionOperation
	var last domain.CompletionImmutableResult
	if err := worker.WithinTenantTx(t.Context(), tenant, nil, func(ctx context.Context, tx db.Tx) error {
		for {
			intent, found, err := st.GetEarliestCompletionIntent(ctx, tx, tenant, session)
			if err != nil || !found {
				return err
			}
			ops = append(ops, intent.Operation)
			if intent.Operation == domain.CompletionOpComplete {
				last = domain.CompletionImmutableResult{}
				if err = json.Unmarshal(intent.ImmutableResult, &last); err != nil {
					return err
				}
			}
			if _, err = st.AckCompletionIntent(ctx, tx, tenant, session, intent.Seq); err != nil {
				return err
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	return ops, last
}

func liveModelInput(req llm.StreamRequest) string {
	raw, _ := json.Marshal(req.Input)
	return string(raw)
}

func newLiveCompletionCase(t *testing.T, waiterSteps, targetSteps []scriptedModelStep) *liveCompletionCase {
	t.Helper()
	ctx := t.Context()
	h := newTestAwaitHarness(t, newScriptedModelResolver(stepFinalText("old")), nil)
	c := &liveCompletionCase{t: t, h: h, a: uuid.NewV7().String(), b: uuid.NewV7().String()}
	c.address = mustCompletionEventID(t, h.sessionID(c.b)).String()
	h.submitUser(c.b, 0, "old question")
	closed, _ := h.waitClosed(c.b, "old answer", domain.StateStageCompletedSuccess)
	h.waitRedisIdle(c.b, "old answer")
	c.old = closed.HeadCommitIndex

	relay := eventbus.NewCompletionRelay(h.env.PrimaryPools.Worker, h.env.Store, h.bus, eventbus.RelayConfig{})
	if stats, err := relay.RelaySession(ctx, h.tenantID, h.sessionID(c.b)); err != nil || stats.Acked != 1 {
		t.Fatalf("relay the old answer: %+v, %v", stats, err)
	}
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
				_, _ = relay.RelaySession(ctx, h.tenantID, h.sessionID(c.b))
				_, _ = delivery.SweepListeners(ctx, &listeners)
			}
		}
	})
	t.Cleanup(pump.Wait)

	// Both sessions share the resolver. Route each request by its history.
	waiterSteps = append([]scriptedModelStep{stepAwaitCall("check", fmt.Sprintf(`{"events":[%q],"timeout":60,"message":"watch"}`, c.address))}, waiterSteps...)
	scripts := map[bool]*scriptedModelResolver{true: newScriptedModelResolver(waiterSteps...), false: newScriptedModelResolver(targetSteps...)}
	route := func(ctx context.Context, req llm.StreamRequest, emit func(llm.StreamEvent) error) (llm.StreamResult, error) {
		return scripts[strings.Contains(liveModelInput(req), "WAITER_OBSERVE")].Stream(ctx, req, emit)
	}
	c.models = newScriptedModelResolver(slices.Repeat([]scriptedModelStep{route}, len(waiterSteps)+len(targetSteps))...)
	c.authorizer = func(_ context.Context, tenant uuid.UUID, from public.SessionID, events []eventbuspub.DynamicEventID) error {
		if tenant == h.tenantID && from == h.sessionID(c.a) && len(events) == 1 && events[0].String() == c.address {
			return nil
		}
		return domain.DefaultAuthorizeAwaitEvents(from, events)
	}
	c.restart()
	return c
}

func (c *liveCompletionCase) restart() {
	c.t.Helper()
	c.h.startRunnerWithTestClock(c.t.Context(), c.models, runner.WithAwaitAuthorizer(c.authorizer))
}

func (c *liveCompletionCase) key() store.TurnKey {
	return store.TurnKey{TenantID: c.h.tenantID, SessionID: c.h.sessionID(c.b)}
}

func (c *liveCompletionCase) startWaiter() {
	c.t.Helper()
	c.h.submitUser(c.a, 0, "WAITER_OBSERVE")
}

func (c *liveCompletionCase) waitWaiterParked(desc string) {
	c.t.Helper()
	parked, state := c.h.waitClosed(c.a, desc, domain.StateStageAwaitPending)
	c.h.waitRedisIdle(c.a, desc)
	if len(c.h.listCompletedTools(c.a)) != 0 {
		c.t.Fatalf("%s: wait settled early", desc)
	}
	wait := domain.EventWaitKey{TenantID: c.h.tenantID, SessionID: parked.ID, InstanceID: state.PendingCalls[0].InstanceID}
	if countWaitListeners(c.t.Context(), c.t, c.h.env.EventPool, wait) != 1 {
		c.t.Fatalf("%s: wait did not register a listener", desc)
	}
	if _, occurred := fetchListenerMeta(c.t.Context(), c.t, c.h.env.EventPool, wait, c.address); occurred != nil {
		c.t.Fatalf("%s: listener bound before the next completion", desc)
	}
}

func (c *liveCompletionCase) readResult() domain.CompletionImmutableResult {
	c.t.Helper()
	var got domain.CompletionImmutableResult
	if err := json.Unmarshal(c.h.settlement(c.a, "event_occurred")[0].Payload, &got); err != nil {
		c.t.Fatal(err)
	}
	return got
}

func (c *liveCompletionCase) waitResult() domain.CompletionImmutableResult {
	c.t.Helper()
	got := c.readResult()
	if got.CommitIndex <= c.old {
		c.t.Fatalf("waiter observed %+v, want a completion after commit %d", got, c.old)
	}
	return got
}

func (c *liveCompletionCase) session(conv string) domain.Session {
	c.t.Helper()
	var session domain.Session
	if err := c.h.env.PrimaryPools.Worker.WithinTenantRead(c.t.Context(), c.h.tenantID, func(ctx context.Context, r db.Reader) error {
		var err error
		session, err = c.h.env.Store.GetSession(ctx, r, c.h.tenantID, c.h.sessionID(conv))
		return err
	}); err != nil {
		c.t.Fatal(err)
	}
	return session
}

func (c *liveCompletionCase) submit(clock int64, action op.Command) string {
	c.t.Helper()
	id := uuid.NewV7().String()
	if _, err := c.h.operator.SubmitControl(c.h.customerCtx, op.Submission{
		TenantID: c.h.tenantID, ActorID: c.h.actorID, ConversationID: c.b, MessageID: id, ExpectedTurnClock: clock, Action: action,
	}); err != nil {
		c.t.Fatal(err)
	}
	return id
}

func (c *liveCompletionCase) cancelQueued(id string) {
	c.t.Helper()
	if removed, err := c.h.operator.CancelPendingInput(c.h.customerCtx, c.h.tenantID, c.h.actorID, c.b, id); err != nil || !removed {
		c.t.Fatalf("cancel queued input = (%t, %v)", removed, err)
	}
}

func (c *liveCompletionCase) forgetOwner() {
	c.t.Helper()
	c.h.dropRedis(c.key(), "")
}

func (c *liveCompletionCase) askX() {
	c.t.Helper()
	c.h.submitUser(c.b, 1, "question X")
}

func (c *liveCompletionCase) fireSchedule() {
	c.t.Helper()
	c.h.fireSchedule(c.b)
}

func (h *testAwaitHarness) fireSchedule(conv string) {
	h.t.Helper()
	ctx := h.t.Context()
	conn := h.env.PrimaryDB.OpenSuperuser(h.t)
	id, key := uuid.NewV7(), store.TurnKey{TenantID: h.tenantID, SessionID: h.sessionID(conv)}
	if _, err := conn.Exec(ctx, `INSERT INTO public.agent_session_schedule_deliveries
		(tenant_id, agent_session_id, schedule_id, fire_seq, target_revert_clock, due_at, description, message)
		VALUES ($1, $2, $3, 1, 0, now(), 'schedule', 'scheduled prompt')`, key.TenantID, key.SessionID.UUID(), id); err != nil {
		h.t.Fatal(err)
	}
	if err := h.delivery.DeliverScheduleDelivery(ctx, key, turncontrol.ScheduleDeliveryControl{ScheduleID: id, FireSeq: 1}); err != nil {
		h.t.Fatal(err)
	}
}

func (c *liveCompletionCase) commitOf(kind domain.CommitType, source string) int64 {
	c.t.Helper()
	for _, row := range c.h.recordsOfType(c.b, kind) {
		if row.SourceEventID == source {
			return row.CommitIndex
		}
	}
	c.t.Fatalf("missing %s commit from %q", kind, source)
	return 0
}

// Work queued behind a running answer decides which result the next completion carries.
func TestCompletionCoversQueuedWork(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		queue func(*liveCompletionCase, domain.Session) string
		// covers reports the input or note that the published result must follow.
		covers func(*liveCompletionCase, string) int64
		failed bool
	}{
		{
			name: "follow-up",
			queue: func(c *liveCompletionCase, s domain.Session) string {
				return c.h.submitUser(c.b, s.TurnClock, "question Y")
			},
			covers: func(c *liveCompletionCase, id string) int64 { return c.commitOf(domain.CommitTypeIndexEventSteer, id) },
		},
		{
			name: "cancelled follow-up",
			queue: func(c *liveCompletionCase, s domain.Session) string {
				id := c.h.submitUser(c.b, s.TurnClock, "question Y")
				c.cancelQueued(id)
				return id
			},
		},
		{
			name: "malformed follow-up",
			queue: func(c *liveCompletionCase, s domain.Session) string {
				view, err := c.h.turns.Inspect(c.t.Context(), c.key())
				if err != nil {
					c.t.Fatal(err)
				}
				bad := store.TurnControl{MessageID: uuid.NewV7().String(), ExpectedTurnClock: s.TurnClock, Payload: `{"text":`}
				if _, err = c.h.turns.AdmitControl(c.t.Context(), c.key(), view.MessageID, bad); err != nil {
					c.t.Fatal(err)
				}
				return bad.MessageID
			},
		},
		{
			name: "settings",
			queue: func(c *liveCompletionCase, s domain.Session) string {
				return c.submit(s.TurnClock, &op.ConfigCommand{Model: "mock-model"})
			},
		},
		{
			name: "progress note",
			queue: func(c *liveCompletionCase, s domain.Session) string {
				return c.submit(s.TurnClock, &op.ProgressCommand{Text: "still working"})
			},
		},
		{
			name: "stopped before a follow-up",
			queue: func(c *liveCompletionCase, s domain.Session) string {
				id := c.h.submitUser(c.b, s.TurnClock, "question Y")
				target := op.TurnTarget{RevertClock: s.RevertClock, TurnClock: s.TurnClock}
				if err := c.h.operator.StopTurnTarget(c.h.customerCtx, c.h.tenantID, c.h.actorID, c.b, target, nil); err != nil {
					c.t.Fatal(err)
				}
				return id
			},
			failed: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, entered, release := pausedOutput(t, stepFinalText("answer to X"))
			c := newLiveCompletionCase(t, []scriptedModelStep{stepFinalText("handled")}, []scriptedModelStep{first, stepFinalText("answer to Y")})
			c.askX()
			awaitBarrier(t, entered)
			c.startWaiter()
			c.waitWaiterParked("running answer")
			id := tc.queue(c, c.session(c.b))
			release()

			got := c.waitResult()
			if tc.failed {
				if failures := c.h.recordsOfType(c.b, domain.CommitTypeCompletedFailure); len(failures) != 1 ||
					got.CommitIndex != failures[0].CommitIndex || got.Outcome != domain.CompletionOutcomeFailure {
					t.Fatalf("published %+v, want the stopped turn in %+v", got, failures)
				}
				return
			}
			closed, _ := c.h.waitClosed(c.b, "answered", domain.StateStageCompletedSuccess)
			c.h.waitRedisIdle(c.b, "answered")
			answers := c.h.recordsOfType(c.b, domain.CommitTypeCompletedSuccess)
			if last := answers[len(answers)-1].CommitIndex; got.CommitIndex != last || got.Outcome != domain.CompletionOutcomeSuccess {
				t.Fatalf("published %+v, want the final answer at %d", got, last)
			}
			if tc.covers != nil && tc.covers(c, id) >= got.CommitIndex {
				t.Fatalf("published answer %d precedes the queued input", got.CommitIndex)
			}
			if closed.CompletionResetPending {
				t.Fatalf("closed turn still owes a completion: %+v", closed)
			}
		})
	}
}

// loseDeferredOwner stops the worker right after it commits an answer that
// queued work keeps from closing the turn, and expires its lease.
func (c *liveCompletionCase) loseDeferredOwner(start func(), queue func(domain.Session), entered <-chan struct{}, release func()) domain.Session {
	c.t.Helper()
	policy := &pauseAfterCommit{TenantTransactor: c.h.runnerTx}
	c.h.runnerTx = policy
	c.restart()
	start()
	awaitBarrier(c.t, entered)
	c.startWaiter()
	c.waitWaiterParked("running answer")
	queue(c.session(c.b))
	committed, resume := pauseRunnerCommit(policy)
	defer resume()
	release()
	awaitBarrier(c.t, committed)
	deferred := c.session(c.b)
	if !deferred.TurnOpen || !deferred.CompletionResetPending {
		c.t.Fatalf("answer behind queued work was not deferred: %+v", deferred)
	}
	c.h.dropRedis(c.key(), ":lease")
	return deferred
}

func (c *liveCompletionCase) takeOver() {
	c.t.Helper()
	c.restart()
	if err := c.h.dispatch(c.t.Context(), domain.WakeupRequest{TenantID: c.h.tenantID, SessionID: c.h.sessionID(c.b), Reason: domain.WakeupReasonHandoff}); err != nil {
		c.t.Fatal(err)
	}
}

func TestDeferredCompletionTakeover(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) (*liveCompletionCase, <-chan struct{}, func()) {
		t.Helper()
		first, entered, release := pausedOutput(t, stepFinalText("answer to X"))
		return newLiveCompletionCase(t, []scriptedModelStep{stepFinalText("handled")}, []scriptedModelStep{first, stepFinalText("answer to Y")}), entered, release
	}

	for _, tc := range []struct {
		name   string
		start  func(*liveCompletionCase)
		system bool
	}{
		{"customer", (*liveCompletionCase).askX, false},
		{"system", (*liveCompletionCase).fireSchedule, true},
	} {
		t.Run("follow-up continues the "+tc.name+" turn", func(t *testing.T) {
			c, entered, release := setup(t)
			var id string
			deferred := c.loseDeferredOwner(func() { tc.start(c) }, func(s domain.Session) { id = c.h.submitUser(c.b, s.TurnClock, "question Y") }, entered, release)
			if (deferred.SystemOriginTurnClock != nil) != tc.system {
				t.Fatalf("unexpected owner of the deferred turn: %+v", deferred)
			}
			c.takeOver()
			got := c.waitResult()
			closed, _ := c.h.waitClosed(c.b, "follow-up answered", domain.StateStageCompletedSuccess)
			if asked := c.commitOf(domain.CommitTypeIndexEventSteer, id); asked <= deferred.HeadCommitIndex || got.CommitIndex <= asked || got.CommitIndex != closed.HeadCommitIndex {
				t.Fatalf("published %+v for input %d, want the answer at head %d", got, asked, closed.HeadCommitIndex)
			}
		})
	}

	receipt := func(c *liveCompletionCase, id string) {
		c.t.Helper()
		if page, err := c.h.turns.Read(c.t.Context(), c.key(), id, ""); err != nil || page.Result == nil || page.Result.Code != "" {
			c.t.Fatalf("queued command receipt = %+v, %v", page.Result, err)
		}
	}
	for _, tc := range []struct {
		name  string
		queue func(*liveCompletionCase, domain.Session) string
		check func(*liveCompletionCase, domain.Session, string)
	}{
		{
			name: "settings",
			queue: func(c *liveCompletionCase, s domain.Session) string {
				return c.submit(s.TurnClock, &op.ConfigCommand{Model: "mock-model"})
			},
			check: func(c *liveCompletionCase, deferred domain.Session, id string) {
				receipt(c, id)
				if rows := c.h.recordsOfType(c.b, domain.CommitTypeSnapshotLlmSettings); rows[len(rows)-1].CommitIndex <= deferred.HeadCommitIndex {
					c.t.Fatalf("queued settings were not applied: %+v", rows)
				}
			},
		},
		{
			name: "resume",
			queue: func(c *liveCompletionCase, s domain.Session) string {
				return c.submit(s.TurnClock, &op.ResumeCommand{})
			},
			check: func(c *liveCompletionCase, _ domain.Session, id string) {
				receipt(c, id)
				if resumed := c.h.recordsOfType(c.b, domain.CommitTypeResume); len(resumed) != 1 {
					c.t.Fatalf("resumes = %+v, want one", resumed)
				}
			},
		},
		{
			name: "schedule",
			queue: func(c *liveCompletionCase, _ domain.Session) string {
				c.fireSchedule()
				return ""
			},
			check: func(c *liveCompletionCase, deferred domain.Session, _ string) {
				fired := c.h.recordsOfType(c.b, domain.CommitTypeIndexEventSteerSchedule)
				if len(fired) == 0 || fired[len(fired)-1].CommitIndex <= deferred.HeadCommitIndex {
					c.t.Fatalf("queued schedule was not delivered: %+v", fired)
				}
			},
		},
	} {
		for _, owner := range []struct {
			name  string
			start func(*liveCompletionCase)
			lose  func(*liveCompletionCase)
		}{
			{"customer turn", (*liveCompletionCase).askX, func(*liveCompletionCase) {}},
			{"forgotten customer turn", (*liveCompletionCase).askX, (*liveCompletionCase).forgetOwner},
			{"forgotten system turn", (*liveCompletionCase).fireSchedule, (*liveCompletionCase).forgetOwner},
		} {
			t.Run(tc.name+" waits for the close of a "+owner.name, func(t *testing.T) {
				c, entered, release := setup(t)
				var id string
				deferred := c.loseDeferredOwner(func() { owner.start(c) }, func(s domain.Session) { id = tc.queue(c, s) }, entered, release)
				owner.lose(c)
				c.takeOver()
				if got := c.waitResult(); got.CommitIndex != deferred.HeadCommitIndex || got.Outcome != domain.CompletionOutcomeSuccess {
					t.Fatalf("published %+v, want the deferred answer at %d", got, deferred.HeadCommitIndex)
				}
				closed, _ := c.h.waitState(c.b, "queued control settled", func(s domain.Session, state domain.AgentState) bool {
					return !s.TurnOpen && s.HeadCommitIndex > deferred.HeadCommitIndex && turncontrol.Completed(state)
				})
				c.h.waitRedisIdle(c.b, "queued control settled")
				if closed.TurnClock != deferred.TurnClock+1 || closed.CompletionResetPending {
					t.Fatalf("queued control did not open the next turn: %+v after %+v", closed, deferred)
				}
				tc.check(c, deferred, id)
			})
		}
	}
}

// A turn that closed without an events database still owes its completion when a
// command opens the next one. If that worker is lost before it records a decision,
// the head is still the previous answer, but the open turn belongs to the command.
func TestCompletionOwedBehindOpenedCommand(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		action op.Command
		again  bool
		stop   bool
	}{
		{name: "settings", action: &op.ConfigCommand{Model: "mock-model"}},
		{name: "settings and resume", again: true},
		{name: "resume", action: &op.ResumeCommand{}, again: true},
		{name: "stopped resume", action: &op.ResumeCommand{}, stop: true},
	} {
		for name, opener := range map[string]bool{"events enabled": true, "events disabled": false} {
			t.Run(tc.name+" opened with "+name, func(t *testing.T) {
				ctx, conv := t.Context(), uuid.NewV7().String()
				models := newScriptedModelResolver(stepFinalText("first answer"), stepFinalText("second answer"))
				h := newTestAwaitHarness(t, models, nil)
				worker, key := h.env.PrimaryPools.Worker, store.TurnKey{TenantID: h.tenantID, SessionID: h.sessionID(conv)}
				policy := &pauseAfterCommit{TenantTransactor: h.runnerTx}
				h.runnerTx = policy
				start := func(events bool) {
					h.env.Store = h.env.Store.WithCompletionIntentsEnabled(events)
					h.startRunnerWithTestClock(ctx, models)
				}
				start(false)
				h.submitUser(conv, 0, "first question")
				first, _ := h.waitClosed(conv, "first answer", domain.StateStageCompletedSuccess)
				h.waitRedisIdle(conv, "first answer")
				if first.CompletionSeq != 0 || !first.CompletionResetPending {
					t.Fatalf("answer without an events database = %+v, want an owed completion", first)
				}

				start(opener)
				opened, resume := pauseRunnerCommit(policy)
				defer resume()
				id := uuid.NewV7().String()
				if tc.action == nil {
					// Recover the original wire decision even if the API default changes.
					cmd := store.TurnControl{MessageID: id, ExpectedTurnClock: first.TurnClock, Payload: `{"command":{"kind":"config","model":"mock-model","resume":true}}`}
					if _, err := h.turns.AdmitControl(ctx, key, "", cmd); err != nil {
						t.Fatal(err)
					}
					if err := h.dispatch(ctx, domain.WakeupRequest{TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonSwitchLLM}); err != nil {
						t.Fatal(err)
					}
				} else if _, err := h.operator.SubmitControl(h.customerCtx, op.Submission{
					TenantID: h.tenantID, ActorID: h.actorID, ConversationID: conv, MessageID: id, ExpectedTurnClock: first.TurnClock, Action: tc.action,
				}); err != nil {
					t.Fatal(err)
				}
				awaitBarrier(t, opened)
				if head := orphanSnapshot(ctx, t, worker, key).Session; !head.TurnOpen || head.TurnClock != first.TurnClock+1 || head.HeadCommitIndex != first.HeadCommitIndex {
					t.Fatalf("command did not stop between opening and deciding: %+v after %+v", head, first)
				}
				if tc.stop {
					if err := h.operator.StopTurn(h.customerCtx, h.tenantID, h.actorID, conv, id, nil); err != nil {
						t.Fatal(err)
					}
				}
				h.dropRedis(key, ":lease")
				resume()
				start(true)
				if err := h.dispatch(ctx, domain.WakeupRequest{TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonHandoff}); err != nil {
					t.Fatal(err)
				}

				closed, _ := h.waitState(conv, "command settled", func(s domain.Session, state domain.AgentState) bool {
					return !s.TurnOpen && s.HeadCommitIndex > first.HeadCommitIndex && turncontrol.Completed(state)
				})
				h.waitRedisIdle(conv, "command settled")
				if tc.stop {
					page, err := h.turns.Read(ctx, key, id, "")
					if err != nil || page.Result == nil || page.Result.Code != apperr.CodeRPCCanceled {
						t.Fatalf("command not cancelled: %+v, %v", page.Result, err)
					}
					failures := h.recordsOfType(conv, domain.CommitTypeCompletedFailure)
					ops, last := drainCompletionIntents(t, worker, h.env.Store, key.TenantID, key.SessionID)
					if len(failures) != 1 || last.CommitIndex != failures[0].CommitIndex || last.Outcome != domain.CompletionOutcomeFailure || !slices.Equal(ops, []domain.CompletionOperation{domain.CompletionOpComplete}) {
						t.Fatalf("unexpected cancellation result: failures=%d ops=%v last=%+v", len(failures), ops, last)
					}
					return
				}
				if page, err := h.turns.Read(ctx, key, id, ""); err != nil || page.Result == nil || page.Result.Code != "" {
					t.Fatalf("command receipt = %+v, %v", page.Result, err)
				}
				resumed := 0
				if tc.again {
					resumed = 1
				}
				answers, resumes := h.recordsOfType(conv, domain.CommitTypeCompletedSuccess), h.recordsOfType(conv, domain.CommitTypeResume)
				if len(answers) != 1+resumed || len(resumes) != resumed {
					t.Fatalf("command left %d resumes and %d answers, want %d and %d", len(resumes), len(answers), resumed, 1+resumed)
				}
				ops, last := drainCompletionIntents(t, worker, h.env.Store, key.TenantID, key.SessionID)
				if closed.CompletionResetPending || closed.CompletionSeq != 1 || !slices.Equal(ops, []domain.CompletionOperation{domain.CompletionOpComplete}) || last.CommitIndex != answers[len(answers)-1].CommitIndex {
					t.Fatalf("published %v ending at %+v, want the last of %+v once", ops, last, answers)
				}
			})
		}
	}
}

// An outgoing writer can acquire the row lock after its successor has already
// read the baseline. The queued resume must still follow that writer's answer.
func TestTakeoverSeesAnswerCommittedAfterBaseline(t *testing.T) {
	t.Parallel()
	ctx, conv := t.Context(), uuid.NewV7().String()
	models := newScriptedModelResolver(stepFinalText("resumed"))
	h := newTestAwaitHarness(t, models, nil)
	key := store.TurnKey{TenantID: h.tenantID, SessionID: h.sessionID(conv)}
	worker, st := h.env.PrimaryPools.Worker, h.env.Store
	seedSessionCommits(t, worker, st, key, true, []store.CommitInput{
		{Payload: domain.LlmSettingsSnapshotPayload{ProviderID: h.providerID, Protocol: llm.ProtocolResponses, Model: "mock-model"}},
		{Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "first"}}}},
	})
	open := orphanSnapshot(ctx, t, worker, key).Session
	answer := sync.OnceValue(func() error {
		return worker.WithinTenantTx(ctx, key.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
			_, err := st.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
				TenantID: key.TenantID, SessionID: key.SessionID, Fence: open.Fence(),
				Commits: []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}},
			})
			return err
		})
	})
	h.runnerTx = beforeRecoveryLock{TenantTransactor: worker, before: func(context.Context) error { return answer() }}
	h.startRunnerWithTestClock(ctx, models)
	resume := store.TurnControl{MessageID: uuid.NewV7().String(), ExpectedTurnClock: open.TurnClock, Payload: `{"command":{"kind":"resume"}}`}
	if _, err := h.turns.AdmitControl(ctx, key, "", resume); err != nil {
		t.Fatal(err)
	}
	if err := h.dispatch(ctx, domain.WakeupRequest{TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonHandoff}); err != nil {
		t.Fatal(err)
	}
	h.waitRedisIdle(conv, "resumed after the late answer")
	closed, _ := h.waitClosed(conv, "resume", domain.StateStageCompletedSuccess)
	ops, last := drainCompletionIntents(t, worker, st, key.TenantID, key.SessionID)
	want := []domain.CompletionOperation{domain.CompletionOpComplete, domain.CompletionOpReset, domain.CompletionOpComplete}
	if closed.TurnClock != open.TurnClock+1 || !slices.Equal(ops, want) || last.CommitIndex != closed.HeadCommitIndex {
		t.Fatalf("opened at clock %d, got %+v with %v ending at %+v, want %v", open.TurnClock, closed, ops, last, want)
	}
}

func TestWatchdogHandsDeferredCompletionToRunner(t *testing.T) {
	t.Parallel()
	for name, ownerLost := range map[string]bool{"acknowledged owner": false, "owner lost": true} {
		t.Run(name, func(t *testing.T) {
			first, entered, release := pausedOutput(t, stepFinalText("answer to X"))
			c := newLiveCompletionCase(t, []scriptedModelStep{stepFinalText("handled")}, []scriptedModelStep{first})
			h, ctx := c.h, t.Context()
			var queued string
			deferred := c.loseDeferredOwner(c.askX, func(s domain.Session) { queued = h.submitUser(c.b, s.TurnClock, "question Y") }, entered, release)
			c.cancelQueued(queued)
			if ownerLost {
				h.dropRedis(c.key(), "")
			}

			now := time.Now()
			makeRecoveryEntryDueNow(ctx, t, h.redis, h.turns, c.key(), now)
			wd := watchdog.New(h.turns, watchdog.NewSessionInspector(h.env.PrimaryPools.Worker, h.turns), ignoreWakeup, watchdog.Config{Now: func() time.Time { return now }})
			if report, err := wd.Sweep(ctx); err != nil || report.Woken != 1 || report.Removed != 0 {
				t.Fatalf("watchdog sweep = (%+v, %v), want one wakeup", report, err)
			}
			if after := c.session(c.b); after != deferred {
				t.Fatalf("watchdog changed the deferred turn: before=%+v after=%+v", deferred, after)
			}
			view, err := h.turns.Inspect(ctx, c.key())
			if err != nil || (len(view.Pending) == 1) != ownerLost {
				t.Fatalf("recovery queue = %+v, %v; want a recovery control only without an owner", view, err)
			}

			c.takeOver()
			got := c.waitResult()
			closed, _ := h.waitClosed(c.b, "deferred answer", domain.StateStageCompletedSuccess)
			h.waitRedisIdle(c.b, "deferred answer")
			if closed.CompletionResetPending || closed.TurnClock != deferred.TurnClock || closed.HeadCommitIndex != deferred.HeadCommitIndex ||
				got.CommitIndex != deferred.HeadCommitIndex || got.Outcome != domain.CompletionOutcomeSuccess {
				t.Fatalf("closed %+v with completion %+v, want the original turn at commit %d", closed, got, deferred.HeadCommitIndex)
			}
		})
	}
}

func TestChildAnswerBeforeQueuedMaintenance(t *testing.T) {
	for _, tc := range []struct {
		name   string
		action op.Command
	}{
		{"config", &op.ConfigCommand{Model: "mock-model"}},
		{"compact", &op.CompactCommand{}},
	} {
		for _, enabled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/events=%t", tc.name, enabled), func(t *testing.T) {
				ctx, parent := t.Context(), uuid.NewV7().String()
				reply, entered, release := pausedOutput(t, stepFinalText("child answer"))
				defer release()
				models := newScriptedModelResolver(stepFinalText("parent answer"), reply)
				h := newTestAwaitHarness(t, models, nil)
				h.env.Store = h.env.Store.WithCompletionIntentsEnabled(enabled)
				h.startRunnerWithTestClock(ctx, models)
				h.submitUser(parent, 0, "work")
				h.waitClosed(parent, "parent ready", domain.StateStageCompletedSuccess)
				h.waitRedisIdle(parent, "parent ready")
				child, err := h.operator.SpawnSubagent(h.customerCtx, h.tenantID, h.actorID, op.SpawnSubagentRequest{
					ParentConversationID: parent, Name: "worker", Text: "child task",
				})
				if err != nil {
					t.Fatal(err)
				}
				awaitBarrier(t, entered)
				c := liveCompletionCase{t: t, h: h, b: child.ConversationID}
				clock := c.session(c.b).TurnClock
				id := c.submit(clock, tc.action)
				release()
				h.waitRedisIdle(c.b, "child maintenance")
				page, err := h.turns.Read(ctx, c.key(), id, "")
				if err != nil || page.Result == nil || page.Result.Code != "" {
					t.Fatalf("maintenance receipt %+v: %v", page.Result, err)
				}
				answers := h.recordsOfType(c.b, domain.CommitTypeCompletedSuccess)
				if len(answers) != 1 {
					t.Fatalf("child completed %d times", len(answers))
				}
				sid := h.sessionID(c.b)
				source := "completion:" + sid.String() + ":0:" + answers[0].ID.String()
				// Only the original business terminal may generate a notification.
				if _, ok := tc.action.(*op.CompactCommand); ok && len(h.recordsOfType(c.b, domain.CommitTypeCompactionPoint)) != 1 {
					t.Fatal("child maintenance did not commit its checkpoint")
				}
				notif, ok := store.SubagentNotificationSourceIDFromCompletion(source)
				if !ok {
					t.Fatal("missing source")
				}
				if err = h.env.PrimaryPools.Worker.WithinTenantRead(ctx, h.tenantID, func(ctx context.Context, r db.Reader) error {
					_, found, readErr := h.env.Store.GetSubagentNotification(ctx, r, h.tenantID, h.sessionID(parent), notif)
					if readErr != nil || !found {
						t.Fatalf("missing parent notification: %v", readErr)
					}
					intent, found, readErr := h.env.Store.GetEarliestCompletionIntent(ctx, r, h.tenantID, sid)
					if readErr != nil || found != enabled || found && intent.SourceEventID != source {
						t.Fatalf("child intent: %+v, %v", intent, readErr)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
