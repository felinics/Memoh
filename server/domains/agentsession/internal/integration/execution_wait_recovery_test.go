package integration_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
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
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/authority"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	operator "github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/watchdog"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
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

type postCommitGate struct {
	db.TenantTransactor
	armed     atomic.Bool
	committed chan struct{}
	release   chan struct{}
	once      sync.Once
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
			Stdout: public.ClientOutputRange{Data: []byte("partial"), Segments: []workspace.OutputSegment{{Stream: workspace.StreamStdout, Length: 7}}, NextOffset: 7, Truncated: true},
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
		testExecutionWaitRecovery(t, nil, false)
	})
	t.Run("ask answer", func(t *testing.T) {
		testExecutionWaitRecovery(t, &op.AnswerCommand{
			AskID: 1, Response: op.AskResponse{Answers: map[string]op.QuestionAnswer{"q": {UserNote: new("same text")}}},
		}, false)
	})
	t.Run("execution input", func(t *testing.T) {
		testExecutionWaitRecovery(t, nil, true)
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
func testExecutionWaitRecovery(t *testing.T, answer *op.AnswerCommand, executionInput bool) {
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
	openingExecution := ""
	if executionInput {
		openingExecution = call.ExecutionID
	}
	if err = pools.Worker.WithinTenantTx(ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
		current, _, createErr := owned.CreateSessionAndOpenTurn(ctx, tx, store.CreateSessionParams{
			TenantID: tenant, ID: session, ActorID: &actor, ConversationID: &conversation,
		}, statemachine.InputCommits(firstMessage, "same text", openingExecution, nil, &settings))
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
		}, statemachine.InputCommits(opening, "run", "", nil, &settings))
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
		}, statemachine.InputCommits(uuid.NewV7().String(), "not the referenced message", "", nil, &settings))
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

func (g *postCommitGate) WithinTenantTx(ctx context.Context, tenant uuid.UUID, opts *db.TxOptions, fn func(context.Context, db.Tx) error) error {
	err := g.TenantTransactor.WithinTenantTx(ctx, tenant, opts, fn)
	if err == nil && g.armed.CompareAndSwap(true, false) {
		g.once.Do(func() { close(g.committed) })
		select {
		case <-g.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

func assertNoCustomerKeys(ctx context.Context, t *testing.T, cache *redis.Client, turns *store.TurnStore, key store.TurnKey) {
	t.Helper()
	raw, err := cache.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	base, err := turns.StateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, pattern := range []string{base + ":receipt:*", base + ":stream:*"} {
		keys, scanErr := raw.Do(ctx, raw.B().Keys().Pattern(pattern).Build()).AsStrSlice()
		if scanErr != nil || len(keys) != 0 {
			t.Fatalf("expected no customer keys matching %q, got %v (err=%v)", pattern, keys, scanErr)
		}
	}
}

func TestExecutionWaitSystemRedisLoss(t *testing.T) {
	for _, tc := range []struct {
		name      string
		source    string
		parkFirst bool
		signal    string
	}{
		{name: "schedule_before_park_notice", source: "schedule", parkFirst: false, signal: "notice"},
		{name: "timeout_after_park_deadline", source: "timeout", parkFirst: true, signal: "deadline"},
		{name: "event_after_park_notice", source: "event", parkFirst: true, signal: "notice"},
		{name: "schedule_before_park_deadline", source: "schedule", parkFirst: false, signal: "deadline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := openDualTestEnv(t)
			server := redistest.Connect(t)
			cache1 := server.NewClient(t)
			cache2 := server.NewClient(t)
			wakeupCfg := agentsession.DefaultWakeupConfig()
			queue := newRiverQueue(t, env, wakeupCfg)
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
			defer cancel()

			var (
				llmMu       sync.Mutex
				llmReqs     []string
				spawnIssued atomic.Bool
				scriptDone  atomic.Bool
			)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				bodyStr := string(body)
				llmMu.Lock()
				llmReqs = append(llmReqs, bodyStr)
				llmMu.Unlock()
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				if strings.Contains(bodyStr, "output-from-script") {
					scriptDone.Store(true)
					item, _ := json.Marshal(map[string]any{
						"type": "message", "id": "msg_done_" + uuid.NewV7().String(), "status": "completed", "role": "assistant",
						"content": []map[string]any{{"type": "output_text", "text": "system-done"}},
					})
					_, _ = fmt.Fprintf(w, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":%s}\n\n", item)
					_, _ = fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_done\",\"status\":\"completed\",\"model\":\"gpt-test\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"total_tokens\":15}}}\n\n")
					return
				}
				if spawnIssued.CompareAndSwap(false, true) {
					yieldMS := 60000
					if tc.signal == "deadline" {
						yieldMS = 500
					}
					argsJSON, _ := json.Marshal(map[string]any{
						"script": "echo output-from-script", "name": "SysScript", "yield_time_ms": yieldMS,
					})
					item, _ := json.Marshal(map[string]any{
						"type": "function_call", "id": "fc_sys", "call_id": "sys_call_1", "name": "spawn_script", "arguments": string(argsJSON),
					})
					_, _ = fmt.Fprintf(w, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":%s}\n\n", item)
					_, _ = fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_spawn\",\"status\":\"completed\",\"model\":\"gpt-test\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"total_tokens\":15}}}\n\n")
					return
				}
				item, _ := json.Marshal(map[string]any{
					"type": "message", "id": "msg_init", "status": "completed", "role": "assistant",
					"content": []map[string]any{{"type": "output_text", "text": "unexpected"}},
				})
				_, _ = fmt.Fprintf(w, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":%s}\n\n", item)
				_, _ = fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_err\",\"status\":\"completed\",\"model\":\"gpt-test\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"total_tokens\":15}}}\n\n")
			}))
			t.Cleanup(upstream.Close)

			modCfg := agentsession.DefaultConfig()
			modCfg.AllowInsecureCustomBaseURL = true
			apiMod := agentsession.New(modCfg, agentsession.Dependencies{
				Pool: env.PrimaryPools.App, Redis: cache1, WakeupConfig: wakeupCfg, WakeupEnqueuer: queue, HTTPClient: upstream.Client(),
			})
			t.Cleanup(func() { _ = apiMod.Close() })

			tenantID, actorID, conversationID := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
			sessionID, err := turncontrol.SessionID(tenantID, actorID, conversationID.String())
			if err != nil {
				t.Fatal(err)
			}
			key := store.TurnKey{TenantID: tenantID, SessionID: sessionID}
			memberCtx := authctxtest.WithCustomer(ctx, actorID, tenantID, public.PermChatUse, public.PermProvidersRead, public.PermProvidersWrite)
			prov, err := apiMod.Providers().CreateProvider(memberCtx, llm.CreateProviderInput{
				TenantID: tenantID, DisplayName: "SysLoss Mock", AuthMode: llm.AuthModeNone,
				Config: llm.ResponsesConfig{BaseURL: upstream.URL, DefaultModel: "gpt-test"},
				Models: []llm.ModelSpec{{ID: "gpt-test", ContextWindow: new(int64(256000)), SupportsTools: new(true)}},
			})
			if err != nil {
				t.Fatal(err)
			}
			// Seed closed session with valid workspace Cwd so SettingsAtHead resolves waitWorkspace.
			settings := domain.LlmSettingsSnapshotPayload{
				ProviderID: prov.ID, Protocol: llm.ProtocolResponses, Model: "gpt-test",
				Cwd: &domain.WorkspaceCwd{EnvironmentID: waitWorkspace, Path: "project"},
			}
			var eventWaitInst, dynamicEventID string
			var scheduleID uuid.UUID
			now := time.Now().UTC().Truncate(time.Microsecond)
			if err = env.PrimaryPools.Worker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
				cur, _, createErr := env.Store.CreateSessionAndOpenTurn(txCtx, tx, store.CreateSessionParams{
					TenantID: tenantID, ID: sessionID, ActorID: &actorID, ConversationID: &conversationID,
				}, statemachine.InputCommits(uuid.NewV7().String(), "seed workspace", "", nil, &settings))
				if createErr != nil {
					return createErr
				}
				tail := []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}}
				switch tc.source {
				case "timeout":
					eventWaitInst = domain.NewToolInstanceID()
					past := now.Add(-time.Second)
					argsJSON, _ := json.Marshal(map[string]any{"message": "timer ping", "timeout": 1})
					metaJSON, _ := domain.EncodeAwaitMeta(domain.AwaitMeta{Message: "timer ping"})
					tail = []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{{
						InstanceID: eventWaitInst, CallID: "tm_1", Name: domain.AwaitEventToolName, Kind: domain.PendingCallKindAwaitEvent,
						Arguments: argsJSON, AwaitMeta: metaJSON, TimeoutAt: &past,
					}}}}}
				case "event":
					eventWaitInst = domain.NewToolInstanceID()
					evID := mustTerminalEventID(t, "term-"+uuid.NewV7().String())
					dynamicEventID = evID.String()
					argsJSON, _ := json.Marshal(map[string]any{"events": []string{dynamicEventID}, "message": "wait event", "timeout": 60})
					metaJSON, _ := domain.EncodeAwaitMeta(domain.AwaitMeta{EventIDs: []string{dynamicEventID}, Message: "wait event"})
					future := now.Add(time.Minute)
					tail = []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{{
						InstanceID: eventWaitInst, CallID: "ev_1", Name: domain.AwaitEventToolName, Kind: domain.PendingCallKindAwaitEvent,
						Arguments: argsJSON, AwaitMeta: metaJSON, TimeoutAt: &future,
					}}}}}
				}
				if _, appErr := env.Store.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
					TenantID: tenantID, SessionID: sessionID, Fence: cur.Fence(), Commits: tail,
				}); appErr != nil {
					return appErr
				}
				_, stopErr := env.Store.StopTurnLocked(txCtx, tx, cur, now)
				return stopErr
			}); err != nil {
				t.Fatal(err)
			}

			var sysCtrl turncontrol.SystemControl
			switch tc.source {
			case "schedule":
				scheduleID = uuid.NewV7()
				superConn, superErr := pgx.Connect(ctx, env.PrimaryDB.Superuser)
				if superErr != nil {
					t.Fatal(superErr)
				}
				t.Cleanup(func() { _ = superConn.Close(context.WithoutCancel(ctx)) })
				if _, err = superConn.Exec(ctx, `INSERT INTO public.agent_session_schedule_deliveries
					(tenant_id, agent_session_id, schedule_id, fire_seq, target_revert_clock, due_at, description, message)
					VALUES ($1, $2, $3, 1, 0, now(), 'sys loss test', 'RUN_SYSTEM_SCRIPT')`,
					tenantID, sessionID.UUID(), scheduleID); err != nil {
					t.Fatal(err)
				}
				sysCtrl, err = turncontrol.NewScheduleDeliveryControl(scheduleID, 1)
			case "timeout":
				sysCtrl, err = turncontrol.NewAwaitTimeoutControl(eventWaitInst)
			case "event":
				bus := eventbus.New(env.EventPool, nil, nil, eventbus.Config{Now: func() time.Time { return now }})
				registerPendingWait(ctx, t, bus, domain.EventWaitKey{TenantID: tenantID, SessionID: sessionID, InstanceID: eventWaitInst}, now.Add(time.Minute), dynamicEventID)
				if _, occErr := bus.Occur(ctx, eventbus.OccurRequest{TenantID: tenantID, EventID: dynamicEventID}); occErr != nil {
					t.Fatal(occErr)
				}
				sysCtrl, err = turncontrol.NewEventReadyControl(eventWaitInst, dynamicEventID, "")
			}
			if err != nil {
				t.Fatal(err)
			}
			encodedSys, _, err := turncontrol.EncodeSystemControl(sysCtrl)
			if err != nil {
				t.Fatal(err)
			}

			var (
				inspectGateOnce sync.Once
				inspectBlocked  = make(chan struct{})
				inspectRelease  = make(chan struct{})
				scriptFinished  atomic.Bool
			)
			conn := &claimingExecutionConnector{
				onInspect: func(_ context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
					if !scriptFinished.Load() {
						if !tc.parkFirst {
							inspectGateOnce.Do(func() { close(inspectBlocked) })
							<-inspectRelease
						}
						return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}, nil
					}
					return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32)}, nil
				},
				onRead: func(_ context.Context, req public.ExecutionRequest) (public.OutputResult, error) {
					phase := workspace.ExecutionPhaseRunning
					if scriptFinished.Load() {
						phase = workspace.ExecutionPhaseFinished
					}
					return public.OutputResult{
						Execution: public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: phase, ExitCode: new(int32)},
						Output:    public.ClientOutput{Stdout: public.ClientOutputRange{Data: []byte("output-from-script"), Segments: []workspace.OutputSegment{{Stream: workspace.StreamStdout, Length: 18}}, NextOffset: 18, EOF: scriptFinished.Load()}},
					}, nil
				},
			}

			turns1 := store.NewTurnStore(cache1)
			worker1 := agentsession.New(modCfg, agentsession.Dependencies{
				Pool: env.PrimaryPools.Worker, AgentEventsPool: env.EventPool, Redis: cache1, Worker: true,
				WakeupConfig: wakeupCfg, WakeupEnqueuer: queue, WorkspaceOperations: conn, HTTPClient: upstream.Client(),
			})
			if err = worker1.StartTurns(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err = turns1.AdmitSystemControl(ctx, key, encodedSys); err != nil {
				t.Fatal(err)
			}
			wakeReq := domain.WakeupRequest{TenantID: tenantID, SessionID: sessionID, Reason: domain.WakeupReasonSteer}
			if err = worker1.BuildWakeupRegistry().Execute(ctx, agentjobs.WakeupJobArgs{
				TenantID: tenantID.String(), SessionID: sessionID.String(), Reason: wakeReq.Reason,
			}, jobs.ExecMeta{}); err != nil {
				t.Fatal(err)
			}

			if tc.parkFirst {
				waitForCondition(t, 10*time.Second, "system owner parks execution wait", func() (bool, error) {
					v, rErr := turns1.Inspect(ctx, key)
					return rErr == nil && v.Scope == store.ScopeSystem && !v.Running && v.MessageID != "", rErr
				})
			} else {
				select {
				case <-inspectBlocked:
				case <-ctx.Done():
					t.Fatal("timed out waiting for unparked first Inspect")
				}
			}
			preLoss := orphanSnapshot(ctx, t, env.PrimaryPools.Worker, key)
			// GetTurnSnapshot omits system_origin_turn_clock; verify it from GetSessionBaseline.
			var preLossBase store.SessionBaseline
			if err = env.PrimaryPools.Worker.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
				var rErr error
				preLossBase, rErr = env.Store.GetSessionBaseline(rCtx, r, tenantID, sessionID)
				return rErr
			}); err != nil {
				t.Fatal(err)
			}
			if !preLoss.Session.TurnOpen || !preLossBase.TurnOpen || preLossBase.SystemOriginTurnClock == nil || *preLossBase.SystemOriginTurnClock <= 0 || len(preLoss.State.PendingCalls) != 1 {
				t.Fatalf("unexpected pre-loss snapshot/baseline: snap=%+v base=%+v", preLoss, preLossBase)
			}
			waitCall := preLoss.State.PendingCalls[0]
			if !waitCall.HasExecutionDeadline() {
				t.Fatalf("expected bound execution wait with deadline before Redis loss: %+v", waitCall)
			}

			// Stop worker1 completely before simulating Redis loss via a fresh namespace (cache2).
			close(inspectRelease)
			stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			_ = worker1.CloseContext(stopCtx)
			stopCancel()

			turns2 := store.NewTurnStore(cache2)
			emptyView, err := turns2.Inspect(ctx, key)
			if err != nil || emptyView.MessageID != "" || emptyView.Running || len(emptyView.Pending) != 0 || isInRecoveryIndex(ctx, t, cache2, turns2, key) {
				t.Fatalf("expected empty Redis namespace for loss simulation: %+v, %v", emptyView, err)
			}

			// Start worker2 on fresh Redis cache2 and deliver notice/deadline.
			worker2 := agentsession.New(modCfg, agentsession.Dependencies{
				Pool: env.PrimaryPools.Worker, AgentEventsPool: env.EventPool, Redis: cache2, Worker: true,
				WakeupConfig: wakeupCfg, WakeupEnqueuer: queue, WorkspaceOperations: conn, HTTPClient: upstream.Client(),
			})
			if err = worker2.StartTurns(ctx); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				sc, scCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				defer scCancel()
				_ = worker2.CloseContext(sc)
			})
			reg2 := worker2.BuildWakeupRegistry()
			scriptFinished.Store(tc.signal == "notice")

			if tc.signal == "notice" {
				// Route at least the first notice through the real subscriber -> FindExecutionWaits -> River job row.
				wsID, parseErr := workspace.ParseWorkspaceID(waitCall.WorkspaceID)
				if parseErr != nil {
					t.Fatal(parseErr)
				}
				payload, mErr := json.Marshal(workspace.ProcessResultAvailableV1{
					TenantID: tenantID, WorkspaceID: wsID.UUID(), ExecutionID: waitCall.ExecutionID,
				})
				if mErr != nil {
					t.Fatal(mErr)
				}
				evt := events.StoredEvent{
					ID: uuid.NewV7(), TenantID: tenantID, Source: workspace.EventSource, Type: workspace.EventProcessResultAvailableV1,
					Scope: events.ScopeTenant, Subject: wsID.String(), Payload: payload, OccurredAt: time.Now().UTC(),
				}
				subReg := events.NewSubscriberRegistry()
				sub := agentsession.NewExecutionWaitSubscriber(agentsession.Dependencies{
					Pool: env.PrimaryPools.Worker, WakeupConfig: wakeupCfg,
				})
				sub.RegisterEventSubscribers(subReg)
				subs := subReg.SubscribersFor(evt.Type)
				if len(subs) != 1 {
					t.Fatalf("expected 1 execution result subscriber, got %d", len(subs))
				}
				if err = env.PrimaryPools.Worker.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
					return subs[0].InvokeTx(txCtx, tx, evt)
				}); err != nil {
					t.Fatal(err)
				}
				var matched []riverWaitRow
				for _, r := range queryRiverWaitJobs(ctx, t, env.PrimaryPools.Worker, wakeupCfg.WakeupRiverSchema, waitCall.InstanceID) {
					if r.Args.EventID == evt.ID.String() {
						matched = append(matched, r)
					}
				}
				if len(matched) != 1 {
					t.Fatalf("subscriber did not enqueue unique notice job for %s: %+v", waitCall.InstanceID, matched)
				}
				if err = reg2.Execute(ctx, matched[0].Args, jobs.ExecMeta{}); err != nil {
					t.Fatalf("recover via notice: %v", err)
				}
			} else {
				deadlineArgs := agentjobs.ExecutionWaitJobArgs{
					TenantID: tenantID.String(), SessionID: sessionID.String(), InstanceID: waitCall.InstanceID,
					WorkspaceID: waitCall.WorkspaceID, ExecutionID: waitCall.ExecutionID, Deadline: *waitCall.TimeoutAt,
				}
				if tc.parkFirst {
					// Wait for the real deadline to pass before triggering recovery.
					if rem := time.Until(*waitCall.TimeoutAt); rem > 0 {
						time.Sleep(rem + 25*time.Millisecond)
					}
				} else {
					// Backdate the scheduled wait check via a matching deadline job only after verifying it exists.
					rows := queryRiverWaitJobs(ctx, t, env.PrimaryPools.Worker, wakeupCfg.WakeupRiverSchema, waitCall.InstanceID)
					if len(rows) != 1 {
						t.Fatalf("expected committed deadline job before Redis loss, got %d", len(rows))
					}
					if rem := time.Until(rows[0].Args.Deadline); rem > 0 {
						time.Sleep(rem + 25*time.Millisecond)
					}
					deadlineArgs = rows[0].Args
				}
				if err = reg2.Execute(ctx, deadlineArgs, jobs.ExecMeta{}); !jobs.IsSnooze(err) {
					t.Fatalf("deadline recovery expected Snooze, got %v", err)
				}
			}

			// Verify recovered system owner identity, clocks, zero customer keys, and completion.
			waitForCondition(t, 15*time.Second, "recovered system turn finishes inference", func() (bool, error) {
				snap := orphanSnapshot(ctx, t, env.PrimaryPools.Worker, key)
				return !snap.Session.TurnOpen && snap.State.Stage == domain.StateStageCompletedSuccess, nil
			})
			assertNoCustomerKeys(ctx, t, cache2, turns2, key)
			if !scriptDone.Load() {
				t.Fatal("next model request did not receive script output")
			}
			// Verify no Resume commit, no OutcomeUnknown, and source consumed exactly once.
			var sourceCount, resumeCount int
			if err = env.PrimaryPools.Worker.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
				sess, gErr := env.Store.GetSession(rCtx, r, tenantID, sessionID)
				if gErr != nil {
					return gErr
				}
				if sess.RevertClock != preLoss.Session.RevertClock || sess.TurnClock <= preLoss.Session.TurnClock {
					return fmt.Errorf("unexpected clocks: pre=%+v post=%+v", preLoss.Session, sess)
				}
				recs, _, lErr := env.Store.ListCommitPage(rCtx, r, store.ListCommitsRangeParams{
					TenantID: tenantID, SessionID: sessionID, GroupLimit: 100,
					ExpectedRevertClock: &sess.RevertClock, Range: store.CommitRange{AfterCommitIndex: 0, UpToCommitIndex: &sess.HeadCommitIndex},
				})
				if lErr != nil {
					return lErr
				}
				for _, rec := range recs {
					if rec.CommitType == domain.CommitTypeResume {
						resumeCount++
					}
					switch p := rec.Payload.(type) {
					case domain.SchedulePayload:
						if p.ScheduleID == scheduleID.String() {
							sourceCount++
						}
					case domain.AwaitTimedOutPayload:
						if p.CallID == "tm_1" {
							sourceCount++
						}
					case domain.DynamicEventObservedPayload:
						if p.EventID == dynamicEventID {
							sourceCount++
						}
					case domain.CompletedToolPayload:
						if strings.Contains(string(p.Result.Output), "outcome_unknown") {
							return fmt.Errorf("unexpected outcome_unknown: %s", p.Result.Output)
						}
						if p.Call.Name == domain.AwaitEventToolName {
							var out struct {
								Status  string `json:"status"`
								EventID string `json:"event_id"`
							}
							if uErr := json.Unmarshal(p.Result.Output, &out); uErr == nil {
								if tc.source == "timeout" && p.Call.CallID == "tm_1" && out.Status == "timed_out" {
									sourceCount++
								}
								if tc.source == "event" && p.Call.CallID == "ev_1" && out.Status == "event_occurred" && out.EventID == dynamicEventID {
									sourceCount++
								}
							}
						}
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if sourceCount != 1 || resumeCount != 0 {
				t.Fatalf("sourceCount=%d (want 1), resumeCount=%d (want 0)", sourceCount, resumeCount)
			}
			view2, err := turns2.Inspect(ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			if view2.MessageID != "" && !store.IsInternalID(view2.MessageID) {
				t.Fatalf("unexpected non-system owner after recovery: %+v", view2)
			}
		})
	}
}

func TestExecutionWaitRepairFences(t *testing.T) {
	_, pools, st := openTestEnv(t)

	// Part 1: Both client and system repairs claim the DB lease fence before publishing to Redis,
	// rejecting old lease writers via fenced StopTurn (never StopTurnLocked).
	for _, isSystem := range []bool{false, true} {
		name := "client_fence"
		if isSystem {
			name = "system_fence"
		}
		t.Run(name, func(t *testing.T) {
			cache := redistest.Connect(t).NewClient(t)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			turns := store.NewTurnStore(cache)
			gate := &postCommitGate{TenantTransactor: pools.Worker, committed: make(chan struct{}), release: make(chan struct{})}
			connector := newOrphanConnector(t)
			worker := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
				Pool: pools.Worker, TenantTx: gate, Redis: cache, Worker: true,
				WorkspaceOperations: connector, WakeupEnqueuer: jobstest.NewFakeEnqueuer(nil),
			})
			if err := worker.StartTurns(ctx); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				sc, scCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer scCancel()
				_ = worker.CloseContext(sc)
			})
			tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
			session, err := turncontrol.SessionID(tenant, actor, conv.String())
			if err != nil {
				t.Fatal(err)
			}
			key := store.TurnKey{TenantID: tenant, SessionID: session}
			oldToken := "old-lease-" + uuid.NewV7().String()
			opening := uuid.NewV7().String()
			call := orphanCall(time.Now().UTC().Add(time.Minute))
			if !isSystem {
				call.AwaitMeta = store.ExecutionWaitAnchor(opening)
			} else {
				// Residual client anchor on a system turn must not downgrade identity to client.
				call.AwaitMeta = store.ExecutionWaitAnchor(uuid.NewV7().String())
			}
			if err = pools.Worker.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
				owned := st.WithLease(oldToken)
				cur, _, cErr := owned.CreateSessionAndOpenTurn(txCtx, tx, store.CreateSessionParams{
					TenantID: tenant, ID: session, ActorID: &actor, ConversationID: &conv,
				}, statemachine.InputCommits(opening, "run", "", nil, nil))
				if cErr != nil {
					return cErr
				}
				if isSystem {
					if _, aErr := owned.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
						TenantID: tenant, SessionID: session, Fence: cur.Fence(), CloseTurn: true,
						Commits: []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}},
					}); aErr != nil {
						return aErr
					}
					cur, cErr = owned.BeginTurn(txCtx, tx, store.BeginTurnParams{
						TenantID: tenant, SessionID: session, TurnOpenMode: store.TurnOpenModeSystemStart,
					})
					if cErr != nil {
						return cErr
					}
				}
				_, aErr := owned.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
					TenantID: tenant, SessionID: session, Fence: cur.Fence(),
					Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}}},
				})
				return aErr
			}); err != nil {
				t.Fatal(err)
			}
			before := orphanSnapshot(ctx, t, pools.Worker, key)
			gate.armed.Store(true)
			notice := agentjobs.ExecutionWaitJobArgs{
				TenantID: tenant.String(), SessionID: session.String(), InstanceID: call.InstanceID,
				WorkspaceID: call.WorkspaceID, ExecutionID: call.ExecutionID, EventID: uuid.NewV7().String(),
			}
			done := make(chan error, 1)
			go func() { done <- worker.BuildWakeupRegistry().Execute(ctx, notice, jobs.ExecMeta{}) }()
			select {
			case <-gate.committed:
			case <-ctx.Done():
				t.Fatal("timed out waiting for repair commit")
			}
			// Fenced write using old lease token MUST be rejected after repair claimed the fence.
			err = pools.Worker.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
				_, stopErr := st.WithLease(oldToken).StopTurn(txCtx, tx, store.StopTurnParams{
					TenantID: tenant, SessionID: session, Fence: before.Session.Fence(),
				})
				return stopErr
			})
			if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindConflict {
				t.Fatalf("old lease StopTurn succeeded after repair claim: %v", err)
			}
			close(gate.release)
			if execErr := <-done; execErr != nil {
				t.Fatalf("repair execution failed: %v", execErr)
			}
			check := connector.inspect(ctx, t, call)
			view, vErr := turns.Inspect(ctx, key)
			if vErr != nil {
				t.Fatal(vErr)
			}
			if isSystem {
				if view.Scope != store.ScopeSystem || !store.IsInternalID(view.MessageID) {
					t.Fatalf("system turn downgraded despite residual anchor: %+v", view)
				}
				assertNoCustomerKeys(ctx, t, cache, turns, key)
			} else if view.Scope != store.ScopeClient || view.MessageID != opening {
				t.Fatalf("client turn recovered wrong owner: %+v", view)
			}
			check.reply <- public.ExecutionResult{ExecutionID: check.request.ExecutionID, Phase: workspace.ExecutionPhaseRunning}
		})
	}

	// Part 1b: Partial failure (last == false) keeps the turn open and rotates lease_token_hash
	// so a stale writer cannot StopTurn or settle remaining sibling B with the old token.
	t.Run("partial_failure_fences_stale_writer", func(t *testing.T) {
		cache := redistest.Connect(t).NewClient(t)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		worker := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
			Pool: pools.Worker, Redis: cache, Worker: true, WakeupEnqueuer: jobstest.NewFakeEnqueuer(nil),
		})
		t.Cleanup(func() {
			sc, scCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer scCancel()
			_ = worker.CloseContext(sc)
		})
		tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
		session, err := turncontrol.SessionID(tenant, actor, conv.String())
		if err != nil {
			t.Fatal(err)
		}
		key := store.TurnKey{TenantID: tenant, SessionID: session}
		oldToken := "old-lease-" + uuid.NewV7().String()
		opening := uuid.NewV7().String()
		missing := orphanCall(time.Now().UTC().Add(time.Minute))
		sibling := orphanCall(time.Now().UTC().Add(2 * time.Minute))
		sibling.WorkspaceID = missing.WorkspaceID
		if err = pools.Worker.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
			owned := st.WithLease(oldToken)
			cur, _, cErr := owned.CreateSessionAndOpenTurn(txCtx, tx, store.CreateSessionParams{
				TenantID: tenant, ID: session, ActorID: &actor, ConversationID: &conv,
			}, statemachine.InputCommits(opening, "run", "", nil, nil))
			if cErr != nil {
				return cErr
			}
			_, aErr := owned.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
				TenantID: tenant, SessionID: session, Fence: cur.Fence(),
				Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{missing, sibling}}}},
			})
			return aErr
		}); err != nil {
			t.Fatal(err)
		}
		before := orphanSnapshot(ctx, t, pools.Worker, key)
		notice := agentjobs.ExecutionWaitJobArgs{
			TenantID: tenant.String(), SessionID: session.String(), InstanceID: missing.InstanceID,
			WorkspaceID: missing.WorkspaceID, ExecutionID: missing.ExecutionID, EventID: uuid.NewV7().String(),
		}
		if err = worker.BuildWakeupRegistry().Execute(ctx, notice, jobs.ExecMeta{}); err != nil {
			t.Fatalf("partial failure recovery failed: %v", err)
		}
		mid := orphanSnapshot(ctx, t, pools.Worker, key)
		if !mid.Session.TurnOpen || len(mid.State.PendingCalls) != 1 || !mid.State.PendingCalls[0].Equal(sibling) {
			t.Fatalf("unexpected state after partial failure: %+v", mid)
		}
		stopErr := pools.Worker.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
			_, sErr := st.WithLease(oldToken).StopTurn(txCtx, tx, store.StopTurnParams{
				TenantID: tenant, SessionID: session, Fence: before.Session.Fence(),
			})
			return sErr
		})
		if ae, ok := errors.AsType[*apperr.Error](stopErr); !ok || ae.Kind != apperr.KindConflict {
			t.Fatalf("old lease StopTurn succeeded after partial failure: %v", stopErr)
		}
		completeErr := pools.Worker.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
			_, cErr := st.WithLease(oldToken).CompleteToolCall(txCtx, tx, store.CompleteToolCallParams{
				TenantID: tenant, SessionID: session, Fence: before.Session.Fence(),
				ExpectedCall: sibling, Result: domain.ToolResult{Output: []byte(`{"stale":true}`)},
				SettlementKind: domain.SettlementExecuted,
			})
			return cErr
		})
		if ae, ok := errors.AsType[*apperr.Error](completeErr); !ok || ae.Kind != apperr.KindConflict {
			t.Fatalf("old lease CompleteToolCall succeeded after partial failure: %v", completeErr)
		}
		after := orphanSnapshot(ctx, t, pools.Worker, key)
		if !after.Session.TurnOpen || len(after.State.PendingCalls) != 1 || !after.State.PendingCalls[0].Equal(sibling) {
			t.Fatalf("stale writes mutated remaining sibling B: %+v", after)
		}
	})

	// Part 2: Inconsistent SystemOriginTurnClock fails closed without downgrading or interrupting.
	t.Run("invalid_system_origin_fails_closed", func(t *testing.T) {
		cache := redistest.Connect(t).NewClient(t)
		testDB2, pools2, st2 := openTestEnv(t)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
		session, _ := turncontrol.SessionID(tenant, actor, conv.String())
		key := store.TurnKey{TenantID: tenant, SessionID: session}
		opening := uuid.NewV7().String()
		call := orphanCall(time.Now().UTC().Add(-time.Second))
		call.AwaitMeta = store.ExecutionWaitAnchor(opening)
		if err := pools2.Worker.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
			cur, _, cErr := st2.CreateSessionAndOpenTurn(txCtx, tx, store.CreateSessionParams{
				TenantID: tenant, ID: session, ActorID: &actor, ConversationID: &conv,
			}, statemachine.InputCommits(opening, "run", "", nil, nil))
			if cErr != nil {
				return cErr
			}
			_, aErr := st2.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
				TenantID: tenant, SessionID: session, Fence: cur.Fence(),
				Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}}},
			})
			return aErr
		}); err != nil {
			t.Fatal(err)
		}
		superConn, superErr := pgx.Connect(ctx, testDB2.Superuser)
		if superErr != nil {
			t.Fatal(superErr)
		}
		t.Cleanup(func() { _ = superConn.Close(context.WithoutCancel(ctx)) })
		tag, err := superConn.Exec(ctx, `UPDATE public.agent_sessions SET system_origin_turn_clock = turn_clock + 5 WHERE tenant_id = $1 AND id = $2`, tenant, session.UUID())
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("corrupt system_origin_turn_clock: rows=%d err=%v", tag.RowsAffected(), err)
		}
		worker2 := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
			Pool: pools2.Worker, Redis: cache, Worker: true, WakeupEnqueuer: jobstest.NewFakeEnqueuer(nil),
		})
		t.Cleanup(func() {
			sc, scCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer scCancel()
			_ = worker2.CloseContext(sc)
		})
		before := orphanSnapshot(ctx, t, pools2.Worker, key)
		notice := agentjobs.ExecutionWaitJobArgs{
			TenantID: tenant.String(), SessionID: session.String(), InstanceID: call.InstanceID,
			WorkspaceID: call.WorkspaceID, ExecutionID: call.ExecutionID, EventID: uuid.NewV7().String(),
		}
		err = worker2.BuildWakeupRegistry().Execute(ctx, notice, jobs.ExecMeta{})
		if err == nil || jobs.IsCancel(err) || jobs.IsSnooze(err) || errors.Is(err, store.ErrTurnConflict) || errors.Is(err, store.ErrTurnLeaseLost) {
			t.Fatalf("expected non-transient internal inconsistency error, got %v", err)
		}
		after := orphanSnapshot(ctx, t, pools2.Worker, key)
		if !after.Session.TurnOpen || len(after.State.PendingCalls) != 1 || !after.State.PendingCalls[0].Equal(call) || after.Session.CommitSeq != before.Session.CommitSeq {
			t.Fatalf("inconsistent system origin altered session: before=%+v after=%+v", before, after)
		}
		if view, _ := store.NewTurnStore(cache).Inspect(ctx, key); view.MessageID != "" {
			t.Fatalf("inconsistent system origin published owner: %+v", view)
		}
	})

	// Part 3: Stale write committing before repair lock invalidates the repair baseline.
	t.Run("stale_write_invalidates_repair", func(t *testing.T) {
		cache := redistest.Connect(t).NewClient(t)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		turns := store.NewTurnStore(cache)
		tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
		session, _ := turncontrol.SessionID(tenant, actor, conv.String())
		key := store.TurnKey{TenantID: tenant, SessionID: session}
		opening := uuid.NewV7().String()
		call := orphanCall(time.Now().UTC().Add(time.Minute))
		call.AwaitMeta = store.ExecutionWaitAnchor(opening)
		if err := pools.Worker.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
			cur, _, cErr := st.CreateSessionAndOpenTurn(txCtx, tx, store.CreateSessionParams{
				TenantID: tenant, ID: session, ActorID: &actor, ConversationID: &conv,
			}, statemachine.InputCommits(opening, "run", "", nil, nil))
			if cErr != nil {
				return cErr
			}
			_, aErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
				TenantID: tenant, SessionID: session, Fence: cur.Fence(),
				Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}}},
			})
			return aErr
		}); err != nil {
			t.Fatal(err)
		}
		hook := &preTxHook{
			TenantTransactor: pools.Worker,
			beforeTx: func() {
				_ = pools.Worker.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
					snap := orphanSnapshot(ctx, t, pools.Worker, key)
					_, appErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
						TenantID: tenant, SessionID: session, Fence: snap.Session.Fence(),
						Commits: []store.CommitInput{{Payload: domain.ProgressNotePayload{Message: "stale write"}}},
					})
					return appErr
				})
			},
		}
		worker := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
			Pool: pools.Worker, TenantTx: hook, Redis: cache, Worker: true, WakeupEnqueuer: jobstest.NewFakeEnqueuer(nil),
		})
		t.Cleanup(func() {
			sc, scCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer scCancel()
			_ = worker.CloseContext(sc)
		})
		notice := agentjobs.ExecutionWaitJobArgs{
			TenantID: tenant.String(), SessionID: session.String(), InstanceID: call.InstanceID,
			WorkspaceID: call.WorkspaceID, ExecutionID: call.ExecutionID, EventID: uuid.NewV7().String(),
		}
		if err := worker.BuildWakeupRegistry().Execute(ctx, notice, jobs.ExecMeta{}); !jobs.IsSnooze(err) {
			t.Fatalf("expected Snooze after concurrent write changed CommitSeq, got %v", err)
		}
		if view, _ := turns.Inspect(ctx, key); view.MessageID != "" {
			t.Fatalf("stale baseline repair published owner: %+v", view)
		}
	})

	// Part 3: Revert before repair invalidates recovery without publishing stale proof.
	t.Run("revert_invalidates_repair", func(t *testing.T) {
		cache := redistest.Connect(t).NewClient(t)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		turns := store.NewTurnStore(cache)
		tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
		session, _ := turncontrol.SessionID(tenant, actor, conv.String())
		key := store.TurnKey{TenantID: tenant, SessionID: session}
		opening := uuid.NewV7().String()
		call := orphanCall(time.Now().UTC().Add(time.Minute))
		call.AwaitMeta = store.ExecutionWaitAnchor(opening)
		var base store.SessionBaseline
		if err := pools.Worker.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
			cur, _, cErr := st.CreateSessionAndOpenTurn(txCtx, tx, store.CreateSessionParams{
				TenantID: tenant, ID: session, ActorID: &actor, ConversationID: &conv,
			}, statemachine.InputCommits(opening, "run", "", nil, &domain.LlmSettingsSnapshotPayload{
				ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "local",
			}))
			if cErr != nil {
				return cErr
			}
			_, aErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
				TenantID: tenant, SessionID: session, Fence: cur.Fence(),
				Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}}},
			})
			return aErr
		}); err != nil {
			t.Fatal(err)
		}
		var (
			revErr   error
			reverted domain.Session
		)
		hook := &preTxHook{
			TenantTransactor: pools.Worker,
			beforeTx: func() {
				revErr = pools.Worker.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
					snap := orphanSnapshot(ctx, t, pools.Worker, key)
					var err error
					reverted, err = st.RevertTo(txCtx, tx, store.RevertToParams{
						TenantID: tenant, SessionID: session, Fence: snap.Session.Fence(), TargetCommitIndex: 1,
					})
					return err
				})
			},
		}
		worker := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
			Pool: pools.Worker, TenantTx: hook, Redis: cache, Worker: true, WakeupEnqueuer: jobstest.NewFakeEnqueuer(nil),
		})
		t.Cleanup(func() {
			sc, scCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer scCancel()
			_ = worker.CloseContext(sc)
		})
		_ = pools.Worker.WithinTenantRead(ctx, tenant, func(rCtx context.Context, r db.Reader) error {
			base, _ = st.GetSessionBaseline(rCtx, r, tenant, session)
			return nil
		})
		notice := agentjobs.ExecutionWaitJobArgs{
			TenantID: tenant.String(), SessionID: session.String(), InstanceID: call.InstanceID,
			WorkspaceID: call.WorkspaceID, ExecutionID: call.ExecutionID, EventID: uuid.NewV7().String(),
		}
		err := worker.BuildWakeupRegistry().Execute(ctx, notice, jobs.ExecMeta{})
		if revErr != nil || reverted.RevertClock != base.RevertClock+1 {
			t.Fatalf("concurrent revert failed: base=%+v reverted=%+v err=%v", base, reverted, revErr)
		}
		if !jobs.IsSnooze(err) {
			t.Fatalf("expected Snooze after concurrent revert (base=%+v reverted=%+v), got %v", base, reverted, err)
		}
		if view, _ := turns.Inspect(ctx, key); view.MessageID != "" {
			t.Fatalf("reverted turn published stale owner: %+v", view)
		}
	})
}

func TestExecutionWaitRepairContention(t *testing.T) {
	_, pools, st := openTestEnv(t)
	cache := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(cache)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	session, _ := turncontrol.SessionID(tenant, actor, conv.String())
	key := store.TurnKey{TenantID: tenant, SessionID: session}
	opening := uuid.NewV7().String()
	call := orphanCall(time.Now().UTC().Add(time.Minute))
	call.AwaitMeta = store.ExecutionWaitAnchor(opening)
	if err := pools.Worker.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
		cur, _, cErr := st.CreateSessionAndOpenTurn(txCtx, tx, store.CreateSessionParams{
			TenantID: tenant, ID: session, ActorID: &actor, ConversationID: &conv,
		}, statemachine.InputCommits(opening, "run", "", nil, nil))
		if cErr != nil {
			return cErr
		}
		_, aErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: tenant, SessionID: session, Fence: cur.Fence(),
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}}},
		})
		return aErr
	}); err != nil {
		t.Fatal(err)
	}

	gate := &postCommitGate{TenantTransactor: pools.Worker, committed: make(chan struct{}), release: make(chan struct{})}
	connector := newOrphanConnector(t)
	worker := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
		Pool: pools.Worker, TenantTx: gate, Redis: cache, Worker: true,
		WorkspaceOperations: connector, WakeupEnqueuer: jobstest.NewFakeEnqueuer(nil),
	})
	if err := worker.StartTurns(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		sc, scCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer scCancel()
		_ = worker.CloseContext(sc)
	})
	reg := worker.BuildWakeupRegistry()
	notice := agentjobs.ExecutionWaitJobArgs{
		TenantID: tenant.String(), SessionID: session.String(), InstanceID: call.InstanceID,
		WorkspaceID: call.WorkspaceID, ExecutionID: call.ExecutionID, EventID: uuid.NewV7().String(),
	}
	gate.armed.Store(true)
	firstDone := make(chan error, 1)
	go func() { firstDone <- reg.Execute(ctx, notice, jobs.ExecMeta{Attempt: 1, MaxAttempts: 1}) }()
	select {
	case <-gate.committed:
	case <-ctx.Done():
		t.Fatal("timed out waiting for first repairer reservation")
	}
	// Second repairer collides with active reservation and snoozes even on final attempt.
	secondNotice := notice
	secondNotice.EventID = uuid.NewV7().String()
	if err := reg.Execute(ctx, secondNotice, jobs.ExecMeta{Attempt: 1, MaxAttempts: 1}); !jobs.IsSnooze(err) {
		t.Fatalf("second repairer did not snooze on active reservation: %v", err)
	}
	// Queue a system control during the reservation so release returns ErrTurnConflict (-1).
	if _, err := turns.AdmitSystemControl(ctx, key, eventControl(t)); err != nil {
		t.Fatal(err)
	}
	close(gate.release)
	if err := <-firstDone; !jobs.IsSnooze(err) {
		t.Fatalf("first repairer expected Snooze on release conflict even on last attempt, got %v", err)
	}
	// Next call observes view.MessageID == "" && view.Active() and proactively wakes with ExpectedWait.
	// The queued system control runs first and defers itself without inspecting the open customer wait.
	if err := reg.Execute(ctx, notice, jobs.ExecMeta{Attempt: 1, MaxAttempts: 1}); !jobs.IsSnooze(err) {
		t.Fatalf("active-slot wake did not snooze notice: %v", err)
	}
	waitForCondition(t, 10*time.Second, "queued system control defers ahead of recovery", func() (bool, error) {
		v, readErr := turns.Inspect(ctx, key)
		return readErr == nil && !v.Running && v.MessageID == "" && len(v.Pending) == 0, readErr
	})
	if connector.hasPendingCalls() {
		t.Fatal("queued system control unexpectedly inspected customer execution wait")
	}
	// Once the slot is vacant again, retry recovers the owner and inspects the original wait.
	if err := reg.Execute(ctx, notice, jobs.ExecMeta{Attempt: 1, MaxAttempts: 1}); err != nil {
		t.Fatalf("recovery after deferred system control failed: %v", err)
	}
	check := connector.inspect(ctx, t, call)
	check.reply <- public.ExecutionResult{ExecutionID: check.request.ExecutionID, Phase: workspace.ExecutionPhaseRunning}

	// Subcase: release lease loss returns Snooze and retry converges without a fake owner.
	t.Run("release_lease_lost_retries_cleanly", func(t *testing.T) {
		c2 := redistest.Connect(t).NewClient(t)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		t2 := store.NewTurnStore(c2)
		tn, ac, cv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
		sd, _ := turncontrol.SessionID(tn, ac, cv.String())
		k2 := store.TurnKey{TenantID: tn, SessionID: sd}
		op2 := uuid.NewV7().String()
		w2 := orphanCall(time.Now().UTC().Add(time.Minute))
		w2.AwaitMeta = store.ExecutionWaitAnchor(op2)
		if err := pools.Worker.WithinTenantTx(ctx, tn, nil, func(txCtx context.Context, tx db.Tx) error {
			cur, _, cErr := st.CreateSessionAndOpenTurn(txCtx, tx, store.CreateSessionParams{
				TenantID: tn, ID: sd, ActorID: &ac, ConversationID: &cv,
			}, statemachine.InputCommits(op2, "run", "", nil, nil))
			if cErr != nil {
				return cErr
			}
			_, aErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
				TenantID: tn, SessionID: sd, Fence: cur.Fence(),
				Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{w2}}}},
			})
			return aErr
		}); err != nil {
			t.Fatal(err)
		}
		g2 := &postCommitGate{TenantTransactor: pools.Worker, committed: make(chan struct{}), release: make(chan struct{})}
		conn2 := newOrphanConnector(t)
		wk2 := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
			Pool: pools.Worker, TenantTx: g2, Redis: c2, Worker: true,
			WorkspaceOperations: conn2, WakeupEnqueuer: jobstest.NewFakeEnqueuer(nil),
		})
		if err := wk2.StartTurns(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			sc, scCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer scCancel()
			_ = wk2.CloseContext(sc)
		})
		r2 := wk2.BuildWakeupRegistry()
		n2 := agentjobs.ExecutionWaitJobArgs{
			TenantID: tn.String(), SessionID: sd.String(), InstanceID: w2.InstanceID,
			WorkspaceID: w2.WorkspaceID, ExecutionID: w2.ExecutionID, EventID: uuid.NewV7().String(),
		}
		g2.armed.Store(true)
		done2 := make(chan error, 1)
		go func() { done2 <- r2.Execute(ctx, n2, jobs.ExecMeta{Attempt: 1, MaxAttempts: 1}) }()
		select {
		case <-g2.committed:
		case <-ctx.Done():
			t.Fatal("timed out waiting for release_lease_lost commit")
		}
		deleteSessionLease(ctx, t, c2, t2, k2)
		close(g2.release)
		if err := <-done2; !jobs.IsSnooze(err) {
			t.Fatalf("release lease loss expected Snooze, got %v", err)
		}
		if v, _ := t2.Inspect(ctx, k2); v.MessageID != "" {
			t.Fatalf("lost-lease release published fake owner: %+v", v)
		}
		if err := r2.Execute(ctx, n2, jobs.ExecMeta{Attempt: 1, MaxAttempts: 1}); err != nil {
			t.Fatalf("retry after lease loss failed: %v", err)
		}
		chk := conn2.inspect(ctx, t, w2)
		chk.reply <- public.ExecutionResult{ExecutionID: chk.request.ExecutionID, Phase: workspace.ExecutionPhaseRunning}
	})

	// Subcase: proactive active-slot wake with ExpectedWait protects parked sibling B when control vanishes and A already settled.
	t.Run("active_slot_wake_protects_parked_sibling", func(t *testing.T) {
		c3 := redistest.Connect(t).NewClient(t)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		t3 := store.NewTurnStore(c3)
		tn, ac, cv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
		sd, _ := turncontrol.SessionID(tn, ac, cv.String())
		k3 := store.TurnKey{TenantID: tn, SessionID: sd}
		op3 := uuid.NewV7().String()
		a := orphanCall(time.Now().UTC().Add(-time.Second))
		b := orphanCall(time.Now().UTC().Add(time.Minute))
		b.WorkspaceID = a.WorkspaceID
		b.AwaitMeta = store.ExecutionWaitAnchor(op3)
		if err := pools.Worker.WithinTenantTx(ctx, tn, nil, func(txCtx context.Context, tx db.Tx) error {
			cur, _, cErr := st.CreateSessionAndOpenTurn(txCtx, tx, store.CreateSessionParams{
				TenantID: tn, ID: sd, ActorID: &ac, ConversationID: &cv,
			}, statemachine.InputCommits(op3, "run", "", nil, nil))
			if cErr != nil {
				return cErr
			}
			_, aErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
				TenantID: tn, SessionID: sd, Fence: cur.Fence(),
				Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{b}}}},
			})
			return aErr
		}); err != nil {
			t.Fatal(err)
		}
		// Seed a queued control with empty current (view.MessageID == "" && view.Active()).
		if _, err := t3.AdmitSystemControl(ctx, k3, eventControl(t)); err != nil {
			t.Fatal(err)
		}
		before := orphanSnapshot(ctx, t, pools.Worker, k3)
		conn3 := newDeniedConnector(t)
		wk3 := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
			Pool: pools.Worker, Redis: c3, Worker: true,
			WorkspaceOperations: conn3, WakeupEnqueuer: jobstest.NewFakeEnqueuer(nil),
		})
		if err := wk3.StartTurns(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			sc, scCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer scCancel()
			_ = wk3.CloseContext(sc)
		})
		n3 := agentjobs.ExecutionWaitJobArgs{
			TenantID: tn.String(), SessionID: sd.String(), InstanceID: b.InstanceID,
			WorkspaceID: b.WorkspaceID, ExecutionID: b.ExecutionID, EventID: uuid.NewV7().String(),
		}
		if err := wk3.BuildWakeupRegistry().Execute(ctx, n3, jobs.ExecMeta{Attempt: 1, MaxAttempts: 1}); !jobs.IsSnooze(err) {
			t.Fatalf("expected Snooze when waking active slot: %v", err)
		}
		waitForCondition(t, 10*time.Second, "active-slot wake finishes deferring control", func() (bool, error) {
			v, readErr := t3.Inspect(ctx, k3)
			return readErr == nil && !v.Running && v.MessageID == "" && len(v.Pending) == 0, readErr
		})
		// Sibling B must still be untouched if the control was retired before inspection.
		after := orphanSnapshot(ctx, t, pools.Worker, k3)
		if after.Session.RevertClock != before.Session.RevertClock || len(after.State.PendingCalls) != 1 || !after.State.PendingCalls[0].Equal(b) {
			t.Fatalf("active slot wake mutated sibling B: before=%+v after=%+v", before, after)
		}
	})
}

func TestExecutionWaitPartialFailureHandoff(t *testing.T) {
	for _, tc := range []struct {
		name     string
		siblings func(now time.Time) []domain.PendingToolCall
		wantKeep bool
	}{
		{
			name: "pure_event_remaining",
			siblings: func(now time.Time) []domain.PendingToolCall {
				argsJSON, _ := json.Marshal(map[string]any{"events": []string{"terminal:job:exited"}, "message": "wait", "timeout": 60})
				metaJSON, _ := domain.EncodeAwaitMeta(domain.AwaitMeta{EventIDs: []string{"terminal:job:exited"}, Message: "wait"})
				return []domain.PendingToolCall{{
					InstanceID: domain.NewToolInstanceID(), CallID: "ev", Name: domain.AwaitEventToolName, Kind: domain.PendingCallKindAwaitEvent,
					Arguments: argsJSON, AwaitMeta: metaJSON, TimeoutAt: new(now.Add(time.Minute)),
				}}
			},
			wantKeep: true,
		},
		{
			name: "zero_deadline_execution_remaining",
			siblings: func(_ time.Time) []domain.PendingToolCall {
				return []domain.PendingToolCall{{
					InstanceID: domain.NewToolInstanceID(), CallID: "z", Name: "spawn_script", Kind: domain.PendingCallKindAwaitExecution,
					WorkspaceID: waitWorkspace, ExecutionID: workspace.NewExecutionID().String(), DispatchID: uuid.NewV7().String(),
					Arguments: []byte(`{"script":"pwd","name":"Zero","yield_time_ms":0}`),
				}}
			},
			wantKeep: true,
		},
		{
			name: "zero_deadline_and_event_mixed_remaining",
			siblings: func(now time.Time) []domain.PendingToolCall {
				argsJSON, _ := json.Marshal(map[string]any{"events": []string{"terminal:mix:exited"}, "message": "wait", "timeout": 60})
				metaJSON, _ := domain.EncodeAwaitMeta(domain.AwaitMeta{EventIDs: []string{"terminal:mix:exited"}, Message: "wait"})
				return []domain.PendingToolCall{
					{
						InstanceID: domain.NewToolInstanceID(), CallID: "zmix", Name: "spawn_script", Kind: domain.PendingCallKindAwaitExecution,
						WorkspaceID: waitWorkspace, ExecutionID: workspace.NewExecutionID().String(), DispatchID: uuid.NewV7().String(),
						Arguments: []byte(`{"script":"pwd","name":"ZeroMix","yield_time_ms":0}`),
					},
					{
						InstanceID: domain.NewToolInstanceID(), CallID: "evmix", Name: domain.AwaitEventToolName, Kind: domain.PendingCallKindAwaitEvent,
						Arguments: argsJSON, AwaitMeta: metaJSON, TimeoutAt: new(now.Add(time.Minute)),
					},
				}
			},
			wantKeep: true,
		},
		{
			name: "ordinary_tool_remaining",
			siblings: func(_ time.Time) []domain.PendingToolCall {
				return []domain.PendingToolCall{{
					InstanceID: domain.NewToolInstanceID(), CallID: "tool", Name: "unknown_tool", Kind: domain.PendingCallKindTool,
				}}
			},
			wantKeep: true,
		},
		{
			name: "independent_deadline_sibling_remaining",
			siblings: func(now time.Time) []domain.PendingToolCall {
				s := orphanCall(now.Add(time.Minute))
				s.WorkspaceID = waitWorkspace
				s.ExecutionID = workspace.NewExecutionID().String()
				return []domain.PendingToolCall{s}
			},
			wantKeep: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, pools, st := openTestEnv(t)
			cache := redistest.Connect(t).NewClient(t)
			turns := store.NewTurnStore(cache)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			now := time.Now().UTC()
			tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
			session, _ := turncontrol.SessionID(tenant, actor, conv.String())
			key := store.TurnKey{TenantID: tenant, SessionID: session}
			badA := orphanCall(now.Add(-time.Second))
			badA.WorkspaceID = waitWorkspace
			badMsgID := uuid.NewV7().String()
			badA.AwaitMeta = store.ExecutionWaitAnchor(badMsgID) // unprovable random anchor
			sibs := tc.siblings(now)
			allCalls := append([]domain.PendingToolCall{badA}, sibs...)
			if err := pools.Worker.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
				cur, _, cErr := st.CreateSessionAndOpenTurn(txCtx, tx, store.CreateSessionParams{
					TenantID: tenant, ID: session, ActorID: &actor, ConversationID: &conv,
				}, statemachine.InputCommits(uuid.NewV7().String(), "other message", "", nil, nil))
				if cErr != nil {
					return cErr
				}
				_, aErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
					TenantID: tenant, SessionID: session, Fence: cur.Fence(),
					Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: allCalls}}},
				})
				return aErr
			}); err != nil {
				t.Fatal(err)
			}
			connector := newOrphanConnector(t)
			worker := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
				Pool: pools.Worker, Redis: cache, Worker: true,
				WorkspaceOperations: connector, WakeupEnqueuer: jobstest.NewFakeEnqueuer(nil),
			})
			if err := worker.StartTurns(ctx); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				sc, scCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer scCancel()
				_ = worker.CloseContext(sc)
			})
			reg := worker.BuildWakeupRegistry()
			argsA := agentjobs.ExecutionWaitJobArgs{
				TenantID: tenant.String(), SessionID: session.String(), InstanceID: badA.InstanceID,
				WorkspaceID: badA.WorkspaceID, ExecutionID: badA.ExecutionID, Deadline: *badA.TimeoutAt,
			}
			if err := reg.Execute(ctx, argsA, jobs.ExecMeta{}); err != nil {
				t.Fatalf("fail A: %v", err)
			}
			partial := orphanSnapshot(ctx, t, pools.Worker, key)
			if !partial.Session.TurnOpen || len(partial.State.PendingCalls) != len(sibs) {
				t.Fatalf("partial failure altered wrong calls: %+v", partial.State)
			}
			if got := isInRecoveryIndex(ctx, t, cache, turns, key); got != tc.wantKeep {
				t.Fatalf("recovery index present = %t, want %t", got, tc.wantKeep)
			}
			// Re-delivering old A must be a no-op.
			if err := reg.Execute(ctx, argsA, jobs.ExecMeta{}); err != nil {
				t.Fatalf("repeat A: %v", err)
			}
			if again := orphanSnapshot(ctx, t, pools.Worker, key); again.Session != partial.Session {
				t.Fatalf("repeat A altered session: %+v -> %+v", partial.Session, again.Session)
			}
			if tc.wantKeep {
				makeRecoveryEntryDueNow(ctx, t, cache, turns, key, now.Add(-time.Second))
				var woke bool
				wd := watchdog.New(turns, watchdog.NewSessionInspector(pools.Worker, turns), func(c context.Context, req domain.WakeupRequest) error {
					woke = true
					return reg.Execute(c, agentjobs.WakeupJobArgs{
						TenantID: req.TenantID.String(), SessionID: req.SessionID.String(), Reason: req.Reason,
					}, jobs.ExecMeta{})
				}, watchdog.Config{Now: func() time.Time { return now }})
				rep, sweepErr := wd.Sweep(ctx)
				if sweepErr != nil || !woke || rep.Woken != 1 {
					t.Fatalf("watchdog handoff: woke=%t report=%+v err=%v", woke, rep, sweepErr)
				}
				if tc.name == "zero_deadline_execution_remaining" || tc.name == "zero_deadline_and_event_mixed_remaining" {
					check := connector.inspect(ctx, t, sibs[0])
					if tc.name == "zero_deadline_execution_remaining" {
						// GetTurnSnapshot omits system_origin_turn_clock; read it from GetSessionBaseline.
						var sysBase store.SessionBaseline
						if err := pools.Worker.WithinTenantRead(ctx, tenant, func(rCtx context.Context, r db.Reader) error {
							var rErr error
							sysBase, rErr = st.GetSessionBaseline(rCtx, r, tenant, session)
							return rErr
						}); err != nil {
							t.Fatal(err)
						}
						if sysBase.SystemOriginTurnClock == nil || *sysBase.SystemOriginTurnClock <= 0 {
							t.Fatalf("expected positive system origin after recovery resume handoff: %+v", sysBase)
						}
						opSvc := operator.New(pools.App, st, turns, func(context.Context, domain.WakeupRequest) error { return nil }, nil)
						memberCtx := authctxtest.WithCustomer(ctx, actor, tenant, public.PermChatUse, public.PermProvidersRead)
						if stopErr := opSvc.StopTurn(memberCtx, tenant, actor, conv.String(), badMsgID, nil); stopErr == nil {
							t.Fatal("old customer message Stop unexpectedly matched system recovery owner")
						}
						if stopErr := opSvc.StopTurnTarget(memberCtx, tenant, actor, conv.String(), op.TurnTarget{
							RevertClock: sysBase.RevertClock, TurnClock: *sysBase.SystemOriginTurnClock,
						}, nil); stopErr != nil {
							t.Fatalf("valid system target Stop rejected: %v", stopErr)
						}
					}
					check.reply <- public.ExecutionResult{ExecutionID: check.request.ExecutionID, Phase: workspace.ExecutionPhaseRunning}
				}
				assertNoCustomerKeys(ctx, t, cache, turns, key)
			}
		})
	}

	// Concurrent stale-baseline second repairer race: first repairer fails A and keeps recovery;
	// second repairer read the same old baseline, sees CommitSeq mismatch (ErrTurnLeaseLost),
	// and STILL releases with KeepRecovery=true so the recovery ZSET stays intact for Watchdog.
	t.Run("stale_baseline_second_repairer_preserves_index", func(t *testing.T) {
		_, pools, st := openTestEnv(t)
		cache := redistest.Connect(t).NewClient(t)
		turns := store.NewTurnStore(cache)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		now := time.Now().UTC()
		tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
		session, _ := turncontrol.SessionID(tenant, actor, conv.String())
		key := store.TurnKey{TenantID: tenant, SessionID: session}
		badA := orphanCall(now.Add(-time.Second))
		badA.WorkspaceID = waitWorkspace
		badA.AwaitMeta = store.ExecutionWaitAnchor(uuid.NewV7().String())
		zeroB := domain.PendingToolCall{
			InstanceID: domain.NewToolInstanceID(), CallID: "zb", Name: "spawn_script", Kind: domain.PendingCallKindAwaitExecution,
			WorkspaceID: waitWorkspace, ExecutionID: workspace.NewExecutionID().String(), DispatchID: uuid.NewV7().String(),
			Arguments: []byte(`{"script":"pwd","name":"ZeroB","yield_time_ms":0}`),
		}
		if err := pools.Worker.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
			cur, _, cErr := st.CreateSessionAndOpenTurn(txCtx, tx, store.CreateSessionParams{
				TenantID: tenant, ID: session, ActorID: &actor, ConversationID: &conv,
			}, statemachine.InputCommits(uuid.NewV7().String(), "other message", "", nil, nil))
			if cErr != nil {
				return cErr
			}
			_, aErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
				TenantID: tenant, SessionID: session, Fence: cur.Fence(),
				Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{badA, zeroB}}}},
			})
			return aErr
		}); err != nil {
			t.Fatal(err)
		}
		argsA := agentjobs.ExecutionWaitJobArgs{
			TenantID: tenant.String(), SessionID: session.String(), InstanceID: badA.InstanceID,
			WorkspaceID: badA.WorkspaceID, ExecutionID: badA.ExecutionID, Deadline: *badA.TimeoutAt,
		}
		// Second repairer pauses right before opening its tx so first repairer commits and keeps ZSET first.
		var once sync.Once
		secondEntered := make(chan struct{})
		secondRelease := make(chan struct{})
		delayed := &preTxHook{
			TenantTransactor: pools.Worker,
			beforeTx: func() {
				once.Do(func() {
					close(secondEntered)
					<-secondRelease
				})
			},
		}
		connector := newOrphanConnector(t)
		secondWorker := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
			Pool: pools.Worker, TenantTx: delayed, Redis: cache, Worker: true,
			WorkspaceOperations: connector, WakeupEnqueuer: jobstest.NewFakeEnqueuer(nil),
		})
		if err := secondWorker.StartTurns(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			sc, scCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer scCancel()
			_ = secondWorker.CloseContext(sc)
		})
		// Wait until second repairer has read old baseline and reserved the slot; then simulate first repairer failing A directly.
		secondDone := make(chan error, 1)
		go func() {
			secondDone <- secondWorker.BuildWakeupRegistry().Execute(ctx, argsA, jobs.ExecMeta{})
		}()
		select {
		case <-secondEntered:
		case <-ctx.Done():
			t.Fatal("timed out waiting for second repairer to enter hook")
		}
		// Simulate first repairer committing partial failure of A (advancing CommitSeq) and keeping recovery.
		if err := pools.Worker.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
			snap := orphanSnapshot(ctx, t, pools.Worker, key)
			_, setErr := st.SettlePendingTools(txCtx, tx, store.SettlePendingToolsParams{
				TenantID: tenant, SessionID: session, Fence: snap.Session.Fence(),
				ExpectedMainTrackIndex: &snap.Session.MainTrackCommitIndex,
				Settlements: []store.PendingToolSettlement{{
					ExpectedCall: badA, Result: domain.ToolResult{IsError: true, Output: []byte(`{"error":"interrupted"}`)},
					SettlementKind: domain.SettlementInterrupted,
				}},
			})
			return setErr
		}); err != nil {
			t.Fatal(err)
		}
		close(secondRelease)
		if err := <-secondDone; !jobs.IsSnooze(err) {
			t.Fatalf("stale second repairer expected Snooze, got %v", err)
		}
		if !isInRecoveryIndex(ctx, t, cache, turns, key) {
			t.Fatal("stale second repairer dropped KeepRecovery ZSET entry")
		}
		makeRecoveryEntryDueNow(ctx, t, cache, turns, key, now.Add(-time.Second))
		var woke bool
		wd := watchdog.New(turns, watchdog.NewSessionInspector(pools.Worker, turns), func(c context.Context, req domain.WakeupRequest) error {
			woke = true
			return secondWorker.BuildWakeupRegistry().Execute(c, agentjobs.WakeupJobArgs{
				TenantID: req.TenantID.String(), SessionID: req.SessionID.String(), Reason: req.Reason,
			}, jobs.ExecMeta{})
		}, watchdog.Config{Now: func() time.Time { return now }})
		if rep, sweepErr := wd.Sweep(ctx); sweepErr != nil || !woke || rep.Woken != 1 {
			t.Fatalf("watchdog did not process zeroB after stale second repairer: woke=%t rep=%+v err=%v", woke, rep, sweepErr)
		}
		check := connector.inspect(ctx, t, zeroB)
		check.reply <- public.ExecutionResult{ExecutionID: check.request.ExecutionID, Phase: workspace.ExecutionPhaseRunning}
	})
}
