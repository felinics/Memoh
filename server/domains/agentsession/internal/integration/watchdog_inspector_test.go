package integration_test

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/watchdog"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kernelredis "github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

type beforeRecoveryLock struct {
	db.TenantTransactor
	before func(context.Context) error
}

type afterBaselineRead struct {
	db.TenantTransactor
	after func(context.Context) error
}

type delayedWaitWrite struct {
	db.TenantTransactor
	entered chan struct{}
	resume  chan struct{}
	result  chan error
}

func (p delayedWaitWrite) WithinTenantTx(ctx context.Context, tenant uuid.UUID, opts *db.TxOptions, fn func(context.Context, db.Tx) error) error {
	select {
	case <-p.resume:
		return p.TenantTransactor.WithinTenantTx(ctx, tenant, opts, fn)
	case <-ctx.Done():
		return ctx.Err()
	case p.entered <- struct{}{}:
	}
	<-p.resume
	// Force the verified write to reach PG even if a heartbeat has since
	// noticed the expired lease. The database fence must reject it on its own.
	late, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := p.TenantTransactor.WithinTenantTx(late, tenant, opts, fn)
	p.result <- err
	return err
}

func (p *afterBaselineRead) WithinTenantRead(ctx context.Context, tenant uuid.UUID, fn func(context.Context, db.Reader) error) error {
	if err := p.TenantTransactor.WithinTenantRead(ctx, tenant, fn); err != nil || p.after == nil {
		return err
	}
	after := p.after
	p.after = nil
	return after(ctx)
}

func (p beforeRecoveryLock) WithinTenantTx(ctx context.Context, tenant uuid.UUID, opts *db.TxOptions, fn func(context.Context, db.Tx) error) error {
	if err := p.before(ctx); err != nil {
		return err
	}
	return p.TenantTransactor.WithinTenantTx(ctx, tenant, opts, fn)
}

func checkRecoveryHead(t *testing.T, pool *db.Pool, st *store.Store, key store.TurnKey, clock, head int64, open bool) {
	t.Helper()
	checkRecoveryHeadContext(t.Context(), t, pool, st, key, clock, head, open)
}

func checkRecoveryHeadContext(ctx context.Context, t *testing.T, pool *db.Pool, st *store.Store, key store.TurnKey, clock, head int64, open bool) {
	t.Helper()
	if err := pool.WithinTenantRead(ctx, key.TenantID, func(readCtx context.Context, r db.Reader) error {
		s, readErr := st.GetSession(readCtx, r, key.TenantID, key.SessionID)
		if readErr != nil {
			return readErr
		}
		if s.TurnClock != clock || s.TurnOpen != open || s.HeadCommitIndex != head {
			t.Errorf("head: %+v, want clock=%d head=%d open=%t", s, clock, head, open)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func checkRecoveredReply(t *testing.T, pool *db.Pool, st *store.Store, key store.TurnKey, clock, head int64, reason domain.ResumeReason) {
	t.Helper()
	checkRecoveryHead(t, pool, st, key, clock, head, false)
	if err := pool.WithinTenantRead(t.Context(), key.TenantID, func(ctx context.Context, r db.Reader) error {
		records, err := st.ListCommitsRange(ctx, r, store.ListCommitsRangeParams{
			TenantID: key.TenantID, SessionID: key.SessionID,
			Range: store.CommitRange{UpToCommitIndex: &head},
		})
		if err != nil {
			return err
		}
		var resumes, replies, successes, requests int
		for _, rec := range records {
			switch p := rec.Payload.(type) {
			case domain.ResumePayload:
				resumes++
				if p.Reason != reason || rec.CommitIndex != head-1 {
					t.Errorf("resume at %d: %s, want %s at %d", rec.CommitIndex, p.Reason, reason, head-1)
				}
			case domain.CompletedFailurePayload:
				t.Errorf("worker loss committed a failure: %+v", p)
			case domain.AssistantFinalPayload:
				replies++
				if rec.CommitIndex != head || len(p.Parts) != 1 || p.Parts[0].Text != "done" {
					t.Errorf("unexpected reply at %d: %+v", rec.CommitIndex, p)
				}
			case domain.CompletedSuccessPayload:
				if rec.CommitIndex == head {
					successes++
				}
			case domain.ProviderRequestLogPayload:
				requests++
			}
		}
		if resumes != 1 || replies != 1 || successes != 1 || requests != 1 {
			t.Errorf("expected one recovered reply: resumes=%d replies=%d successes=%d requests=%d", resumes, replies, successes, requests)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestWatchdogRecoversIndexedTurnsWithoutSessionKeys(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	newKey := func() store.TurnKey { return store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()} }
	empty, completed, needsResume, resuming := newKey(), newKey(), newKey(), newKey()
	seedSessionCommits(t, pools.Worker, st, empty, true)
	seedSessionCommits(t, pools.Worker, st, completed, true, []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}})
	initial := []store.CommitInput{
		{Payload: domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "test"}},
		{Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "hello"}}}},
	}
	seedSessionCommits(t, pools.Worker, st, needsResume, true, initial)
	seedSessionCommits(t, pools.Worker, st, resuming, true, initial, []store.CommitInput{{Payload: domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}}})
	now := time.Now()
	wakes := make(map[public.SessionID]int)
	worker, trace := traceSessionQueries(t, pools.Worker)
	wd := watchdog.New(turns, watchdog.NewSessionInspector(worker, turns), func(_ context.Context, req domain.WakeupRequest) error {
		wakes[req.SessionID]++
		return nil
	}, watchdog.Config{Now: func() time.Time { return now }})
	// The index outlives individual session keys. Only due members are candidates.
	for _, k := range []store.TurnKey{empty, completed, needsResume, resuming} {
		makeRecoveryEntryDueNow(ctx, t, client, turns, k, now)
	}
	if got, err := wd.Sweep(ctx); err != nil || got != (watchdog.SweepReport{Scanned: 4, Removed: 1, Woken: 3}) {
		t.Fatalf("due entries: %+v, %v", got, err)
	}
	// Each claim needs one baseline, one lock, one post-lock head and one projection.
	// The empty turn needs only the closing update after that. The answered one
	// still owes a completion, which only a runner can publish.
	want := map[string]int{"GetSessionBaseline": 4, "LockSessionForWrite": 4, "GetHeadCommitIndices": 4, "GetStateSnapshot": 4, "StopTurn": 1}
	if !maps.Equal(trace.calls, want) {
		t.Fatalf("recovery queries: got %v, want %v", trace.calls, want)
	}
	checkRecoveryHead(t, pools.Worker, st, empty, 1, 0, false)
	if got, err := wd.Sweep(ctx); err != nil || got != (watchdog.SweepReport{}) {
		t.Fatalf("must respect retry delay: %+v, %v", got, err)
	}
	for _, k := range []store.TurnKey{completed, needsResume, resuming} {
		head, reason := int64(1), domain.ResumeReasonRecovery
		if k == resuming {
			head, reason = 2, domain.ResumeReasonUserRequest
		}
		checkRecoveryHead(t, pools.Worker, st, k, 1, head, true)
		view, err := turns.Inspect(ctx, k)
		if err != nil || len(view.Pending) != 1 || wakes[k.SessionID] != 1 || !isInRecoveryIndex(ctx, t, client, turns, k) {
			t.Fatalf("missing or duplicate wakeup: %+v, wakes=%v, err=%v", view, wakes, err)
		}
		input, system, err := turncontrol.DecodeTurnControl(view.Pending[0])
		if err != nil || !system || input.System.RecoveryResume.InterruptedTurnClock != 1 || input.System.RecoveryResume.MainTrackCommitIndex != head {
			t.Fatalf("unexpected recovery control: %+v, %v", input, err)
		}
		model := &wdScriptedModel{profile: defaultTestProfile()}
		var handoffs []domain.WakeupRequest
		runSingleTurnSync(ctx, t, pools.Worker, st, model, turns, k, &handoffs)
		if k == completed {
			if model.calls != 0 || len(handoffs) != 0 {
				t.Fatalf("answered turn: calls=%d handoffs=%+v, want only a close", model.calls, handoffs)
			}
			checkRecoveryHead(t, pools.Worker, st, k, 1, 1, false)
			continue
		}
		if model.calls != 1 || len(handoffs) != 0 {
			t.Fatalf("recovery for %s: calls=%d handoffs=%+v", reason, model.calls, handoffs)
		}
		checkRecoveredReply(t, pools.Worker, st, k, 2, 3, reason)
	}
	now = now.Add(time.Hour)
	if got, err := wd.Sweep(ctx); err != nil || got.Scanned != 0 {
		t.Fatalf("unsettled after recovery: %+v, %v", got, err)
	}
}

func TestWatchdogRecoversBeforeDynamicWaitRegistration(t *testing.T) {
	t.Parallel()
	ctx, conv := t.Context(), uuid.NewV7().String()
	models := newScriptedModelResolver()
	h := newTestAwaitHarness(t, models, nil)
	key := store.TurnKey{TenantID: h.tenantID, SessionID: h.sessionID(conv)}
	models.steps = []scriptedModelStep{stepAwaitCall("wait", h.askArgs(conv, 1, "wait", 3600)), stepFinalText("done")}

	// Lose the handoff after the primary snapshot commits but before the
	// events database can register a listener. No timeout worker is running.
	dispatch := h.dispatch
	h.dispatch = ignoreWakeup
	h.eventsTx.broken.Store(true)
	h.startRunner(ctx, models, runner.WithAwaitSupport(h.bus, newAwaitRiverEnqueuer(t, h.env), nil))
	msg := h.submitUser(conv, 0, "wait")
	open, state := h.waitState(conv, "unregistered wait", func(s domain.Session, st domain.AgentState) bool {
		return s.TurnOpen && st.Stage == domain.StateStageAwaitPending && len(st.PendingCalls) == 1
	})
	call := state.PendingCalls[0]
	wait := domain.EventWaitKey{TenantID: key.TenantID, SessionID: key.SessionID, InstanceID: call.InstanceID}
	if !pollUntil(10*time.Second, 20*time.Millisecond, func() bool {
		view, err := h.turns.Inspect(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		return !view.Running && view.MessageID == msg
	}) || !call.IsDynamicAwait() || countWaitListeners(ctx, t, h.env.EventPool, wait) != 0 {
		t.Fatalf("expected an abandoned dynamic wait without a listener: %+v", call)
	}

	// Lose the current message but keep the recovery index. A wakeup without
	// a versioned control would leave the next runner with nothing to acquire.
	h.dropRedis(key, "")
	if !isInRecoveryIndex(ctx, t, h.redis, h.turns, key) {
		t.Fatal("registration failure lost the recovery entry")
	}
	now := time.Now()
	makeRecoveryEntryDueNow(ctx, t, h.redis, h.turns, key, now)
	pool := h.env.PrimaryPools.Worker
	var wakes []domain.WakeupRequest
	wd := watchdog.New(h.turns, watchdog.NewSessionInspector(pool, h.turns), func(_ context.Context, req domain.WakeupRequest) error {
		wakes = append(wakes, req)
		return nil
	}, watchdog.Config{Now: func() time.Time { return now }})
	wantWake := domain.WakeupRequest{TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonRecovery}
	if got, err := wd.Sweep(ctx); err != nil || got != (watchdog.SweepReport{Scanned: 1, Woken: 1}) || len(wakes) != 1 || wakes[0] != wantWake {
		t.Fatalf("recover registration: %+v, wakes=%+v, err=%v", got, wakes, err)
	}
	checkRecoveryHead(t, pool, h.env.Store, key, open.TurnClock, open.HeadCommitIndex, true)
	view, err := h.turns.Inspect(ctx, key)
	if err != nil || len(view.Pending) != 1 {
		t.Fatalf("missing recovery control: %+v, %v", view, err)
	}
	input, system, err := turncontrol.DecodeTurnControl(view.Pending[0])
	want := turncontrol.RecoveryResumeControl{
		RevertClock: open.RevertClock, InterruptedTurnClock: open.TurnClock, MainTrackCommitIndex: open.MainTrackCommitIndex,
	}
	if err != nil || !system || input.System.RecoveryResume == nil || *input.System.RecoveryResume != want {
		t.Fatalf("recovery control: %+v, %v, want %+v", input, err, want)
	}

	h.eventsTx.broken.Store(false)
	if err = dispatch(ctx, wakes[0]); err != nil {
		t.Fatal(err)
	}
	parked, pending := h.waitClosed(conv, "recovered listener", domain.StateStageAwaitPending)
	h.waitRedisIdle(conv, "registered wait")
	if parked.TurnClock != open.TurnClock+1 || parked.NextAwaitTimeoutAt == nil || !parked.NextAwaitTimeoutAt.Equal(*call.TimeoutAt) ||
		len(pending.PendingCalls) != 1 || !pending.PendingCalls[0].Equal(call) || countWaitListeners(ctx, t, h.env.EventPool, wait) != 1 {
		t.Fatalf("registration changed the wait or its deadline: %+v, %+v", parked, pending)
	}
	requireParkedTimeout(t, h.env.PrimaryDB, key, call.InstanceID, *call.TimeoutAt)

	// A stale index entry after parking must not reopen the same wait.
	makeRecoveryEntryDueNow(ctx, t, h.redis, h.turns, key, now)
	if got, err := wd.Sweep(ctx); err != nil || got != (watchdog.SweepReport{Scanned: 1, Removed: 1}) || len(wakes) != 1 {
		t.Fatalf("parked wait: %+v, wakes=%+v, err=%v", got, wakes, err)
	}
	checkRecoveryHead(t, pool, h.env.Store, key, parked.TurnClock, parked.HeadCommitIndex, false)
	id := mustAskEventID(t, key.SessionID, 1).String()
	if res, err := h.bus.Occur(ctx, eventbus.OccurRequest{TenantID: key.TenantID, EventID: id}); err != nil || res.NotifiedListeners != 1 {
		t.Fatalf("notify recovered listener: %+v, %v", res, err)
	}
	if out := h.settlement(conv, "event_occurred")[0]; out.EventID != id {
		t.Fatalf("wrong event: %+v", out)
	}
}

func TestWatchdogFencesLateEventWriteAfterQueueLoss(t *testing.T) {
	t.Parallel()
	ctx, conv := t.Context(), uuid.NewV7().String()
	models := newScriptedModelResolver()
	h := newTestAwaitHarness(t, models, nil)
	models.steps = []scriptedModelStep{stepAwaitCall("wait", h.askArgs(conv, 1, "wait", 3600))}
	parked, state := h.park(conv, "wait", "last event listener")
	key := store.TurnKey{TenantID: h.tenantID, SessionID: parked.ID}
	pool := h.env.PrimaryPools.Worker
	gate := delayedWaitWrite{
		TenantTransactor: pool, entered: make(chan struct{}), resume: make(chan struct{}), result: make(chan error, 1),
	}
	release := sync.OnceFunc(func() { close(gate.resume) })
	defer release()
	h.runnerTx = gate
	h.startRunnerWithTestClock(ctx, models)
	id := mustAskEventID(t, parked.ID, 1).String()
	if res, err := h.bus.Occur(ctx, eventbus.OccurRequest{TenantID: h.tenantID, EventID: id}); err != nil || res.NotifiedListeners != 1 {
		t.Fatalf("notify last listener: %+v, %v", res, err)
	}
	// The system worker has verified its lease after reading the event, but
	// has not locked the session or acknowledged the delivery.
	awaitBarrier(t, gate.entered)
	view, err := h.turns.Inspect(ctx, key)
	if err != nil || !view.Running || view.MessageID != "" || len(view.Pending) != 1 || view.Pending[0].Scope != store.ScopeSystem {
		t.Fatalf("expected an unacknowledged system delivery: %+v, %v", view, err)
	}
	h.dropRedis(key, ":lease")
	h.dropRedis(key, ":controls")
	due, tracked, err := recoveryScoreMillis(ctx, t, h.redis, h.turns, key)
	if err != nil || !tracked {
		t.Fatalf("lost recovery index with queue: tracked=%t, %v", tracked, err)
	}
	wd := watchdog.New(h.turns, watchdog.NewSessionInspector(pool, h.turns), ignoreWakeup,
		watchdog.Config{Now: func() time.Time { return time.UnixMilli(due) }})
	report, err := wd.Sweep(ctx)
	if err != nil || report != (watchdog.SweepReport{Scanned: 1, Removed: 1}) || isInRecoveryIndex(ctx, t, h.redis, h.turns, key) {
		t.Fatalf("retire parked wait: %+v, %v", report, err)
	}
	release()
	select {
	case writeErr := <-gate.result:
		if !errors.Is(writeErr, store.ErrTurnLeaseLost) {
			t.Fatalf("late event transaction was not fenced: %v", writeErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("late event transaction did not finish")
	}
	h.unchanged(conv, parked, state)
}

func TestWatchdogRecoversAfterRunnerDiscardsLastControl(t *testing.T) {
	t.Parallel()
	t.Run("damaged", func(t *testing.T) {
		checkRecoveryAfterDiscard(t, `{"command":{"kind":"invalid_op"}}`, public.CodeInvalidPayload)
	})
	t.Run("rejected", func(t *testing.T) {
		checkRecoveryAfterDiscard(t, `{"text":"late"}`, public.CodeClockConflict)
	})
}

func checkRecoveryAfterDiscard(t *testing.T, payload, code string) {
	t.Helper()
	ctx := t.Context()
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedSessionCommits(t, pools.Worker, st, key, true, []store.CommitInput{
		{Payload: domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "test"}},
		{Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "hello"}}}},
	}, []store.CommitInput{{Payload: domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}}})
	// Rejecting this delivery must not retire the session's durable resume.
	bad := store.TurnControl{MessageID: "broken", ExpectedTurnClock: 1, Payload: payload}
	if ok, err := turns.AdmitControl(ctx, key, "", bad); err != nil || !ok {
		t.Fatalf("admit: %t %v", ok, err)
	}
	model := &wdScriptedModel{profile: defaultTestProfile()}
	var handoffs []domain.WakeupRequest
	runSingleTurnSync(ctx, t, pools.Worker, st, model, turns, key, &handoffs)
	checkRecoveryHead(t, pools.Worker, st, key, 1, 2, true)
	_, receipt := readAllStreamEvents(t, turns, key, bad.MessageID)
	if receipt == nil || receipt.Code != code || model.calls != 0 || len(handoffs) != 0 {
		t.Fatalf("discarded control: receipt=%+v want=%s calls=%d handoffs=%v", receipt, code, model.calls, handoffs)
	}
	requireRecoveryWake(t, pools.Worker, client, turns, key)
	runSingleTurnSync(ctx, t, pools.Worker, st, model, turns, key, &handoffs)
	checkRecoveredReply(t, pools.Worker, st, key, 2, 3, domain.ResumeReasonUserRequest)
	if model.calls != 1 || len(handoffs) != 0 || isInRecoveryIndex(ctx, t, client, turns, key) {
		t.Fatalf("final settlement: calls=%d handoffs=%v", model.calls, handoffs)
	}
}

func TestRunnerSettlesStopOnDamagedOpeningControl(t *testing.T) {
	t.Parallel()
	t.Run("direct", func(t *testing.T) { checkDamagedOpeningStop(t, false) })
	t.Run("crash after discard", func(t *testing.T) { checkDamagedOpeningStop(t, true) })
}

func checkDamagedOpeningStop(t *testing.T, crash bool) {
	t.Helper()
	ctx := t.Context()
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	// The previous owner committed the input but never acknowledged it in Redis.
	seedSessionCommits(t, pools.Worker, st, key, true, []store.CommitInput{
		{SourceEventID: "opening", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "start"}}}},
	})
	if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: "opening", Payload: `{}`}); err != nil {
		t.Fatal(err)
	}
	if err := turns.Cancel(ctx, key, "opening", domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
		t.Fatal(err)
	}
	view, err := turns.Inspect(ctx, key)
	if err != nil || !turncontrol.CancelTargetsQueuedHead(view.Cancel, view.Pending) {
		t.Fatalf("missing stop before ACK: %+v %v", view, err)
	}
	if crash {
		recoverDiscardedStop(t, pools.Worker, client, turns, key, "opening")
		checkRecoveryHead(t, pools.Worker, st, key, 1, 1, true)
	}
	model := &wdScriptedModel{profile: defaultTestProfile()}
	var wakes []domain.WakeupRequest
	runSingleTurnSync(ctx, t, pools.Worker, st, model, turns, key, &wakes)
	checkRecoveryHead(t, pools.Worker, st, key, 1, 2, false)
	if err = pools.Worker.WithinTenantRead(ctx, key.TenantID, func(ctx context.Context, r db.Reader) error {
		rec, found, readErr := st.GetLatestCommitByType(ctx, r, store.GetLatestCommitByTypeParams{
			TenantID: key.TenantID, SessionID: key.SessionID, CommitType: domain.CommitTypeCompletedFailure,
		})
		failure, ok := rec.Payload.(domain.CompletedFailurePayload)
		if !found || !ok || failure.Kind != domain.FailureKindCancelled || failure.CancelID != view.Cancel.StopID {
			t.Errorf("missing accepted cancellation: %+v", rec)
		}
		return readErr
	}); err != nil {
		t.Fatal(err)
	}
	if model.calls != 0 || len(wakes) != 0 || isInRecoveryIndex(ctx, t, client, turns, key) {
		t.Fatalf("stop: calls=%d wakes=%v", model.calls, wakes)
	}
}

func recoverDiscardedStop(t *testing.T, pool *db.Pool, client *kernelredis.Client, turns *store.TurnStore, key store.TurnKey, id string) {
	t.Helper()
	ctx := t.Context()
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t %v", ok, err)
	}
	// The worker dies after removing the damaged delivery, before settling its stop.
	if err = turns.Consume(ctx, lease, inspectedControl(t, turns, lease, 0, id), store.TurnResult{Code: public.CodeInvalidPayload}); err != nil {
		t.Fatal(err)
	}
	deleteSessionLease(ctx, t, client, turns, key)
	requireRecoveryWake(t, pool, client, turns, key)
	view, err := turns.Inspect(ctx, key)
	if err != nil || view.Cancel == nil || view.Cancel.TargetMessageID != id || len(view.Pending) != 0 {
		t.Fatalf("expected only the accepted stop: %+v %v", view, err)
	}
}

func requireRecoveryWake(t *testing.T, pool *db.Pool, client *kernelredis.Client, turns *store.TurnStore, key store.TurnKey) {
	t.Helper()
	ctx := t.Context()
	due, tracked, err := recoveryScoreMillis(ctx, t, client, turns, key)
	if err != nil || !tracked {
		t.Fatalf("lost recovery entry: tracked=%t err=%v", tracked, err)
	}
	var wakes []domain.WakeupRequest
	wd := watchdog.New(turns, watchdog.NewSessionInspector(pool, turns), func(_ context.Context, req domain.WakeupRequest) error {
		wakes = append(wakes, req)
		return nil
	}, watchdog.Config{Now: func() time.Time { return time.UnixMilli(due) }})
	want := domain.WakeupRequest{TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonRecovery}
	if got, err := wd.Sweep(ctx); err != nil || got != (watchdog.SweepReport{Scanned: 1, Woken: 1}) || len(wakes) != 1 || wakes[0] != want {
		t.Fatalf("recovery: report=%+v wakes=%v err=%v", got, wakes, err)
	}
}

func TestRunnerRetryOfDiscardedStopPreservesParkedWait(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	deadline := time.Now().UTC().Add(time.Minute)
	wait := domain.PendingToolCall{
		InstanceID: domain.NewToolInstanceID(), CallID: "await", Name: "await_event", Kind: domain.PendingCallKindAwaitEvent,
		WorkspaceID: waitWorkspace, ExecutionID: waitExecution, DispatchID: uuid.NewV7().String(),
		TimeoutAt: &deadline, Arguments: []byte(`{"message":"waiting","timeout":60}`),
	}
	seedSessionCommits(t, pools.Worker, st, key, false,
		[]store.CommitInput{{SourceEventID: "previous", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "wait"}}}}},
		[]store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{wait}}}},
	)
	bad := store.TurnControl{MessageID: "broken", ExpectedTurnClock: 1, Payload: `{}`}
	if _, err := turns.AdmitControl(ctx, key, "", bad); err != nil {
		t.Fatal(err)
	}
	if err := turns.Cancel(ctx, key, bad.MessageID, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
		t.Fatal(err)
	}
	recoverDiscardedStop(t, pools.Worker, client, turns, key, bad.MessageID)
	model := &wdScriptedModel{profile: defaultTestProfile()}
	var wakes []domain.WakeupRequest
	runSingleTurnSync(ctx, t, pools.Worker, st, model, turns, key, &wakes)
	checkRecoveryHead(t, pools.Worker, st, key, 1, 2, false)
	assertNoRunnerFailure(t, pools.Worker, st, key, "discarded stop")
	if err := pools.Worker.WithinTenantRead(ctx, key.TenantID, func(ctx context.Context, r db.Reader) error {
		state, readErr := st.GetStateAt(ctx, r, store.GetStateAtParams{TenantID: key.TenantID, SessionID: key.SessionID})
		if state.Stage != domain.StateStageAwaitPending || len(state.PendingCalls) != 1 || state.PendingCalls[0].InstanceID != wait.InstanceID {
			t.Errorf("stop changed the previous turn's pending wait: %+v", state)
		}
		return readErr
	}); err != nil {
		t.Fatal(err)
	}
	if model.calls != 0 || len(wakes) != 0 || isInRecoveryIndex(ctx, t, client, turns, key) {
		t.Fatalf("stop retry: calls=%d wakes=%v", model.calls, wakes)
	}
}

func commitConcurrentOpen(ctx context.Context, pool *db.Pool, st *store.Store, key store.TurnKey, existing bool) error {
	return pool.WithinTenantTx(ctx, key.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		if !existing {
			if _, err := st.CreateSession(ctx, tx, store.CreateSessionParams{TenantID: key.TenantID, ID: key.SessionID}); err != nil {
				return err
			}
		}
		_, err := st.WithLease("previous").BeginTurn(ctx, tx, store.BeginTurnParams{TenantID: key.TenantID, SessionID: key.SessionID})
		return err
	})
}

func TestRunnerDiscardCannotRetireConcurrentOpen(t *testing.T) {
	t.Parallel()
	for _, existing := range []bool{false, true} {
		ctx := t.Context()
		_, pools, st := openTestEnv(t)
		client := redistest.Connect(t).NewClient(t)
		turns := store.NewTurnStore(client)
		key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
		clock := int64(0)
		if existing {
			seedSessionCommits(t, pools.Worker, st, key, false)
			clock++
		}
		bad := store.TurnControl{MessageID: "broken", ExpectedTurnClock: clock, Payload: `{}`}
		if _, err := turns.AdmitControl(ctx, key, "", bad); err != nil {
			t.Fatal(err)
		}
		// A previous owner's transaction becomes visible after the idle read.
		pool := &afterBaselineRead{TenantTransactor: pools.Worker, after: func(ctx context.Context) error {
			return commitConcurrentOpen(ctx, pools.Worker, st, key, existing)
		}}
		model := &wdScriptedModel{profile: defaultTestProfile()}
		var wakes []domain.WakeupRequest
		runSingleTurnSync(ctx, t, pool, st, model, turns, key, &wakes)
		checkRecoveryHead(t, pools.Worker, st, key, clock+1, 0, true)
		if pool.after != nil || model.calls != 0 || len(wakes) != 0 || !isInRecoveryIndex(ctx, t, client, turns, key) {
			t.Errorf("lost a concurrent open: existing=%t calls=%d wakes=%v", existing, model.calls, wakes)
		}
	}
}

func TestRunnerColdRejectionPreservesConcurrentFirstCommit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	key := admitRunnerInput(t, turns, "first")
	view, err := turns.Inspect(ctx, key)
	if err != nil || len(view.Pending) != 1 {
		t.Fatalf("first input: %+v %v", view, err)
	}
	first, _, err := turncontrol.DecodeTurnControl(view.Pending[0])
	if err != nil {
		t.Fatal(err)
	}
	// Only the clock changed. The recording owner already read the original delivery.
	base, err := turns.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(view.Pending[0].Raw, "\x000\x00", "\x001\x00", 1)
	if changed == view.Pending[0].Raw {
		t.Fatal("missing opening clock")
	}
	if err = raw.Do(ctx, raw.B().Lset().Key(base+":controls").Index(0).Element(changed).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	pool := &afterBaselineRead{TenantTransactor: pools.Worker, after: func(ctx context.Context) error {
		return pools.Worker.WithinTenantTx(ctx, key.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
			_, _, createErr := st.WithLease("previous").CreateSessionAndOpenTurn(ctx, tx, store.CreateSessionParams{
				ID: key.SessionID, TenantID: key.TenantID, ActorID: &first.Actor, ConversationID: &first.Conversation,
			}, statemachine.InputCommits("first", first.Text, "", nil, first.Settings))
			return createErr
		})
	}}
	model := &wdScriptedModel{profile: defaultTestProfile()}
	var wakes []domain.WakeupRequest
	runSingleTurnSync(ctx, t, pool, st, model, turns, key, &wakes)
	checkRecoveryHead(t, pools.Worker, st, key, 1, 1, true)
	if pool.after != nil || model.calls != 0 || len(wakes) != 1 || wakes[0].Reason != domain.WakeupReasonHandoff || !isInRecoveryIndex(ctx, t, client, turns, key) {
		t.Fatalf("first commit lost to rejection: calls=%d wakes=%v", model.calls, wakes)
	}
	if page, readErr := turns.Read(ctx, key, "first", ""); readErr != nil || page.Result != nil {
		t.Fatalf("premature rejection: %+v %v", page, readErr)
	}
	runSingleTurnSync(ctx, t, pools.Worker, st, model, turns, key, &wakes)
	checkRecoveredReply(t, pools.Worker, st, key, 2, 3, domain.ResumeReasonRecovery)
	if err = pools.Worker.WithinTenantRead(ctx, key.TenantID, func(ctx context.Context, r db.Reader) error {
		inputs, readErr := st.ListCommitsRange(ctx, r, store.ListCommitsRangeParams{
			TenantID: key.TenantID, SessionID: key.SessionID,
			Range: store.CommitRange{CommitTypes: []domain.CommitType{domain.CommitTypeIndexEventSteer}},
		})
		if len(inputs) != 1 || inputs[0].CommitIndex != 1 || inputs[0].SourceEventID != "first" {
			t.Errorf("expected only the original input: %+v", inputs)
		}
		return readErr
	}); err != nil {
		t.Fatal(err)
	}
	_, receipt := readAllStreamEvents(t, turns, key, "first")
	if receipt == nil || *receipt != (store.TurnResult{Clock: 2}) || model.calls != 1 || len(wakes) != 1 || isInRecoveryIndex(ctx, t, client, turns, key) {
		t.Fatalf("successor: receipt=%+v calls=%d wakes=%v", receipt, model.calls, wakes)
	}
}

func TestRunnerRechecksMissingSessionBeforeFinishingControl(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	for _, ctrl := range []store.TurnControl{
		{MessageID: "no-settings", Payload: `{"text":"follow-up"}`},
		wdRecoveryControl(t, 1, 0),
	} {
		key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
		if ok, err := turns.AdmitControl(ctx, key, "", ctrl); err != nil || !ok {
			t.Fatalf("admit: %t %v", ok, err)
		}
		pool := &afterBaselineRead{TenantTransactor: pools.Worker, after: func(ctx context.Context) error {
			return commitConcurrentOpen(ctx, pools.Worker, st, key, false)
		}}
		model := &wdScriptedModel{profile: defaultTestProfile()}
		var wakes []domain.WakeupRequest
		runSingleTurnSync(ctx, t, pool, st, model, turns, key, &wakes)
		checkRecoveryHead(t, pools.Worker, st, key, 1, 0, true)
		view, err := turns.Inspect(ctx, key)
		if err != nil || len(view.Pending) != 1 || view.Pending[0].MessageID != ctrl.MessageID || !isInRecoveryIndex(ctx, t, client, turns, key) {
			t.Fatalf("retired %q after a concurrent open: %+v %v", ctrl.MessageID, view, err)
		}
		if pool.after != nil || model.calls != 0 || len(wakes) != 1 || wakes[0].Reason != domain.WakeupReasonHandoff {
			t.Fatalf("handoff for %q: calls=%d wakes=%v", ctrl.MessageID, model.calls, wakes)
		}
	}
}

func TestWatchdogCannotRetireConcurrentFirstCommit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	makeRecoveryEntryDueNow(ctx, t, client, turns, key, time.Now().Add(-time.Minute))
	pool := beforeRecoveryLock{TenantTransactor: pools.Worker, before: func(ctx context.Context) error {
		return commitConcurrentOpen(ctx, pools.Worker, st, key, false)
	}}
	wd := watchdog.New(turns, watchdog.NewSessionInspector(pool, turns), func(context.Context, domain.WakeupRequest) error {
		t.Fatal("stale claim dispatched new session")
		return nil
	}, watchdog.Config{})
	got, err := wd.Sweep(ctx)
	if err != nil || got.Stale != 1 || got.Removed != 0 || !isInRecoveryIndex(ctx, t, client, turns, key) {
		t.Fatalf("retired concurrent creation: report=%+v err=%v", got, err)
	}
	checkRecoveryHead(t, pools.Worker, st, key, 1, 0, true)
}

func TestWatchdogPollsWithoutPostgresUntilClaim(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	live := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	queued := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	claimed := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	for _, k := range []store.TurnKey{live, queued, claimed} {
		seedSessionCommits(t, pools.Worker, st, k, true)
	}
	c := store.TurnControl{MessageID: "client", ExpectedTurnClock: 1, Payload: `{"text":"queued"}`}
	lease := wdAcquireAndAck(t, turns, live, c)
	if _, err := turns.AdmitControl(ctx, queued, "", c); err != nil {
		t.Fatal(err)
	}
	member, err := store.EncodeRecoveryMember(queued)
	if err != nil {
		t.Fatal(err)
	}
	if err = turns.RemoveRecoveryMember(ctx, store.RecoveryBucketFor(queued), member); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	makeRecoveryEntryDueNow(ctx, t, client, turns, live, now)
	makeRecoveryEntryDueNow(ctx, t, client, turns, claimed, now)
	res, err := turns.ClaimDueRecovery(ctx, claimed, store.RecoveryClaimOptions{Now: now})
	if err != nil || res.Claim == nil {
		t.Fatalf("missing competing claim: %+v %v", res, err)
	}
	meters := telemetrytest.NewProviders(t)
	before := pools.Worker.RawPool().Stat().AcquireCount()
	wd := watchdog.New(turns, watchdog.NewSessionInspector(pools.Worker, turns), func(context.Context, domain.WakeupRequest) error {
		t.Error("dispatched work without a claim")
		return nil
	}, watchdog.Config{Interval: 20 * time.Millisecond, Now: func() time.Time { return now }, MeterProvider: meters.MeterProvider})
	if err = wd.Start(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for meters.CounterInt64(t, "agentsession.watchdog.sweeps") < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	ready := wd.Ready()
	if err = wd.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if !ready || meters.CounterInt64(t, "agentsession.watchdog.sweeps") < 2 ||
		meters.CounterInt64(t, "agentsession.watchdog.entries") != 1 ||
		meters.CounterInt64(t, "agentsession.watchdog.entries", attribute.String("outcome", "deferred")) != 1 {
		t.Fatalf("expected a lease deferral followed by an idle sweep: ready=%t metrics=%+v", ready, meters.CollectMetrics(t))
	}
	if acquired := pools.Worker.RawPool().Stat().AcquireCount() - before; acquired != 0 {
		t.Fatalf("discovery acquired %d PostgreSQL connections without a claim", acquired)
	}
	if valid, verifyErr := turns.VerifyRecoveryClaim(ctx, *res.Claim); verifyErr != nil || !valid {
		t.Fatalf("claim displaced: %v %v", valid, verifyErr)
	}
	if err = turns.Verify(ctx, lease); err != nil {
		t.Fatal(err)
	}
	view, err := turns.Inspect(ctx, queued)
	if err != nil || len(view.Pending) != 1 || view.Pending[0].Payload != c.Payload || isInRecoveryIndex(ctx, t, client, turns, queued) {
		t.Fatalf("changed unindexed work: %+v %v", view, err)
	}
	for _, k := range []store.TurnKey{live, queued, claimed} {
		checkRecoveryHead(t, pools.Worker, st, k, 1, 0, true)
	}
}

func TestWatchdogPreservesStandaloneProgressAfterBeginTurnCrash(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedSessionCommits(t, pools.Worker, st, key, false, []store.CommitInput{
		{Payload: domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "test"}},
		{Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "hello"}}}},
	}, []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}})
	checkRecoveryHead(t, pools.Worker, st, key, 1, 2, false)
	cmd := store.TurnControl{
		Scope: store.ScopeClient, MessageID: "progress-before-crash", ExpectedTurnClock: 1,
		Payload: `{"command":{"kind":"progress","text":"report ready"}}`,
	}
	if queued, err := turns.AdmitControl(ctx, key, "", cmd); err != nil || !queued {
		t.Fatalf("admit standalone progress: queued=%t err=%v", queued, err)
	}
	lease, acquired, err := turns.Acquire(ctx, key)
	if err != nil || !acquired {
		t.Fatalf("acquire before crash: acquired=%t err=%v", acquired, err)
	}
	// The new turn has committed, but its first decision and Redis ACK have not.
	if err = pools.Worker.WithinTenantTx(ctx, key.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		_, beginErr := st.WithLease(lease.Token).BeginTurn(txCtx, tx, store.BeginTurnParams{
			TenantID: key.TenantID, SessionID: key.SessionID, ExpectedTurnClock: &cmd.ExpectedTurnClock,
		})
		return beginErr
	}); err != nil {
		t.Fatal(err)
	}
	deleteSessionLease(ctx, t, client, turns, key)
	makeRecoveryEntryDueNow(ctx, t, client, turns, key, time.Now().Add(-time.Minute))
	checkRecoveryHead(t, pools.Worker, st, key, 2, 2, true)
	before, err := turns.Inspect(ctx, key)
	if err != nil || before.Running || before.MessageID != "" || len(before.Pending) != 1 || before.Pending[0].MessageID != cmd.MessageID {
		t.Fatalf("expected an unacknowledged command: view=%+v err=%v", before, err)
	}

	var wakes []domain.WakeupRequest
	wd := watchdog.New(turns, watchdog.NewSessionInspector(pools.Worker, turns), func(_ context.Context, req domain.WakeupRequest) error {
		wakes = append(wakes, req)
		return nil
	}, watchdog.Config{})
	wantWake := domain.WakeupRequest{TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonRecovery}
	if got, sweepErr := wd.Sweep(ctx); sweepErr != nil || got != (watchdog.SweepReport{Scanned: 1, Woken: 1}) || len(wakes) != 1 || wakes[0] != wantWake {
		t.Fatalf("standalone command recovery: report=%+v wakes=%+v err=%v", got, wakes, sweepErr)
	}
	// The preceding success does not belong to the still-undecided command.
	checkRecoveryHead(t, pools.Worker, st, key, 2, 2, true)
	after, err := turns.Inspect(ctx, key)
	if err != nil || after.Running || after.MessageID != "" || after.Cancel != nil || len(after.Pending) != 1 || after.Pending[0] != before.Pending[0] {
		t.Fatalf("sweep changed the command: view=%+v err=%v", after, err)
	}
	if page, readErr := turns.Read(ctx, key, cmd.MessageID, ""); readErr != nil || page.Result != nil {
		t.Fatalf("premature command receipt: result=%+v err=%v", page.Result, readErr)
	}

	model := &wdScriptedModel{profile: defaultTestProfile()}
	var handoffs []domain.WakeupRequest
	runSingleTurnSync(ctx, t, pools.Worker, st, model, turns, key, &handoffs)
	page, err := turns.Read(ctx, key, cmd.MessageID, "")
	if err != nil || page.Result == nil || page.Result.Code != "" {
		t.Fatalf("valid progress must succeed after takeover: result=%+v err=%v", page.Result, err)
	}
	var settledClock int64
	if err = pools.Worker.WithinTenantRead(ctx, key.TenantID, func(readCtx context.Context, r db.Reader) error {
		session, readErr := st.GetSession(readCtx, r, key.TenantID, key.SessionID)
		if readErr != nil {
			return readErr
		}
		settledClock = session.TurnClock
		record, found, readErr := st.FindInput(readCtx, r, key.TenantID, key.SessionID, "progress:"+cmd.MessageID)
		if readErr != nil {
			return readErr
		}
		if session.TurnOpen || session.HeadCommitIndex != 3 || !found || record.CommitIndex != 3 || record.Payload != (domain.ProgressNotePayload{Message: "report ready"}) {
			t.Errorf("expected one committed progress note and a closed turn: session=%+v record=%+v", session, record)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Neither a retried admission nor a duplicate wake may issue another turn.
	if queued, retryErr := turns.AdmitControl(ctx, key, "", cmd); retryErr != nil || queued {
		t.Fatalf("duplicate progress: queued=%t err=%v", queued, retryErr)
	}
	runSingleTurnSync(ctx, t, pools.Worker, st, model, turns, key, &handoffs)
	checkRecoveryHead(t, pools.Worker, st, key, settledClock, 3, false)
	if retry, readErr := turns.Read(ctx, key, cmd.MessageID, ""); readErr != nil || retry.Result == nil || *retry.Result != *page.Result {
		t.Fatalf("duplicate wake changed the receipt: result=%+v err=%v", retry.Result, readErr)
	}
	if model.calls != 0 || len(handoffs) != 0 || isInRecoveryIndex(ctx, t, client, turns, key) {
		t.Fatalf("progress left work behind: calls=%d handoffs=%+v", model.calls, handoffs)
	}
}

func TestWatchdogStopAfterClaimVerificationKeepsTimerCancellable(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	for _, target := range []string{"message", "customer_turn", "system_origin_without_owner"} {
		t.Run(target, func(t *testing.T) {
			ctx := t.Context()
			client := redistest.Connect(t).NewClient(t)
			turns := store.NewTurnStore(client)
			tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7().String()
			id, idErr := turncontrol.SessionID(tenant, actor, conv)
			if idErr != nil {
				t.Fatal(idErr)
			}
			key := store.TurnKey{TenantID: tenant, SessionID: id}
			msg := uuid.NewV7().String()
			timer := domain.PendingToolCall{
				InstanceID: domain.NewToolInstanceID(), CallID: "timer", Name: domain.AwaitEventToolName, Kind: domain.PendingCallKindAwaitEvent,
				TimeoutAt: new(time.Now().UTC().Add(time.Hour)), Arguments: []byte(`{"message":"later","timeout":3600}`),
			}
			system := target == "system_origin_without_owner"
			seedSessionCommits(t, pools.Worker, st, key, !system,
				[]store.CommitInput{{SourceEventID: msg, Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "wait"}}}}},
				[]store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{timer}}}},
			)
			clock := int64(1)
			if system {
				// The original parked clock remains a valid stop target until
				// the system owner parks again, even if its Redis state is lost.
				if txErr := pools.Worker.WithinTenantTx(ctx, tenant, nil, func(c context.Context, tx db.Tx) error {
					_, err := st.BeginTurn(c, tx, store.BeginTurnParams{TenantID: tenant, SessionID: id, TurnOpenMode: store.TurnOpenModeSystemStart})
					return err
				}); txErr != nil {
					t.Fatal(txErr)
				}
				clock++
			} else {
				wdAcquireAndAck(t, turns, key, store.TurnControl{MessageID: msg, Payload: `{"text":"wait"}`})
				deleteSessionLease(ctx, t, client, turns, key)
			}
			makeRecoveryEntryDueNow(ctx, t, client, turns, key, time.Now().Add(-time.Minute))

			// Accept Stop after VerifyRecoveryClaim, before opening the PG
			// transaction. Drop the stop wakeup so only recovery can settle it.
			chat := sessionoperator.New(pools.App, st, turns, ignoreWakeup, nil)
			pool := beforeRecoveryLock{TenantTransactor: pools.Worker, before: func(c context.Context) error {
				c = authctx.WithContext(c, authctxtest.Customer(actor, tenant, public.PermChatUse, public.PermProvidersRead))
				if target == "message" {
					return chat.StopTurn(c, tenant, actor, conv, msg, nil)
				}
				return chat.StopTurnTarget(c, tenant, actor, conv, op.TurnTarget{TurnClock: 1}, nil)
			}}
			wd := watchdog.New(turns, watchdog.NewSessionInspector(pool, turns), ignoreWakeup, watchdog.Config{})
			if got, err := wd.Sweep(ctx); err != nil || got != (watchdog.SweepReport{Scanned: 1, Skipped: 1, Stale: 1}) {
				t.Fatalf("stop did not invalidate the claim: %+v, %v", got, err)
			}
			checkRecoveryHead(t, pools.Worker, st, key, clock, 2, true)
			requireRecoveryWake(t, pools.Worker, client, turns, key)
			view, inspectErr := turns.Inspect(ctx, key)
			if inspectErr != nil || view.Cancel == nil || view.Cancel.StopID == "" || len(view.Pending) != 0 {
				t.Fatalf("missing stop or unexpected recovery input: %+v, %v", view, inspectErr)
			}
			model := &wdScriptedModel{profile: defaultTestProfile()}
			var wakes []domain.WakeupRequest
			runSingleTurnSync(ctx, t, pools.Worker, st, model, turns, key, &wakes)
			if model.calls != 0 || len(wakes) != 0 || isInRecoveryIndex(ctx, t, client, turns, key) {
				t.Fatalf("stop left work: calls=%d wakes=%v", model.calls, wakes)
			}
			if readErr := pools.Worker.WithinTenantRead(ctx, tenant, func(c context.Context, r db.Reader) error {
				session, err := st.GetSession(c, r, tenant, id)
				if err != nil {
					return err
				}
				if session.TurnOpen || session.NextAwaitTimeoutAt != nil || session.HeadCommitIndex != 3 {
					t.Fatalf("timer still armed or extra commits: %+v", session)
				}
				records, err := st.GetCommitExact(c, r, store.GetCommitExactParams{TenantID: tenant, SessionID: id, CommitIndex: 3})
				if err != nil {
					return err
				}
				var cancelled, cleared, failed bool
				for _, rec := range records {
					switch p := rec.Payload.(type) {
					case domain.CompletedToolPayload:
						cancelled = p.Call.InstanceID == timer.InstanceID && p.SettlementKind == domain.SettlementCancelled
					case domain.PendingToolsSnapshotPayload:
						cleared = len(p.Calls) == 0
					case domain.CompletedFailurePayload:
						failed = p.Kind == domain.FailureKindCancelled && p.CancelID == view.Cancel.StopID
					}
				}
				if !cancelled || !cleared || !failed {
					t.Fatalf("accepted stop did not settle the timer: %+v", records)
				}
				return nil
			}); readErr != nil {
				t.Fatal(readErr)
			}
		})
	}
}

func TestWatchdogPresealRejectsStaleClaimAndSuccessor(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	seedSessionCommits(t, pools.Worker, st, key, true)
	makeRecoveryEntryDueNow(ctx, t, client, turns, key, time.Now().Add(-time.Minute))
	res, err := turns.ClaimDueRecovery(ctx, key, store.RecoveryClaimOptions{})
	if err != nil || res.Claim == nil {
		t.Fatalf("claim: %+v, %v", res, err)
	}
	inspector := watchdog.NewSessionInspector(pools.Worker, turns)
	stale := *res.Claim
	stale.Token = uuid.NewV4().String()
	if _, err = inspector(ctx, stale); !errors.Is(err, store.ErrTurnLeaseLost) {
		t.Fatalf("accepted a different claim token: %v", err)
	}
	checkRecoveryHead(t, pools.Worker, st, key, 1, 0, true)
	var successor store.TurnLease
	pool := beforeRecoveryLock{TenantTransactor: pools.Worker, before: func(ctx context.Context) error {
		if _, admitErr := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: "successor", ExpectedTurnClock: 1, Payload: `{"text":"start"}`}); admitErr != nil {
			return admitErr
		}
		var ok bool
		var acquireErr error
		successor, ok, acquireErr = turns.Acquire(ctx, key)
		if !ok || acquireErr != nil {
			t.Fatalf("acquire successor: %t %v", ok, acquireErr)
		}
		return pools.Worker.WithinTenantTx(ctx, key.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
			_, beginErr := st.WithLease(successor.Token).BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: key.TenantID, SessionID: key.SessionID})
			return beginErr
		})
	}}
	if _, err = watchdog.NewSessionInspector(pool, turns)(ctx, *res.Claim); !errors.Is(err, store.ErrTurnLeaseLost) {
		t.Fatalf("lost PG fencing: %v", err)
	}
	if _, err = inspector(ctx, *res.Claim); !errors.Is(err, store.ErrTurnLeaseLost) {
		t.Fatalf("accepted stale Redis claim: %v", err)
	}
	checkRecoveryHead(t, pools.Worker, st, key, 2, 0, true)
	if err = turns.Verify(ctx, successor); err != nil {
		t.Fatal(err)
	}
	view, err := turns.Inspect(ctx, key)
	if err != nil || len(view.Pending) != 1 || view.Pending[0].MessageID != "successor" {
		t.Fatalf("lost concurrent admission: %+v %v", view, err)
	}
}
