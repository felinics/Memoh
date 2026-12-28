package store

import (
	"encoding/json/jsontext"
	"errors"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
)

func TestStartDispatchProofStaysOnOriginalSnapshot(t *testing.T) {
	t.Parallel()
	start := domain.PendingToolCall{
		InstanceID: domain.NewToolInstanceID(), CallID: "c1", Name: "start_execution", Kind: domain.PendingCallKindStartExecution,
		Arguments: jsontext.Value(`{"script":"pwd"}`),
	}
	bound := start
	bound.WorkspaceID, bound.ExecutionID, bound.DispatchID = "wks_01h2xcejqtf2nbrexx3vqjhp41", "exec_01h2xcejqtf2nbrexx3vqjhp42", domain.NewToolInstanceID()
	params := ReplacePendingToolParams{ExpectedCall: start, NewCall: bound}
	calls := []domain.PendingToolCall{bound}
	if _, err := New().replacementInput(params, calls); !errors.Is(err, ErrTurnConflict) {
		t.Fatal("a start reservation requires an issuing lease")
	}
	lease := TurnLease{Token: uuid.NewV4().String()}
	input, err := New().WithLease(lease.Token).replacementInput(params, calls)
	if err != nil || input.SourceEventID != executionSource(bound.ExecutionID) {
		t.Fatalf("missing execution lookup key: %v", err)
	}
	kind, raw, err := domain.MarshalCommitPayload(input.Payload)
	if err != nil || strings.Contains(string(raw), lease.Token) || strings.Contains(string(raw), lease.WorkerFence()) {
		t.Fatalf("invalid snapshot or exposed lease: %v", err)
	}
	payload, err := domain.UnmarshalCommitPayload(kind, raw)
	if err != nil {
		t.Fatal(err)
	}
	origin := &domain.CommitRecord{CommitIndex: 2, Payload: payload}
	turn := TurnSnapshotResult{Session: domain.Session{HeadCommitIndex: 3}, HasSettings: true, Settings: domain.CommitRecord{CommitIndex: 1}}
	successor := TurnLease{Token: uuid.NewV4().String()}
	if !matchesOriginalDispatch(origin, turn, bound, dispatchProof(bound, lease.WorkerFence())) ||
		matchesOriginalDispatch(origin, turn, bound, dispatchProof(bound, successor.WorkerFence())) {
		t.Fatal("only the first lease may resolve a start")
	}
	params.ExpectedCall = bound
	carried, err := New().WithLease(successor.Token).replacementInput(params, calls)
	snapshot, ok := carried.Payload.(domain.PendingToolsSnapshotPayload)
	if err != nil || !ok || carried.SourceEventID != "" || snapshot.DispatchProof != "" {
		t.Fatal("copying a pending start must not renew its proof or origin")
	}
}

func TestStopExecutionCannotCreateItsOwnOrigin(t *testing.T) {
	t.Parallel()
	stop := domain.PendingToolCall{
		InstanceID: domain.NewToolInstanceID(), CallID: "c1", Name: "stop_execution", Kind: domain.PendingCallKindStopExecution,
		Arguments: jsontext.Value(`{"execution_id":"exec_01h2xcejqtf2nbrexx3vqjhp42"}`),
	}
	bound := stop
	bound.WorkspaceID, bound.ExecutionID, bound.DispatchID = "wks_01h2xcejqtf2nbrexx3vqjhp41", "exec_01h2xcejqtf2nbrexx3vqjhp42", domain.NewToolInstanceID()
	if validOriginRequest(stop) || !validOriginRequest(bound) {
		t.Fatal("only a bound stop can look up the original start")
	}
	if executionOriginSource(stop, bound) != "" || executionOriginSource(bound, bound) != "" {
		t.Fatal("neither a stop reservation nor its replay may record an execution origin")
	}
	lease := TurnLease{Token: uuid.NewV4().String()}
	worker := New().WithLease(lease.Token)
	source := worker.dispatchSource(stop, bound)
	if source == "" || source == executionSource(bound.ExecutionID) || source != stopDispatchSource(bound, lease.WorkerFence()) {
		t.Fatal("the first stop must have its own dispatch receipt")
	}
	if strings.Contains(source, lease.Token) || strings.Contains(source, lease.WorkerFence()) {
		t.Fatal("the dispatch receipt exposed the worker lease")
	}
	successor := TurnLease{Token: uuid.NewV4().String()}
	if source == stopDispatchSource(bound, successor.WorkerFence()) || New().WithLease(successor.Token).dispatchSource(bound, bound) != "" {
		t.Fatal("a successor cannot inherit or reissue the stop receipt")
	}
	if New().dispatchSource(stop, bound) != "" || worker.dispatchSource(stop, stop) != "" {
		t.Fatal("a stop receipt requires both a lease and a new binding")
	}
	otherDispatch, otherInstance := bound, bound
	otherDispatch.DispatchID = domain.NewToolInstanceID()
	otherInstance.InstanceID = domain.NewToolInstanceID()
	if source == stopDispatchSource(otherDispatch, lease.WorkerFence()) || source == stopDispatchSource(otherInstance, lease.WorkerFence()) {
		t.Fatal("a stop receipt cannot authorize another dispatch or tool instance")
	}
	bound.WorkspaceID = ""
	if validOriginRequest(bound) {
		t.Fatal("an incomplete binding cannot select an execution origin")
	}
}

func TestWriteStdinHasDistinctClaimProofAndNoOrigin(t *testing.T) {
	t.Parallel()
	write := domain.PendingToolCall{
		InstanceID: domain.NewToolInstanceID(), CallID: "c1", Name: "write_stdin", Kind: domain.PendingCallKindWriteStdin,
		Arguments: jsontext.Value(`{"execution_id":"exec_01h2xcejqtf2nbrexx3vqjhp42","data":"y\n"}`),
	}
	bound := write
	bound.WorkspaceID, bound.ExecutionID, bound.DispatchID = "wks_01h2xcejqtf2nbrexx3vqjhp41", "exec_01h2xcejqtf2nbrexx3vqjhp42", domain.NewToolInstanceID()
	if validOriginRequest(write) || !validOriginRequest(bound) {
		t.Fatal("only a bound write_stdin can look up the original start")
	}
	if executionOriginSource(write, bound) != "" || executionOriginSource(bound, bound) != "" {
		t.Fatal("write_stdin must never record an execution origin")
	}
	lease := TurnLease{Token: uuid.NewV4().String()}
	worker := New().WithLease(lease.Token)
	source := worker.dispatchSource(write, bound)
	want := "dispatch:write_stdin:" + dispatchDigest(bound.InstanceID, bound.DispatchID, lease.WorkerFence())
	if source != want || source == executionSource(bound.ExecutionID) || source == stopDispatchSource(bound, lease.WorkerFence()) {
		t.Fatalf("unexpected write_stdin dispatch proof: %q", source)
	}
	if strings.Contains(source, lease.Token) || strings.Contains(source, lease.WorkerFence()) {
		t.Fatal("write_stdin proof exposed the worker lease")
	}
	if worker.dispatchSource(bound, bound) != "" || New().dispatchSource(write, bound) != "" {
		t.Fatal("write_stdin proof requires both a lease and a new binding")
	}
}
