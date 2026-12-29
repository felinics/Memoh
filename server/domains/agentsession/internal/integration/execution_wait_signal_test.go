package integration_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	agentjobs "github.com/felinics/memoh/v2/server/domains/agentsession/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/watchdog"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type deniedConnector struct {
	t    *testing.T
	seen chan public.ExecutionRequest
}

// Pause the signal after PostgreSQL has returned the old pending snapshot,
// before the worker can observe the lease in Redis.
type waitSnapshotGate struct {
	explainTracer
	once   sync.Once
	read   chan struct{}
	resume chan struct{}
}

func newDeniedConnector(t *testing.T) *deniedConnector {
	t.Helper()
	return &deniedConnector{t: t, seen: make(chan public.ExecutionRequest, 3)}
}

func (*deniedConnector) WorkspaceCapabilities(context.Context, public.BindingRequest) (public.WorkspaceCapabilities, error) {
	return public.WorkspaceCapabilities{}, nil
}

func (c *deniedConnector) StartExecution(context.Context, public.ExecutionRequest) (public.ExecutionResult, error) {
	c.t.Error("worker replayed the start")
	return public.ExecutionResult{}, errors.New("unexpected start")
}

func (c *deniedConnector) ApplyPatch(context.Context, public.Invocation) (*patch.Result, error) {
	c.t.Error("replacement worker replayed the patch")
	return nil, errors.New("unexpected patch")
}

func (c *deniedConnector) StopExecution(context.Context, public.ExecutionRequest) (public.ExecutionResult, error) {
	c.t.Error("a foreign stop reached the connector")
	return public.ExecutionResult{}, errors.New("unexpected stop")
}

func (c *deniedConnector) WriteStdin(context.Context, public.ExecutionRequest) (public.InputResult, error) {
	c.t.Error("unauthorized write_stdin reached the connector")
	return public.InputResult{}, errors.New("unexpected write_stdin")
}

func (c *deniedConnector) ReadOutput(context.Context, public.ExecutionRequest) (public.OutputResult, error) {
	c.t.Error("unauthorized output read reached the connector")
	return public.OutputResult{}, errors.New("unexpected read")
}

func (c *deniedConnector) InspectExecution(ctx context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
	select {
	case c.seen <- req:
		return public.ExecutionResult{}, errors.New("revoked at connector")
	case <-ctx.Done():
		return public.ExecutionResult{}, ctx.Err()
	}
}

func TestExecutionWaitNoticeDuringParkRechecksAccessAfterRestart(t *testing.T) {
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	turns := store.NewTurnStore(client)
	if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: "original", Payload: `{}`}); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t, %v", ok, err)
	}
	deadline := time.Now().UTC().Add(time.Minute)
	call := domain.PendingToolCall{
		Name: "spawn_script", CallID: "reused", InstanceID: domain.NewToolInstanceID(), DispatchID: uuid.NewV7().String(),
		Kind: domain.PendingCallKindAwaitExecution, ExecutionID: "exec_01jzj5f4esed2rrhxjb06pnpfm",
		WorkspaceID: workspace.NewWorkspaceID().String(), TimeoutAt: &deadline, Arguments: []byte(`{"script":"true","yield_time_ms":30000}`),
	}
	calls := []domain.PendingToolCall{call}
	seedPendingSessionForEPQ(ctx, t, pools.Worker, st.WithLease(lease.Token), key.TenantID, key.SessionID, calls)
	ackOpeningControl(ctx, t, turns, lease, "original")
	denied := newDeniedConnector(t)
	queue := jobstest.NewFakeEnqueuer(nil)
	deps := agentsession.Dependencies{Pool: pools.Worker, Redis: client, Worker: true, WakeupEnqueuer: queue, WorkspaceOperations: denied}
	first := agentsession.New(agentsession.DefaultConfig(), deps)
	reg := first.BuildWakeupRegistry()
	notice := agentjobs.ExecutionWaitJobArgs{
		TenantID: key.TenantID.String(), SessionID: key.SessionID.String(), InstanceID: call.InstanceID,
		WorkspaceID: call.WorkspaceID, ExecutionID: call.ExecutionID, EventID: uuid.NewV7().String(),
	}
	stale := notice
	stale.InstanceID = domain.NewToolInstanceID()
	if err = reg.Execute(ctx, stale, jobs.ExecMeta{}); err != nil {
		t.Fatalf("unrelated instance reached the active owner: %v", err)
	}
	turns.SetWaitScheduler(func(ctx context.Context, k store.TurnKey, pending []domain.PendingToolCall) error {
		if scheduleErr := agentjobs.ScheduleExecutionWaits(ctx, queue, k.TenantID, k.SessionID, pending); scheduleErr != nil {
			return scheduleErr
		}
		if signalErr := reg.Execute(ctx, notice, jobs.ExecMeta{}); !jobs.IsSnooze(signalErr) {
			t.Fatalf("signal acknowledged before park: %v", signalErr)
		}
		return nil
	})
	if parked, parkErr := turns.Park(ctx, lease, calls); !parked || parkErr != nil {
		t.Fatalf("park: %t, %v", parked, parkErr)
	}
	if err = first.Close(); err != nil {
		t.Fatal(err)
	}
	worker := agentsession.New(agentsession.DefaultConfig(), deps)
	if err = worker.StartTurns(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stop, done := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer done()
		if stopErr := errors.Join(worker.StopTurns(stop), worker.Close()); stopErr != nil {
			t.Error(stopErr)
		}
	})
	sub, err := turns.SubscribeState(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()
	reg = worker.BuildWakeupRegistry()
	if err = reg.Execute(ctx, notice, jobs.ExecMeta{}); err != nil {
		t.Fatal(err)
	}
	want := executionRequestFor(t, lease, call)
	select {
	case req := <-denied.seen:
		if !req.HasWellFormedWorkerFence() || req.WorkerFence == lease.WorkerFence() {
			t.Fatal("resumed inspection must use a fresh worker lease")
		}
		want.WorkerFence = req.WorkerFence
		if req != want {
			t.Fatalf("resumed the wrong inspection: %+v", req)
		}
	case <-ctx.Done():
		t.Fatal("deferred notice did not reach the connector")
	}
	assertDeniedWait(ctx, t, pools.Worker, key, call, sub, 0)
	if err = reg.Execute(ctx, notice, jobs.ExecMeta{}); err != nil || len(denied.seen) != 0 {
		t.Fatalf("settled instance accepted a late notice: %v", err)
	}
}

func (g *waitSnapshotGate) TraceBatchQuery(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	if !strings.HasPrefix(data.SQL, "-- name: GetTurnSnapshot :") {
		return
	}
	g.once.Do(func() {
		close(g.read)
		select {
		case <-g.resume:
		case <-ctx.Done():
		}
	})
}

func TestExecutionWaitLateWakeLeavesParkedSiblingAlone(t *testing.T) {
	for _, signal := range []string{"deadline", "notice"} {
		t.Run(signal, func(t *testing.T) {
			t.Parallel()
			checkLateExecutionWake(t, signal)
		})
	}
}

func checkLateExecutionWake(t *testing.T, signal string) {
	t.Helper()
	_, pools, st := openTestEnv(t)
	cache := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(cache)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	opening := uuid.NewV7().String()
	if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: opening, Payload: `{}`}); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t, %v", ok, err)
	}
	call, sibling := orphanCall(time.Now().UTC().Add(-time.Second)), orphanCall(time.Now().UTC().Add(time.Minute))
	sibling.WorkspaceID = call.WorkspaceID
	call.AwaitMeta, sibling.AwaitMeta = store.ExecutionWaitAnchor(opening), store.ExecutionWaitAnchor(opening)
	seedPendingSessionForEPQ(ctx, t, pools.Worker, st.WithLease(lease.Token), key.TenantID, key.SessionID, []domain.PendingToolCall{call, sibling})
	ackOpeningControl(ctx, t, turns, lease, opening)
	if ok, err = turns.Relinquish(ctx, lease, true); err != nil || !ok {
		t.Fatalf("handoff: %t, %v", ok, err)
	}
	sub, err := turns.SubscribeState(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()
	waitForPark := func() {
		t.Helper()
		for {
			view, readErr := turns.Inspect(ctx, key)
			if readErr != nil || view.MessageID != opening || view.Cancel != nil || len(view.Pending) != 0 {
				t.Fatalf("lost parked turn: %+v, %v", view, readErr)
			}
			if !view.Running {
				return
			}
			if _, readErr = sub.Next(ctx); readErr != nil {
				t.Fatal(readErr)
			}
		}
	}
	connector := newOrphanConnector(t)
	owner := orphanWorker(ctx, t, pools.Worker, cache, connector)
	wake := agentjobs.WakeupJobArgs{TenantID: key.TenantID.String(), SessionID: key.SessionID.String(), Reason: domain.WakeupReasonHandoff}
	if err = owner.Execute(ctx, wake, jobs.ExecMeta{}); err != nil {
		t.Fatal(err)
	}
	first := connector.inspect(ctx, t, call)
	gate := &waitSnapshotGate{read: make(chan struct{}), resume: make(chan struct{})}
	cfg := pools.Worker.RawPool().Config()
	cfg.ConnConfig.Tracer = gate
	raw, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	traced := db.NewPool(raw)
	t.Cleanup(traced.Close)
	denied := newDeniedConnector(t)
	late := orphanWorker(ctx, t, traced, cache, denied)
	args := agentjobs.ExecutionWaitJobArgs{
		TenantID: wake.TenantID, SessionID: wake.SessionID, InstanceID: call.InstanceID,
		WorkspaceID: call.WorkspaceID, ExecutionID: call.ExecutionID, Deadline: *call.TimeoutAt,
	}
	if signal == "notice" {
		args.Deadline, args.EventID = time.Time{}, uuid.NewV7().String()
	}
	done := make(chan error, 1)
	go func() { done <- late.Execute(ctx, args, jobs.ExecMeta{}) }()
	select {
	case <-gate.read:
	case err = <-done:
		t.Fatalf("signal missed the pending snapshot: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	connector.replyAtDeadline(ctx, t, first)
	check := connector.inspect(ctx, t, sibling)
	check.reply <- public.ExecutionResult{ExecutionID: check.request.ExecutionID, Phase: workspace.ExecutionPhaseRunning}
	waitForPark()
	before := orphanSnapshot(ctx, t, pools.Worker, key)
	assertTimedOutWait(ctx, t, pools.Worker, key, call)
	close(gate.resume)
	select {
	case err = <-done:
		if (signal == "deadline" && !jobs.IsSnooze(err)) || (signal == "notice" && err != nil) {
			t.Fatalf("late signal handoff: %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	waitForPark()
	after := orphanSnapshot(ctx, t, pools.Worker, key)
	if len(denied.seen) != 0 || after.Session != before.Session || !after.Session.TurnOpen ||
		len(after.State.PendingCalls) != 1 || !after.State.PendingCalls[0].Equal(sibling) {
		t.Fatal("late signal inspected or changed the parked sibling")
	}
	args.InstanceID, args.Deadline, args.EventID = sibling.InstanceID, time.Time{}, uuid.NewV7().String()
	if err = late.Execute(ctx, args, jobs.ExecMeta{}); err != nil {
		t.Fatal(err)
	}
	select {
	case req := <-denied.seen:
		if req.InstanceID != sibling.InstanceID || req.DispatchID != sibling.DispatchID {
			t.Fatalf("wrong sibling inspection: %+v", req)
		}
	case <-ctx.Done():
		t.Fatal("a matching notice could not wake the parked sibling")
	}
}

func assertTimedOutWait(ctx context.Context, t *testing.T, pool *db.Pool, key store.TurnKey, call domain.PendingToolCall) {
	t.Helper()
	var record domain.CommitRecord
	err := pool.WithinTenantRead(ctx, key.TenantID, func(ctx context.Context, r db.Reader) error {
		var err error
		record, _, err = store.New().GetLatestCommitByType(ctx, r, store.GetLatestCommitByTypeParams{
			TenantID: key.TenantID, SessionID: key.SessionID, CommitType: domain.CommitTypeWorkCompletedTool,
		})
		return err
	})
	completed, ok := record.Payload.(domain.CompletedToolPayload)
	if err != nil || !ok || !domain.ToolCallMatchesPending(completed.Call, call) || completed.Result.IsError {
		t.Fatalf("missing deadline settlement: %+v, %v", record.Payload, err)
	}
	want := `{"execution_id":"` + call.ExecutionID + `","timed_out":true,"phase":"running","exited_event_id":"terminal:` + call.ExecutionID + `:exited",
		"stdout":{"data":"partial","offset":0,"next_offset":7,"eof":false,"truncated":true,"lost":false,"unavailable":false,"original_token_count":2}}`
	if !domain.JSONValuesEqualLossless(completed.Result.Output, []byte(want)) {
		t.Fatal("timeout lost output status, inferred an exit or accepted a stale result")
	}
}

func waitForExecutionResult(ctx context.Context, t *testing.T, pool *db.Pool, key store.TurnKey, call domain.PendingToolCall, sub *redis.SignalSubscription, after int64) domain.ToolResult {
	t.Helper()
	st := store.New()
	for {
		var record domain.CommitRecord
		var found bool
		err := pool.WithinTenantRead(ctx, key.TenantID, func(ctx context.Context, r db.Reader) error {
			var err error
			record, found, err = st.GetLatestCommitByType(ctx, r, store.GetLatestCommitByTypeParams{
				TenantID: key.TenantID, SessionID: key.SessionID, CommitType: domain.CommitTypeWorkCompletedTool,
			})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if found && record.CommitIndex > after {
			completed, ok := record.Payload.(domain.CompletedToolPayload)
			if !ok || !domain.ToolCallMatchesPending(completed.Call, call) {
				t.Fatal("settlement did not match the exact tool instance")
			}
			return completed.Result
		}
		if _, err := sub.Next(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

func assertDeniedWait(ctx context.Context, t *testing.T, pool *db.Pool, key store.TurnKey, call domain.PendingToolCall, sub *redis.SignalSubscription, after int64) {
	t.Helper()
	settled := waitForExecutionResult(ctx, t, pool, key, call, sub, after)
	var result map[string]string
	if err := json.Unmarshal(settled.Output, &result); !settled.IsError || err != nil || len(result) != 1 || result["error"] == "" || strings.Contains(result["error"], "revoked at connector") {
		t.Fatal("expected only a sanitized error, no inferred outcome")
	}
}

func TestWatchdogPreservesValidExecutionWait(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	client := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(client)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	now := time.Now().UTC()
	deadline := now.Add(time.Minute)

	seedWait := func(owner string) (store.TurnKey, domain.PendingToolCall) {
		t.Helper()
		key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
		call := orphanCall(deadline)
		call.AwaitMeta = store.ExecutionWaitAnchor(owner)
		if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: owner, Payload: `{}`}); err != nil {
			t.Fatal(err)
		}
		lease, ok, err := turns.Acquire(ctx, key)
		if err != nil || !ok {
			t.Fatalf("acquire: %t, %v", ok, err)
		}
		seedPendingSessionForEPQ(ctx, t, pools.Worker, st.WithLease(lease.Token), key.TenantID, key.SessionID, []domain.PendingToolCall{call})
		ackOpeningControl(ctx, t, turns, lease, owner)
		if _, err = turns.Relinquish(ctx, lease, true); err != nil {
			t.Fatal(err)
		}
		return key, call
	}

	// Case 1: unparked execution wait with a live owner receipt wakes without closing turn_open.
	unparkedKey, unparkedCall := seedWait(uuid.NewV7().String())
	makeRecoveryEntryDueNow(ctx, t, client, turns, unparkedKey, now.Add(-time.Second))
	var wakes []domain.WakeupRequest
	wd := watchdog.New(turns, watchdog.NewSessionInspector(pools.Worker, turns), func(_ context.Context, req domain.WakeupRequest) error {
		wakes = append(wakes, req)
		return nil
	}, watchdog.Config{Now: func() time.Time { return now }})
	rep, err := wd.Sweep(ctx)
	if err != nil || rep.Woken != 1 || rep.Removed != 0 || len(wakes) != 1 || wakes[0].SessionID != unparkedKey.SessionID {
		t.Fatalf("unparked wait sweep: report=%+v wakes=%+v err=%v", rep, wakes, err)
	}
	snap := orphanSnapshot(ctx, t, pools.Worker, unparkedKey)
	if !snap.Session.TurnOpen || len(snap.State.PendingCalls) != 1 || !snap.State.PendingCalls[0].Equal(unparkedCall) {
		t.Fatalf("watchdog closed or altered unparked execution wait: %+v", snap)
	}

	// Case 2: vacant Redis state with open execution wait removes stale index entry without closing or waking.
	vacantKey := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	vacantCall := orphanCall(deadline)
	seedPendingSessionForEPQ(ctx, t, pools.Worker, st.WithLease("dead"), vacantKey.TenantID, vacantKey.SessionID, []domain.PendingToolCall{vacantCall})
	makeRecoveryEntryDueNow(ctx, t, client, turns, vacantKey, now.Add(-time.Second))
	makeRecoveryEntryDueNow(ctx, t, client, turns, unparkedKey, now.Add(time.Hour))
	wakes = nil
	rep, err = wd.Sweep(ctx)
	if err != nil || rep.Removed != 1 || rep.Woken != 0 || len(wakes) != 0 || isInRecoveryIndex(ctx, t, client, turns, vacantKey) {
		t.Fatalf("vacant wait sweep: report=%+v wakes=%+v err=%v", rep, wakes, err)
	}
	snap = orphanSnapshot(ctx, t, pools.Worker, vacantKey)
	if !snap.Session.TurnOpen || len(snap.State.PendingCalls) != 1 || !snap.State.PendingCalls[0].Equal(vacantCall) {
		t.Fatalf("watchdog closed or altered vacant execution wait: %+v", snap)
	}
}
