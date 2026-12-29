package integration_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	agentjobs "github.com/felinics/memoh/v2/server/domains/agentsession/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/authority"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type capabilityConnector struct {
	public.WorkspaceOperations
}

func (capabilityConnector) WorkspaceCapabilities(context.Context, public.BindingRequest) (public.WorkspaceCapabilities, error) {
	return public.WorkspaceCapabilities{Source: "test", Directory: "project", CanStart: true, CanInspect: true, CanReadOutput: true, CanWriteStdin: true, CanStop: true, CanPatch: true}, nil
}

// A zero-yield start settles without ever entering the execution wait index.
func reserveOrigin(ctx context.Context, tx db.Tx, st *store.Store, session domain.Session) error {
	call := domain.PendingToolCall{
		Kind: domain.PendingCallKindStartExecution, Name: "spawn_script", Arguments: []byte(`{"script":"pwd","name":"Print directory","yield_time_ms":0}`),
		CallID: "reused", InstanceID: domain.NewToolInstanceID(),
	}
	if _, err := st.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
		TenantID: session.TenantID, SessionID: session.ID, Fence: session.Fence(),
		Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}}},
	}); err != nil {
		return err
	}
	bound := call
	bound.WorkspaceID, bound.ExecutionID, bound.DispatchID = waitWorkspace, waitExecution, uuid.NewV7().String()
	if _, err := st.ReplacePendingTool(ctx, tx, store.ReplacePendingToolParams{
		TenantID: session.TenantID, SessionID: session.ID, Fence: session.Fence(), ExpectedCall: call, NewCall: bound,
	}); err != nil {
		return err
	}
	_, err := st.SettlePendingTools(ctx, tx, store.SettlePendingToolsParams{
		TenantID: session.TenantID, SessionID: session.ID, Fence: session.Fence(),
		Settlements: []store.PendingToolSettlement{{ExpectedCall: bound, Result: domain.ToolResult{Output: []byte(`{"phase":"running"}`)}}},
	})
	return err
}

func invocationFor(t *testing.T, lease store.TurnLease, call domain.PendingToolCall) public.Invocation {
	t.Helper()
	id, err := workspace.ParseWorkspaceID(call.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	return public.Invocation{
		TenantID: lease.TenantID, SessionID: lease.SessionID, WorkspaceID: id,
		InstanceID: call.InstanceID, DispatchID: call.DispatchID, WorkerFence: lease.WorkerFence(),
	}
}

func executionRequestFor(t *testing.T, lease store.TurnLease, call domain.PendingToolCall) public.ExecutionRequest {
	t.Helper()
	id, err := workspace.ParseExecutionID(call.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	return public.ExecutionRequest{Invocation: invocationFor(t, lease, call), ExecutionID: id}
}

func TestSharedWorkspaceKeepsExecutionOriginInItsSession(t *testing.T) {
	_, pools, st := openTestEnv(t)
	ctx := t.Context()
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	resolver := authority.New(pools.App, st, turns)
	tenant, starter, peer := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	call := originRead(waitExecution)
	call.WorkspaceID, call.ExecutionID, call.DispatchID = waitWorkspace, waitExecution, uuid.NewV7().String()

	// Even an identical pending read in the same workspace cannot transfer the start.
	bindRead := func(actor uuid.UUID, task string, origin bool) public.ExecutionRequest {
		t.Helper()
		lease, message := openWorkspaceSession(ctx, t, pools.Worker, turns, tenant, actor, task, origin)
		ackOpeningControl(ctx, t, turns, lease, message)
		appendOriginCall(ctx, t, pools.Worker, lease, call)
		req := executionRequestFor(t, lease, call)
		binding := public.BindingRequest{TenantID: tenant, SessionID: req.SessionID, WorkspaceID: req.WorkspaceID, WorkerFence: req.WorkerFence}
		got, check, err := resolver.ResolveBinding(ctx, binding)
		if err != nil || got.ActorID != actor || check == nil {
			t.Fatalf("resolve %s binding: got actor %v, want %v: %v", task, got, actor, err)
		}
		if err := check(ctx); err != nil {
			t.Fatalf("recheck %s binding: %v", task, err)
		}
		return req
	}
	req := bindRead(starter, "start", true)
	other := bindRead(peer, "read", false)
	intent, check, err := resolver.ResolveOutput(ctx, req)
	want := public.OutputIntent{ActorID: starter, Offset: 3}
	if err != nil || intent != want || check == nil || check(ctx) != nil {
		t.Fatalf("original session lost its read: %v", err)
	}
	assertOriginDenied(ctx, t, resolver.ResolveOutput, other)
	req.WorkerFence = other.WorkerFence
	assertOriginDenied(ctx, t, resolver.ResolveOutput, req)
}

func TestExecutionOrigin(t *testing.T) {
	_, pools, st := openTestEnv(t)
	cache := redistest.Connect(t).NewClient(t)
	turns := store.NewTurnStore(cache)
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	open := func(start bool) (store.TurnLease, string) {
		t.Helper()
		return openWorkspaceSession(ctx, t, pools.Worker, turns, tenant, actor, "execution:"+waitExecution, start)
	}
	owner, _ := open(true)
	resolver := authority.New(pools.App, store.New(), store.NewTurnStore(cache))
	subscribe := func(key store.TurnKey) *redis.SignalSubscription {
		t.Helper()
		sub, err := turns.SubscribeState(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sub.Close() })
		return sub
	}
	// Drive the unbound tool call through a fresh worker model turn so takeover
	// recovery never dispatches an abandoned owner's unbound tool calls.
	wake := func(lease store.TurnLease, call domain.PendingToolCall, connector public.WorkspaceOperations) int64 {
		t.Helper()
		after := orphanSnapshot(ctx, t, pools.Worker, lease.TurnKey).Session.HeadCommitIndex
		if ok, err := turns.Relinquish(ctx, lease, true); err != nil || !ok {
			t.Fatalf("handoff: %t, %v", ok, err)
		}
		models := &hookedModelResolver{profile: defaultTestProfile(), onCall: func(_ context.Context, idx int, _ llm.StreamRequest, emit func(llm.StreamEvent) error) (llm.StreamResult, error) {
			if idx == 0 {
				if err := emit(llm.OutputItemEvent{Item: llm.ToolCallItem{CallID: call.CallID, Name: call.Name, Arguments: call.Arguments}}); err != nil {
					return llm.StreamResult{}, err
				}
				return llm.StreamResult{Model: "local", FinishReason: llm.FinishReasonToolCalls}, nil
			}
			return llm.StreamResult{Model: "local", FinishReason: llm.FinishReasonStop}, nil
		}}
		r := runner.New(
			pools.Worker, st, models, turns, func(context.Context, domain.WakeupRequest) error { return nil }, nil, 2,
			runner.WithWorkspaceOperations(capabilityConnector{connector}),
			runner.WithExecutionWaitScheduler(func(context.Context, db.WriteTx, uuid.UUID, public.SessionID, domain.PendingToolCall) error {
				return nil
			}),
		)
		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.Stop(context.WithoutCancel(ctx)) })
		if err := r.Wake(ctx, domain.WakeupRequest{TenantID: tenant, SessionID: lease.SessionID, Reason: domain.WakeupReasonHandoff}); err != nil {
			t.Fatal(err)
		}
		return after
	}
	// Same actor, tenant and workspace. Neither another conversation's
	// reservation nor a different execution in the current one is sufficient.
	forged := originRead(waitExecution)
	forged.Arguments = []byte(`{"execution_id":"` + waitExecution + `","actor_id":"` + actor.String() + `"}`)
	for _, tc := range []struct {
		name  string
		start bool
		call  domain.PendingToolCall
	}{
		{"foreign wait", false, originWait(`,"yield_time_ms":60000`)},
		{"foreign read", false, originRead(waitExecution)},
		{"never started", true, originRead(otherExecution)},
		{"model-supplied actor", true, forged},
		{"oversized yield", true, originWait(`,"yield_time_ms":300001`)},
	} {
		other, _ := open(tc.start)
		sub := subscribe(other.TurnKey)
		denied := newDeniedConnector(t)
		after := wake(other, tc.call, denied)
		var record domain.CommitRecord
		for {
			var found bool
			err := pools.Worker.WithinTenantRead(ctx, tenant, func(rCtx context.Context, r db.Reader) error {
				var rErr error
				record, found, rErr = st.GetLatestCommitByType(rCtx, r, store.GetLatestCommitByTypeParams{
					TenantID: tenant, SessionID: other.SessionID, CommitType: domain.CommitTypeWorkCompletedTool,
				})
				return rErr
			})
			if err != nil {
				t.Fatal(err)
			}
			if found && record.CommitIndex > after {
				break
			}
			if _, err := sub.Next(ctx); err != nil {
				t.Fatal(err)
			}
		}
		completed, ok := record.Payload.(domain.CompletedToolPayload)
		var result map[string]string
		if !ok || completed.Call.CallID != tc.call.CallID || completed.Call.Name != tc.call.Name ||
			!completed.Result.IsError || json.Unmarshal(completed.Result.Output, &result) != nil ||
			len(result) != 1 || result["error"] == "" || strings.Contains(result["error"], "revoked at connector") {
			t.Fatalf("%s: expected only a sanitized error, got %+v", tc.name, record.Payload)
		}
		if len(denied.seen) != 0 {
			t.Fatalf("%s reached the connector", tc.name)
		}
	}
	seen := newOrphanConnector(t)
	changes := subscribe(owner.TurnKey)
	requested := originWait(`,"yield_time_ms":60000,"offset":3`)
	after := wake(owner, requested, seen)
	var err error
	check := seen.inspections.next(ctx, t, "initial inspection")
	registered := check.request
	view := orphanSnapshot(ctx, t, pools.Worker, owner.TurnKey)
	if len(view.State.PendingCalls) != 1 {
		t.Fatal("expected one bound wait")
	}
	resolved, verify, resolveErr := resolver.ResolveInspect(ctx, registered)
	if resolveErr != nil || resolved != actor || verify == nil || verify(ctx) != nil ||
		registered.InstanceID != view.State.PendingCalls[0].InstanceID || registered.ExecutionID.String() != waitExecution || registered.WorkerFence == owner.WorkerFence() {
		t.Fatalf("invalid resumed wait: %+v, %v", registered, resolveErr)
	}
	wrong := view.State.PendingCalls[0]
	wrong.WorkspaceID = "wks_01j00000000000000000000002"
	if err = pools.App.WithinTenantRead(ctx, tenant, func(ctx context.Context, r db.Reader) error {
		found, readErr := st.HasExecutionOrigin(ctx, r, view.Session, wrong)
		if found {
			return errors.New("another workspace matched the reservation")
		}
		return readErr
	}); err != nil {
		t.Fatal(err)
	}
	check.reply <- public.ExecutionResult{ExecutionID: registered.ExecutionID, Phase: workspace.ExecutionPhaseRunning}
	for {
		view, readErr := turns.Inspect(ctx, owner.TurnKey)
		if readErr != nil || view.MessageID == "" {
			t.Fatalf("wait did not retain its message: %v", readErr)
		}
		if !view.Running {
			break
		}
		if _, err = changes.Next(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// Only the registered wait survives a worker restart.
	successor := orphanWorker(ctx, t, pools.Worker, cache, seen)
	job := agentjobs.WakeupJobArgs{TenantID: tenant.String(), SessionID: owner.SessionID.String(), Reason: domain.WakeupReasonHandoff}
	if err = successor.Execute(ctx, job, jobs.ExecMeta{}); err != nil {
		t.Fatal(err)
	}
	check = seen.inspections.next(ctx, t, "inspection after restart")
	if registered.WorkerFence == check.request.WorkerFence || verify(ctx) == nil {
		t.Fatal("the resumed worker reused the original lease")
	}
	assertOriginDenied(ctx, t, resolver.ResolveOutput, registered)
	registered.WorkerFence = check.request.WorkerFence
	resolved, verify, resolveErr = resolver.ResolveInspect(ctx, check.request)
	if check.request != registered || resolveErr != nil || resolved != actor || verify == nil || verify(ctx) != nil {
		t.Fatalf("wrong inspection after restart: %+v, %v", check.request, resolveErr)
	}
	check.reply <- public.ExecutionResult{ExecutionID: registered.ExecutionID, Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32)}
	settleOriginRead(ctx, t, resolver, actor, seen.readAfterInspect(ctx, t, registered), 0)
	requested.InstanceID = registered.InstanceID
	assertOriginOutput(t, waitForExecutionResult(ctx, t, pools.Worker, owner.TurnKey, requested, changes, after), 0)
	if seen.hasPendingCalls() {
		t.Fatal("wait replayed a settled operation")
	}

	// A standalone read has its own dispatch and no timer. A nonzero exit
	// describes the original command, not a failure to read its output.
	reader, _ := open(true)
	reads := subscribe(reader.TurnKey)
	call := originRead(waitExecution)
	after = wake(reader, call, seen)
	read := seen.reads.next(ctx, t, "standalone output read")
	view = orphanSnapshot(ctx, t, pools.Worker, reader.TurnKey)
	bound := call
	bound.InstanceID = read.request.InstanceID
	bound.OutputIndex = new(0)
	bound.WorkspaceID, bound.ExecutionID, bound.DispatchID = waitWorkspace, waitExecution, read.request.DispatchID
	if read.request.SessionID != reader.SessionID || read.request.InstanceID == "" || read.request.WorkerFence == reader.WorkerFence() ||
		bound.DispatchID == "" || len(view.State.PendingCalls) != 1 || !view.State.PendingCalls[0].Equal(bound) || bound.IsAwaitCall() {
		t.Fatal("output read did not preserve its exact pending dispatch")
	}
	requireNoExecutionWait(ctx, t, pools.Worker, tenant, bound)
	if start, check, err := resolver.ResolveStart(ctx, read.request); err == nil || start.ActorID != uuid.Nil() || check != nil {
		t.Fatalf("read authorized ResolveStart: %+v, %v", start, err)
	}
	assertOriginDenied(ctx, t, resolver.ResolveInspect, read.request)
	assertOriginDenied(ctx, t, resolver.ResolveStop, read.request)
	assertOriginDenied(ctx, t, resolver.ResolvePatch, read.request.Invocation)
	settleOriginRead(ctx, t, resolver, actor, read, 9)
	call.InstanceID = read.request.InstanceID
	assertOriginOutput(t, waitForExecutionResult(ctx, t, pools.Worker, reader.TurnKey, call, reads, after), 9)
	if seen.hasPendingCalls() {
		t.Fatal("standalone read sent more than one request")
	}

	// Bypass worker admission with an already-bound request. Even an exact
	// dispatch must prove both its original reservation and its arguments.
	for _, tc := range []struct {
		start, revert bool
		call          domain.PendingToolCall
	}{
		{false, false, originWait(`,"yield_time_ms":60000`)},
		{true, true, originWait(`,"yield_time_ms":60000`)},
		{false, false, originRead(waitExecution)},
		{true, true, originRead(waitExecution)},
		{true, false, originRead(otherExecution)},
		{true, false, forged},
	} {
		lease, message := open(tc.start)
		ackOpeningControl(ctx, t, turns, lease, message)
		session := orphanSnapshot(ctx, t, pools.Worker, lease.TurnKey).Session
		if tc.revert {
			if err := pools.Worker.WithinTenantTx(ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
				_, revertErr := st.WithLease(lease.Token).RevertTo(ctx, tx, store.RevertToParams{
					TenantID: tenant, SessionID: session.ID, Fence: session.Fence(), TargetCommitIndex: 1,
				})
				return revertErr
			}); err != nil {
				t.Fatal(err)
			}
		}
		bound := tc.call
		bound.WorkspaceID, bound.ExecutionID, bound.DispatchID = waitWorkspace, waitExecution, uuid.NewV7().String()
		if bound.Kind == domain.PendingCallKindAwaitEvent {
			bound.TimeoutAt = new(time.Now().UTC().Add(time.Minute))
		}
		appendOriginCall(ctx, t, pools.Worker, lease, bound)
		req := executionRequestFor(t, lease, bound)
		assertOriginDenied(ctx, t, resolver.ResolveOutput, req)
		if bound.Kind == domain.PendingCallKindAwaitEvent {
			assertOriginDenied(ctx, t, resolver.ResolveInspect, req)
		}
	}
}

func requireNoExecutionWait(ctx context.Context, t *testing.T, pool *db.Pool, tenant uuid.UUID, call domain.PendingToolCall) {
	t.Helper()
	if err := pool.WithinTenantTx(ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
		waits, cursor, err := store.New().FindExecutionWaits(ctx, tx, tenant, call.WorkspaceID, call.ExecutionID, uuid.Nil())
		if err != nil {
			return err
		}
		if len(waits) != 0 || cursor != uuid.Nil() {
			return errors.New("unexpected execution wait or continuation cursor")
		}
		return nil
	}); err != nil {
		t.Fatalf("%s: %v", call.Name, err)
	}
}

func assertStartDenied(ctx context.Context, t *testing.T, resolver *authority.Resolver, req public.ExecutionRequest) {
	t.Helper()
	intent, check, err := resolver.ResolveStart(ctx, req)
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindPermissionDenied ||
		intent.ActorID != uuid.Nil() || intent.Script != "" || len(intent.Env) != 0 || intent.Directory != "" || intent.DisplayName != "" || check != nil {
		t.Fatalf("unproven start returned authority or the wrong error: %v", err)
	}
}

func assertOriginDenied[R any, I comparable](ctx context.Context, t *testing.T, resolve func(context.Context, R) (I, func(context.Context) error, error), req R) {
	t.Helper()
	var zero I
	intent, check, err := resolve(ctx, req)
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindPermissionDenied || intent != zero || check != nil {
		t.Fatalf("unproven request returned authority or the wrong error: %v", err)
	}
}

func settleOriginRead(ctx context.Context, t *testing.T, resolver *authority.Resolver, actor uuid.UUID, read executionCall[public.OutputResult], exit int32) {
	t.Helper()
	intent, check, err := resolver.ResolveOutput(ctx, read.request)
	want := public.OutputIntent{ActorID: actor, Offset: 3}
	if read.request.ExecutionID.String() != waitExecution || err != nil || intent != want || check == nil {
		t.Fatalf("read did not resolve the original actor and persisted offset: %v", err)
	}
	wrong := read.request
	wrong.DispatchID = uuid.NewV7().String()
	assertOriginDenied(ctx, t, resolver.ResolveOutput, wrong)
	if err = check(ctx); err != nil {
		t.Fatal(err)
	}
	read.reply <- public.OutputResult{
		Execution: public.ExecutionResult{ExecutionID: read.request.ExecutionID, Phase: workspace.ExecutionPhaseFinished, ExitCode: &exit},
		Output: public.ClientOutput{
			Stdout: public.ClientOutputRange{Offset: 3, Data: []byte("OK"), NextOffset: 5, EOF: true},
		},
	}
}

func assertOriginOutput(t *testing.T, result domain.ToolResult, exit int32) {
	t.Helper()
	want := `{"execution_id":"` + waitExecution + `","phase":"finished","exit_code":` + strconv.Itoa(int(exit)) + `,
		"stdout":{"data":"OK","offset":3,"next_offset":5,"eof":true,"truncated":false,"lost":false,"unavailable":false,"original_token_count":1}}`
	if result.IsError || !domain.JSONValuesEqualLossless(result.Output, []byte(want)) {
		t.Fatal("read did not preserve the command outcome and output range")
	}
}

func originWait(fields string) domain.PendingToolCall {
	return domain.PendingToolCall{
		Kind: domain.PendingCallKindAwaitEvent, Name: "await_event", CallID: "reused", InstanceID: domain.NewToolInstanceID(),
		Arguments: []byte(`{"execution_id":"` + waitExecution + `","message":"Wait for script"` + fields + `}`),
	}
}

func originRead(execution string) domain.PendingToolCall {
	return domain.PendingToolCall{
		Kind: domain.PendingCallKindReadOutput, Name: "read_output", CallID: "reused", InstanceID: domain.NewToolInstanceID(),
		Arguments: []byte(`{"execution_id":"` + execution + `","name":"Read script output","offset":3}`),
	}
}

func appendOriginCall(ctx context.Context, t *testing.T, pool *db.Pool, lease store.TurnLease, call domain.PendingToolCall) int64 {
	t.Helper()
	session := orphanSnapshot(ctx, t, pool, lease.TurnKey).Session
	if err := pool.WithinTenantTx(ctx, lease.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		_, appendErr := store.New().WithLease(lease.Token).AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
			TenantID: lease.TenantID, SessionID: lease.SessionID, Fence: session.Fence(),
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}}},
		})
		return appendErr
	}); err != nil {
		t.Fatal(err)
	}
	return session.HeadCommitIndex
}
