package runner

import (
	"encoding/json/v2"
	"fmt"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

type executionMergeCase struct {
	name               string
	kind               domain.PendingCallKind
	before, read, want public.ExecutionResult
	timedOut           bool
	wantError          string
}

func TestExecutionOutputSummaryMerge(t *testing.T) {
	t.Parallel()
	registered := public.ExecutionResult{Phase: workspace.ExecutionPhaseRegistered}
	unconfirmed := public.ExecutionResult{Phase: workspace.ExecutionPhaseStartUnconfirmed}
	running := public.ExecutionResult{Phase: workspace.ExecutionPhaseRunning}
	unknown := public.ExecutionResult{Phase: workspace.ExecutionPhaseOutcomeUnknown}
	finished := public.ExecutionResult{Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32)}
	const loss = "Execution outcome unknown. Do not retry the command."
	cases := []executionMergeCase{
		{"loss after deadline", domain.PendingCallKindAwaitEvent, running, unknown, unknown, true, loss},
		{"dispatch recorded", domain.PendingCallKindAwaitEvent, registered, unconfirmed, unconfirmed, true, ""},
		{"start confirmed", domain.PendingCallKindAwaitEvent, unconfirmed, running, running, true, ""},
		{"stale registration", domain.PendingCallKindAwaitEvent, unconfirmed, registered, unconfirmed, true, ""},
		{"stale dispatch", domain.PendingCallKindAwaitEvent, running, unconfirmed, running, true, ""},
		{"progress cannot correct loss", domain.PendingCallKindAwaitEvent, unknown, running, unknown, false, loss},
		{"stale running after finish", domain.PendingCallKindAwaitEvent, finished, running, finished, false, ""},
	}
	checkExecutionMerges(t, cases, public.ClientOutputRange{Lost: true}, outputRange{Lost: true})
}

func TestExecutionOutputFinalEvidence(t *testing.T) {
	t.Parallel()
	success := public.ExecutionResult{Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32)}
	failure := public.ExecutionResult{Phase: workspace.ExecutionPhaseFinished, ExitCode: new(int32(23))}
	signaled := public.ExecutionResult{Phase: workspace.ExecutionPhaseFinished, Signal: "SIGTERM"}
	running := public.ExecutionResult{Phase: workspace.ExecutionPhaseRunning}
	unknown := public.ExecutionResult{Phase: workspace.ExecutionPhaseOutcomeUnknown}
	const failed = "Execution did not finish successfully."
	cases := []executionMergeCase{
		{"immediate start", domain.PendingCallKindStartExecution, running, failure, failure, false, failed},
		{"registered", domain.PendingCallKindStartExecution, public.ExecutionResult{Phase: workspace.ExecutionPhaseRegistered}, success, success, false, ""},
		{"unconfirmed start", domain.PendingCallKindAwaitExecution, public.ExecutionResult{Phase: workspace.ExecutionPhaseStartUnconfirmed}, failure, failure, true, failed},
		{"late success", domain.PendingCallKindAwaitExecution, running, success, success, true, ""},
		{"late failure", domain.PendingCallKindAwaitEvent, running, failure, failure, true, failed},
		{"corrected loss", domain.PendingCallKindAwaitEvent, unknown, success, success, false, ""},
		{"corrected loss with exit code", domain.PendingCallKindAwaitEvent, unknown, failure, failure, false, failed},
		{"corrected loss with signal", domain.PendingCallKindAwaitExecution, unknown, signaled, signaled, false, failed},
		{"stale progress", domain.PendingCallKindAwaitEvent, failure, running, failure, false, failed},
		{"stale loss", domain.PendingCallKindStartExecution, success, unknown, success, false, ""},
		{"conflicting finish", domain.PendingCallKindAwaitExecution, signaled, success, signaled, false, failed},
	}
	checkExecutionMerges(t, cases, public.ClientOutputRange{Unavailable: true}, outputRange{Unavailable: true})
}

func checkExecutionMerges(t *testing.T, cases []executionMergeCase, tail public.ClientOutputRange, wantTail outputRange) {
	t.Helper()
	now := time.Now().UTC()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var pending domain.PendingToolCall
			switch tc.kind {
			case domain.PendingCallKindStartExecution:
				pending = pendingExecution(tc.kind, `{"script":"pwd","name":"Run pwd","yield_time_ms":0}`)
			case domain.PendingCallKindAwaitExecution:
				pending = pendingExecution(domain.PendingCallKindStartExecution, `{"script":"pwd","name":"Run pwd","yield_time_ms":1}`)
			case domain.PendingCallKindAwaitEvent:
				pending = pendingExecution(tc.kind, fmt.Sprintf(`{"execution_id":%q,"message":"Wait for pwd","yield_time_ms":1}`, newExecutionID()))
			default:
				t.Fatalf("unexpected pending call kind: %q", tc.kind)
			}
			call, ok := reserveExecution(pending, now.Add(-time.Millisecond))
			call.Kind, call.WorkspaceID = tc.kind, testWorkspace
			if !ok || call.Validate() != nil {
				t.Fatal("invalid execution reservation")
			}
			before, read := tc.before, tc.read
			id, err := workspace.ParseExecutionID(call.ExecutionID)
			if err != nil {
				t.Fatal(err)
			}
			before.ExecutionID, read.ExecutionID = id, id
			prior, ready := executionOutcome(call, id, before, now)
			if !ready || prior.TimedOut != tc.timedOut {
				t.Fatal("unexpected wait state before reading output")
			}
			stdout := tail
			wantOut := wantTail
			if !stdout.Lost && !stdout.Unavailable {
				stdout = public.ClientOutputRange{Data: []byte("ok"), NextOffset: 2, EOF: true}
				wantOut = outputRange{Data: "ok", NextOffset: 2, EOF: true}
			}
			out := prior.withOutput(call, id, public.OutputResult{Execution: read, Output: public.ClientOutput{Stdout: stdout}}, nil)
			var got executionReport
			if out.Validate() != nil || json.Unmarshal(out.Output, &got) != nil || got.ExecutionID != id {
				t.Fatal("invalid tool result or execution identity")
			}
			if got.Phase != tc.want.Phase || got.TimedOut != tc.timedOut {
				t.Fatalf("phase=%s timed_out=%t", got.Phase, got.TimedOut)
			}
			if got.Error != tc.wantError || out.IsError != (tc.wantError != "") || got.Signal != tc.want.Signal ||
				(got.ExitCode == nil) != (tc.want.ExitCode == nil) || got.ExitCode != nil && *got.ExitCode != *tc.want.ExitCode {
				t.Fatal("incorrect command verdict or retry guidance")
			}
			if got.Stdout == nil || *got.Stdout != wantOut {
				t.Fatalf("lost output evidence during settlement: got=%+v want=%+v", got.Stdout, wantOut)
			}
		})
	}
}
