package public_test

import (
	"strings"
	"testing"
	"uuid"

	session "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func TestWorkspaceDispatchIdentity(t *testing.T) {
	t.Parallel()
	binding := session.BindingRequest{TenantID: uuid.NewV7(), SessionID: session.NewSessionID(), WorkspaceID: workspace.NewWorkspaceID(), WorkerFence: strings.Repeat("a", 64)}
	invocation := session.Invocation{TenantID: binding.TenantID, SessionID: binding.SessionID, WorkspaceID: binding.WorkspaceID, WorkerFence: binding.WorkerFence, InstanceID: uuid.NewV7().String(), DispatchID: uuid.NewV7().String()}
	req := session.ExecutionRequest{Invocation: invocation, ExecutionID: workspace.NewExecutionID()}
	if !binding.Valid() || !invocation.Valid() || !req.Valid() || (session.ExecutionRequest{Invocation: invocation}).Valid() {
		t.Fatal("only process operations require an execution")
	}
	for _, raw := range []string{"", "provider-call-id", uuid.NewV4().String(), "00000000-0000-7000-0000-000000000000", "AAAAAAAA-AAAA-7AAA-8AAA-AAAAAAAAAAAA"} {
		bad := req
		bad.InstanceID = raw
		if bad.Valid() || bad.Invocation.Valid() {
			t.Error("accepted invalid instance")
		}
		bad = req
		bad.DispatchID = raw
		if bad.Valid() || bad.Invocation.Valid() {
			t.Error("accepted invalid dispatch")
		}
	}
	for _, fence := range []string{"", strings.Repeat("a", 63), strings.Repeat("f", 65), strings.Repeat("A", 64), strings.Repeat("g", 64)} {
		req.WorkerFence, binding.WorkerFence = fence, fence
		if binding.Valid() || req.Valid() || req.HasWellFormedWorkerFence() {
			t.Error("accepted invalid worker fence")
		}
	}
}

func TestExecutionResultExitEvidence(t *testing.T) {
	t.Parallel()
	for _, phase := range []workspace.ExecutionPhase{workspace.ExecutionPhaseUnspecified, 255} {
		if (session.ExecutionResult{Phase: phase}).HasValidExitEvidence() {
			t.Errorf("invalid phase %d accepted as evidence", phase)
		}
	}
	for _, phase := range []workspace.ExecutionPhase{
		workspace.ExecutionPhaseRegistered, workspace.ExecutionPhaseStartUnconfirmed,
		workspace.ExecutionPhaseRunning, workspace.ExecutionPhaseOutcomeUnknown,
	} {
		r := session.ExecutionResult{Phase: phase}
		if !r.HasValidExitEvidence() {
			t.Errorf("valid phase %s rejected", phase)
		}
		r.ExitCode = new(int32)
		if r.HasValidExitEvidence() {
			t.Errorf("%s accepted an exit code", phase)
		}
		r.ExitCode, r.Signal = nil, "SIGTERM"
		if r.HasValidExitEvidence() {
			t.Errorf("%s accepted a signal", phase)
		}
	}
	for _, tc := range []struct {
		signal string
		code   *int32
		valid  bool
	}{
		{"", nil, true},
		{"", new(int32), true},
		{"", new(int32(17)), true},
		{"SIGTERM", nil, true},
		{"SIGHUP", new(int32(129)), true},
		{"SIGKILL", new(int32(255)), true},
		{"SIGTERM", new(int32(128)), false},
		{"SIGTERM", new(int32(256)), false},
		{"SIGTERM\x00", new(int32(143)), false},
		{"SIGUNKNOWN", nil, false},
	} {
		r := session.ExecutionResult{Phase: workspace.ExecutionPhaseFinished, ExitCode: tc.code, Signal: tc.signal}
		if r.HasValidExitEvidence() != tc.valid {
			t.Errorf("unexpected exit validation for signal %q, want valid=%t", tc.signal, tc.valid)
		}
	}
}
