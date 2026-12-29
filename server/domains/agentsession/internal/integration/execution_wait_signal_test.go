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
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	operator "github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/watchdog"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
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
	if signalErr := reg.Execute(ctx, notice, jobs.ExecMeta{}); !jobs.IsSnooze(signalErr) {
		t.Fatalf("signal acknowledged before park: %v", signalErr)
	}
	if parked, parkErr := turns.Park(ctx, lease, store.TurnControl{MessageID: "original", Scope: store.ScopeClient}, calls); !parked || parkErr != nil {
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
	for _, tc := range []struct {
		name    string
		signal  string
		sibling string
	}{
		{name: "deadline", signal: "deadline", sibling: "future"},
		{name: "notice", signal: "notice", sibling: "future"},
		{name: "notice_nil_sibling", signal: "notice", sibling: "nil"},
		{name: "notice_expired_sibling", signal: "notice", sibling: "expired"},
		{name: "notice_immediate_sibling", signal: "notice", sibling: "immediate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkLateExecutionWake(t, tc.signal, tc.sibling)
		})
	}
}

func checkLateExecutionWake(t *testing.T, signal, siblingMode string) {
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
	now := time.Now().UTC()
	sibDeadline := now.Add(time.Minute)
	call, sibling := orphanCall(now.Add(-time.Second)), orphanCall(sibDeadline)
	sibling.WorkspaceID = call.WorkspaceID
	switch siblingMode {
	case "nil":
		sibling.TimeoutAt = nil
	case "expired":
		past := now.Add(-2 * time.Second)
		sibling.TimeoutAt = &past
	case "immediate":
		sibling.ImmediateOutcome = []byte(`{"status":"ready"}`)
	}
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
	if siblingMode == "future" {
		check.reply <- public.ExecutionResult{ExecutionID: check.request.ExecutionID, Phase: workspace.ExecutionPhaseRunning}
		waitForPark()
	} else {
		// Drop the owner's lease before B finishes while keeping current in place.
		deleteSessionLease(ctx, t, cache, turns, key)
	}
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
		t.Fatal("late signal inspected or changed the sibling")
	}
	if siblingMode != "future" {
		if !isInRecoveryIndex(ctx, t, cache, turns, key) {
			t.Fatal("late signal removed recovery index for unparkable sibling")
		}
		makeRecoveryEntryDueNow(ctx, t, cache, turns, key, now.Add(-time.Second))
		var woke bool
		wd := watchdog.New(turns, watchdog.NewSessionInspector(pools.Worker, turns), func(c context.Context, req domain.WakeupRequest) error {
			woke = true
			return late.Execute(c, agentjobs.WakeupJobArgs{
				TenantID: req.TenantID.String(), SessionID: req.SessionID.String(), Reason: req.Reason,
			}, jobs.ExecMeta{})
		}, watchdog.Config{Now: func() time.Time { return now }})
		if rep, sweepErr := wd.Sweep(ctx); sweepErr != nil || !woke || rep.Woken != 1 {
			t.Fatalf("watchdog did not wake unparkable sibling: woke=%t rep=%+v err=%v", woke, rep, sweepErr)
		}
	} else {
		args.InstanceID, args.Deadline, args.EventID = sibling.InstanceID, time.Time{}, uuid.NewV7().String()
		if err = late.Execute(ctx, args, jobs.ExecMeta{}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case req := <-denied.seen:
		if req.InstanceID != sibling.InstanceID || req.DispatchID != sibling.DispatchID {
			t.Fatalf("wrong sibling inspection: %+v", req)
		}
	case <-ctx.Done():
		t.Fatal("could not wake the sibling")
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

// seedSystemWait leaves an execution wait in a turn opened by a system control.
// Its acknowledged owner loses the lease before parking.
func seedSystemWait(ctx context.Context, t *testing.T, pool *db.Pool, st *store.Store, turns *store.TurnStore, call domain.PendingToolCall) (store.TurnLease, string, domain.Session) {
	t.Helper()
	key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
	control := eventControl(t)
	if _, err := turns.AdmitSystemControl(ctx, key, control); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire system turn: %t, %v", ok, err)
	}
	owned := st.WithLease(lease.Token)
	seedPendingSessionForEPQ(ctx, t, pool, owned, key.TenantID, key.SessionID, []domain.PendingToolCall{call})
	var session domain.Session
	if err = pool.WithinTenantTx(ctx, key.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		var beginErr error
		session, beginErr = owned.BeginTurn(ctx, tx, store.BeginTurnParams{
			TenantID: key.TenantID, SessionID: key.SessionID, TurnOpenMode: store.TurnOpenModeSystemStart,
		})
		return beginErr
	}); err != nil || session.SystemOriginTurnClock == nil {
		t.Fatalf("open system turn: %+v, %v", session, err)
	}
	view, err := turns.Inspect(ctx, key)
	if err != nil || len(view.Pending) != 1 {
		t.Fatalf("inspect system control: %+v, %v", view, err)
	}
	owner := store.NewInternalOwnerID()
	if err = turns.AckInternal(ctx, lease, view.Pending[0], owner, store.InternalTurnTarget{
		RevertClock: session.RevertClock, OriginTurnClock: *session.SystemOriginTurnClock, TurnClock: session.TurnClock,
	}); err != nil {
		t.Fatal(err)
	}
	if ok, err = turns.Relinquish(ctx, lease, true); err != nil || !ok {
		t.Fatalf("lose system owner: %t, %v", ok, err)
	}
	return lease, owner, session
}

func TestSystemOwnerSettlesExecutionWait(t *testing.T) {
	_, pools, st := openTestEnv(t)
	for _, signal := range []string{"notice", "deadline"} {
		t.Run(signal, func(t *testing.T) {
			cache := redistest.Connect(t).NewClient(t)
			turns := store.NewTurnStore(cache)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			if signal == "notice" {
				// Drive conversion through a real Runner under a confirmed system owner so
				// we assert exact single scheduling, Sweep takeover, and 3 distinct fences.
				key := store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
				ctrl := eventControl(t)
				if _, err := turns.AdmitSystemControl(ctx, key, ctrl); err != nil {
					t.Fatal(err)
				}
				lease, ok, err := turns.Acquire(ctx, key)
				if err != nil || !ok {
					t.Fatalf("acquire system turn: %t, %v", ok, err)
				}
				owned := st.WithLease(lease.Token)
				settings := domain.LlmSettingsSnapshotPayload{
					ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "mock-model",
					Cwd: &domain.WorkspaceCwd{EnvironmentID: waitWorkspace, Path: "project"},
				}
				var before domain.Session
				if err = pools.Worker.WithinTenantTx(ctx, key.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
					if _, cErr := owned.CreateSession(txCtx, tx, store.CreateSessionParams{ID: key.SessionID, TenantID: key.TenantID}); cErr != nil {
						return cErr
					}
					// Complete an initial user turn so turn_clock >= 1 before opening a system turn.
					first, bErr := owned.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: key.TenantID, SessionID: key.SessionID})
					if bErr != nil {
						return bErr
					}
					if _, aErr := owned.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
						TenantID: key.TenantID, SessionID: key.SessionID, Fence: first.Fence(), CloseTurn: true,
						Commits: []store.CommitInput{{Payload: settings}, {Payload: domain.CompletedSuccessPayload{}}},
					}); aErr != nil {
						return aErr
					}
					before, bErr = owned.BeginTurn(txCtx, tx, store.BeginTurnParams{
						TenantID: key.TenantID, SessionID: key.SessionID, TurnOpenMode: store.TurnOpenModeSystemStart,
					})
					if bErr != nil {
						return bErr
					}
					res, aErr := owned.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
						TenantID: key.TenantID, SessionID: key.SessionID, Fence: before.Fence(),
						Commits: []store.CommitInput{{Payload: domain.ResumePayload{Reason: domain.ResumeReasonRecovery}}},
					})
					if aErr == nil {
						before.HeadCommitIndex, before.MainTrackCommitIndex = res.CommitIndex, res.CommitIndex
					}
					return aErr
				}); err != nil || before.SystemOriginTurnClock == nil || *before.SystemOriginTurnClock <= 0 {
					t.Fatalf("open system turn: %+v, %v", before, err)
				}
				view, err := turns.Inspect(ctx, key)
				if err != nil || len(view.Pending) != 1 {
					t.Fatalf("inspect system control: %+v, %v", view, err)
				}
				owner := store.NewInternalOwnerID()
				if err = turns.AckInternal(ctx, lease, view.Pending[0], owner, store.InternalTurnTarget{
					RevertClock: before.RevertClock, OriginTurnClock: *before.SystemOriginTurnClock, TurnClock: before.TurnClock,
				}); err != nil {
					t.Fatal(err)
				}
				if ok, err = turns.Relinquish(ctx, lease, true); err != nil || !ok {
					t.Fatalf("relinquish system turn: %t, %v", ok, err)
				}

				sub, err := turns.SubscribeState(ctx, key)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = sub.Close() }()
				var scheduleCount int
				var scheduledMu sync.Mutex
				var scheduledCall domain.PendingToolCall
				connector := newOrphanConnector(t)
				execConn := &claimingExecutionConnector{
					onInspect: connector.InspectExecution,
					onRead:    connector.ReadOutput,
				}
				models := newScriptedModelResolver(stepOutput(llm.FinishReasonToolCalls,
					toolCallEvent("sys_sp", "spawn_script", `{"script":"sleep 10","name":"SysWait","yield_time_ms":60000}`),
				))
				r := runner.New(
					pools.Worker, st, models, turns,
					func(context.Context, domain.WakeupRequest) error { return nil },
					nil, 2,
					runner.WithWorkspaceOperations(execConn),
					runner.WithExecutionWaitScheduler(func(_ context.Context, _ db.WriteTx, tenantID uuid.UUID, sessionID public.SessionID, call domain.PendingToolCall) error {
						scheduledMu.Lock()
						defer scheduledMu.Unlock()
						if tenantID != key.TenantID || sessionID != key.SessionID || !call.HasExecutionDeadline() {
							return errors.New("unexpected schedule args")
						}
						scheduleCount++
						scheduledCall = call
						return nil
					}),
				)
				if err = r.Start(ctx); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = r.Stop(context.WithoutCancel(ctx)) })
				if err = r.Wake(ctx, domain.WakeupRequest{TenantID: key.TenantID, SessionID: key.SessionID, Reason: domain.WakeupReasonHandoff}); err != nil {
					t.Fatal(err)
				}
				lostCheck := connector.inspections.next(ctx, t, "initial system inspection")
				lostFence := lostCheck.request.WorkerFence
				scheduledMu.Lock()
				call := scheduledCall
				count := scheduleCount
				scheduledMu.Unlock()
				if count != 1 || !call.HasExecutionDeadline() {
					t.Fatalf("expected 1 scheduled deadline before first inspect, got %d (%+v)", count, call)
				}
				readBaseline := func() store.SessionBaseline {
					t.Helper()
					var base store.SessionBaseline
					if rErr := db.SingleTenantRead(ctx, pools.Worker, key.TenantID, func(rCtx context.Context, r db.Reader) error {
						var bErr error
						base, bErr = st.GetSessionBaseline(rCtx, r, key.TenantID, key.SessionID)
						return bErr
					}); rErr != nil {
						t.Fatal(rErr)
					}
					return base
				}
				lostSnap := orphanSnapshot(ctx, t, pools.Worker, key)
				lostBase := readBaseline()
				if len(lostSnap.State.PendingCalls) != 1 || !lostSnap.State.PendingCalls[0].Equal(call) {
					t.Fatalf("scheduled call mismatch: got %+v want %+v", lostSnap.State.PendingCalls, call)
				}
				deleteSessionLease(ctx, t, cache, turns, key)
				lostCheck.reply <- public.ExecutionResult{ExecutionID: lostCheck.request.ExecutionID, Phase: workspace.ExecutionPhaseRunning}

				// Take over via real Watchdog.Sweep rather than fabricating WakeupReasonRecovery.
				makeRecoveryEntryDueNow(ctx, t, cache, turns, key, time.Now().Add(-time.Second))
				var swept bool
				wd := watchdog.New(turns, watchdog.NewSessionInspector(pools.Worker, turns), func(c context.Context, req domain.WakeupRequest) error {
					swept = true
					return r.Wake(c, req)
				}, watchdog.Config{})
				if rep, sweepErr := wd.Sweep(ctx); sweepErr != nil || !swept || rep.Woken != 1 {
					t.Fatalf("watchdog takeover: swept=%t rep=%+v err=%v", swept, rep, sweepErr)
				}
				midCheck := connector.inspect(ctx, t, call)
				midFence := midCheck.request.WorkerFence
				midBase := readBaseline()
				midCheck.reply <- public.ExecutionResult{ExecutionID: midCheck.request.ExecutionID, Phase: workspace.ExecutionPhaseRunning}
				for {
					v, readErr := turns.Inspect(ctx, key)
					if readErr != nil || v.MessageID != owner || v.Scope != store.ScopeSystem {
						t.Fatalf("lost system owner before park: %+v, %v", v, readErr)
					}
					if !v.Running {
						break
					}
					if _, err = sub.Next(ctx); err != nil {
						t.Fatal(err)
					}
				}
				if isInRecoveryIndex(ctx, t, cache, turns, key) {
					t.Fatal("system wait stayed in recovery index after re-parking")
				}
				noticeReg := orphanWorker(ctx, t, pools.Worker, cache, execConn)
				noticeArgs := agentjobs.ExecutionWaitJobArgs{
					TenantID: key.TenantID.String(), SessionID: key.SessionID.String(), InstanceID: call.InstanceID,
					WorkspaceID: call.WorkspaceID, ExecutionID: call.ExecutionID, EventID: uuid.NewV7().String(),
				}
				if err = noticeReg.Execute(ctx, noticeArgs, jobs.ExecMeta{}); err != nil {
					t.Fatalf("notice handoff: %v", err)
				}
				finalCheck := connector.inspect(ctx, t, call)
				finalFence := finalCheck.request.WorkerFence
				if lostFence == midFence || midFence == finalFence || lostFence == finalFence {
					t.Fatalf("expected 3 distinct worker fences, got lost=%q mid=%q final=%q", lostFence, midFence, finalFence)
				}
				if !lostCheck.request.HasWellFormedWorkerFence() || !midCheck.request.HasWellFormedWorkerFence() || !finalCheck.request.HasWellFormedWorkerFence() {
					t.Fatal("malformed worker fence")
				}
				finalBase := readBaseline()
				originMatches := func(b store.SessionBaseline) bool {
					return b.RevertClock == before.RevertClock &&
						b.SystemOriginTurnClock != nil &&
						*b.SystemOriginTurnClock == *before.SystemOriginTurnClock
				}
				if before.TurnClock >= lostBase.TurnClock || lostBase.TurnClock >= midBase.TurnClock || midBase.TurnClock >= finalBase.TurnClock ||
					!originMatches(lostBase) || !originMatches(midBase) || !originMatches(finalBase) {
					t.Fatalf("unexpected clock progression: before=%+v lost=%+v mid=%+v final=%+v", before, lostBase, midBase, finalBase)
				}
				scheduledMu.Lock()
				finalCount := scheduleCount
				scheduledMu.Unlock()
				if finalCount != 1 {
					t.Fatalf("expected exactly 1 schedule call across takeover and park, got %d", finalCount)
				}
				finished := public.ExecutionResult{ExecutionID: finalCheck.request.ExecutionID, Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32)}
				finalCheck.reply <- finished
				read := connector.readAfterInspect(ctx, t, finalCheck.request)
				read.reply <- public.OutputResult{Execution: finished}
				result := waitForExecutionResult(ctx, t, pools.Worker, key, call, sub, before.HeadCommitIndex)
				var report struct {
					Phase workspace.ExecutionPhase `json:"phase"`
				}
				if err = json.Unmarshal(result.Output, &report); err != nil || result.IsError || report.Phase != workspace.ExecutionPhaseFinished {
					t.Fatalf("notice did not settle the finished script: %s, %v", result.Output, err)
				}
				return
			}

			call := orphanCall(time.Now().UTC().Add(-time.Second))
			lost, owner, before := seedSystemWait(ctx, t, pools.Worker, st, turns, call)
			key := lost.TurnKey
			sub, err := turns.SubscribeState(ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = sub.Close() }()
			connector := newOrphanConnector(t)
			reg := orphanWorker(ctx, t, pools.Worker, cache, connector)
			args := agentjobs.ExecutionWaitJobArgs{
				TenantID: key.TenantID.String(), SessionID: key.SessionID.String(), InstanceID: call.InstanceID,
				WorkspaceID: call.WorkspaceID, ExecutionID: call.ExecutionID, Deadline: *call.TimeoutAt,
			}
			if err = reg.Execute(ctx, args, jobs.ExecMeta{}); !jobs.IsSnooze(err) {
				t.Fatalf("deadline must retry until settlement: %v", err)
			}
			check := connector.inspect(ctx, t, call)
			view, err := turns.Inspect(ctx, key)
			if err != nil || !view.Running || view.MessageID != owner || view.Scope != store.ScopeSystem || check.request.WorkerFence == lost.WorkerFence() {
				t.Fatalf("wait resumed without its owner or a fresh fence: %+v, %v", view, err)
			}
			var resumed store.SessionBaseline
			if err = db.SingleTenantRead(ctx, pools.Worker, key.TenantID, func(ctx context.Context, r db.Reader) error {
				var readErr error
				resumed, readErr = st.GetSessionBaseline(ctx, r, key.TenantID, key.SessionID)
				return readErr
			}); err != nil {
				t.Fatal(err)
			}
			if !resumed.TurnOpen || resumed.TurnClock <= before.TurnClock || resumed.SystemOriginTurnClock == nil {
				t.Fatalf("expected an open system turn after clock %d, got open=%t clock=%d", before.TurnClock, resumed.TurnOpen, resumed.TurnClock)
			}
			if got, want := *resumed.SystemOriginTurnClock, *before.SystemOriginTurnClock; got != want {
				t.Fatalf("takeover changed the turn origin from %d to %d", want, got)
			}
			connector.replyAtDeadline(ctx, t, check)
			waitForExecutionResult(ctx, t, pools.Worker, key, call, sub, before.HeadCommitIndex)
			assertTimedOutWait(ctx, t, pools.Worker, key, call)
		})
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

	// Case 2: vacant Redis state with open execution wait and non-zero origin < turn removes
	// the stale index entry without advancing settlement watermarks, preserving Stop(origin).
	tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	vacantSession, err := turncontrol.SessionID(tenant, actor, conv.String())
	if err != nil {
		t.Fatal(err)
	}
	vacantKey := store.TurnKey{TenantID: tenant, SessionID: vacantSession}
	vacantCall := orphanCall(deadline)
	var vacantSess domain.Session
	if err = pools.Worker.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
		_, cErr := st.CreateSession(txCtx, tx, store.CreateSessionParams{ID: vacantSession, TenantID: tenant, ActorID: &actor, ConversationID: &conv})
		if cErr != nil {
			return cErr
		}
		// Close an initial turn so turn_clock >= 1 before opening a system turn (origin >= 1).
		cur, cErr := st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenant, SessionID: vacantSession})
		if cErr != nil {
			return cErr
		}
		if _, aErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenant, SessionID: vacantSession, Fence: cur.Fence(), CloseTurn: true,
			Commits: []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}},
		}); aErr != nil {
			return aErr
		}
		_, cErr = st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenant, SessionID: vacantSession, TurnOpenMode: store.TurnOpenModeSystemStart})
		if cErr != nil {
			return cErr
		}
		// Advance turn_clock once via system takeover so 0 < origin < turn.
		cur, cErr = st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenant, SessionID: vacantSession, TurnOpenMode: store.TurnOpenModeSystemTakeover})
		if cErr != nil {
			return cErr
		}
		vacantSess = cur
		_, aErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenant, SessionID: vacantSession, Fence: cur.Fence(),
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{vacantCall}}}},
		})
		return aErr
	}); err != nil || vacantSess.SystemOriginTurnClock == nil || *vacantSess.SystemOriginTurnClock <= 0 || *vacantSess.SystemOriginTurnClock >= vacantSess.TurnClock {
		t.Fatalf("seed non-zero origin < turn: %+v, %v", vacantSess, err)
	}
	makeRecoveryEntryDueNow(ctx, t, client, turns, vacantKey, now.Add(-time.Second))
	makeRecoveryEntryDueNow(ctx, t, client, turns, unparkedKey, now.Add(time.Hour))
	wakes = nil
	rep, err = wd.Sweep(ctx)
	if err != nil || rep.Removed != 1 || rep.Woken != 0 || len(wakes) != 0 || isInRecoveryIndex(ctx, t, client, turns, vacantKey) {
		t.Fatalf("vacant wait sweep: report=%+v wakes=%+v err=%v", rep, wakes, err)
	}
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	vacantState, err := turns.StateKey(vacantKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"revert_clock", "clock"} {
		if val, _ := raw.Do(ctx, raw.B().Hget().Key(vacantState).Field(field).Build()).ToString(); val != "" && val != "0" {
			t.Fatalf("vacant remove advanced settlement watermark %s=%q", field, val)
		}
	}
	snap = orphanSnapshot(ctx, t, pools.Worker, vacantKey)
	if !snap.Session.TurnOpen || len(snap.State.PendingCalls) != 1 || !snap.State.PendingCalls[0].Equal(vacantCall) {
		t.Fatalf("watchdog closed or altered vacant execution wait: %+v", snap)
	}
	opSvc := operator.New(pools.App, st, turns, func(context.Context, domain.WakeupRequest) error { return nil }, nil)
	memberCtx := authctxtest.WithCustomer(ctx, actor, tenant, public.PermChatUse, public.PermProvidersRead)
	originClock := *vacantSess.SystemOriginTurnClock
	for _, bad := range []op.TurnTarget{
		{RevertClock: vacantSess.RevertClock, TurnClock: originClock - 1},
		{RevertClock: vacantSess.RevertClock, TurnClock: vacantSess.TurnClock + 1},
		{RevertClock: vacantSess.RevertClock + 1, TurnClock: originClock},
	} {
		if stopErr := opSvc.StopTurnTarget(memberCtx, tenant, actor, conv.String(), bad, nil); stopErr == nil {
			t.Fatalf("expected out-of-range StopTurnTarget %+v to fail", bad)
		}
	}
	if stopErr := opSvc.StopTurnTarget(memberCtx, tenant, actor, conv.String(), op.TurnTarget{
		RevertClock: vacantSess.RevertClock, TurnClock: originClock,
	}, nil); stopErr != nil {
		t.Fatalf("expected same-generation Stop(origin=%d) to succeed after vacant index removal: %v", originClock, stopErr)
	}

	// Case 3: a system owner lost before parking wakes like a customer owner.
	systemCall := orphanCall(deadline)
	systemLease, _, _ := seedSystemWait(ctx, t, pools.Worker, st, turns, systemCall)
	systemKey := systemLease.TurnKey
	makeRecoveryEntryDueNow(ctx, t, client, turns, systemKey, now.Add(-time.Second))
	wakes = nil
	rep, err = wd.Sweep(ctx)
	if err != nil || rep.Woken != 1 || rep.Removed != 0 || len(wakes) != 1 || wakes[0].SessionID != systemKey.SessionID {
		t.Fatalf("system wait sweep: report=%+v wakes=%+v err=%v", rep, wakes, err)
	}
	snap = orphanSnapshot(ctx, t, pools.Worker, systemKey)
	if !snap.Session.TurnOpen || len(snap.State.PendingCalls) != 1 || !snap.State.PendingCalls[0].Equal(systemCall) {
		t.Fatalf("watchdog closed or altered system execution wait: %+v", snap)
	}
}
