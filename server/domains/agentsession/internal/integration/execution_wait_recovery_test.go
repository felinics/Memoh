package integration_test

import (
	"context"
	"encoding/json/v2"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	agentjobs "github.com/felinics/memoh/v2/server/domains/agentsession/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/authority"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type executionCall[T any] struct {
	request public.ExecutionRequest
	reply   chan T
}

type executionCalls[T any] chan executionCall[T]

type orphanConnector struct {
	*deniedConnector
	inspections executionCalls[public.ExecutionResult]
	reads       executionCalls[public.OutputResult]
}

func (calls executionCalls[T]) send(ctx context.Context, req public.ExecutionRequest) (T, error) {
	var zero T
	call := executionCall[T]{request: req, reply: make(chan T, 1)}
	select {
	case calls <- call:
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	select {
	case result := <-call.reply:
		return result, nil
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

func (calls executionCalls[T]) next(ctx context.Context, t *testing.T, step string) executionCall[T] {
	t.Helper()
	select {
	case got := <-calls:
		return got
	case <-ctx.Done():
		t.Fatalf("waiting for %s: %v", step, ctx.Err())
		return executionCall[T]{}
	}
}

func newOrphanConnector(t *testing.T) *orphanConnector {
	t.Helper()
	return &orphanConnector{
		deniedConnector: newDeniedConnector(t),
		inspections:     make(executionCalls[public.ExecutionResult], 3),
		reads:           make(executionCalls[public.OutputResult], 1),
	}
}

func (c *orphanConnector) InspectExecution(ctx context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
	return c.inspections.send(ctx, req)
}

func (c *orphanConnector) ReadOutput(ctx context.Context, req public.ExecutionRequest) (public.OutputResult, error) {
	return c.reads.send(ctx, req)
}

func (c *orphanConnector) hasPendingCalls() bool {
	return len(c.inspections) != 0 || len(c.reads) != 0
}

func (c *orphanConnector) inspect(ctx context.Context, t *testing.T, call domain.PendingToolCall) executionCall[public.ExecutionResult] {
	t.Helper()
	got := c.inspections.next(ctx, t, "inspection of "+call.InstanceID)
	e := got.request
	if e.InstanceID != call.InstanceID || e.DispatchID != call.DispatchID ||
		e.WorkspaceID.String() != call.WorkspaceID || e.ExecutionID.String() != call.ExecutionID {
		t.Fatalf("expected inspection of instance %s, dispatch %s; got %+v", call.InstanceID, call.DispatchID, e)
	}
	return got
}

func (c *orphanConnector) readAfterInspect(ctx context.Context, t *testing.T, inspect public.ExecutionRequest) executionCall[public.OutputResult] {
	t.Helper()
	read := c.reads.next(ctx, t, "output after inspection")
	if read.request != inspect {
		t.Fatalf("expected only an output read for the inspected dispatch and lease, got %+v", read.request)
	}
	return read
}

func (c *orphanConnector) replyAtDeadline(ctx context.Context, t *testing.T, check executionCall[public.ExecutionResult]) {
	t.Helper()
	result := public.ExecutionResult{ExecutionID: check.request.ExecutionID, Phase: workspace.ExecutionPhaseRunning}
	check.reply <- result
	read := c.readAfterInspect(ctx, t, check.request)
	read.reply <- public.OutputResult{
		Execution: result,
		Output: public.ClientOutput{
			Stdout: public.ClientOutputRange{Data: []byte("partial"), NextOffset: 7, Truncated: true},
		},
	}
}

func orphanWorker(ctx context.Context, t *testing.T, pool *db.Pool, cache *redis.Client, connector public.WorkspaceOperations) *jobs.Registry {
	t.Helper()
	worker := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
		Pool: pool, Redis: cache, Worker: true, WorkspaceOperations: connector, WakeupEnqueuer: jobstest.NewFakeEnqueuer(nil),
	})
	if err := worker.StartTurns(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := worker.CloseContext(stopCtx); err != nil {
			t.Error(err)
		}
	})
	return worker.BuildWakeupRegistry()
}

func orphanCall(deadline time.Time) domain.PendingToolCall {
	return domain.PendingToolCall{
		Kind: domain.PendingCallKindAwaitExecution, Name: "spawn_script", CallID: uuid.NewV7().String(),
		InstanceID: domain.NewToolInstanceID(), DispatchID: uuid.NewV7().String(), TimeoutAt: &deadline,
		WorkspaceID: workspace.NewWorkspaceID().String(), ExecutionID: "exec_01jzj5f4esed2rrhxjb06pnpfm",
		Arguments: []byte(`{"script":"pwd","name":"Print directory","yield_time_ms":30000}`),
	}
}

func orphanSnapshot(ctx context.Context, t *testing.T, pool *db.Pool, key store.TurnKey) store.TurnSnapshotResult {
	t.Helper()
	var snapshot store.TurnSnapshotResult
	if err := pool.WithinTenantRead(ctx, key.TenantID, func(ctx context.Context, r db.Reader) error {
		var err error
		snapshot, err = store.New().GetTurnSnapshot(ctx, r, store.TurnSnapshotParams{TenantID: key.TenantID, SessionID: key.SessionID})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestExecutionWaitRecoversOriginalAfterRedisLoss(t *testing.T) {
	t.Run("user message", func(t *testing.T) {
		testExecutionWaitRecovery(t, nil)
	})
	t.Run("ask answer", func(t *testing.T) {
		testExecutionWaitRecovery(t, &op.AnswerCommand{
			AskID: 1, Response: op.AskResponse{Answers: map[string]op.QuestionAnswer{"q": {UserNote: new("same text")}}},
		})
	})
}

// An answer can open a turn only after the first message established the
// workspace binding. Close that turn with a pending form, then answer it.
func openWaitAnswer(ctx context.Context, tx db.Tx, st *store.Store, current domain.Session, opening string, answer *op.AnswerCommand) (domain.Session, error) {
	create := &op.CreateAskCommand{
		ExpectedRevertClock: current.RevertClock,
		Form:                op.AskForm{Questions: []op.AskQuestion{{ID: "q", Question: "What should I run?"}}},
	}
	if err := st.CreateAskLocked(ctx, tx, current, uuid.NewV7().String(), create); err != nil {
		return domain.Session{}, err
	}
	if _, err := st.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
		TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(), CloseTurn: true,
		Commits: []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}},
	}); err != nil {
		return domain.Session{}, err
	}
	baseline, err := st.GetSessionBaseline(ctx, tx, current.TenantID, current.ID)
	if err != nil {
		return domain.Session{}, err
	}
	locked, err := st.LockSessionStateMatchingBaseline(ctx, tx, current.TenantID, current.ID, baseline)
	if err != nil {
		return domain.Session{}, err
	}
	commits, err := st.AnswerCommits(ctx, tx, locked.Session, opening, answer)
	if err != nil {
		return domain.Session{}, err
	}
	return st.BeginTurnAndAppendLocked(ctx, tx, locked, baseline.TurnClock, baseline.LeaseTokenHash, store.TurnOpenModeUser, nil, commits, time.Time{})
}

// Let the runner convert a reserved start to a parked wait. A fresh Redis
// namespace then models the loss of all controls, receipts and streams.
func testExecutionWaitRecovery(t *testing.T, answer *op.AnswerCommand) {
	t.Helper()
	_, pools, st := openTestEnv(t)
	server := redistest.Connect(t)
	cache := server.NewClient(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	tenant, actor, conversation := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	session, err := turncontrol.SessionID(tenant, actor, conversation.String())
	if err != nil {
		t.Fatal(err)
	}
	key := store.TurnKey{TenantID: tenant, SessionID: session}
	opening, followup := uuid.NewV7().String(), uuid.NewV7().String()
	turns := store.NewTurnStore(cache)
	firstMessage := opening
	control := store.TurnControl{MessageID: opening, Payload: `{"text":"same text"}`}
	if answer != nil {
		firstMessage = uuid.NewV7().String()
		payload, encodeErr := json.Marshal(turncontrol.Input{Answer: answer})
		if encodeErr != nil {
			t.Fatal(encodeErr)
		}
		control.ExpectedTurnClock, control.Payload = 1, string(payload)
	}
	if _, err = turns.AdmitControl(ctx, key, "", control); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("initial lease: %t, %v", ok, err)
	}
	call := orphanCall(time.Now().UTC().Add(time.Minute))
	call.Kind = domain.PendingCallKindStartExecution
	unbound := call
	unbound.WorkspaceID, unbound.ExecutionID, unbound.DispatchID, unbound.TimeoutAt = "", "", "", nil
	settings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "local",
		Cwd: &domain.WorkspaceCwd{EnvironmentID: call.WorkspaceID, Path: "project"},
	}
	owned := st.WithLease(lease.Token)
	if err = pools.Worker.WithinTenantTx(ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
		current, _, createErr := owned.CreateSessionAndOpenTurn(ctx, tx, store.CreateSessionParams{
			TenantID: tenant, ID: session, ActorID: &actor, ConversationID: &conversation,
		}, statemachine.UserMessageCommits(firstMessage, "same text", &settings))
		if createErr != nil {
			return createErr
		}
		if answer != nil {
			current, createErr = openWaitAnswer(ctx, tx, owned, current, opening, answer)
			if createErr != nil {
				return createErr
			}
		}
		if _, _, appendErr := statemachine.AppendUserTx(ctx, tx, owned, current, followup, "same text", nil); appendErr != nil {
			return appendErr
		}
		if _, appendErr := owned.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: tenant, SessionID: session, Fence: current.Fence(),
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{unbound}}}},
		}); appendErr != nil {
			return appendErr
		}
		_, bindErr := owned.ReplacePendingTool(ctx, tx, store.ReplacePendingToolParams{
			TenantID: tenant, SessionID: session, Fence: current.Fence(), ExpectedCall: unbound, NewCall: call,
		})
		return bindErr
	}); err != nil {
		t.Fatal(err)
	}
	ackOpeningControl(ctx, t, turns, lease, opening)
	resolver := authority.New(pools.App, st, turns)
	request := executionRequestFor(t, lease, call)
	intent, deliver, resolveErr := resolver.ResolveStart(ctx, request)
	if resolveErr != nil || deliver == nil || deliver(ctx) != nil || intent.ActorID != actor || intent.Script != "pwd" || intent.Directory != "project" || len(intent.Env) != 0 || intent.DisplayName != "Print directory" {
		t.Fatalf("original start unavailable: %v", resolveErr)
	}
	if ok, err = turns.Relinquish(ctx, lease, true); err != nil || !ok {
		t.Fatalf("handoff: %t, %v", ok, err)
	}
	// Both stores agree on the successor while the start is still pending.
	// The new lease owns the turn, not the right to send its predecessor's command.
	successor, acquired, err := turns.Acquire(ctx, key)
	if err != nil || !acquired {
		t.Fatalf("acquire successor: %t, %v", acquired, err)
	}
	if err = pools.Worker.WithinTenantTx(ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
		leased := st.WithLease(successor.Token)
		baseline, bErr := leased.GetSessionBaseline(ctx, tx, tenant, session)
		if bErr != nil {
			return bErr
		}
		locked, lErr := leased.LockSessionStateMatchingBaseline(ctx, tx, tenant, session, baseline)
		if lErr != nil {
			return lErr
		}
		_, claimErr := leased.ClaimSessionLeaseLocked(ctx, tx, locked.Session)
		return claimErr
	}); err != nil {
		t.Fatal(err)
	}
	binding := public.BindingRequest{TenantID: tenant, SessionID: session, WorkspaceID: request.WorkspaceID, WorkerFence: successor.WorkerFence()}
	boundActor, verify, bindErr := resolver.ResolveBinding(ctx, binding)
	if bindErr != nil || boundActor.ActorID != actor || verify == nil || verify(ctx) != nil || deliver(ctx) == nil {
		t.Fatalf("expected only the new lease to own the binding: %v", bindErr)
	}
	assertStartDenied(ctx, t, resolver, request)
	request.WorkerFence = binding.WorkerFence
	assertStartDenied(ctx, t, resolver, request)
	assertOriginDenied(ctx, t, resolver.ResolveOutput, request)
	if ok, err = turns.Relinquish(ctx, successor, true); err != nil || !ok {
		t.Fatalf("handoff before inspection: %t, %v", ok, err)
	}
	connector := newOrphanConnector(t)
	first := orphanWorker(ctx, t, pools.Worker, cache, connector)
	sub, err := turns.SubscribeState(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()
	wake := agentjobs.WakeupJobArgs{TenantID: tenant.String(), SessionID: session.String(), Reason: domain.WakeupReasonHandoff}
	if err = first.Execute(ctx, wake, jobs.ExecMeta{}); err != nil {
		t.Fatal(err)
	}
	initial := connector.inspect(ctx, t, call)
	inspector, recheck, inspectErr := resolver.ResolveInspect(ctx, initial.request)
	if inspectErr != nil || inspector != actor || recheck == nil || recheck(ctx) != nil {
		t.Fatalf("successor could not inspect the original execution: %v", inspectErr)
	}
	assertStartDenied(ctx, t, resolver, initial.request)
	initial.reply <- public.ExecutionResult{ExecutionID: initial.request.ExecutionID, Phase: workspace.ExecutionPhaseRunning}
	for {
		view, readErr := turns.Inspect(ctx, key)
		if readErr != nil || view.MessageID != opening {
			t.Fatalf("lost opening input before park: %+v, %v", view, readErr)
		}
		if !view.Running {
			break
		}
		if _, err = sub.Next(ctx); err != nil {
			t.Fatal(err)
		}
	}
	parked := orphanSnapshot(ctx, t, pools.Worker, key)
	call.Kind, call.AwaitMeta = domain.PendingCallKindAwaitExecution, store.ExecutionWaitAnchor(opening)
	if !parked.Session.TurnOpen || len(parked.State.PendingCalls) != 1 || !parked.State.PendingCalls[0].Equal(call) {
		t.Fatalf("invalid durable wait: %+v", parked.State)
	}
	swapped := call
	swapped.AwaitMeta = store.ExecutionWaitAnchor(followup)
	err = pools.Worker.WithinTenantTx(ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
		_, replaceErr := st.ReplacePendingTool(ctx, tx, store.ReplacePendingToolParams{
			TenantID: tenant, SessionID: session, Fence: parked.Session.Fence(), ExpectedCall: call, NewCall: swapped,
		})
		return replaceErr
	})
	if !hasErrCode(err, public.CodeInvalidPayload) {
		t.Fatalf("replaced original message with follow-up: %v", err)
	}
	fresh := server.NewClient(t)
	turns = store.NewTurnStore(fresh)
	reg := orphanWorker(ctx, t, pools.Worker, fresh, connector)
	notice := agentjobs.ExecutionWaitJobArgs{
		TenantID: tenant.String(), SessionID: session.String(), EventID: uuid.NewV7().String(),
		InstanceID: call.InstanceID, WorkspaceID: call.WorkspaceID, ExecutionID: call.ExecutionID,
	}
	other := notice
	other.TenantID = uuid.NewV7().String()
	if err = reg.Execute(ctx, other, jobs.ExecMeta{}); err != nil {
		t.Fatal(err)
	}
	if err = reg.Execute(ctx, notice, jobs.ExecMeta{}); err != nil {
		t.Fatal(err)
	}
	next := connector.inspect(ctx, t, call)
	want := initial.request
	if next.request.WorkerFence == want.WorkerFence || !next.request.HasWellFormedWorkerFence() {
		t.Fatal("recovered wait did not acquire a fresh fence")
	}
	want.WorkerFence = next.request.WorkerFence
	if next.request != want {
		t.Fatalf("changed execution or repeated start: %+v", next.request)
	}
	resolved, check, authErr := authority.New(pools.Worker, st, turns).ResolveInspect(ctx, next.request)
	if authErr != nil || resolved != actor || check == nil || check(ctx) != nil {
		t.Fatalf("recovered inspection has the wrong authority: %v", authErr)
	}
	view, readErr := turns.Inspect(ctx, key)
	if readErr != nil || !view.Running || view.MessageID != opening || len(view.Pending) != 0 {
		t.Fatalf("did not recover the original input: %+v, %v", view, readErr)
	}
	if err = reg.Execute(ctx, notice, jobs.ExecMeta{}); !jobs.IsSnooze(err) {
		t.Fatalf("duplicate signal overtook the new owner: %v", err)
	}
	current := orphanSnapshot(ctx, t, pools.Worker, key)
	if current.Session.TurnClock <= parked.Session.TurnClock || current.Session.CommitSeq != parked.Session.CommitSeq ||
		len(current.State.PendingCalls) != 1 || !current.State.PendingCalls[0].Equal(call) {
		t.Fatal("recovery appended history or changed the pending invocation before inspection")
	}
	if !current.Session.TurnOpen || connector.hasPendingCalls() {
		t.Fatal("recovery closed the turn or dispatched duplicate work")
	}
	next.reply <- public.ExecutionResult{ExecutionID: next.request.ExecutionID, Phase: workspace.ExecutionPhaseRunning}
}

func TestExecutionWaitDeadlineSurvivesLostOwner(t *testing.T) {
	_, pools, st := openTestEnv(t)
	cache := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(cache)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	tenant, actor, conversation := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	session, err := turncontrol.SessionID(tenant, actor, conversation.String())
	if err != nil {
		t.Fatal(err)
	}
	key := store.TurnKey{TenantID: tenant, SessionID: session}
	opening := uuid.NewV7().String()
	call, sibling := orphanCall(time.Now().UTC().Add(-time.Second)), orphanCall(time.Now().UTC().Add(time.Minute))
	sibling.WorkspaceID = call.WorkspaceID
	call.AwaitMeta, sibling.AwaitMeta = store.ExecutionWaitAnchor(opening), store.ExecutionWaitAnchor(opening)
	settings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "local",
		Cwd: &domain.WorkspaceCwd{EnvironmentID: call.WorkspaceID, Path: "project"},
	}
	if err = pools.Worker.WithinTenantTx(ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
		current, _, createErr := st.CreateSessionAndOpenTurn(ctx, tx, store.CreateSessionParams{
			TenantID: tenant, ID: session, ActorID: &actor, ConversationID: &conversation,
		}, statemachine.UserMessageCommits(opening, "run", &settings))
		if createErr != nil {
			return createErr
		}
		_, appendErr := st.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: tenant, SessionID: session, Fence: current.Fence(),
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call, sibling}}}},
		})
		return appendErr
	}); err != nil {
		t.Fatal(err)
	}
	args := agentjobs.ExecutionWaitJobArgs{
		TenantID: tenant.String(), SessionID: session.String(), Deadline: *call.TimeoutAt,
		InstanceID: call.InstanceID, WorkspaceID: call.WorkspaceID, ExecutionID: call.ExecutionID,
	}
	connector := newOrphanConnector(t)
	resolver := authority.New(pools.Worker, st, turns)
	inspect := func(want domain.PendingToolCall) executionCall[public.ExecutionResult] {
		t.Helper()
		got := connector.inspect(ctx, t, want)
		resolved, check, authErr := resolver.ResolveInspect(ctx, got.request)
		if authErr != nil || resolved != actor || check == nil || check(ctx) != nil {
			t.Fatalf("wrong authority after deadline for %s: %v", want.InstanceID, authErr)
		}
		return got
	}
	last := jobs.ExecMeta{Attempt: 1, MaxAttempts: 1}
	first := orphanWorker(ctx, t, pools.Worker, cache, connector)
	if err = first.Execute(ctx, args, last); !jobs.IsSnooze(err) {
		t.Fatalf("deadline consumed on asynchronous handoff: %v", err)
	}
	lost := inspect(call)
	before := orphanSnapshot(ctx, t, pools.Worker, key)
	if err = first.Execute(ctx, args, last); !jobs.IsSnooze(err) {
		t.Fatalf("duplicate deadline overtook the live lease: %v", err)
	}
	// Expire only the crashed owner's lease while inspect is outstanding.
	// No notice, drain or handoff job drives the successor.
	raw, err := cache.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stateKey, err := turns.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	leaseKey := stateKey + ":lease"
	if n, expireErr := raw.Do(ctx, raw.B().Del().Key(leaseKey).Build()).AsInt64(); expireErr != nil || n != 1 {
		t.Fatalf("expire owner: %d, %v", n, expireErr)
	}
	reg := orphanWorker(ctx, t, pools.Worker, cache, connector)
	if err = reg.Execute(ctx, args, last); !jobs.IsSnooze(err) {
		t.Fatalf("replacement consumed the deadline before settlement: %v", err)
	}
	next := inspect(call)
	if next.request.WorkerFence == lost.request.WorkerFence {
		t.Fatal("replacement reused the crashed owner's fence")
	}
	lost.reply <- public.ExecutionResult{ExecutionID: lost.request.ExecutionID, Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32)}
	connector.replyAtDeadline(ctx, t, next)
	inspect(sibling)
	partial := orphanSnapshot(ctx, t, pools.Worker, key)
	if !partial.Session.TurnOpen || partial.Session.HeadCommitIndex != before.Session.HeadCommitIndex+1 ||
		len(partial.State.PendingCalls) != 1 || !partial.State.PendingCalls[0].Equal(sibling) {
		t.Fatal("recheck did not settle exactly the expired instance")
	}
	assertTimedOutWait(ctx, t, pools.Worker, key, call)
	if err = reg.Execute(ctx, args, last); err != nil || orphanSnapshot(ctx, t, pools.Worker, key).Session != partial.Session {
		t.Fatalf("settled deadline touched the active sibling: %v", err)
	}
	sub, err := turns.SubscribeState(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()
	if err = turns.Cancel(ctx, key, opening, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
		t.Fatal(err)
	}
	closed := orphanSnapshot(ctx, t, pools.Worker, key)
	for closed.Session.TurnOpen {
		if _, err = sub.Next(ctx); err != nil {
			t.Fatal(err)
		}
		closed = orphanSnapshot(ctx, t, pools.Worker, key)
	}
	if !closed.State.FailureCancelled || len(closed.State.PendingCalls) != 0 {
		t.Fatalf("stop left the turn pending: %+v", closed.State)
	}
	if err = reg.Execute(ctx, args, last); err != nil || connector.hasPendingCalls() || orphanSnapshot(ctx, t, pools.Worker, key).Session != closed.Session {
		t.Fatalf("late deadline revived the closed turn: %v", err)
	}
}

func TestExecutionWaitFailsOnlyUnprovableInstance(t *testing.T) {
	_, pools, st := openTestEnv(t)
	server := redistest.Connect(t)
	cache := server.NewClient(t)
	queue := jobstest.NewFakeEnqueuer(nil)
	api := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{Pool: pools.App, Redis: cache, WakeupEnqueuer: queue})
	t.Cleanup(api.DrainObservers)
	ctx := t.Context()
	tenant, actor, conversation := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	session, err := turncontrol.SessionID(tenant, actor, conversation.String())
	if err != nil {
		t.Fatal(err)
	}
	key := store.TurnKey{TenantID: tenant, SessionID: session}
	provider, err := api.Providers().CreateProvider(modelAdmin(ctx, tenant), llm.CreateProviderInput{
		TenantID: tenant, DisplayName: "Wait recovery", AuthMode: llm.AuthModeNone,
		Config: llm.ResponsesConfig{BaseURL: "https://models.example.test/v1", DefaultModel: "local"},
		Models: []llm.ModelSpec{{ID: "local", ContextWindow: new(int64(256000))}},
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().UTC().Add(-time.Minute)
	first, sibling := orphanCall(deadline), orphanCall(deadline)
	sibling.WorkspaceID = first.WorkspaceID
	first.AwaitMeta = store.ExecutionWaitAnchor(uuid.NewV7().String())
	settings := domain.LlmSettingsSnapshotPayload{
		ProviderID: provider.ID, Protocol: llm.ProtocolResponses, Model: "local",
		Cwd: &domain.WorkspaceCwd{EnvironmentID: first.WorkspaceID, Path: "project"},
	}
	if err = pools.Worker.WithinTenantTx(ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
		current, _, createErr := st.CreateSessionAndOpenTurn(ctx, tx, store.CreateSessionParams{
			TenantID: tenant, ID: session, ActorID: &actor, ConversationID: &conversation,
		}, statemachine.UserMessageCommits(uuid.NewV7().String(), "not the referenced message", &settings))
		if createErr != nil {
			return createErr
		}
		_, appendErr := st.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: tenant, SessionID: session, Fence: current.Fence(),
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{first, sibling}}}},
		})
		return appendErr
	}); err != nil {
		t.Fatal(err)
	}
	args := agentjobs.ExecutionWaitJobArgs{
		TenantID: tenant.String(), SessionID: session.String(), Deadline: deadline,
		InstanceID: first.InstanceID, WorkspaceID: first.WorkspaceID, ExecutionID: first.ExecutionID,
	}
	before := orphanSnapshot(ctx, t, pools.Worker, key)
	offline := server.NewClient(t)
	broken := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
		Pool: pools.Worker, Redis: offline, Worker: true, WakeupEnqueuer: queue,
	})
	if err = offline.Close(); err != nil {
		t.Fatal(err)
	}
	if err = broken.BuildWakeupRegistry().Execute(ctx, args, jobs.ExecMeta{}); err == nil || jobs.IsCancel(err) {
		t.Fatalf("coordination outage was not retryable: %v", err)
	}
	if err = broken.Close(); err != nil {
		t.Fatal(err)
	}
	if got := orphanSnapshot(ctx, t, pools.Worker, key); got.Session != before.Session {
		t.Fatal("a Redis read error changed the open session")
	}
	// Leave the runner stopped: no handler may acquire a new input while we
	// check admission and deliver an old timer to the same session.
	worker := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
		Pool: pools.Worker, Redis: cache, Worker: true, WakeupEnqueuer: queue,
	})
	t.Cleanup(func() { _ = worker.Close() })
	reg := worker.BuildWakeupRegistry()
	stale := args
	stale.Deadline = deadline.Add(-time.Second)
	if err = reg.Execute(ctx, stale, jobs.ExecMeta{}); err != nil || orphanSnapshot(ctx, t, pools.Worker, key).Session != before.Session {
		t.Fatalf("a stale timer touched the current wait: %v", err)
	}
	for range 2 {
		if err = reg.Execute(ctx, args, jobs.ExecMeta{}); err != nil {
			t.Fatal(err)
		}
	}
	partial := orphanSnapshot(ctx, t, pools.Worker, key)
	if !partial.Session.TurnOpen || partial.Session.HeadCommitIndex != before.Session.HeadCommitIndex+1 ||
		len(partial.State.PendingCalls) != 1 || !partial.State.PendingCalls[0].Equal(sibling) {
		t.Fatalf("signal cleared a sibling or repeated the settlement: %+v", partial.State)
	}
	args.InstanceID = sibling.InstanceID
	if err = reg.Execute(ctx, args, jobs.ExecMeta{}); err != nil {
		t.Fatal(err)
	}
	closed := orphanSnapshot(ctx, t, pools.Worker, key)
	if closed.Session.TurnOpen || closed.State.Stage != domain.StateStageCompletedFailure || closed.State.FailureCancelled ||
		len(closed.State.PendingCalls) != 0 || closed.Session.Fence() != before.Session.Fence() {
		t.Fatalf("unprovable input did not fail the original turn: %+v", closed.State)
	}
	member := authctx.WithContext(ctx, authctxtest.Customer(actor, tenant, public.PermChatUse, public.PermProvidersRead))
	next := op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: conversation.String(), MessageID: uuid.NewV7().String(),
		ExpectedTurnClock: closed.Session.TurnClock, Action: &op.InputCommand{Text: "new input"},
	}
	if _, err = api.Operator().SubmitControl(member, next); err != nil {
		t.Fatalf("new input blocked after failed wait: %v", err)
	}
	turns := store.NewTurnStore(cache)
	checkLateDeadline := func(running bool) {
		t.Helper()
		queued, readErr := turns.Inspect(ctx, key)
		if readErr != nil || queued.Running != running || queued.MessageID != "" || queued.Cancel != nil ||
			len(queued.Pending) != 1 || queued.Pending[0].MessageID != next.MessageID ||
			queued.Pending[0].ExpectedTurnClock != closed.Session.TurnClock {
			t.Fatalf("unexpected successor before late deadline: %+v, %v", queued, readErr)
		}
		if execErr := reg.Execute(ctx, args, jobs.ExecMeta{}); execErr != nil {
			t.Fatal(execErr)
		}
		after, readErr := turns.Inspect(ctx, key)
		if readErr != nil || after.Running != queued.Running || after.MessageID != queued.MessageID || after.Cancel != nil ||
			after.Version != queued.Version || after.Phase != queued.Phase || !slices.Equal(after.Pending, queued.Pending) {
			t.Fatalf("late deadline changed the successor: before=%+v after=%+v, %v", queued, after, readErr)
		}
		got := orphanSnapshot(ctx, t, pools.Worker, key)
		if got.Session != closed.Session || got.State.Stage != domain.StateStageCompletedFailure || len(got.State.PendingCalls) != 0 {
			t.Fatal("late deadline changed the closed turn or revived an old wait")
		}
	}
	checkLateDeadline(false)
	// A nudge can acquire the successor before its input is acknowledged.
	lease, acquired, err := turns.Acquire(ctx, key)
	if err != nil || !acquired {
		t.Fatalf("acquire successor: %t, %v", acquired, err)
	}
	checkLateDeadline(true)
	if err = turns.Verify(ctx, lease); err != nil {
		t.Fatalf("late deadline replaced the successor's lease: %v", err)
	}
}
