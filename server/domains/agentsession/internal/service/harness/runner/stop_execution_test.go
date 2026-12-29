package runner

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type resultCheck func(workspace.ExecutionID, public.ExecutionResult, error) (executionReport, error)

func TestStopExecutionReservation(t *testing.T) {
	t.Parallel()
	id := newExecutionID()
	args := fmt.Sprintf(`{"execution_id":%q,"name":"Stop script"}`, id)
	for _, raw := range []string{
		`{}`, `null`, fmt.Sprintf(`{"execution_id":%q}`, id), fmt.Sprintf(`{"execution_id":%q,"name":""}`, id),
		`{"execution_id":null,"name":"Stop"}`, `{"execution_id":1,"name":"Stop"}`, `{"execution_id":"","name":"Stop"}`,
		`{"execution_id":"` + testWorkspace + `","name":"Stop"}`, `{"execution_id":"exec_00000000000000000000000000","name":"Stop"}`,
	} {
		if _, ok := reserveExecution(pendingExecution(domain.PendingCallKindStopExecution, raw), time.Now()); ok {
			t.Errorf("accepted invalid stop: %s", raw)
		}
	}
	for _, extra := range []string{
		`"pid":42`, `"actor_id":"other"`, `"workspace_id":"other"`, `"directory":"."`, `"cmd":"pwd"`, `"script":"pwd"`,
		`"yield_time_ms":1`, `"timeout":0`, `"offset":0`, `"stdout_offset":0`, `"stderr_offset":0`, `"signal":9`,
		`"dispatch_id":"other"`, `"execution_id":"` + id + `"`,
	} {
		raw := fmt.Sprintf(`{"execution_id":%q,"name":"Stop",%s}`, id, extra)
		if _, ok := reserveExecution(pendingExecution(domain.PendingCallKindStopExecution, raw), time.Now()); ok {
			t.Errorf("accepted extra stop field: %s", extra)
		}
	}
	first := pendingExecution(domain.PendingCallKindStopExecution, args)
	second := pendingExecution(first.Kind, args)
	a, ok := reserveExecution(first, time.Now())
	b, again := reserveExecution(second, time.Now())
	a.WorkspaceID, b.WorkspaceID = testWorkspace, testWorkspace
	if !ok || !again || a.Validate() != nil || b.Validate() != nil || !first.SameInvocation(a) || !second.SameInvocation(b) ||
		a.ExecutionID != id || b.ExecutionID != id || a.CallID != b.CallID || a.InstanceID == b.InstanceID || a.DispatchID == b.DispatchID {
		t.Fatal("repeated provider call ID changed the target or reused a dispatch")
	}
	if _, repeated := reserveExecution(a, time.Now()); repeated || a.IsAwaitCall() || a.TimeoutAt != nil || a.HasImmediateOutcome() {
		t.Fatal("a bound stop was reissued or turned into a wait")
	}
	state := domain.AgentState{Stage: domain.StateStageToolPending, PendingCalls: []domain.PendingToolCall{a}}
	if needsRecovery(state, false) || needsRecovery(state, true) || state.CanPark(true) {
		t.Fatal("a bound stop must be inspected without resuming or parking")
	}
	ordinary := pendingExecution(domain.PendingCallKindTool, `{}`)
	ordinary.CallID, second.CallID = "ordinary", "sibling"
	state.PendingCalls = append(state.PendingCalls, ordinary, second)
	batch := collectOrdinaryPendingTools(state.PendingCalls)
	if !needsRecovery(state, false) || len(batch) != 1 || !batch[0].Equal(ordinary) {
		t.Fatal("mixed recovery must not dispatch unbound siblings or batch a stop as an ordinary call")
	}
}

// Losing the worker after stop was sent must not replay the stop or send an
// unreserved sibling, even when the provider reused the original start ID.
func TestStopExecutionWorkerHandoff(t *testing.T) {
	s := newWorkspaceSession(t)
	ctx := t.Context()
	var start, stop public.ExecutionRequest
	first, machine := s.open(t, executionConnector{
		start: func(c context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
			intent, verify, err := s.resolver.ResolveStart(c, req)
			if err != nil || verify == nil || verify(c) != nil || intent.ActorID != s.actor || start.DispatchID != "" || intent.Script != "pwd" {
				t.Fatalf("unexpected start: %v", err)
			}
			start = req
			return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}, nil
		},
		read: func(c context.Context, req public.ExecutionRequest) (public.OutputResult, error) {
			intent, verify, err := s.resolver.ResolveOutput(c, req)
			if err != nil || verify == nil || verify(c) != nil || intent != (public.OutputIntent{ActorID: s.actor}) || req != start {
				t.Fatal("only the initial start may read output")
			}
			return public.OutputResult{Execution: public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseRunning}}, nil
		},
		stop: func(c context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
			actor, verify, err := s.resolver.ResolveStop(c, req)
			if err != nil || verify == nil || verify(c) != nil || actor != s.actor || stop.DispatchID != "" || req.ExecutionID != start.ExecutionID ||
				req.DispatchID == start.DispatchID || req.InstanceID == start.InstanceID {
				t.Fatal("repeated or incorrectly authorized stop")
			}
			stop = req
			expireTurnLease(c, t, s.rc, s.key)
			return public.ExecutionResult{}, errors.New("stop reply lost")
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
	origin := pendingExecution(domain.PendingCallKindStartExecution, `{"script":"pwd","name":"Print directory","yield_time_ms":0}`)
	appendCalls(origin)
	if err := first.prepareExecution(ctx, machine, origin); err != nil || start.ExecutionID.IsZero() {
		t.Fatalf("start: %v", err)
	}
	request := pendingExecution(domain.PendingCallKindStopExecution, fmt.Sprintf(`{"execution_id":%q,"name":"Stop pwd"}`, start.ExecutionID))
	sibling := pendingExecution(domain.PendingCallKindStartExecution, `{"script":"unreserved","name":"Unreserved script"}`)
	sibling.CallID = "sibling"
	appendCalls(request, sibling)
	state, err := machine.State(ctx)
	if err != nil || len(state.PendingCalls) != 2 {
		t.Fatalf("mixed pending calls: %v", err)
	}
	if _, lost := errors.AsType[handoff](first.step(ctx, machine, state)); !lost || stop.InstanceID != request.InstanceID {
		t.Fatal("stop was not interrupted after reservation")
	}
	inspections := 0
	second, recovered := s.open(t, executionConnector{inspect: func(c context.Context, req public.ExecutionRequest) (public.ExecutionResult, error) {
		inspections++
		want := stop
		want.WorkerFence = req.WorkerFence
		actor, verify, resolveErr := s.resolver.ResolveInspect(c, req)
		if inspections != 1 || req != want || req.WorkerFence == stop.WorkerFence || resolveErr != nil || actor != s.actor || verify == nil || verify(c) != nil {
			t.Fatalf("expected one authorized inspection under the new lease: %v", resolveErr)
		}
		return public.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32(143)), Signal: "SIGTERM"}, nil
	}})
	if actor, verify, resolveErr := s.resolver.ResolveStop(ctx, stop); resolveErr == nil || actor != uuid.Nil() || verify != nil {
		t.Fatal("old worker retained stop authority")
	}
	replay := stop
	replay.WorkerFence = second.lease.WorkerFence()
	if actor, verify, resolveErr := s.resolver.ResolveStop(ctx, replay); resolveErr == nil || actor != uuid.Nil() || verify != nil {
		t.Fatal("new lease acquired stop authority for a previous dispatch")
	}
	state, err = recovered.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = second.runRecoveryStep(ctx, recovered, state); err != nil {
		t.Fatal(err)
	}
	state, err = recovered.State(ctx)
	if err != nil || state.Stage != domain.StateStageToolPending || len(state.PendingCalls) != 1 || state.CanPark(true) {
		t.Fatalf("recovery did not isolate the bound stop: %v", err)
	}
	bound := state.PendingCalls[0]
	if !request.SameInvocation(bound) || bound.DispatchID != stop.DispatchID || bound.ExecutionID != start.ExecutionID.String() || bound.WorkspaceID != testWorkspace || bound.TimeoutAt != nil {
		t.Fatal("recovery changed the stop dispatch")
	}
	if err = second.step(ctx, recovered, state); err != nil || inspections != 1 || second.parked {
		t.Fatalf("stop recovery: %v, inspections=%d", err, inspections)
	}
	if _, err = recovered.CompleteToolCall(ctx, bound, unsupportedTool()); err == nil {
		t.Fatal("accepted duplicate stop settlement")
	}
	if err = s.pool.WithinTenantRead(ctx, s.key.TenantID, func(c context.Context, r db.Reader) error {
		rec, found, readErr := s.st.GetLatestCommitByType(c, r, store.GetLatestCommitByTypeParams{
			TenantID: s.key.TenantID, SessionID: s.key.SessionID, CommitType: domain.CommitTypeWorkCompletedTool,
		})
		completion, ok := rec.Payload.(domain.CompletedToolPayload)
		var report executionReport
		if readErr != nil || !found || !ok || completion.Call.InstanceID != request.InstanceID || completion.Result.IsError ||
			json.Unmarshal(completion.Result.Output, &report) != nil || report.ExecutionID != start.ExecutionID || report.Phase != workspace.ExecutionPhaseFinished ||
			report.ExitCode == nil || *report.ExitCode != 143 || report.Signal != "SIGTERM" || report.Stdout != nil {
			t.Fatal("incorrect stop settlement after handoff")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func inspectStop(id workspace.ExecutionID, result public.ExecutionResult, err error) (executionReport, error) {
	return executionSummary(domain.PendingCallKindStopExecution, id, result, err)
}

func TestStopExecutionEvidence(t *testing.T) {
	t.Parallel()
	id := workspace.NewExecutionID()
	for _, tc := range []struct {
		name   string
		result public.ExecutionResult
		want   string
		failed bool
	}{
		{"running", public.ExecutionResult{Phase: workspace.ExecutionPhaseRunning}, `"phase":"running"`, false},
		{"unknown outcome", public.ExecutionResult{Phase: workspace.ExecutionPhaseOutcomeUnknown}, `"phase":"outcome_unknown"`, false},
		{"late after failure", public.ExecutionResult{Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32(7))}, `"phase":"finished","exit_code":7`, false},
		{"late after success", public.ExecutionResult{Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32)}, `"phase":"finished","exit_code":0`, false},
		{"confirmed non-start", public.ExecutionResult{Phase: workspace.ExecutionPhaseFinished}, `"phase":"finished"`, false},
		{"signaled", public.ExecutionResult{Phase: workspace.ExecutionPhaseFinished, Signal: "SIGTERM"}, `"phase":"finished","signal":"SIGTERM"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.result.ExecutionID = id
			for op, check := range map[string]resultCheck{"stop": checkedStopResult, "inspect": inspectStop} {
				report, err := check(id, tc.result, nil)
				out := report.toolResult()
				want := fmt.Sprintf(`{"execution_id":%q,%s}`, id, tc.want)
				if err != nil || out.IsError != tc.failed || out.Validate() != nil || !domain.JSONValuesEqualLossless(out.Output, []byte(want)) {
					t.Fatalf("%s: got %s (isError=%t), want %s (isError=%t)", op, out.Output, out.IsError, want, tc.failed)
				}
			}
		})
	}
}

func TestStopExecutionRefusalAndLostReply(t *testing.T) {
	t.Parallel()
	id := workspace.NewExecutionID()
	call := domain.PendingToolCall{Kind: domain.PendingCallKindStopExecution, ExecutionID: id.String()}
	denied := apperr.New(apperr.KindPermissionDenied, public.CodeInvalidInput, "private refusal")
	lost := errors.New("reply lost")
	for _, tc := range []struct {
		name      string
		check     resultCheck
		result    public.ExecutionResult
		err, want error
	}{
		{"lost", checkedStopResult, public.ExecutionResult{}, lost, errStopReplyLost},
		{"connector unavailable", checkedStopResult, public.ExecutionResult{}, apperr.New(apperr.KindPrecondition, "agentcore.workspace_operation_unavailable", "unavailable"), errStopReplyLost},
		{"timeout", checkedStopResult, public.ExecutionResult{}, apperr.New(apperr.KindTimeout, public.CodeInvalidInput, "timed out"), errStopReplyLost},
		{"lost inspection", inspectStop, public.ExecutionResult{}, lost, errNoEvidence},
		{"denied", checkedStopResult, public.ExecutionResult{}, fmt.Errorf("wrapped: %w", denied), errNoEvidence},
		{"denied inspection", inspectStop, public.ExecutionResult{}, denied, errNoEvidence},
		{"partial", checkedStopResult, public.ExecutionResult{ExecutionID: id, Phase: workspace.ExecutionPhaseRunning}, lost, errNoEvidence},
		{"other execution", checkedStopResult, public.ExecutionResult{ExecutionID: workspace.NewExecutionID(), Phase: workspace.ExecutionPhaseFinished}, nil, errNoEvidence},
		{"partial inspection", inspectStop, public.ExecutionResult{ExecutionID: id, Phase: workspace.ExecutionPhaseFinished}, lost, errNoEvidence},
	} {
		result, err := tc.check(id, tc.result, tc.err)
		if !errors.Is(err, tc.want) || result != (executionReport{}) {
			t.Errorf("%s: retained evidence or incorrect recovery: %v", tc.name, err)
		}
	}
	for _, result := range []public.ExecutionResult{
		{ExecutionID: id, Phase: workspace.ExecutionPhaseUnspecified},
		{ExecutionID: id, Phase: workspace.ExecutionPhase(255)},
		{ExecutionID: id, Phase: workspace.ExecutionPhaseRunning, ExitCode: new(int32)},
		{ExecutionID: id, Phase: workspace.ExecutionPhaseOutcomeUnknown, Signal: "SIGTERM"},
		{ExecutionID: id, Phase: workspace.ExecutionPhaseFinished, Signal: "SIGTERM\x00"},
		{ExecutionID: id, Phase: workspace.ExecutionPhaseFinished, Signal: "SIGTERM", ExitCode: new(int32)},
	} {
		for op, check := range map[string]resultCheck{"stop": checkedStopResult, "inspect": inspectStop} {
			got, err := check(id, result, nil)
			if !errors.Is(err, errNoEvidence) || got != (executionReport{}) {
				t.Errorf("%s: malformed stop evidence was retained or treated as a lost reply", op)
			}
		}
	}
	accepted := public.ExecutionResult{ExecutionID: id, Phase: workspace.ExecutionPhaseRunning}
	prior, err := checkedStopResult(id, accepted, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := prior.withOutput(call, id, public.OutputResult{Execution: accepted}, nil); !got.IsError {
		t.Error("a verified stop accepted a pipe read")
	}
}
