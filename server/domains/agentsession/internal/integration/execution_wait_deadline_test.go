package integration_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	agentjobs "github.com/felinics/memoh/v2/server/domains/agentsession/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/authority"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type interceptWaitEnqueuer struct {
	kerneljobs.Enqueuer
	mu            sync.Mutex
	inserted      []agentjobs.ExecutionWaitJobArgs
	onBefore      func(context.Context, db.WriteTx, agentjobs.ExecutionWaitJobArgs) error
	onAfterInsert func(context.Context, db.WriteTx, agentjobs.ExecutionWaitJobArgs) error
}

type claimingExecutionConnector struct {
	capabilityConnector
	resolver  *authority.Resolver
	onStart   func(context.Context, public.ExecutionRequest) (public.ExecutionResult, error)
	onInspect func(context.Context, public.ExecutionRequest) (public.ExecutionResult, error)
	onRead    func(context.Context, public.ExecutionRequest) (public.OutputResult, error)
	onStop    func(context.Context, public.ExecutionRequest) (public.ExecutionResult, error)
	starts    atomic.Int32
	stops     atomic.Int32
}

type riverWaitRow struct {
	Kind        string
	Queue       string
	State       string
	ScheduledAt time.Time
	RawArgs     []byte
	Args        agentjobs.ExecutionWaitJobArgs
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

type localModelResolver struct {
	*scriptedModelResolver
}

func (e *interceptWaitEnqueuer) InsertTx(ctx context.Context, tx db.WriteTx, args kerneljobs.JobArgs, opts *kerneljobs.InsertOpts) (kerneljobs.InsertResult, error) {
	waitArgs, isWait := args.(agentjobs.ExecutionWaitJobArgs)
	if !isWait {
		return e.Enqueuer.InsertTx(ctx, tx, args, opts)
	}
	e.mu.Lock()
	before, after := e.onBefore, e.onAfterInsert
	e.mu.Unlock()
	if before != nil {
		if err := before(ctx, tx, waitArgs); err != nil {
			return kerneljobs.InsertResult{}, err
		}
	}
	res, err := e.Enqueuer.InsertTx(ctx, tx, args, opts)
	if err != nil {
		return res, err
	}
	e.mu.Lock()
	e.inserted = append(e.inserted, waitArgs)
	e.mu.Unlock()
	if after != nil {
		if hookErr := after(ctx, tx, waitArgs); hookErr != nil {
			return kerneljobs.InsertResult{}, hookErr
		}
	}
	return res, nil
}

func (e *interceptWaitEnqueuer) setHooks(
	before func(context.Context, db.WriteTx, agentjobs.ExecutionWaitJobArgs) error,
	after func(context.Context, db.WriteTx, agentjobs.ExecutionWaitJobArgs) error,
) {
	e.mu.Lock()
	e.onBefore = before
	e.onAfterInsert = after
	e.mu.Unlock()
}

func (e *interceptWaitEnqueuer) countFor(instanceID string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, a := range e.inserted {
		if a.InstanceID == instanceID {
			n++
		}
	}
	return n
}

func (c *claimingExecutionConnector) StartExecution(ctx context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
	c.starts.Add(1)
	if c.resolver != nil {
		if err := c.resolver.ClaimDispatch(ctx, req.Invocation); err != nil {
			return public.ExecutionResult{}, err
		}
	}
	if c.onStart != nil {
		return c.onStart(ctx, req)
	}
	return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}, nil
}

func (c *claimingExecutionConnector) InspectExecution(ctx context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
	if c.onInspect != nil {
		return c.onInspect(ctx, req)
	}
	return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}, nil
}

func (c *claimingExecutionConnector) ReadOutput(ctx context.Context, req public.ExecutionRequest) (public.OutputResult, error) {
	if c.onRead != nil {
		return c.onRead(ctx, req)
	}
	return public.OutputResult{
		Execution: public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning},
		Output:    public.ClientOutput{Stdout: public.ClientOutputRange{Data: []byte("still running"), Segments: []workspace.OutputSegment{{Stream: workspace.StreamStdout, Length: 13}}, NextOffset: 13}},
	}, nil
}

func (c *claimingExecutionConnector) StopExecution(ctx context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
	c.stops.Add(1)
	if c.onStop != nil {
		return c.onStop(ctx, req)
	}
	return public.ExecutionResult{}, errors.New("unexpected stop")
}

func queryRiverWaitJobs(ctx context.Context, t *testing.T, worker *db.Pool, schema, instanceID string) []riverWaitRow {
	t.Helper()
	query := fmt.Sprintf(`SELECT kind, queue, state::text, scheduled_at, args
		FROM %s.river_job
		WHERE kind = $1 AND args->>'instance_id' = $2
		ORDER BY id ASC`, schema)
	rows, err := worker.RawPool().Query(ctx, query, (agentjobs.ExecutionWaitJobArgs{}).Kind(), instanceID)
	if err != nil {
		t.Fatalf("query river wait jobs: %v", err)
	}
	defer rows.Close()
	var out []riverWaitRow
	for rows.Next() {
		var row riverWaitRow
		if scanErr := rows.Scan(&row.Kind, &row.Queue, &row.State, &row.ScheduledAt, &row.RawArgs); scanErr != nil {
			t.Fatalf("scan river wait job: %v", scanErr)
		}
		if err := json.Unmarshal(row.RawArgs, &row.Args); err != nil {
			t.Fatalf("decode river wait job args: %v", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate river wait jobs: %v", err)
	}
	return out
}

func countWaitIndexRows(ctx context.Context, t *testing.T, worker *db.Pool, tenant uuid.UUID, session public.SessionID, wsID, execID string) int {
	t.Helper()
	var count int
	err := worker.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
		waits, _, findErr := store.New().FindExecutionWaits(txCtx, tx, tenant, wsID, execID, uuid.Nil())
		if findErr != nil {
			return findErr
		}
		for _, w := range waits {
			if w.SessionID == session {
				count++
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("FindExecutionWaits: %v", err)
	}
	return count
}

func readPendingDispatchSource(ctx context.Context, t *testing.T, superuserDSN string, tenant uuid.UUID, session public.SessionID) *string {
	t.Helper()
	conn, err := pgx.Connect(ctx, superuserDSN)
	if err != nil {
		t.Fatalf("connect superuser for pending_dispatch_source: %v", err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	var src *string
	if err = conn.QueryRow(ctx,
		`SELECT pending_dispatch_source FROM public.agent_sessions WHERE tenant_id = $1 AND id = $2`,
		tenant, session.UUID(),
	).Scan(&src); err != nil {
		t.Fatalf("read pending_dispatch_source: %v", err)
	}
	return src
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startScriptRunner(
	ctx context.Context,
	t *testing.T,
	pool *db.Pool,
	st *store.Store,
	turns *store.TurnStore,
	models llm.ModelResolver,
	connector public.WorkspaceOperations,
	queue kerneljobs.Enqueuer,
) (*runner.Runner, *syncLogBuffer) {
	t.Helper()
	logs := &syncLogBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r := runner.New(
		pool, st, models, turns,
		func(context.Context, domain.WakeupRequest) error { return nil },
		logger, 2,
		runner.WithWorkspaceOperations(connector),
		runner.WithExecutionWaitScheduler(func(txCtx context.Context, tx db.WriteTx, tenantID uuid.UUID, sessionID public.SessionID, call domain.PendingToolCall) error {
			return agentjobs.ScheduleExecutionWaitTx(txCtx, tx, queue, tenantID, sessionID, call)
		}),
	)
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop(context.WithoutCancel(ctx)) })
	return r, logs
}

func newLocalScriptedModelResolver(steps ...scriptedModelStep) llm.ModelResolver {
	return &localModelResolver{scriptedModelResolver: newScriptedModelResolver(steps...)}
}

func (m *localModelResolver) BindModel(ctx context.Context, tenant uuid.UUID, provider llm.ProviderID, model string) (llm.BoundModel, error) {
	if _, err := m.scriptedModelResolver.BindModel(ctx, tenant, provider, model); err != nil {
		return nil, err
	}
	return m, nil
}

func (*localModelResolver) Profile() llm.ModelProfile {
	p := (*scriptedModelResolver)(nil).Profile()
	p.Model.ID = "local"
	return p
}

func localStepOutput(reason llm.FinishReason, events ...llm.StreamEvent) scriptedModelStep {
	return func(_ context.Context, _ llm.StreamRequest, emit func(llm.StreamEvent) error) (llm.StreamResult, error) {
		for _, event := range events {
			if err := emit(event); err != nil {
				return llm.StreamResult{}, err
			}
		}
		return llm.StreamResult{
			Model: "local", FinishReason: reason,
			Usage: llm.Usage{InputTokens: new(int64(10)), OutputTokens: new(int64(5)), TotalTokens: new(int64(15))},
		}, nil
	}
}

func localStepFinalText(text string) scriptedModelStep {
	return localStepOutput(llm.FinishReasonStop, llm.TextDeltaEvent{Text: text},
		llm.OutputItemEvent{Item: llm.MessageItem{ID: "msg_" + uuid.NewV7().String(), Role: llm.RoleAssistant, Phase: llm.MessagePhaseFinal, Text: text}})
}

func waitUntilCallParked(ctx context.Context, t *testing.T, turns *store.TurnStore, key store.TurnKey, wantMsg string) {
	t.Helper()
	sub, err := turns.SubscribeState(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()
	for {
		view, readErr := turns.Inspect(ctx, key)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if wantMsg != "" {
			// Before Ack promotes the opening control to current, it may sit at Pending[0].
			waitingOpen := view.Running && view.MessageID == "" && len(view.Pending) > 0 && view.Pending[0].MessageID == wantMsg
			if view.MessageID != wantMsg && !waitingOpen {
				t.Fatalf("owner changed while waiting to park: got %q want %q (%+v)", view.MessageID, wantMsg, view)
			}
		}
		if !view.Running {
			if wantMsg != "" && view.MessageID != wantMsg {
				t.Fatalf("parked under unexpected owner: got %q want %q (%+v)", view.MessageID, wantMsg, view)
			}
			return
		}
		if _, err = sub.Next(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

func TestExecutionWaitDeadlineAtomicCommit(t *testing.T) {
	env := openDualTestEnv(t)
	wakeupCfg := agentsession.DefaultWakeupConfig()
	baseQueue := newRiverQueue(t, env, wakeupCfg)
	queue := &interceptWaitEnqueuer{Enqueuer: baseQueue}
	cache := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(cache)
	resolver := authority.New(env.PrimaryPools.App, env.Store, turns)

	assertJobMatchesWait := func(ctx context.Context, call domain.PendingToolCall, tenant uuid.UUID, session public.SessionID) {
		t.Helper()
		rows := queryRiverWaitJobs(ctx, t, env.PrimaryPools.Worker, wakeupCfg.WakeupRiverSchema, call.InstanceID)
		if len(rows) != 1 {
			t.Fatalf("instance %s: got %d river jobs, want 1", call.InstanceID, len(rows))
		}
		row := rows[0]
		if row.Kind != (agentjobs.ExecutionWaitJobArgs{}).Kind() || row.Queue != public.WakeupQueueName {
			t.Fatalf("unexpected river kind/queue: %s / %s", row.Kind, row.Queue)
		}
		wantDeadline := call.TimeoutAt.UTC().Truncate(time.Microsecond)
		if row.Args.TenantID != tenant.String() || row.Args.SessionID != session.String() ||
			row.Args.InstanceID != call.InstanceID || row.Args.WorkspaceID != call.WorkspaceID ||
			row.Args.ExecutionID != call.ExecutionID || !row.Args.Deadline.UTC().Truncate(time.Microsecond).Equal(wantDeadline) ||
			!row.ScheduledAt.UTC().Truncate(time.Microsecond).Equal(wantDeadline) {
			t.Fatalf("river job mismatch: row=%+v call=%+v", row, call)
		}
		if strings.Contains(string(row.RawArgs), "script") || strings.Contains(string(row.RawArgs), "secret-arg") {
			t.Fatalf("river job leaked private tool arguments: %s", row.RawArgs)
		}
	}

	// Subcase 1: single spawn_script commit visibility (invisible before commit, visible before first Inspect).
	t.Run("single_start_atomic_visibility", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		tenant, actor := uuid.NewV7(), uuid.NewV7()
		lease, opening := openWorkspaceSession(ctx, t, env.PrimaryPools.Worker, turns, tenant, actor, "single", false)
		key := lease.TurnKey
		if ok, err := turns.Relinquish(ctx, lease, true); err != nil || !ok {
			t.Fatalf("relinquish: %t, %v", ok, err)
		}
		entered := make(chan agentjobs.ExecutionWaitJobArgs, 1)
		release := make(chan struct{})
		queue.setHooks(nil, func(_ context.Context, _ db.WriteTx, args agentjobs.ExecutionWaitJobArgs) error {
			entered <- args
			<-release
			return nil
		})
		inspectEntered := make(chan public.ExecutionRequest, 1)
		inspectRelease := make(chan struct{})
		conn := &claimingExecutionConnector{
			resolver: resolver,
			onInspect: func(_ context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
				inspectEntered <- req
				<-inspectRelease
				return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}, nil
			},
		}
		models := newLocalScriptedModelResolver(localStepOutput(llm.FinishReasonToolCalls,
			toolCallEvent("c1", "spawn_script", `{"script":"echo secret-arg","name":"Run","yield_time_ms":30000}`),
		))
		r, logs := startScriptRunner(ctx, t, env.PrimaryPools.Worker, env.Store, turns, models, conn, queue)
		if err := r.Wake(ctx, domain.WakeupRequest{TenantID: tenant, SessionID: key.SessionID, Reason: domain.WakeupReasonHandoff}); err != nil {
			t.Fatal(err)
		}
		var inserted agentjobs.ExecutionWaitJobArgs
		select {
		case inserted = <-entered:
		case <-ctx.Done():
			snap := orphanSnapshot(context.WithoutCancel(ctx), t, env.PrimaryPools.Worker, key)
			t.Fatalf("timed out waiting for InsertTx (starts=%d stage=%s pending=%+v logs=%s)", conn.starts.Load(), snap.State.Stage, snap.State.PendingCalls, logs.String())
		}
		// Observer uses root ctx and separate pool connection (never the tx ctx).
		preSnap := orphanSnapshot(ctx, t, env.PrimaryPools.Worker, key)
		if len(preSnap.State.PendingCalls) != 1 || preSnap.State.PendingCalls[0].Kind != domain.PendingCallKindStartExecution {
			t.Fatalf("wait became visible before commit: %+v", preSnap.State.PendingCalls)
		}
		if idxRows := countWaitIndexRows(ctx, t, env.PrimaryPools.Worker, tenant, key.SessionID, inserted.WorkspaceID, inserted.ExecutionID); idxRows != 0 {
			t.Fatalf("wait index row visible before commit: %d", idxRows)
		}
		if jobs := queryRiverWaitJobs(ctx, t, env.PrimaryPools.Worker, wakeupCfg.WakeupRiverSchema, inserted.InstanceID); len(jobs) != 0 {
			t.Fatalf("river job visible before commit: %+v", jobs)
		}
		close(release)
		queue.setHooks(nil, nil)
		select {
		case <-inspectEntered:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for first InspectExecution (logs=%s)", logs.String())
		}
		postSnap := orphanSnapshot(ctx, t, env.PrimaryPools.Worker, key)
		if len(postSnap.State.PendingCalls) != 1 || postSnap.State.PendingCalls[0].Kind != domain.PendingCallKindAwaitExecution {
			t.Fatalf("wait not committed before Inspect: %+v", postSnap.State.PendingCalls)
		}
		waitCall := postSnap.State.PendingCalls[0]
		if idxRows := countWaitIndexRows(ctx, t, env.PrimaryPools.Worker, tenant, key.SessionID, waitCall.WorkspaceID, waitCall.ExecutionID); idxRows != 1 {
			t.Fatalf("wait index rows after commit = %d, want 1", idxRows)
		}
		assertJobMatchesWait(ctx, waitCall, tenant, key.SessionID)
		close(inspectRelease)
		waitUntilCallParked(ctx, t, turns, key, opening)
	})

	// Subcase 2: explicit await_event(execution_id) registers a deadline job in the binding tx.
	t.Run("explicit_await_event_registers_job", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		tenant, actor := uuid.NewV7(), uuid.NewV7()
		lease, opening := openWorkspaceSession(ctx, t, env.PrimaryPools.Worker, turns, tenant, actor, "explicit", true)
		key := lease.TurnKey
		if ok, err := turns.Relinquish(ctx, lease, true); err != nil || !ok {
			t.Fatalf("relinquish: %t, %v", ok, err)
		}
		inspectEntered := make(chan struct{}, 1)
		inspectRelease := make(chan struct{})
		conn := &claimingExecutionConnector{
			resolver: resolver,
			onInspect: func(_ context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
				select {
				case inspectEntered <- struct{}{}:
				default:
				}
				<-inspectRelease
				return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}, nil
			},
		}
		models := newLocalScriptedModelResolver(localStepOutput(llm.FinishReasonToolCalls,
			toolCallEvent("ew1", "await_event", `{"execution_id":"`+waitExecution+`","message":"wait again","yield_time_ms":30000}`),
		))
		r, logs := startScriptRunner(ctx, t, env.PrimaryPools.Worker, env.Store, turns, models, conn, queue)
		if err := r.Wake(ctx, domain.WakeupRequest{TenantID: tenant, SessionID: key.SessionID, Reason: domain.WakeupReasonHandoff}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-inspectEntered:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for explicit await inspect (logs=%s)", logs.String())
		}
		snap := orphanSnapshot(ctx, t, env.PrimaryPools.Worker, key)
		if len(snap.State.PendingCalls) != 1 || !snap.State.PendingCalls[0].IsExecutionAwait() {
			t.Fatalf("unexpected pending wait: %+v", snap.State.PendingCalls)
		}
		assertJobMatchesWait(ctx, snap.State.PendingCalls[0], tenant, key.SessionID)
		close(inspectRelease)
		waitUntilCallParked(ctx, t, turns, key, opening)
	})

	// Subcase 3: batch start converts each call in its own transaction and persists one job per instance.
	t.Run("batch_starts_commit_individually", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		tenant, actor := uuid.NewV7(), uuid.NewV7()
		lease, opening := openWorkspaceSession(ctx, t, env.PrimaryPools.Worker, turns, tenant, actor, "batch", false)
		key := lease.TurnKey
		if ok, err := turns.Relinquish(ctx, lease, true); err != nil || !ok {
			t.Fatalf("relinquish: %t, %v", ok, err)
		}
		var firstInserted string
		var secondObserved bool
		queue.setHooks(func(_ context.Context, _ db.WriteTx, args agentjobs.ExecutionWaitJobArgs) error {
			if firstInserted == "" {
				firstInserted = args.InstanceID
				return nil
			}
			// Before the second job inserts, the first job must already be committed and visible externally.
			if len(queryRiverWaitJobs(ctx, t, env.PrimaryPools.Worker, wakeupCfg.WakeupRiverSchema, firstInserted)) != 1 {
				return errors.New("first batch wait job not committed before second insert")
			}
			secondObserved = true
			return nil
		}, nil)
		defer queue.setHooks(nil, nil)
		conn := &claimingExecutionConnector{resolver: resolver}
		models := newLocalScriptedModelResolver(localStepOutput(llm.FinishReasonToolCalls,
			toolCallEvent("b1", "spawn_script", `{"script":"sleep 5","name":"First","yield_time_ms":30000}`),
			toolCallEvent("b2", "spawn_script", `{"script":"sleep 5","name":"Second","yield_time_ms":30000}`),
		))
		r, _ := startScriptRunner(ctx, t, env.PrimaryPools.Worker, env.Store, turns, models, conn, queue)
		if err := r.Wake(ctx, domain.WakeupRequest{TenantID: tenant, SessionID: key.SessionID, Reason: domain.WakeupReasonHandoff}); err != nil {
			t.Fatal(err)
		}
		waitUntilCallParked(ctx, t, turns, key, opening)
		if !secondObserved {
			t.Fatal("did not observe sequential batch registration")
		}
		snap := orphanSnapshot(ctx, t, env.PrimaryPools.Worker, key)
		if len(snap.State.PendingCalls) != 2 {
			t.Fatalf("expected 2 batch waits, got %+v", snap.State.PendingCalls)
		}
		for _, call := range snap.State.PendingCalls {
			assertJobMatchesWait(ctx, call, tenant, key.SessionID)
		}
	})

	// Subcase 4: ready batch start with positive deadline still registers before settling.
	t.Run("batch_ready_with_positive_deadline_registers", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		tenant, actor := uuid.NewV7(), uuid.NewV7()
		lease, _ := openWorkspaceSession(ctx, t, env.PrimaryPools.Worker, turns, tenant, actor, "batch-ready", false)
		key := lease.TurnKey
		if ok, err := turns.Relinquish(ctx, lease, true); err != nil || !ok {
			t.Fatalf("relinquish: %t, %v", ok, err)
		}
		var readyMu sync.Mutex
		var readyInstances []string
		queue.setHooks(nil, func(_ context.Context, _ db.WriteTx, args agentjobs.ExecutionWaitJobArgs) error {
			readyMu.Lock()
			readyInstances = append(readyInstances, args.InstanceID)
			readyMu.Unlock()
			return nil
		})
		defer queue.setHooks(nil, nil)
		conn := &claimingExecutionConnector{
			resolver: resolver,
			onStart: func(_ context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
				return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32)}, nil
			},
			onRead: func(_ context.Context, req public.ExecutionRequest) (public.OutputResult, error) {
				return public.OutputResult{
					Execution: public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32)},
					Output:    public.ClientOutput{Stdout: public.ClientOutputRange{Data: []byte("ok"), Segments: []workspace.OutputSegment{{Stream: workspace.StreamStdout, Length: 2}}, NextOffset: 2, EOF: true}},
				}, nil
			},
		}
		models := newLocalScriptedModelResolver(
			localStepOutput(llm.FinishReasonToolCalls,
				toolCallEvent("br1", "spawn_script", `{"script":"echo ok","name":"Ready1","yield_time_ms":30000}`),
				toolCallEvent("br2", "spawn_script", `{"script":"echo ok","name":"Ready2","yield_time_ms":30000}`),
			),
			localStepFinalText("batch-done"),
		)
		r, _ := startScriptRunner(ctx, t, env.PrimaryPools.Worker, env.Store, turns, models, conn, queue)
		if err := r.Wake(ctx, domain.WakeupRequest{TenantID: tenant, SessionID: key.SessionID, Reason: domain.WakeupReasonHandoff}); err != nil {
			t.Fatal(err)
		}
		waitForCondition(t, 10*time.Second, "batch ready completion", func() (bool, error) {
			snap := orphanSnapshot(ctx, t, env.PrimaryPools.Worker, key)
			return !snap.Session.TurnOpen && snap.State.Stage == domain.StateStageCompletedSuccess, nil
		})
		readyMu.Lock()
		gotReady := append([]string(nil), readyInstances...)
		readyMu.Unlock()
		if len(gotReady) != 2 {
			t.Fatalf("expected 2 River jobs recorded for ready batch starts, got %v", gotReady)
		}
		for _, inst := range gotReady {
			if inst == "" || len(queryRiverWaitJobs(ctx, t, env.PrimaryPools.Worker, wakeupCfg.WakeupRiverSchema, inst)) != 1 {
				t.Fatalf("expected River job recorded for ready batch start %q", inst)
			}
		}
	})

	// Subcase 5: zero-wait (yield_time_ms: 0) inserts no deadline job.
	t.Run("zero_wait_skips_deadline_job", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		tenant, actor := uuid.NewV7(), uuid.NewV7()
		lease, _ := openWorkspaceSession(ctx, t, env.PrimaryPools.Worker, turns, tenant, actor, "zero-wait", false)
		key := lease.TurnKey
		if ok, err := turns.Relinquish(ctx, lease, true); err != nil || !ok {
			t.Fatalf("relinquish: %t, %v", ok, err)
		}
		var zeroInstance string
		conn := &claimingExecutionConnector{
			resolver: resolver,
			onStart: func(_ context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
				zeroInstance = req.InstanceID
				return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}, nil
			},
		}
		models := newLocalScriptedModelResolver(
			localStepOutput(llm.FinishReasonToolCalls,
				toolCallEvent("z1", "spawn_script", `{"script":"sleep 10","name":"Zero","yield_time_ms":0}`),
			),
			localStepFinalText("zero-done"),
		)
		r, _ := startScriptRunner(ctx, t, env.PrimaryPools.Worker, env.Store, turns, models, conn, queue)
		if err := r.Wake(ctx, domain.WakeupRequest{TenantID: tenant, SessionID: key.SessionID, Reason: domain.WakeupReasonHandoff}); err != nil {
			t.Fatal(err)
		}
		waitForCondition(t, 10*time.Second, "zero wait completion", func() (bool, error) {
			snap := orphanSnapshot(ctx, t, env.PrimaryPools.Worker, key)
			return !snap.Session.TurnOpen && snap.State.Stage == domain.StateStageCompletedSuccess, nil
		})
		if zeroInstance == "" || queue.countFor(zeroInstance) != 0 ||
			len(queryRiverWaitJobs(ctx, t, env.PrimaryPools.Worker, wakeupCfg.WakeupRiverSchema, zeroInstance)) != 0 {
			t.Fatalf("zero-wait unexpectedly scheduled a deadline job for %q", zeroInstance)
		}
	})

	// Subcase 6: already-expired deadline still commits at its original timestamp without extending budget.
	t.Run("expired_deadline_persists_original_time", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		tenant, actor := uuid.NewV7(), uuid.NewV7()
		lease, opening := openWorkspaceSession(ctx, t, env.PrimaryPools.Worker, turns, tenant, actor, "expired", false)
		key := lease.TurnKey
		ackOpeningControl(ctx, t, turns, lease, opening)
		// Use a fresh unbound->start call with an already expired TimeoutAt.
		expiredAt := time.Now().UTC().Add(-5 * time.Second).Truncate(time.Microsecond)
		startCall := domain.PendingToolCall{
			Kind: domain.PendingCallKindStartExecution, Name: "spawn_script", CallID: "exp", InstanceID: domain.NewToolInstanceID(),
			WorkspaceID: waitWorkspace, ExecutionID: workspace.NewExecutionID().String(), DispatchID: uuid.NewV7().String(),
			TimeoutAt: &expiredAt, Arguments: []byte(`{"script":"pwd","name":"Expired","yield_time_ms":30000}`),
		}
		appendOriginCall(ctx, t, env.PrimaryPools.Worker, lease, startCall)
		waiting := startCall
		waiting.Kind = domain.PendingCallKindAwaitExecution
		waiting.AwaitMeta = store.ExecutionWaitAnchor(uuid.NewV7().String())
		snap := orphanSnapshot(ctx, t, env.PrimaryPools.Worker, key)
		if err := env.PrimaryPools.Worker.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
			if _, err := env.Store.WithLease(lease.Token).ReplacePendingTool(txCtx, tx, store.ReplacePendingToolParams{
				TenantID: tenant, SessionID: key.SessionID, Fence: snap.Session.Fence(), ExpectedCall: startCall, NewCall: waiting,
			}); err != nil {
				return err
			}
			return agentjobs.ScheduleExecutionWaitTx(txCtx, tx, baseQueue, tenant, key.SessionID, waiting)
		}); err != nil {
			t.Fatal(err)
		}
		assertJobMatchesWait(ctx, waiting, tenant, key.SessionID)
	})
}

func TestExecutionWaitDeadlineRollback(t *testing.T) {
	env := openDualTestEnv(t)
	wakeupCfg := agentsession.DefaultWakeupConfig()
	baseQueue := newRiverQueue(t, env, wakeupCfg)
	cache := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(cache)
	resolver := authority.New(env.PrimaryPools.App, env.Store, turns)

	errReject := errors.New("reject before insert")
	errRollback := errors.New("rollback after insert")

	for _, tc := range []struct {
		name      string
		failAfter bool
		wantErr   error
	}{
		{name: "reject_before_insert", failAfter: false, wantErr: errReject},
		{name: "rollback_after_insert", failAfter: true, wantErr: errRollback},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			queue := &interceptWaitEnqueuer{Enqueuer: baseQueue}
			tenant, actor := uuid.NewV7(), uuid.NewV7()
			lease, _ := openWorkspaceSession(ctx, t, env.PrimaryPools.Worker, turns, tenant, actor, tc.name, false)
			key := lease.TurnKey
			if ok, err := turns.Relinquish(ctx, lease, true); err != nil || !ok {
				t.Fatalf("relinquish: %t, %v", ok, err)
			}
			// Inject the fault only on the second start's InsertTx so the first sibling commits
			// its own wait and River job independently before rollback hits the second call.
			var (
				siblingInstance string
				capturedReq     public.ExecutionRequest
				dispatchBefore  *string
				rbStarts        atomic.Int32
				insertAttempts  atomic.Int32
			)
			startDone := make(chan struct{}, 1)
			if tc.failAfter {
				queue.setHooks(nil, func(_ context.Context, _ db.WriteTx, args agentjobs.ExecutionWaitJobArgs) error {
					if insertAttempts.Add(1) == 1 {
						siblingInstance = args.InstanceID
						return nil
					}
					return errRollback
				})
			} else {
				queue.setHooks(func(_ context.Context, _ db.WriteTx, args agentjobs.ExecutionWaitJobArgs) error {
					if insertAttempts.Add(1) == 1 {
						siblingInstance = args.InstanceID
						return nil
					}
					return errReject
				}, nil)
			}
			conn := &claimingExecutionConnector{
				resolver: resolver,
				onStart: func(c context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
					if connStartIndex := rbStarts.Add(1); connStartIndex == 2 {
						capturedReq = req
						dispatchBefore = readPendingDispatchSource(c, t, env.PrimaryDB.Superuser, tenant, key.SessionID)
						select {
						case startDone <- struct{}{}:
						default:
						}
					}
					return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}, nil
				},
			}
			models := newLocalScriptedModelResolver(localStepOutput(llm.FinishReasonToolCalls,
				toolCallEvent("sib1", "spawn_script", `{"script":"sleep 10","name":"Sibling","yield_time_ms":120000}`),
				toolCallEvent("rb1", "spawn_script", `{"script":"sleep 5","name":"Rollback","yield_time_ms":30000}`),
			))
			r, logs := startScriptRunner(ctx, t, env.PrimaryPools.Worker, env.Store, turns, models, conn, queue)
			if err := r.Wake(ctx, domain.WakeupRequest{TenantID: tenant, SessionID: key.SessionID, Reason: domain.WakeupReasonHandoff}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-startDone:
			case <-ctx.Done():
				t.Fatalf("timed out waiting for StartExecution (logs=%s)", logs.String())
			}
			waitForCondition(t, 10*time.Second, "rollback handoff releases lease", func() (bool, error) {
				view, err := turns.Inspect(ctx, key)
				return err == nil && !view.Running, err
			})
			if dispatchBefore != nil {
				t.Fatalf("expected claimed dispatch slot to be NULL before conversion, got %q", *dispatchBefore)
			}
			// After rollback, the target remains StartExecution with zero index/job rows and NULL dispatch slot.
			after := orphanSnapshot(ctx, t, env.PrimaryPools.Worker, key)
			var target domain.PendingToolCall
			var siblingKept bool
			for _, c := range after.State.PendingCalls {
				if c.InstanceID == capturedReq.InstanceID {
					target = c
				}
				if c.InstanceID == siblingInstance && c.IsExecutionAwait() {
					siblingKept = true
				}
			}
			if target.Kind != domain.PendingCallKindStartExecution || !siblingKept {
				t.Fatalf("rollback corrupted snapshot: target=%+v sibling=%q siblingKept=%t", target, siblingInstance, siblingKept)
			}
			if idx := countWaitIndexRows(ctx, t, env.PrimaryPools.Worker, tenant, key.SessionID, target.WorkspaceID, target.ExecutionID); idx != 0 {
				t.Fatalf("rolled-back wait left %d index rows", idx)
			}
			if jobs := queryRiverWaitJobs(ctx, t, env.PrimaryPools.Worker, wakeupCfg.WakeupRiverSchema, target.InstanceID); len(jobs) != 0 {
				t.Fatalf("rolled-back wait left river jobs: %+v", jobs)
			}
			if sibJobs := queryRiverWaitJobs(ctx, t, env.PrimaryPools.Worker, wakeupCfg.WakeupRiverSchema, siblingInstance); len(sibJobs) != 1 {
				t.Fatalf("rollback removed sibling river job: %+v", sibJobs)
			}
			if src := readPendingDispatchSource(ctx, t, env.PrimaryDB.Superuser, tenant, key.SessionID); src != nil {
				t.Fatalf("rollback resurrected pending_dispatch_source: %q", *src)
			}
			if ae, ok := errors.AsType[*apperr.Error](resolver.ClaimDispatch(ctx, capturedReq.Invocation)); !ok || ae.Kind != apperr.KindPermissionDenied {
				t.Fatalf("reused dispatch claim was not denied: %v", ae)
			}
			// Clear the fault and retry: successor must Inspect/convert (never restart StartExecution) and commit one job.
			queue.setHooks(nil, nil)
			if err := r.Wake(ctx, domain.WakeupRequest{TenantID: tenant, SessionID: key.SessionID, Reason: domain.WakeupReasonHandoff}); err != nil {
				t.Fatal(err)
			}
			waitForCondition(t, 10*time.Second, "retry converts start to wait", func() (bool, error) {
				jobs := queryRiverWaitJobs(ctx, t, env.PrimaryPools.Worker, wakeupCfg.WakeupRiverSchema, target.InstanceID)
				return len(jobs) == 1, nil
			})
			if got := conn.starts.Load(); got != 2 {
				t.Fatalf("retry replayed StartExecution: starts=%d want 2", got)
			}
		})
	}
}

func TestExecutionWaitDeadlineRiverFiring(t *testing.T) {
	env := openDualTestEnv(t)
	wakeupCfg := agentsession.DefaultWakeupConfig()
	queue := newRiverQueue(t, env, wakeupCfg)
	cache := redistest.Connect(t).NewClient(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	var llmMu sync.Mutex
	var llmReqs []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		llmMu.Lock()
		llmReqs = append(llmReqs, string(body))
		idx := len(llmReqs)
		llmMu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if idx == 1 {
			argsJSON, _ := json.Marshal(map[string]any{
				"script": "sleep 60", "name": "Slow", "yield_time_ms": 1000,
			})
			item, _ := json.Marshal(map[string]any{
				"type": "function_call", "id": "fc_slow", "call_id": "slow_1", "name": "spawn_script", "arguments": string(argsJSON),
			})
			_, _ = fmt.Fprintf(w, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":%s}\n\n", item)
			_, _ = fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt-test\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"total_tokens\":15}}}\n\n")
			return
		}
		item, _ := json.Marshal(map[string]any{
			"type": "message", "id": "msg_final", "status": "completed", "role": "assistant",
			"content": []map[string]any{{"type": "output_text", "text": "timeout-handled"}},
		})
		_, _ = fmt.Fprintf(w, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":%s}\n\n", item)
		_, _ = fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_2\",\"status\":\"completed\",\"model\":\"gpt-test\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"total_tokens\":15}}}\n\n")
	}))
	t.Cleanup(upstream.Close)

	modCfg := agentsession.DefaultConfig()
	modCfg.AllowInsecureCustomBaseURL = true
	apiMod := agentsession.New(modCfg, agentsession.Dependencies{
		Pool: env.PrimaryPools.App, Redis: cache, WakeupConfig: wakeupCfg, WakeupEnqueuer: queue, HTTPClient: upstream.Client(),
		CheckWorkspaceBinding: func(context.Context, workspace.WorkspaceID) error { return nil },
	})
	t.Cleanup(func() { _ = apiMod.Close() })

	var targetInstance atomic.Value
	conn := &claimingExecutionConnector{
		onStart: func(_ context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
			targetInstance.Store(req.InstanceID)
			return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}, nil
		},
	}
	workerMod := agentsession.New(modCfg, agentsession.Dependencies{
		Pool: env.PrimaryPools.Worker, Redis: cache, Worker: true,
		WakeupConfig: wakeupCfg, WakeupEnqueuer: queue, WorkspaceOperations: conn, HTTPClient: upstream.Client(),
	})
	workerCfg := workerMod.WakeupWorkerConfig(kerneljobs.DefaultWorkerConfig())
	workerCfg.FetchPollInterval = 25 * time.Millisecond
	workerCfg.FetchCooldown = 5 * time.Millisecond
	workerCfg.QueueWorkers = map[string]int{public.WakeupQueueName: 2}
	riverClient, err := kerneljobs.NewWorkerClient(env.PrimaryPools.Worker, workerMod.BuildWakeupRegistry(), workerCfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = workerMod.StartTurns(ctx); err != nil {
		t.Fatal(err)
	}
	if err = riverClient.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer stopCancel()
		_ = riverClient.Stop(stopCtx)
		_ = workerMod.CloseContext(stopCtx)
	})

	tenantID, actorID, conversationID := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	sessionID, err := turncontrol.SessionID(tenantID, actorID, conversationID.String())
	if err != nil {
		t.Fatal(err)
	}
	memberCtx := authctxtest.WithCustomer(ctx, actorID, tenantID, public.PermChatUse, public.PermProvidersRead, public.PermProvidersWrite)
	prov, err := apiMod.Providers().CreateProvider(memberCtx, llm.CreateProviderInput{
		TenantID: tenantID, DisplayName: "Deadline River Mock", AuthMode: llm.AuthModeNone,
		Config: llm.ResponsesConfig{BaseURL: upstream.URL, DefaultModel: "gpt-test"},
		Models: []llm.ModelSpec{{ID: "gpt-test", ContextWindow: new(int64(256000)), SupportsTools: new(true)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = apiMod.Operator().SubmitControl(memberCtx, op.Submission{
		TenantID: tenantID, ActorID: actorID, ConversationID: conversationID.String(), MessageID: uuid.NewV7().String(),
		Action: &op.InputCommand{
			ProviderID: prov.ID, Model: "gpt-test", Text: "run slow script",
			WorkspaceID: new(waitWorkspace), WorkingDirectory: new("project"),
		},
	}); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 15*time.Second, "natural River deadline firing completes turn", func() (bool, error) {
		var snap store.TurnSnapshotResult
		readErr := env.PrimaryPools.Worker.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
			var err error
			snap, err = env.Store.GetTurnSnapshot(rCtx, r, store.TurnSnapshotParams{TenantID: tenantID, SessionID: sessionID})
			return err
		})
		if turncontrol.MissingSession(readErr) {
			return false, nil
		}
		if readErr != nil {
			return false, readErr
		}
		return !snap.Session.TurnOpen && snap.State.Stage == domain.StateStageCompletedSuccess, nil
	})
	if conn.stops.Load() != 0 {
		t.Fatalf("timeout unexpectedly called StopExecution %d times", conn.stops.Load())
	}
	llmMu.Lock()
	if len(llmReqs) < 2 || !strings.Contains(llmReqs[1], "timed_out") || !strings.Contains(llmReqs[1], "still running") {
		t.Fatalf("expected timeout output in second model request, got %d requests", len(llmReqs))
	}
	llmMu.Unlock()
	instID, _ := targetInstance.Load().(string)
	if instID == "" {
		t.Fatal("missing target instance")
	}
	waitForCondition(t, 10*time.Second, "River deadline job self-eliminates after settlement", func() (bool, error) {
		rows := queryRiverWaitJobs(ctx, t, env.PrimaryPools.Worker, wakeupCfg.WakeupRiverSchema, instID)
		return len(rows) == 1 && rows[0].State == "completed", nil
	})
}
