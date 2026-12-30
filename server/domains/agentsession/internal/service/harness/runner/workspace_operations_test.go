package runner

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/authority"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	kernelredis "github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type executionHandler func(context.Context, public.ExecutionRequest) (public.ExecutionResult, error)

type executionConnector struct {
	public.WorkspaceOperations
	start, inspect, stop executionHandler
	write                func(context.Context, public.ExecutionRequest) (public.InputResult, error)
	read                 func(context.Context, public.ExecutionRequest) (public.OutputResult, error)
}

type workspaceSession struct {
	key                    store.TurnKey
	actor                  uuid.UUID
	pool                   *db.Pool
	rc                     *kernelredis.Client
	turns                  *store.TurnStore
	st                     *store.Store
	resolver               *authority.Resolver
	scheduleExecutionWaits ExecutionWaitScheduler
}

func (c executionConnector) StartExecution(ctx context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
	return c.start(ctx, req)
}

func (c executionConnector) InspectExecution(ctx context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
	return c.inspect(ctx, req)
}

func (c executionConnector) StopExecution(ctx context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
	return c.stop(ctx, req)
}

func (c executionConnector) WriteStdin(ctx context.Context, req public.ExecutionRequest) (public.InputResult, error) {
	return c.write(ctx, req)
}

func (c executionConnector) ReadOutput(ctx context.Context, req public.ExecutionRequest) (public.OutputResult, error) {
	return c.read(ctx, req)
}

func newWorkspaceSession(t *testing.T) *workspaceSession {
	t.Helper()
	dbtest.RequirePostgres(t)
	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
		return db.MigrateUp(ctx, cfg, migrations.FS)
	}})
	pool := cluster.NewDatabase(t).OpenRolePool(t, dbtest.RoleAppTenant, 2)
	rc := redistest.Connect(t).NewClient(t)
	turns, st := store.NewTurnStore(rc), store.New()
	resolver := authority.New(pool, st, turns)
	ctx := t.Context()
	input := turncontrol.Input{Text: "run pwd", Actor: uuid.NewV7(), Conversation: uuid.NewV7(), Settings: &domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-5",
		Cwd: &domain.WorkspaceCwd{EnvironmentID: testWorkspace, Path: "project"},
	}}
	tenant := uuid.NewV7()
	session, err := turncontrol.SessionID(tenant, input.Actor, input.Conversation.String())
	if err != nil {
		t.Fatal(err)
	}
	key := store.TurnKey{TenantID: tenant, SessionID: session}
	payload, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: uuid.NewV7().String(), Payload: string(payload)}); err != nil {
		t.Fatal(err)
	}
	return &workspaceSession{key: key, actor: input.Actor, pool: pool, rc: rc, turns: turns, st: st, resolver: resolver}
}

func (s *workspaceSession) open(t *testing.T, connector public.WorkspaceOperations) (*turn, domain.AgentStateMachine) {
	t.Helper()
	ctx := t.Context()
	lease, ok, err := s.turns.Acquire(ctx, s.key)
	if err != nil || !ok {
		t.Fatalf("acquire: %t, %v", ok, err)
	}
	worker := &turn{
		pool: s.pool, turns: s.turns, lease: lease, store: s.st.WithLease(lease.Token), workspaceOperations: connector,
		scheduleExecutionWaits: func(ctx context.Context, tx db.WriteTx, tenantID uuid.UUID, sessionID public.SessionID, call domain.PendingToolCall) error {
			if s.scheduleExecutionWaits != nil {
				return s.scheduleExecutionWaits(ctx, tx, tenantID, sessionID, call)
			}
			return nil
		},
	}
	if err = worker.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if ready, startErr := worker.startExecution(ctx, worker.controls()); startErr != nil || !ready {
		t.Fatalf("open: %t, %v", ready, startErr)
	}
	machine, err := worker.machine("")
	if err != nil {
		t.Fatal(err)
	}
	return worker, machine
}

// Lose the lease after the connector sees a committed start, then transfer
// ownership twice: first to park, then to settle from a fresh inspection.
func TestExecutionHandoffInspectsOriginal(t *testing.T) {
	const directory = "project"
	s := newWorkspaceSession(t)
	ctx, key := t.Context(), s.key
	tenant, session := key.TenantID, key.SessionID
	pool, st := s.pool, s.st
	call := pendingExecution(domain.PendingCallKindStartExecution, `{"script":"pwd","name":"Print directory","yield_time_ms":30000}`)
	var sent public.ExecutionRequest
	var currentFence string
	var scheduled domain.PendingToolCall
	var inspections, reads int
	s.scheduleExecutionWaits = func(_ context.Context, tx db.WriteTx, tenantID uuid.UUID, sessionID public.SessionID, got domain.PendingToolCall) error {
		if tx == nil || tenantID != tenant || sessionID != session || !got.MatchesExecution(testWorkspace, sent.ExecutionID.String()) || got.TimeoutAt == nil || got.DispatchID != sent.DispatchID || got.InstanceID != call.InstanceID {
			t.Fatalf("incorrect scheduled wait: %+v", got)
		}
		scheduled = got
		return nil
	}
	connector := executionConnector{}
	connector.start = func(c context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
		intent, verify, err := s.resolver.ResolveStart(c, req)
		if err != nil || verify == nil || verify(c) != nil || intent.ActorID != s.actor || req.InstanceID != call.InstanceID || req.WorkerFence != currentFence {
			t.Fatalf("unauthorized start: %v", err)
		}
		if sent.DispatchID != "" || intent.Script != "pwd" || intent.Directory != directory || req.WorkspaceID.String() != testWorkspace {
			t.Fatal("invalid or repeated start")
		}
		sent = req
		expireTurnLease(c, t, s.rc, key)
		return public.ExecutionResult{}, errors.New("reply lost")
	}
	connector.inspect = func(c context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
		actor, verify, err := s.resolver.ResolveInspect(c, req)
		want := sent
		want.WorkerFence = currentFence
		if err != nil || verify == nil || verify(c) != nil || actor != s.actor || req != want || currentFence == sent.WorkerFence {
			t.Fatalf("unauthorized inspection or incorrect dispatch: %v", err)
		}
		inspections++
		if inspections == 1 {
			return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}, nil
		}
		return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32)}, nil
	}
	connector.read = func(c context.Context, req public.ExecutionRequest) (public.OutputResult, error) {
		intent, verify, err := s.resolver.ResolveOutput(c, req)
		want := sent
		want.WorkerFence = currentFence
		reads++
		if err != nil || verify == nil || verify(c) != nil || req != want || inspections != 2 || reads != 1 || intent != (public.OutputIntent{ActorID: s.actor}) {
			t.Fatal("read before settlement or with the wrong dispatch")
		}
		return public.OutputResult{
			Execution: public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32)},
			Output: public.ClientOutput{
				Stdout: public.ClientOutputRange{Data: []byte("proj"), Segments: outputSegment(4), NextOffset: 4, Truncated: true},
			},
		}, nil
	}
	open := func() (*turn, domain.AgentStateMachine) {
		t.Helper()
		worker, machine := s.open(t, connector)
		currentFence = worker.lease.WorkerFence()
		return worker, machine
	}
	first, machine := open()
	if err := first.locked(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
		_, appendErr := first.store.AppendCommitGroup(c, tx, store.AppendCommitGroupParams{TenantID: tenant, SessionID: session, Fence: current.Fence(), Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}}}})
		return appendErr
	}); err != nil {
		t.Fatal(err)
	}
	state, err := machine.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, lost := errors.AsType[handoff](first.step(ctx, machine, state)); !lost || sent.ExecutionID.IsZero() {
		t.Fatal("missing interrupted start")
	}

	second, secondMachine := open()
	// Both stores now agree on the new worker, but the original start is
	// still pending. A delayed request must not borrow the new lease.
	intent, verify, resolveErr := s.resolver.ResolveStart(ctx, sent)
	if ae, ok := errors.AsType[*apperr.Error](resolveErr); !ok || ae.Kind != apperr.KindPermissionDenied ||
		intent.ActorID != uuid.Nil() || intent.Script != "" || len(intent.Env) != 0 || intent.Directory != "" || intent.DisplayName != "" || verify != nil {
		t.Fatalf("expected denial of the previous worker's start, got %v", resolveErr)
	}
	// Step 1 transitions the recovered StartExecution to AwaitExecution; step 2 inspects and parks.
	secondState, err := second.nextState(ctx, secondMachine)
	if err != nil {
		t.Fatal(err)
	}
	if err = second.driveStep(ctx, secondMachine, second.controls(), secondState); err != nil || second.parked || second.closedInStep {
		t.Fatalf("driveStep await transition: parked=%t closed=%t err=%v", second.parked, second.closedInStep, err)
	}
	secondState, err = second.nextState(ctx, secondMachine)
	if err != nil {
		t.Fatal(err)
	}
	if err = second.driveStep(ctx, secondMachine, second.controls(), secondState); err != nil || !second.parked || second.closedInStep || scheduled.TimeoutAt == nil || inspections != 1 || reads != 0 {
		t.Fatalf("driveStep park: parked=%t closed=%t inspections=%d reads=%d err=%v", second.parked, second.closedInStep, inspections, reads, err)
	}
	third, resumed := open()
	if _, err = resumed.Resume(ctx, domain.ResumeReasonUserRequest); err == nil {
		t.Fatal("direct resume bypassed the pending wait")
	}
	state, err = resumed.State(ctx)
	if err != nil || len(state.PendingCalls) != 1 || !state.PendingCalls[0].Equal(scheduled) {
		t.Fatalf("changed wait: %+v, %v", state, err)
	}
	if err = third.step(ctx, resumed, state); err != nil {
		t.Fatal(err)
	}
	after, err := resumed.State(ctx)
	if err != nil || after.Stage != domain.StateStageToolCompleted || !after.CanRequestLLM() || len(after.PendingCalls) != 0 || inspections != 2 || reads != 1 {
		t.Fatalf("after inspection: %+v, %v", after, err)
	}
	if _, err = resumed.CompleteToolCall(ctx, scheduled, unsupportedTool()); err == nil {
		t.Fatal("late duplicate result accepted")
	}
	if err = pool.WithinTenantRead(ctx, tenant, func(c context.Context, r db.Reader) error {
		rec, found, readErr := st.GetLatestCommitByType(c, r, store.GetLatestCommitByTypeParams{TenantID: tenant, SessionID: session, CommitType: domain.CommitTypeWorkCompletedTool})
		if readErr != nil {
			return readErr
		}
		completion, ok := rec.Payload.(domain.CompletedToolPayload)
		var report executionReport
		if !found || !ok || completion.Call.InstanceID != call.InstanceID || completion.Result.IsError || json.Unmarshal(completion.Result.Output, &report) != nil || report.ExecutionID != sent.ExecutionID || report.ExitCode == nil || *report.ExitCode != 0 {
			t.Fatal("wrong execution settlement")
		}
		if report.Stdout == nil || *report.Stdout != "proj" || !report.HasMore || *report.NextOffset != 4 {
			t.Fatal("missing output at settlement")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// The provider reuses its call ID. Interrupt the separately reserved read,
	// then require the next worker to use its original identity and cursors.
	read := pendingExecution(domain.PendingCallKindReadOutput, `{"execution_id":"`+sent.ExecutionID.String()+`","name":"Read remaining output","offset":4}`)
	if err = third.locked(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
		_, appendErr := third.store.AppendCommitGroup(c, tx, store.AppendCommitGroupParams{TenantID: tenant, SessionID: session, Fence: current.Fence(), Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{read}}}}})
		return appendErr
	}); err != nil {
		t.Fatal(err)
	}
	var firstRead public.ExecutionRequest
	connector.read = func(c context.Context, req public.ExecutionRequest) (public.OutputResult, error) {
		intent, check, resolveErr := s.resolver.ResolveOutput(c, req)
		if resolveErr != nil || check == nil || check(c) != nil || intent != (public.OutputIntent{ActorID: s.actor, Offset: 4}) || req.ExecutionID != sent.ExecutionID || req.DispatchID == sent.DispatchID || req.InstanceID != read.InstanceID || req.WorkerFence != currentFence {
			t.Fatal("incorrect read dispatch")
		}
		if firstRead.DispatchID == "" {
			firstRead = req
			expireTurnLease(c, t, s.rc, key)
			return public.OutputResult{}, errors.New("read reply lost")
		}
		want := firstRead
		want.WorkerFence = currentFence
		if req != want || req.WorkerFence == firstRead.WorkerFence {
			t.Fatal("read handoff did not preserve the dispatch and rotate the fence")
		}
		return public.OutputResult{
			Execution: public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32)},
			Output: public.ClientOutput{
				Stdout: public.ClientOutputRange{Data: []byte(directory[4:]), Segments: outputSegment(3), Offset: 4, NextOffset: 7, EOF: true},
			},
		}, nil
	}
	third.workspaceOperations = connector
	reader, err := third.machine("")
	if err != nil {
		t.Fatal(err)
	}
	if _, lost := errors.AsType[handoff](third.prepareExecution(ctx, reader, read)); !lost || firstRead.DispatchID == "" {
		t.Fatal("read was not interrupted after reservation")
	}
	fourth, recovered := open()
	state, err = recovered.State(ctx)
	if err != nil || state.Stage != domain.StateStageToolPending || len(state.PendingCalls) != 1 || state.PendingCalls[0].DispatchID != firstRead.DispatchID || state.PendingCalls[0].Kind != domain.PendingCallKindReadOutput || state.CanPark(true) {
		t.Fatal("interrupted read missing or parked")
	}
	if err = fourth.step(ctx, recovered, state); err != nil {
		t.Fatal(err)
	}
	if err = pool.WithinTenantRead(ctx, tenant, func(c context.Context, r db.Reader) error {
		rec, found, readErr := st.GetLatestCommitByType(c, r, store.GetLatestCommitByTypeParams{TenantID: tenant, SessionID: session, CommitType: domain.CommitTypeWorkCompletedTool})
		completion, ok := rec.Payload.(domain.CompletedToolPayload)
		var report executionReport
		if readErr != nil || !found || !ok || completion.Call.InstanceID != read.InstanceID || completion.Result.IsError || json.Unmarshal(completion.Result.Output, &report) != nil || report.Stdout == nil || report.Offset != nil || "proj"+*report.Stdout != directory || *report.NextOffset != 7 || !report.EOF {
			t.Fatal("read did not resume at the committed byte cursor")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestWriteStdinOneShotAndRecoveryNeverReplays(t *testing.T) {
	s := newWorkspaceSession(t)
	ctx := t.Context()
	var startReq public.ExecutionRequest
	writes := 0
	var sentWrite public.ExecutionRequest
	first, machine := s.open(t, executionConnector{
		start: func(c context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
			intent, verify, err := s.resolver.ResolveStart(c, req)
			if err != nil || verify == nil || verify(c) != nil || intent.Script != "cat" {
				t.Fatalf("unexpected start: %v", err)
			}
			startReq = req
			return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}, nil
		},
		read: func(_ context.Context, req public.ExecutionRequest) (public.OutputResult, error) {
			return public.OutputResult{Execution: public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}}, nil
		},
		write: func(c context.Context, req public.ExecutionRequest) (public.InputResult, error) {
			writes++
			intent, verify, err := s.resolver.ResolveInput(c, req)
			if err != nil || verify == nil || verify(c) != nil || intent.ActorID != s.actor || string(intent.Data) != "yes\n" {
				t.Fatalf("unexpected write_stdin resolution: %v", err)
			}
			sentWrite = req
			expireTurnLease(c, t, s.rc, s.key)
			return public.InputResult{}, errors.New("reply lost")
		},
	})
	appendCalls := func(calls ...domain.PendingToolCall) {
		t.Helper()
		if err := first.locked(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
			_, err := first.store.AppendCommitGroup(c, tx, store.AppendCommitGroupParams{
				TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
				Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: calls}}},
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	origin := pendingExecution(domain.PendingCallKindStartExecution, `{"script":"cat","name":"Start interactive cat","yield_time_ms":0}`)
	appendCalls(origin)
	if err := first.prepareExecution(ctx, machine, origin); err != nil || startReq.ExecutionID.IsZero() {
		t.Fatalf("start: %v", err)
	}
	writeCall := pendingExecution(domain.PendingCallKindWriteStdin, fmt.Sprintf(`{"execution_id":%q,"name":"Send confirmation","data":"yes\n"}`, startReq.ExecutionID))
	appendCalls(writeCall)
	if _, lost := errors.AsType[handoff](first.prepareExecution(ctx, machine, writeCall)); !lost || writes != 1 || sentWrite.DispatchID == "" {
		t.Fatalf("write_stdin handoff: writes=%d dispatch=%q", writes, sentWrite.DispatchID)
	}
	second, recovered := s.open(t, executionConnector{
		write: func(context.Context, public.ExecutionRequest) (public.InputResult, error) {
			t.Fatal("recovery replayed write_stdin")
			return public.InputResult{}, nil
		},
	})
	state, err := recovered.State(ctx)
	if err != nil || len(state.PendingCalls) != 1 || state.PendingCalls[0].DispatchID != sentWrite.DispatchID {
		t.Fatalf("missing bound write_stdin during recovery: %+v, %v", state, err)
	}
	if err = second.step(ctx, recovered, state); err != nil || writes != 1 {
		t.Fatalf("write_stdin recovery: %v, writes=%d", err, writes)
	}
	if err = s.pool.WithinTenantRead(ctx, s.key.TenantID, func(c context.Context, r db.Reader) error {
		rec, found, readErr := s.st.GetLatestCommitByType(c, r, store.GetLatestCommitByTypeParams{
			TenantID: s.key.TenantID, SessionID: s.key.SessionID, CommitType: domain.CommitTypeWorkCompletedTool,
		})
		completion, ok := rec.Payload.(domain.CompletedToolPayload)
		var report inputReport
		if readErr != nil || !found || !ok || !completion.Result.IsError || json.Unmarshal(completion.Result.Output, &report) != nil ||
			report.ExecutionID != startReq.ExecutionID || report.Outcome != public.InputOutcomeUnknown {
			t.Fatalf("unexpected write_stdin recovery settlement: %+v", rec.Payload)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestExecutionWaitMissingScheduler(t *testing.T) {
	s := newWorkspaceSession(t)
	ctx := t.Context()
	call := pendingExecution(domain.PendingCallKindStartExecution, `{"script":"pwd","name":"Print directory","yield_time_ms":30000}`)
	first, machine := s.open(t, executionConnector{})
	first.scheduleExecutionWaits = nil
	if err := first.locked(ctx, func(c context.Context, tx db.Tx, current domain.Session) error {
		_, err := first.store.AppendCommitGroup(c, tx, store.AppendCommitGroupParams{
			TenantID: current.TenantID, SessionID: current.ID, Fence: current.Fence(),
			Commits: []store.CommitInput{{Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}}},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	reserved := call
	reserved.DispatchID = uuid.NewV7().String()
	reserved.ExecutionID = workspace.NewExecutionID().String()
	deadline := first.session.CreatedAt.Add(domain.MaxExecutionWait)
	reserved.TimeoutAt = &deadline
	registered, err := first.replaceDispatch(ctx, machine, call, reserved)
	if err != nil {
		t.Fatalf("reserve dispatch: %v", err)
	}
	waiting := registered
	waiting.Kind = domain.PendingCallKindAwaitExecution
	updated, err := first.replaceDispatch(ctx, machine, registered, waiting)
	if ae := apperrtest.RequireCode(t, err, public.CodeWakeupEnqueueFailed); ae.Kind != apperr.KindPrecondition || updated.InstanceID != "" {
		t.Fatalf("missing scheduler replaceDispatch = (%+v, %v), want zero value and precondition %s", updated, err, public.CodeWakeupEnqueueFailed)
	}
	if _, awaitErr := first.awaitStartedCall(ctx, machine, registered); awaitErr == nil {
		t.Fatal("awaitStartedCall succeeded without scheduler")
	} else if _, ok := errors.AsType[handoff](awaitErr); !ok {
		t.Fatalf("awaitStartedCall err = %v, want handoff", awaitErr)
	}
	state, err := machine.State(ctx)
	if err != nil || len(state.PendingCalls) != 1 || state.PendingCalls[0].Kind != domain.PendingCallKindStartExecution || !state.PendingCalls[0].Equal(registered) {
		t.Fatalf("wait transition leaked without scheduler: %+v, %v", state, err)
	}
}
