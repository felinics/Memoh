package integration_test

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type progressGate struct {
	db.TenantTransactor
	afterRead   atomic.Bool
	beforeWrite atomic.Bool
	failWrite   atomic.Bool
	entered     chan struct{}
	releaseOnce sync.Once
	release     chan struct{}
}

type kodexTestStack struct {
	pools        dbtestRolePoolsAlias
	store        *store.Store
	api          *agentsession.Module
	gate         *openingGate
	progress     *progressGate
	start        func() func(context.Context) error
	providerID   llm.ProviderID
	upstreamHits *atomic.Int64
}

type dbtestRolePoolsAlias struct {
	App    *db.Pool
	Worker *db.Pool
}

func newProgressGate(base db.TenantTransactor) *progressGate {
	return &progressGate{
		TenantTransactor: base,
		entered:          make(chan struct{}),
		release:          make(chan struct{}),
	}
}

func (p *progressGate) WithinTenantRead(ctx context.Context, tenantID uuid.UUID, fn func(context.Context, db.Reader) error) error {
	err := p.TenantTransactor.WithinTenantRead(ctx, tenantID, fn)
	if err != nil || !p.afterRead.Swap(false) {
		return err
	}
	return p.pause(ctx)
}

func (p *progressGate) WithinTenantTx(ctx context.Context, tenantID uuid.UUID, opts *db.TxOptions, fn func(context.Context, db.Tx) error) error {
	if p.failWrite.Swap(false) {
		// Pause the retry before it can reseal an incorrectly reopened queue.
		p.afterRead.Store(true)
		return errors.New("transient transaction start failure")
	}
	if p.beforeWrite.Swap(false) {
		if err := p.pause(ctx); err != nil {
			return err
		}
	}
	return p.TenantTransactor.WithinTenantTx(ctx, tenantID, opts, fn)
}

func (p *progressGate) pause(ctx context.Context) error {
	close(p.entered)
	select {
	case <-p.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *progressGate) wait(ctx context.Context, t *testing.T) {
	t.Helper()
	select {
	case <-p.entered:
	case <-ctx.Done():
		t.Fatalf("waiting for progress worker: %v", ctx.Err())
	}
}

func (p *progressGate) unlock() {
	p.releaseOnce.Do(func() { close(p.release) })
}

func openKodexStack(t *testing.T, ac authctx.AuthContext, useGate bool) kodexTestStack {
	t.Helper()
	testDB, pools, st := openTestEnv(t)
	cache := redistest.Connect(t).NewClient(t)

	var gate *openingGate
	progress := newProgressGate(pools.Worker)
	t.Cleanup(progress.unlock)
	if useGate {
		gate = &openingGate{
			TenantTransactor: pools.Worker,
			committed:        make(chan struct{}),
			ack:              make(chan struct{}),
			advance:          make(chan struct{}),
		}
		progress.TenantTransactor = gate
	}

	var hits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/keyless/responses" {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		// Hold the response, not a later database write: the runner seals
		// the turn before closing it and no longer admits controls after that.
		if gate != nil {
			select {
			case <-gate.advance:
			case <-r.Context().Done():
				return
			case <-t.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n")
		_, _ = fmt.Fprint(w, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"id\":\"msg_kodex\",\"role\":\"assistant\",\"phase\":\"final_answer\",\"content\":[{\"type\":\"output_text\",\"text\":\"OK\"}]}}\n\n")
		_, _ = fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_kodex\",\"status\":\"completed\",\"usage\":{\"input_tokens\":4,\"output_tokens\":2,\"total_tokens\":6}}}\n\n")
	}))
	t.Cleanup(upstream.Close)

	cfg := agentsession.DefaultConfig()
	cfg.AllowInsecureCustomBaseURL = true
	wakeups := agentsession.DefaultWakeupConfig()
	wakeups.WakeupRiverSchema = "kodex_ctrl_jobs"
	ctx := t.Context()
	if err := jobs.MigrateWithConfig(ctx, migrateConfigFor(testDB), wakeups.RiverMigrateOptions(app.IsolatedWorkerRiverMigrateOptions())); err != nil {
		t.Fatal(err)
	}

	buildMod := func(pool *db.Pool, worker bool) *agentsession.Module {
		t.Helper()
		queue, err := jobs.NewEnqueuer(pool, jobs.WithSchema(wakeups.WakeupRiverSchema))
		if err != nil {
			t.Fatal(err)
		}
		deps := agentsession.Dependencies{
			Pool: pool, Redis: cache, Worker: worker, HTTPClient: upstream.Client(),
			WakeupConfig: wakeups, WakeupEnqueuer: queue,
		}
		if worker {
			deps.TenantTx = progress
		}
		return agentsession.New(cfg, deps)
	}
	api := buildMod(pools.App, false)
	t.Cleanup(api.DrainObservers)

	provider, err := api.Providers().CreateProvider(modelAdmin(ctx, ac.TenantID), llm.CreateProviderInput{
		TenantID:    ac.TenantID,
		DisplayName: "Local Kodex Gateway",
		AuthMode:    llm.AuthModeNone,
		Config:      llm.ResponsesConfig{BaseURL: upstream.URL + "/keyless", DefaultModel: "local"},
		Models:      []llm.ModelSpec{{ID: "local", ContextWindow: new(int64(256000))}, {ID: "local-v2", ContextWindow: new(int64(256000))}},
	})
	if err != nil {
		t.Fatal(err)
	}

	start := func() func(context.Context) error {
		t.Helper()
		worker := buildMod(pools.Worker, true)
		river, err := jobs.NewWorkerClient(pools.Worker, worker.BuildWakeupRegistry(), worker.WakeupWorkerConfig(jobs.DefaultWorkerConfig()))
		if err != nil {
			t.Fatal(err)
		}
		if err = worker.StartTurns(ctx); err != nil {
			t.Fatal(err)
		}
		// Stop consuming jobs before releasing the lease so only a new worker
		// can pick up the handoff.
		var once sync.Once
		stop := func(stopCtx context.Context) error {
			var stopErr error
			once.Do(func() { stopErr = errors.Join(river.Stop(stopCtx), worker.StopTurns(stopCtx)) })
			return stopErr
		}
		t.Cleanup(func() { _ = stop(context.WithoutCancel(ctx)) })
		if err := river.Start(ctx); err != nil {
			t.Fatal(err)
		}
		return stop
	}

	return kodexTestStack{
		pools:        dbtestRolePoolsAlias{App: pools.App, Worker: pools.Worker},
		store:        st,
		api:          api,
		gate:         gate,
		progress:     progress,
		start:        start,
		providerID:   provider.ID,
		upstreamHits: &hits,
	}
}

func TestPreTurnProgressFastPathPreservesTurnClockAndStoppedOutcome(t *testing.T) {
	t.Parallel()
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	ac := authctxtest.Customer(actor, tenant, public.PermChatUse, public.PermProvidersRead)
	stack := openKodexStack(t, ac, false)
	stack.start()

	chat := stack.api.Operator()
	run, cancel := context.WithTimeout(authctx.WithContext(t.Context(), ac), 20*time.Second)
	defer cancel()
	browser := authctxtest.WithCustomer(run, actor, tenant, public.PermChatUse)
	obs, err := chat.Observer(run, tenant, actor)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Run turn 1 to CompletedSuccess.
	convID := uuid.NewV7().String()
	firstMsg := uuid.NewV7().String()
	first := op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: convID, MessageID: firstMsg,
		Action: &op.InputCommand{ProviderID: stack.providerID, Model: "local", Text: "hello"},
	}
	unscopedPAT := authctxtest.WithMachine(run, actor, tenant, authctx.CredentialPAT, public.PermProvidersRead)
	if got, denied := chat.SubmitControl(unscopedPAT, first); !hasErrCode(denied, authctx.CodeForbidden) || got != (op.Admission{}) {
		t.Fatalf("PAT opening admission: %+v, %v", got, denied)
	}
	if _, subErr := chat.SubmitControl(run, first); subErr != nil {
		t.Fatal(subErr)
	}
	turn1, err := chat.WatchTurn(browser, tenant, actor, convID, firstMsg, "", func(op.Event) error { return nil })
	if err != nil || turn1.CompletedTurnClock == nil || *turn1.CompletedTurnClock != 1 {
		t.Fatalf("turn 1 settlement: %+v, err=%v", turn1, err)
	}
	hitsAfterTurn1 := stack.upstreamHits.Load()
	if hitsAfterTurn1 != 1 {
		t.Fatalf("expected 1 LLM call for turn 1, got %d", hitsAfterTurn1)
	}

	// 2. Submit two consecutive standalone ProgressCommands on the idle Completed session.
	// Neither may advance turn_clock or invoke the LLM.
	for i, noteText := range []string{"checkpoint 1", "checkpoint 2"} {
		noteID := uuid.NewV7().String()
		note := op.Submission{
			TenantID: tenant, ActorID: actor, ConversationID: convID, MessageID: noteID,
			ExpectedTurnClock: 1, Action: &op.ProgressCommand{Text: noteText},
		}
		if got, denied := chat.SubmitControl(unscopedPAT, note); !hasErrCode(denied, authctx.CodeForbidden) || got != (op.Admission{}) {
			t.Fatalf("PAT progress admission: %+v, %v", got, denied)
		}
		if _, subErr := chat.SubmitControl(run, note); subErr != nil {
			t.Fatalf("progress %d submit: %v", i, subErr)
		}
		settled, watchErr := chat.WatchTurn(browser, tenant, actor, convID, noteID, "", func(ev op.Event) error {
			t.Errorf("unexpected stream event for standalone progress: %+v", ev)
			return nil
		})
		if watchErr != nil || settled.CompletedTurnClock != nil {
			t.Fatalf("progress %d watch: settled=%+v err=%v", i, settled, watchErr)
		}
		state, stateErr := obs.State(run, convID)
		if stateErr != nil {
			t.Fatal(stateErr)
		}
		if state.TurnOpen || state.TurnClock != 1 || state.Outcome != op.OutcomeSuccess {
			t.Fatalf("progress %d altered turn clock or outcome: %+v", i, state)
		}
	}
	if stack.upstreamHits.Load() != hitsAfterTurn1 {
		t.Fatalf("standalone progress invoked LLM: hits=%d want=%d", stack.upstreamHits.Load(), hitsAfterTurn1)
	}

	// 3. Seed a closed CompletedFailure (cancelled) session and verify standalone ProgressCommand
	// persists the note without advancing turn_clock or disturbing the cancelled outcome.
	stoppedConv := uuid.NewV7()
	seedClosedKodexSession(run, t, stack, tenant, actor, stoppedConv, func(txCtx context.Context, tx db.Tx, cur domain.Session) error {
		_, aErr := stack.store.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenant, SessionID: cur.ID, Fence: cur.Fence(),
			Commits: []store.CommitInput{{Payload: domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled, StopCommandID: "stop:1"}}},
		})
		return aErr
	})

	stoppedNoteID := uuid.NewV7().String()
	stoppedBefore, err := obs.State(run, stoppedConv.String())
	if err != nil {
		t.Fatal(err)
	}
	if _, subErr := chat.SubmitControl(run, op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: stoppedConv.String(), MessageID: stoppedNoteID,
		ExpectedTurnClock: 1, Action: &op.ProgressCommand{Text: "post-stop note"},
	}); subErr != nil {
		t.Fatal(subErr)
	}
	settled, err := chat.WatchTurn(browser, tenant, actor, stoppedConv.String(), stoppedNoteID, "", func(op.Event) error { return nil })
	if err != nil || settled.CompletedTurnClock != nil {
		t.Fatalf("post-stop progress watch: settled=%+v err=%v", settled, err)
	}
	stoppedState, err := obs.State(run, stoppedConv.String())
	if err != nil || stoppedState.TurnOpen || stoppedState.TurnClock != 1 || stoppedState.Outcome != op.OutcomeCancelled ||
		stoppedState.Phase != stoppedBefore.Phase || stoppedState.ErrorCode != stoppedBefore.ErrorCode {
		t.Fatalf("post-stop progress disturbed stopped session: %+v, err=%v", stoppedState, err)
	}
	if stack.upstreamHits.Load() != hitsAfterTurn1 {
		t.Fatalf("post-stop progress triggered LLM: hits=%d want=%d", stack.upstreamHits.Load(), hitsAfterTurn1)
	}
}

func TestNonTerminalIdleSessionsIsolateProgressAndConfigFalse(t *testing.T) {
	t.Parallel()
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	ac := authctxtest.Customer(actor, tenant, public.PermChatUse, public.PermProvidersRead)
	stack := openKodexStack(t, ac, false)
	stack.start()

	chat := stack.api.Operator()
	run, cancel := context.WithTimeout(authctx.WithContext(t.Context(), ac), 20*time.Second)
	defer cancel()
	browser := authctxtest.WithCustomer(run, actor, tenant, public.PermChatUse)
	obs, err := chat.Observer(run, tenant, actor)
	if err != nil {
		t.Fatal(err)
	}

	// Session A: closed ToolCompleted state (non-terminal CanRequestLLM == true).
	toolCompletedConv := uuid.NewV7()
	pendingCall := domain.PendingToolCall{
		InstanceID: "inst-1",
		CallID:     "call-1",
		Name:       "lookup",
		Arguments:  jsontext.Value(`{}`),
	}
	seedClosedKodexSession(run, t, stack, tenant, actor, toolCompletedConv, func(txCtx context.Context, tx db.Tx, cur domain.Session) error {
		if _, aErr := stack.store.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenant, SessionID: cur.ID, Fence: cur.Fence(),
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{pendingCall}}}},
		}); aErr != nil {
			return aErr
		}
		_, cErr := stack.store.CompleteToolCall(txCtx, tx, store.CompleteToolCallParams{
			TenantID:     tenant,
			SessionID:    cur.ID,
			Fence:        cur.Fence(),
			ExpectedCall: pendingCall,
			Result:       domain.ToolResult{Output: jsontext.Value(`{"ok":true}`)},
		})
		return cErr
	})

	// A.1: Standalone ProgressCommand on ToolCompleted -> zero clock advance, zero LLM calls.
	progA := uuid.NewV7().String()
	if _, subErr := chat.SubmitControl(run, op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: toolCompletedConv.String(), MessageID: progA,
		ExpectedTurnClock: 1, Action: &op.ProgressCommand{Text: "note on tool_completed"},
	}); subErr != nil {
		t.Fatal(subErr)
	}
	if settled, wErr := chat.WatchTurn(browser, tenant, actor, toolCompletedConv.String(), progA, "", func(op.Event) error { return nil }); wErr != nil || settled.CompletedTurnClock != nil {
		t.Fatalf("progress on ToolCompleted: settled=%+v err=%v", settled, wErr)
	}
	stA, err := obs.State(run, toolCompletedConv.String())
	if err != nil || stA.TurnOpen || stA.TurnClock != 1 || stA.Stage != op.StageToolCompleted {
		t.Fatalf("ToolCompleted after progress: %+v, err=%v", stA, err)
	}
	if stack.upstreamHits.Load() != 0 {
		t.Fatalf("progress on ToolCompleted triggered LLM: hits=%d", stack.upstreamHits.Load())
	}

	// A.2: Standalone ConfigCommand(resume=false) with IDENTICAL settings on ToolCompleted ->
	// must NOT slide into drive().step() or invoke LLM!
	cfgSame := uuid.NewV7().String()
	if _, subErr := chat.SubmitControl(run, op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: toolCompletedConv.String(), MessageID: cfgSame,
		ExpectedTurnClock: 1, Action: &op.ConfigCommand{Model: "local", Resume: new(false)},
	}); subErr != nil {
		t.Fatal(subErr)
	}
	if settled, wErr := chat.WatchTurn(browser, tenant, actor, toolCompletedConv.String(), cfgSame, "", func(op.Event) error { return nil }); wErr != nil || settled.CompletedTurnClock != nil {
		t.Fatalf("same-settings config(false) on ToolCompleted: settled=%+v err=%v", settled, wErr)
	}
	stA, err = obs.State(run, toolCompletedConv.String())
	if err != nil || stA.TurnOpen || stA.Stage != op.StageToolCompleted {
		t.Fatalf("ToolCompleted after same-settings config(false): %+v, err=%v", stA, err)
	}
	if stack.upstreamHits.Load() != 0 {
		t.Fatalf("same-settings config(false) on ToolCompleted slid into step() and triggered LLM: hits=%d", stack.upstreamHits.Load())
	}

	// A.3: Standalone ConfigCommand(resume=false) with CHANGED model on ToolCompleted ->
	// updates model, writes cancellation failure, ZERO LLM calls.
	cfgSwitch := uuid.NewV7().String()
	if _, subErr := chat.SubmitControl(run, op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: toolCompletedConv.String(), MessageID: cfgSwitch,
		ExpectedTurnClock: stA.TurnClock, Action: &op.ConfigCommand{Model: "local-v2", Resume: new(false)},
	}); subErr != nil {
		t.Fatal(subErr)
	}
	if settled, wErr := chat.WatchTurn(browser, tenant, actor, toolCompletedConv.String(), cfgSwitch, "", func(op.Event) error { return nil }); wErr != nil || settled.CompletedTurnClock != nil {
		t.Fatalf("switch config(false) on ToolCompleted: settled=%+v err=%v", settled, wErr)
	}
	stA, err = obs.State(run, toolCompletedConv.String())
	if err != nil || stA.TurnOpen || stA.Settings.Model != "local-v2" || stA.Outcome != op.OutcomeCancelled {
		t.Fatalf("ToolCompleted after switch config(false): %+v, err=%v", stA, err)
	}
	if stack.upstreamHits.Load() != 0 {
		t.Fatalf("switch config(false) triggered LLM: hits=%d", stack.upstreamHits.Load())
	}
	original, readErr := obs.ControlResult(run, toolCompletedConv.String(), "config", cfgSame, new(int64(0)))
	if readErr != nil || original.Status != "unchanged" || original.Model != "local" || original.CommitIndex == nil {
		t.Fatalf("earlier configuration was replaced by the latest one: %+v %v", original, readErr)
	}
	changed, readErr := obs.ControlResult(run, toolCompletedConv.String(), "config", cfgSwitch, nil)
	if readErr != nil || changed.Status != "applied" || changed.Model != "local-v2" || changed.CommitIndex == nil || *changed.CommitIndex <= *original.CommitIndex {
		t.Fatalf("missing independent switch decision: %+v %v", changed, readErr)
	}
	wrong, readErr := obs.ControlResult(run, toolCompletedConv.String(), "config", cfgSwitch, new(int64(1)))
	if readErr != nil || wrong.Status != "unknown" || wrong.Model != "" {
		t.Fatalf("cross-revision result: %+v %v", wrong, readErr)
	}

	// Session B: closed AwaitPending state (non-terminal with pending await call).
	awaitConv := uuid.NewV7()
	seedClosedKodexSession(run, t, stack, tenant, actor, awaitConv, stack.appendExecutionWait)

	// B.1: Standalone ProgressCommand on AwaitPending -> zero clock advance, zero LLM/tool calls.
	progB := uuid.NewV7().String()
	if _, subErr := chat.SubmitControl(run, op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: awaitConv.String(), MessageID: progB,
		ExpectedTurnClock: 1, Action: &op.ProgressCommand{Text: "note on await_pending"},
	}); subErr != nil {
		t.Fatal(subErr)
	}
	if settled, wErr := chat.WatchTurn(browser, tenant, actor, awaitConv.String(), progB, "", func(op.Event) error { return nil }); wErr != nil || settled.CompletedTurnClock != nil {
		t.Fatalf("progress on AwaitPending: settled=%+v err=%v", settled, wErr)
	}
	stB, err := obs.State(run, awaitConv.String())
	if err != nil || stB.TurnOpen || stB.TurnClock != 1 || stB.Stage != op.StageAwaitPending || len(stB.Tools) != 1 {
		t.Fatalf("AwaitPending after progress: %+v, err=%v", stB, err)
	}

	// B.2: Standalone ConfigCommand(resume=false) on AwaitPending -> rejected cleanly (pending tools),
	// must NOT execute pending tools or invoke LLM!
	beforeRejection := stB
	cfgAwait := uuid.NewV7().String()
	if _, subErr := chat.SubmitControl(run, op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: awaitConv.String(), MessageID: cfgAwait,
		ExpectedTurnClock: 1, Action: &op.ConfigCommand{Model: "local-v2", Resume: new(false)},
	}); subErr != nil {
		t.Fatal(subErr)
	}
	if _, wErr := chat.WatchTurn(browser, tenant, actor, awaitConv.String(), cfgAwait, "", func(op.Event) error { return nil }); !hasErrCode(wErr, public.CodeInvalidInput) {
		t.Fatalf("config(false) on AwaitPending err=%v, want %s", wErr, public.CodeInvalidInput)
	}
	rejected, readErr := obs.ControlResult(run, awaitConv.String(), "config", cfgAwait, nil)
	if readErr != nil || rejected.Status != "rejected" || rejected.RejectionCode != public.CodeInvalidInput || rejected.Model != "" {
		t.Fatalf("unexpected rejection: %+v %v", rejected, readErr)
	}
	stB, err = obs.State(run, awaitConv.String())
	if err != nil || stB.TurnOpen || stB.Stage != op.StageAwaitPending || len(stB.Tools) != 1 ||
		stB.Phase != beforeRejection.Phase || stB.ErrorCode != beforeRejection.ErrorCode || !slices.Equal(stB.Tools, beforeRejection.Tools) {
		t.Fatalf("AwaitPending mutated after rejected config(false): %+v, err=%v", stB, err)
	}
	if stack.upstreamHits.Load() != 0 {
		t.Fatalf("AwaitPending controls triggered LLM: hits=%d", stack.upstreamHits.Load())
	}
}

func TestActiveTurnConcurrentProgressAndFullControlLifecycle(t *testing.T) {
	t.Parallel()
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	ac := authctxtest.Customer(actor, tenant, public.PermChatUse, public.PermProvidersRead)
	stack := openKodexStack(t, ac, true)

	chat := stack.api.Operator()
	run, cancel := context.WithTimeout(authctx.WithContext(t.Context(), ac), 25*time.Second)
	defer cancel()
	browser := authctxtest.WithCustomer(run, actor, tenant, public.PermChatUse)
	obs, err := chat.Observer(run, tenant, actor)
	if err != nil {
		t.Fatal(err)
	}

	convID := uuid.NewV7().String()
	firstID := uuid.NewV7().String()
	if _, subErr := chat.SubmitControl(run, op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: convID, MessageID: firstID,
		Action: &op.InputCommand{ProviderID: stack.providerID, Model: "local", Text: "start active turn"},
	}); subErr != nil {
		t.Fatal(subErr)
	}
	stack.start()
	stack.gate.waitForCommit(run, t)
	close(stack.gate.ack)

	// Wait until the turn is acknowledged and open before queuing concurrent controls.
	for {
		st, stErr := obs.State(run, convID)
		if stErr != nil {
			t.Fatal(stErr)
		}
		if st.CanAppend {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Queue a ProgressCommand AND an idempotent same-settings ConfigCommand(resume=false) on the active turn.
	noteID := uuid.NewV7().String()
	if _, subErr := chat.SubmitControl(run, op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: convID, MessageID: noteID,
		ExpectedTurnClock: 1, Action: &op.ProgressCommand{Text: "in-flight progress"},
	}); subErr != nil {
		t.Fatal(subErr)
	}
	sameCfgID := uuid.NewV7().String()
	if _, subErr := chat.SubmitControl(run, op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: convID, MessageID: sameCfgID,
		ExpectedTurnClock: 1, Action: &op.ConfigCommand{Model: "local", Resume: new(false)},
	}); subErr != nil {
		t.Fatal(subErr)
	}

	close(stack.gate.advance)

	// Both concurrent controls settle as ControlApplied without interrupting turn 1.
	if settled, wErr := chat.WatchTurn(browser, tenant, actor, convID, noteID, "", func(op.Event) error { return nil }); wErr != nil || settled.CompletedTurnClock != nil {
		t.Fatalf("active progress watch: settled=%+v err=%v", settled, wErr)
	}
	if settled, wErr := chat.WatchTurn(browser, tenant, actor, convID, sameCfgID, "", func(op.Event) error { return nil }); wErr != nil || settled.CompletedTurnClock != nil {
		t.Fatalf("active same-settings config watch: settled=%+v err=%v", settled, wErr)
	}
	turn1, err := chat.WatchTurn(browser, tenant, actor, convID, firstID, "", func(op.Event) error { return nil })
	if err != nil || turn1.CompletedTurnClock == nil || *turn1.CompletedTurnClock != 1 {
		t.Fatalf("active turn interrupted by concurrent progress/same-config: settled=%+v err=%v", turn1, err)
	}
	st, err := obs.State(run, convID)
	if err != nil || st.Outcome != op.OutcomeSuccess || st.TurnOpen {
		t.Fatalf("post-active-turn state: %+v, err=%v", st, err)
	}

	// Exercise Configure(resume=true), Compact(resume=false), Compact(resume=true), and Resume.
	cfgResumeID := uuid.NewV7().String()
	if _, subErr := chat.SubmitControl(run, op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: convID, MessageID: cfgResumeID,
		ExpectedTurnClock: st.TurnClock, Action: &op.ConfigCommand{Model: "local-v2", Resume: new(true)},
	}); subErr != nil {
		t.Fatal(subErr)
	}
	if settled, wErr := chat.WatchTurn(browser, tenant, actor, convID, cfgResumeID, "", func(op.Event) error { return nil }); wErr != nil || settled.CompletedTurnClock == nil {
		t.Fatalf("config(resume=true) watch: settled=%+v err=%v", settled, wErr)
	}
	st, err = obs.State(run, convID)
	if err != nil || st.Settings.Model != "local-v2" || st.Outcome != op.OutcomeSuccess {
		t.Fatalf("after config(resume=true): %+v, err=%v", st, err)
	}

	compactFalseID := uuid.NewV7().String()
	if _, subErr := chat.SubmitControl(run, op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: convID, MessageID: compactFalseID,
		ExpectedTurnClock: st.TurnClock, Action: &op.CompactCommand{Resume: new(false)},
	}); subErr != nil {
		t.Fatal(subErr)
	}
	if settled, wErr := chat.WatchTurn(browser, tenant, actor, convID, compactFalseID, "", func(op.Event) error { return nil }); wErr != nil || settled.CompletedTurnClock != nil {
		t.Fatalf("compact(resume=false) watch: settled=%+v err=%v", settled, wErr)
	}
	st, err = obs.State(run, convID)
	if err != nil || st.TurnOpen {
		t.Fatalf("after compact(resume=false): %+v, err=%v", st, err)
	}
	point, readErr := obs.ControlResult(run, convID, "compact", compactFalseID, nil)
	if readErr != nil || !point.Compacted || point.Status != "applied" || point.CommitIndex == nil {
		t.Fatalf("missing manual checkpoint: %+v %v", point, readErr)
	}
	notSwitch, readErr := obs.ControlResult(run, convID, "config", compactFalseID, nil)
	if readErr != nil || notSwitch.Status != "unknown" {
		t.Fatalf("checkpoint became a switch: %+v %v", notSwitch, readErr)
	}

	// Run a follow-up user turn so new history exists before testing Compact(resume=true).
	followID := uuid.NewV7().String()
	if _, subErr := chat.SubmitControl(run, op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: convID, MessageID: followID,
		ExpectedTurnClock: st.TurnClock, Action: &op.InputCommand{Text: "after first compact"},
	}); subErr != nil {
		t.Fatal(subErr)
	}
	if settled, wErr := chat.WatchTurn(browser, tenant, actor, convID, followID, "", func(op.Event) error { return nil }); wErr != nil || settled.CompletedTurnClock == nil {
		t.Fatalf("follow-up turn watch: settled=%+v err=%v", settled, wErr)
	}
	st, err = obs.State(run, convID)
	if err != nil || st.TurnOpen {
		t.Fatalf("after follow-up turn: %+v, err=%v", st, err)
	}

	compactTrueID := uuid.NewV7().String()
	if _, subErr := chat.SubmitControl(run, op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: convID, MessageID: compactTrueID,
		ExpectedTurnClock: st.TurnClock, Action: &op.CompactCommand{Resume: new(true)},
	}); subErr != nil {
		t.Fatal(subErr)
	}
	if settled, wErr := chat.WatchTurn(browser, tenant, actor, convID, compactTrueID, "", func(op.Event) error { return nil }); wErr != nil || settled.CompletedTurnClock == nil {
		t.Fatalf("compact(resume=true) watch: settled=%+v err=%v", settled, wErr)
	}
	st, err = obs.State(run, convID)
	if err != nil || st.TurnOpen {
		t.Fatalf("after compact(resume=true): %+v, err=%v", st, err)
	}

	resumeID := uuid.NewV7().String()
	if _, subErr := chat.SubmitControl(run, op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: convID, MessageID: resumeID,
		ExpectedTurnClock: st.TurnClock, Action: &op.ResumeCommand{},
	}); subErr != nil {
		t.Fatal(subErr)
	}
	if settled, wErr := chat.WatchTurn(browser, tenant, actor, convID, resumeID, "", func(op.Event) error { return nil }); wErr != nil || settled.CompletedTurnClock == nil {
		t.Fatalf("resume watch: settled=%+v err=%v", settled, wErr)
	}
}

func TestRewindReceiptSurvivesLostReplyAndMissingResumeDispatcher(t *testing.T) {
	t.Parallel()
	tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	ac := authctxtest.Customer(actor, tenant, public.PermChatUse, public.PermProvidersRead)
	stack := openKodexStack(t, ac, false)
	ctx := authctx.WithContext(t.Context(), ac)
	seedClosedKodexSession(ctx, t, stack, tenant, actor, conv, stack.appendSuccess)
	req := op.RevertRequest{ConversationID: conv.String(), CommandID: uuid.NewV7().String(), TargetCommitIndex: 1, Resume: true}

	noCoord := sessionoperator.New(stack.pools.App, stack.store, nil, nil, nil)
	if _, err := noCoord.RevertConversation(ctx, tenant, actor, req); !hasErrCode(err, public.CodeStoreFailed) {
		t.Fatalf("missing dispatcher should reject before truncation: %v", err)
	}
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	noWake := sessionoperator.New(stack.pools.App, stack.store, turns, nil, nil)
	if _, err := noWake.RevertConversation(ctx, tenant, actor, req); !hasErrCode(err, public.CodeStoreFailed) {
		t.Fatalf("missing wake enqueue should reject before truncation: %v", err)
	}

	svc := sessionoperator.New(stack.pools.App, stack.store, turns, func(context.Context, domain.WakeupRequest) error {
		return errors.New("queue unreachable")
	}, nil)
	obs, err := svc.Observer(ctx, tenant, actor)
	if err != nil {
		t.Fatal(err)
	}
	before, err := obs.State(ctx, conv.String())
	if err != nil || before.RevertClock != 0 {
		t.Fatalf("missing dispatcher mutated revert clock: %+v %v", before, err)
	}

	_, err = svc.RevertConversation(ctx, tenant, actor, req)
	ae := apperrtest.RequireError(t, err, apperr.KindDependency, public.CodeWakeupEnqueueFailed)
	if ae.Retryable || ae.Fields["revert_committed"] != true || ae.Fields["revert_clock"] != int64(1) ||
		ae.Fields["resume_outcome"] != "unknown" {
		t.Fatalf("unexpected post-revert wake failure: code=%s fields=%+v retryable=%t", ae.Code, ae.Fields, ae.Retryable)
	}
	resumeID, ok := ae.Fields["resume_message_id"].(string)
	if !ok || resumeID == "" {
		t.Fatalf("missing or non-string resume_message_id: fields=%+v", ae.Fields)
	}
	if _, parseErr := uuid.Parse(resumeID); parseErr != nil {
		t.Fatalf("invalid resume_message_id %q: %v", resumeID, parseErr)
	}

	replay, err := svc.RevertConversation(ctx, tenant, actor, req)
	if err != nil || replay.RevertClock != 1 || replay.Receipt == nil || replay.Receipt.Status != "applied" ||
		replay.Receipt.ResumeCommandID != resumeID || replay.Receipt.ResumeStatus != "queued" ||
		replay.Receipt.ResumeErrorCode != public.CodeWakeupEnqueueFailed {
		t.Fatalf("duplicate rewind or lost receipt: state=%+v receipt=%+v err=%v", replay, replay.Receipt, err)
	}
	different := req
	different.Resume = false
	if _, err = svc.RevertConversation(ctx, tenant, actor, different); !hasErrCode(err, public.CodeClockConflict) {
		t.Fatalf("different intent accepted: %v", err)
	}
	result, err := obs.ControlResult(ctx, conv.String(), "revert", req.CommandID, new(int64(0)))
	if err != nil || result.Status != "applied" || result.ResultingRevertClock == nil || *result.ResultingRevertClock != 1 ||
		result.ResumeCommandID != resumeID || result.ResumeStatus != "queued" ||
		result.ResumeErrorCode != public.CodeWakeupEnqueueFailed {
		t.Fatalf("missing original decision: %+v %v", result, err)
	}
}

func seedClosedKodexSession(
	ctx context.Context,
	t *testing.T,
	stack kodexTestStack,
	tenant, actor, conv uuid.UUID,
	setup func(context.Context, db.Tx, domain.Session) error,
) {
	t.Helper()
	sid, err := turncontrol.SessionID(tenant, actor, conv.String())
	if err != nil {
		t.Fatal(err)
	}
	if txErr := stack.pools.App.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, cErr := stack.store.CreateSession(txCtx, tx, store.CreateSessionParams{ID: sid, TenantID: tenant}); cErr != nil {
			return cErr
		}
		if ownErr := stack.store.SetConversationOwner(txCtx, tx, tenant, actor, conv, sid); ownErr != nil {
			return ownErr
		}
		cur, bErr := stack.store.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenant, SessionID: sid})
		if bErr != nil {
			return bErr
		}
		if _, aErr := stack.store.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenant, SessionID: sid, Fence: cur.Fence(),
			Commits: []store.CommitInput{
				{SourceEventID: "seed-settings", Payload: domain.LlmSettingsSnapshotPayload{ProviderID: stack.providerID, Protocol: llm.ProtocolResponses, Model: "local"}},
				{SourceEventID: "seed-user", Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "seed"}}}},
			},
		}); aErr != nil {
			return aErr
		}
		if setup != nil {
			if setupErr := setup(txCtx, tx, cur); setupErr != nil {
				return setupErr
			}
		}
		_, stopErr := stack.store.StopTurn(txCtx, tx, store.StopTurnParams{TenantID: tenant, SessionID: sid, Fence: cur.Fence()})
		return stopErr
	}); txErr != nil {
		t.Fatal(txErr)
	}
}

func (stack kodexTestStack) appendSuccess(ctx context.Context, tx db.Tx, cur domain.Session) error {
	_, err := stack.store.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
		TenantID: cur.TenantID, SessionID: cur.ID, Fence: cur.Fence(),
		Commits: []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}},
	})
	return err
}

func (stack kodexTestStack) appendExecutionWait(ctx context.Context, tx db.Tx, cur domain.Session) error {
	call := originWait(`,"yield_time_ms":60000`)
	call.WorkspaceID, call.ExecutionID = waitWorkspace, waitExecution
	call.DispatchID = uuid.NewV7().String()
	call.TimeoutAt = new(time.Now().UTC().Add(time.Minute))
	_, err := stack.store.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
		TenantID: cur.TenantID, SessionID: cur.ID, Fence: cur.Fence(),
		Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}}},
	})
	return err
}

func TestStopQueuedIdleProgressBeforeWorkerConsumptionPreservesClockOutcomeAndPendingTools(t *testing.T) {
	t.Parallel()
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	ac := authctxtest.Customer(actor, tenant, public.PermChatUse, public.PermProvidersRead)
	stack := openKodexStack(t, ac, false)

	chat := stack.api.Operator()
	run, cancel := context.WithTimeout(authctx.WithContext(t.Context(), ac), 20*time.Second)
	defer cancel()
	browser := authctxtest.WithCustomer(run, actor, tenant, public.PermChatUse)
	obs, err := chat.Observer(run, tenant, actor)
	if err != nil {
		t.Fatal(err)
	}

	// Session 1: closed CompletedSuccess at turn_clock=1.
	completedConv := uuid.NewV7()
	seedClosedKodexSession(run, t, stack, tenant, actor, completedConv, stack.appendSuccess)
	completedBefore, err := obs.State(run, completedConv.String())
	if err != nil {
		t.Fatal(err)
	}

	// Session 2: closed AwaitPending with one pending tool call at turn_clock=1.
	awaitConv := uuid.NewV7()
	seedClosedKodexSession(run, t, stack, tenant, actor, awaitConv, stack.appendExecutionWait)
	awaitBefore, err := obs.State(run, awaitConv.String())
	if err != nil {
		t.Fatal(err)
	}

	// Queue standalone ProgressCommand and call StopTurn BEFORE River worker starts consuming.
	progCompletedID := uuid.NewV7().String()
	if _, subErr := chat.SubmitControl(run, op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: completedConv.String(), MessageID: progCompletedID,
		ExpectedTurnClock: 1, Action: &op.ProgressCommand{Text: "canceled before consume"},
	}); subErr != nil {
		t.Fatal(subErr)
	}
	if stopErr := chat.StopTurn(run, tenant, actor, completedConv.String(), progCompletedID, nil); stopErr != nil {
		t.Fatal(stopErr)
	}

	progAwaitID := uuid.NewV7().String()
	if _, subErr := chat.SubmitControl(run, op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: awaitConv.String(), MessageID: progAwaitID,
		ExpectedTurnClock: 1, Action: &op.ProgressCommand{Text: "canceled await progress"},
	}); subErr != nil {
		t.Fatal(subErr)
	}
	if stopErr := chat.StopTurn(run, tenant, actor, awaitConv.String(), progAwaitID, nil); stopErr != nil {
		t.Fatal(stopErr)
	}

	// Start worker now that both queued ProgressCommands are already marked stopped.
	stack.start()

	if _, wErr := chat.WatchTurn(browser, tenant, actor, completedConv.String(), progCompletedID, "", func(op.Event) error { return nil }); !hasErrCode(wErr, apperr.CodeRPCCanceled) {
		t.Fatalf("stopped queued progress on CompletedSuccess: err=%v, want %s", wErr, apperr.CodeRPCCanceled)
	}
	if _, wErr := chat.WatchTurn(browser, tenant, actor, awaitConv.String(), progAwaitID, "", func(op.Event) error { return nil }); !hasErrCode(wErr, apperr.CodeRPCCanceled) {
		t.Fatalf("stopped queued progress on AwaitPending: err=%v, want %s", wErr, apperr.CodeRPCCanceled)
	}

	completedAfter, err := obs.State(run, completedConv.String())
	if err != nil {
		t.Fatal(err)
	}
	if completedAfter.TurnOpen || completedAfter.TurnClock != 1 ||
		completedAfter.HeadCommitIndex != completedBefore.HeadCommitIndex ||
		completedAfter.Phase != completedBefore.Phase || completedAfter.ErrorCode != completedBefore.ErrorCode ||
		completedAfter.Outcome != op.OutcomeSuccess {
		t.Fatalf("stopped queued progress disturbed CompletedSuccess session: before=%+v after=%+v", completedBefore, completedAfter)
	}

	awaitAfter, err := obs.State(run, awaitConv.String())
	if err != nil {
		t.Fatal(err)
	}
	if awaitAfter.TurnOpen || awaitAfter.TurnClock != 1 ||
		awaitAfter.HeadCommitIndex != awaitBefore.HeadCommitIndex ||
		awaitAfter.Phase != awaitBefore.Phase || awaitAfter.ErrorCode != awaitBefore.ErrorCode || !slices.Equal(awaitAfter.Tools, awaitBefore.Tools) ||
		awaitAfter.Stage != op.StageAwaitPending || len(awaitAfter.Tools) != 1 {
		t.Fatalf("stopped queued progress disturbed AwaitPending session: before=%+v after=%+v", awaitBefore, awaitAfter)
	}
	if stack.upstreamHits.Load() != 0 {
		t.Fatalf("stopped queued progress invoked LLM: hits=%d", stack.upstreamHits.Load())
	}
}

func TestStopDuringLeaseVerificationWindowOfIdleProgressPreservesClockAndPendingTools(t *testing.T) {
	t.Parallel()
	t.Run("before_seal", func(t *testing.T) { checkStoppedProgress(t, false) })
	t.Run("after_aborted_write", func(t *testing.T) { checkStoppedProgress(t, true) })
}

func checkStoppedProgress(t *testing.T, abortWrite bool) {
	t.Helper()
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	ac := authctxtest.Customer(actor, tenant, public.PermChatUse, public.PermProvidersRead)
	stack := openKodexStack(t, ac, false)

	chat := stack.api.Operator()
	run, cancel := context.WithTimeout(authctx.WithContext(t.Context(), ac), 20*time.Second)
	defer cancel()
	browser := authctxtest.WithCustomer(run, actor, tenant, public.PermChatUse)
	obs, err := chat.Observer(run, tenant, actor)
	if err != nil {
		t.Fatal(err)
	}

	awaitConv := uuid.NewV7()
	seedClosedKodexSession(run, t, stack, tenant, actor, awaitConv, stack.appendExecutionWait)
	before, err := obs.State(run, awaitConv.String())
	if err != nil {
		t.Fatal(err)
	}

	stack.start()
	// Pause before the initial seal or after an aborted write reopens admission.
	stack.progress.afterRead.Store(!abortWrite)
	stack.progress.failWrite.Store(abortWrite)

	req := op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: awaitConv.String(), MessageID: uuid.NewV7().String(),
		ExpectedTurnClock: 1, Action: &op.ProgressCommand{Text: "canceled before sealing"},
	}
	if _, subErr := chat.SubmitControl(run, req); subErr != nil {
		t.Fatal(subErr)
	}

	stack.progress.wait(run, t)
	if stopErr := chat.StopTurn(run, tenant, actor, awaitConv.String(), req.MessageID, nil); stopErr != nil {
		t.Fatal(stopErr)
	}
	stack.progress.unlock()

	if _, wErr := chat.WatchTurn(browser, tenant, actor, awaitConv.String(), req.MessageID, "", func(op.Event) error { return nil }); !hasErrCode(wErr, apperr.CodeRPCCanceled) {
		t.Fatalf("lease-window stopped progress: err=%v, want %s", wErr, apperr.CodeRPCCanceled)
	}
	checkProgressWrite(run, t, stack, req, true, "")

	after, err := obs.State(run, awaitConv.String())
	if err != nil {
		t.Fatal(err)
	}
	if after.TurnOpen || after.TurnClock != 1 ||
		after.HeadCommitIndex != before.HeadCommitIndex ||
		after.Phase != before.Phase || after.ErrorCode != before.ErrorCode || !slices.Equal(after.Tools, before.Tools) ||
		after.Stage != op.StageAwaitPending || len(after.Tools) != 1 {
		t.Fatalf("lease-window stopped progress disturbed session: before=%+v after=%+v", before, after)
	}
	if stack.upstreamHits.Load() != 0 {
		t.Fatalf("lease-window stopped progress invoked LLM: hits=%d", stack.upstreamHits.Load())
	}
}

func TestAdmittedInputRejectedBeforeAckDoesNotReportPriorSuccess(t *testing.T) {
	t.Parallel()
	tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	ac := authctxtest.Customer(actor, tenant, public.PermChatUse, public.PermProvidersRead)
	ctx, cancel := context.WithTimeout(authctx.WithContext(t.Context(), ac), 20*time.Second)
	defer cancel()
	stack := openKodexStack(t, ac, false)
	chat := stack.api.Operator()
	obs, err := chat.Observer(ctx, tenant, actor)
	if err != nil {
		t.Fatal(err)
	}
	seedClosedKodexSession(ctx, t, stack, tenant, actor, conv, stack.appendSuccess)
	before, err := obs.State(ctx, conv.String())
	if err != nil || !before.Initialized || before.TurnOpen || before.Outcome != op.OutcomeSuccess {
		t.Fatalf("prior success: %+v, err=%v", before, err)
	}
	req := op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: conv.String(), MessageID: uuid.NewV7().String(),
		ExpectedTurnClock: before.TurnClock, Action: &op.InputCommand{Text: "next input"},
	}
	admission, err := chat.SubmitControl(ctx, req)
	if err != nil || admission.ConversationID != req.ConversationID || admission.MessageID != req.MessageID {
		t.Fatalf("input admission: %+v, err=%v", admission, err)
	}
	// The worker must recheck the saved target after admission, before Ack.
	if _, _, err = stack.api.Providers().UpdateProvider(modelAdmin(ctx, tenant), llm.UpdateProviderInput{
		TenantID: tenant, ProviderID: stack.providerID, Enabled: new(false),
	}); err != nil {
		t.Fatal(err)
	}
	stack.start()
	browser := authctxtest.WithCustomer(ctx, actor, tenant, public.PermChatUse)
	_, err = chat.WatchTurn(browser, tenant, actor, conv.String(), req.MessageID, "", func(ev op.Event) error {
		return fmt.Errorf("unexpected pre-ack event: %+v", ev)
	})
	failure := apperrtest.RequireCode(t, err, llm.CodeProviderDisabled)
	if failure.Fields["settled_message_id"] != req.MessageID {
		t.Fatalf("wrong rejected input receipt: %v", failure.Fields)
	}
	after, err := obs.State(ctx, conv.String())
	if err != nil || !after.Initialized || after.TurnOpen || after.TurnClock != before.TurnClock ||
		after.HistoryHead != before.HistoryHead || after.Phase != "failed" || after.ErrorCode != "operation_failed" ||
		after.Outcome != 0 || len(after.Pending) != 0 || after.ActiveMessageID != "" || stack.upstreamHits.Load() != 0 {
		t.Fatalf("rejected input: before=%+v after=%+v err=%v", before, after, err)
	}
}

func TestRejectedIdleProgressPreservesInitializedSession(t *testing.T) {
	t.Parallel()
	tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	ac := authctxtest.Customer(actor, tenant, public.PermChatUse, public.PermProvidersRead)
	ctx, cancel := context.WithTimeout(authctx.WithContext(t.Context(), ac), 20*time.Second)
	defer cancel()
	browser := authctxtest.WithCustomer(ctx, actor, tenant, public.PermChatUse)
	stack := openKodexStack(t, ac, false)
	chat := stack.api.Operator()
	obs, err := chat.Observer(ctx, tenant, actor)
	if err != nil {
		t.Fatal(err)
	}
	seedClosedKodexSession(ctx, t, stack, tenant, actor, conv, stack.appendSuccess)
	before, err := obs.State(ctx, conv.String())
	if err != nil {
		t.Fatal(err)
	}
	req := op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: conv.String(), MessageID: uuid.NewV7().String(),
		ExpectedTurnClock: before.TurnClock, Action: &op.ProgressCommand{Text: "stale note"},
	}
	requireAdmission := func() {
		t.Helper()
		got, submitErr := chat.SubmitControl(ctx, req)
		want := op.Admission{ConversationID: req.ConversationID, MessageID: req.MessageID}
		if submitErr != nil || got != want {
			t.Fatalf("progress admission = %+v, %v; want %+v, nil", got, submitErr, want)
		}
	}
	requireAdmission()
	// Advance the durable fence after admission but before the worker reads the queue.
	sid, err := turncontrol.SessionID(tenant, actor, conv.String())
	if err != nil {
		t.Fatal(err)
	}
	if err = stack.pools.App.WithinTenantTx(ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
		cur, beginErr := stack.store.BeginTurn(ctx, tx, store.BeginTurnParams{TenantID: tenant, SessionID: sid})
		if beginErr != nil {
			return beginErr
		}
		_, stopErr := stack.store.StopTurn(ctx, tx, store.StopTurnParams{TenantID: tenant, SessionID: sid, Fence: cur.Fence()})
		return stopErr
	}); err != nil {
		t.Fatal(err)
	}
	stack.start()
	if _, err = chat.WatchTurn(browser, tenant, actor, conv.String(), req.MessageID, "", func(op.Event) error { return nil }); !hasErrCode(err, public.CodeClockConflict) {
		t.Fatalf("stale progress: %v, want %s", err, public.CodeClockConflict)
	}
	// The worker's rejection does not revoke the original admission on an exact retry.
	requireAdmission()
	after, err := obs.State(ctx, conv.String())
	if err != nil || after.TurnOpen || after.TurnClock != before.TurnClock+1 || after.HeadCommitIndex != before.HeadCommitIndex ||
		after.Phase != before.Phase || after.ErrorCode != before.ErrorCode || after.Outcome != before.Outcome || stack.upstreamHits.Load() != 0 {
		t.Fatalf("rejected progress: before=%+v after=%+v err=%v", before, after, err)
	}
}

func checkProgressWrite(ctx context.Context, t *testing.T, stack kodexTestStack, req op.Submission, fenced bool, note string) {
	t.Helper()
	sid, err := turncontrol.SessionID(req.TenantID, req.ActorID, req.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	if err = stack.pools.App.WithinTenantRead(ctx, req.TenantID, func(ctx context.Context, r db.Reader) error {
		base, readErr := stack.store.GetSessionBaseline(ctx, r, req.TenantID, sid)
		if readErr != nil {
			return readErr
		}
		if !base.Exists || base.TurnOpen || base.TurnClock != req.ExpectedTurnClock || (base.LeaseTokenHash != "") != fenced {
			return fmt.Errorf("progress baseline: open=%t clock=%d fenced=%t, want closed clock=%d fenced=%t",
				base.TurnOpen, base.TurnClock, base.LeaseTokenHash != "", req.ExpectedTurnClock, fenced)
		}
		record, found, readErr := stack.store.FindInput(ctx, r, req.TenantID, sid, domain.ProgressSourceID(req.MessageID))
		if readErr != nil {
			return readErr
		}
		if found != (note != "") || found && record.Payload != (domain.ProgressNotePayload{Message: note}) {
			return fmt.Errorf("progress record: %+v, want note %q", record, note)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestIdleProgressSealRejectsLateStopAcrossLeaseHandoff(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		handoff       bool
		afterCommit   bool
		failSuccessor bool
	}{
		{name: "before_write"},
		{name: "handoff_before_write", handoff: true},
		{name: "handoff_before_finish", handoff: true, afterCommit: true},
		{name: "handoff_before_finish_with_failed_successor", handoff: true, afterCommit: true, failSuccessor: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
			ac := authctxtest.Customer(actor, tenant, public.PermChatUse, public.PermProvidersRead)
			stack := openKodexStack(t, ac, tc.afterCommit)
			chat := stack.api.Operator()
			run, cancel := context.WithTimeout(authctx.WithContext(t.Context(), ac), 20*time.Second)
			defer cancel()
			browser := authctxtest.WithCustomer(run, actor, tenant, public.PermChatUse)
			obs, err := chat.Observer(run, tenant, actor)
			if err != nil {
				t.Fatal(err)
			}
			seedClosedKodexSession(run, t, stack, tenant, actor, conv, stack.appendSuccess)
			before, err := obs.State(run, conv.String())
			if err != nil {
				t.Fatal(err)
			}
			const note = "sealed checkpoint"
			req := op.Submission{
				TenantID: tenant, ActorID: actor, ConversationID: conv.String(), MessageID: uuid.NewV7().String(),
				ExpectedTurnClock: 1, Action: &op.ProgressCommand{Text: note},
			}
			if _, err = chat.SubmitControl(run, req); err != nil {
				t.Fatal(err)
			}
			if !tc.afterCommit {
				stack.progress.beforeWrite.Store(true)
			}
			stopWorker := stack.start()
			if tc.afterCommit {
				stack.gate.waitForCommit(run, t)
				checkProgressWrite(run, t, stack, req, true, note)
			} else {
				stack.progress.wait(run, t)
				checkProgressWrite(run, t, stack, req, false, "")
			}
			requireStopRejected := func() {
				t.Helper()
				if stopErr := chat.StopTurn(run, tenant, actor, conv.String(), req.MessageID, nil); !hasErrCode(stopErr, public.CodeClockConflict) {
					t.Fatalf("stop after seal: %v, want %s", stopErr, public.CodeClockConflict)
				}
			}
			requireStopRejected()
			if tc.handoff {
				if err = stopWorker(run); err != nil {
					t.Fatal(err)
				}
				requireStopRejected()
				if tc.afterCommit {
					close(stack.gate.advance)
				}
				stack.progress.failWrite.Store(tc.failSuccessor)
				stack.start()
				if tc.failSuccessor {
					stack.progress.wait(run, t)
					requireStopRejected()
					stack.progress.unlock()
				}
			} else {
				stack.progress.unlock()
			}
			settled, err := chat.WatchTurn(browser, tenant, actor, conv.String(), req.MessageID, "", func(ev op.Event) error {
				return fmt.Errorf("unexpected standalone progress event: %+v", ev)
			})
			if err != nil || settled.CompletedTurnClock != nil {
				t.Fatalf("sealed progress settlement: %+v, err=%v", settled, err)
			}
			checkProgressWrite(run, t, stack, req, true, note)
			after, err := obs.State(run, conv.String())
			if err != nil || after.TurnOpen || after.TurnClock != 1 || after.HeadCommitIndex != before.HeadCommitIndex+1 ||
				after.Outcome != op.OutcomeSuccess || after.Phase != before.Phase || after.ErrorCode != before.ErrorCode {
				t.Fatalf("sealed progress: before=%+v after=%+v err=%v", before, after, err)
			}
			if hits := stack.upstreamHits.Load(); hits != 0 {
				t.Fatalf("sealed progress invoked LLM: hits=%d", hits)
			}
		})
	}
}
