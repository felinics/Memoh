package clientconnector

import (
	"context"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	operationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1/operationsv1connect"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
)

type patchStub struct {
	sessionpub.WorkspaceOperations
	apply func(context.Context, sessionpub.Invocation) (*patch.Result, error)
}

func (s patchStub) ApplyPatch(ctx context.Context, req sessionpub.Invocation) (*patch.Result, error) {
	return s.apply(ctx, req)
}

func TestWorkspaceOperationsPatchDispatch(t *testing.T) {
	t.Parallel()
	operation := testOperation().Invocation
	target := encodeInvocation(operation)
	if got, ok := decodeInvocation(target); !ok || got != operation {
		t.Fatal("patch must use only its pending dispatch")
	}
	for _, status := range []patch.Status{patch.Applied, patch.Unknown, patch.Conflict, patch.Rejected} {
		t.Run(string(status), func(t *testing.T) {
			want := &patch.Result{Changes: []patch.Change{
				{Operation: "add", Status: patch.Applied, Added: 1},
				{Operation: "move", Status: status, Moved: true},
				{Operation: "delete", Status: patch.Unattempted},
			}}
			if status == patch.Applied {
				want.Changes[2] = patch.Change{Operation: "delete", Status: patch.Applied, Removed: 1 << 20}
			}
			svc := patchStub{apply: func(_ context.Context, got sessionpub.Invocation) (*patch.Result, error) {
				if got != operation {
					t.Error("patch dispatch changed")
				}
				return want, nil
			}}
			got, err := roundTripClient(t, svc).ApplyPatch(t.Context(), operation)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("patch evidence changed in transit: %+v, %v", got, err)
			}
		})
	}
}

func TestWorkspaceOperationsRejectMixedTargets(t *testing.T) {
	t.Parallel()
	req := testOperation()
	missing := sessionpub.ExecutionRequest{Invocation: req.Invocation}
	target := encodeTarget(missing)
	h := handler{}
	c := client{}
	ctx := t.Context()
	for _, op := range []func(context.Context, sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error){c.StartExecution, c.InspectExecution, c.StopExecution} {
		if got, err := op(ctx, missing); err == nil || got != (sessionpub.ExecutionResult{}) {
			t.Fatal("worker accepted missing execution")
		}
	}
	if got, err := c.ReadOutput(ctx, missing); err == nil || !reflect.DeepEqual(got, sessionpub.OutputResult{}) {
		t.Fatal("worker accepted read without execution")
	}
	if got, err := h.StartExecution(ctx, &operationsv1.StartExecutionRequest{Start: target}); err == nil || got != nil {
		t.Fatal("start without execution")
	}
	if got, err := h.InspectExecution(ctx, &operationsv1.InspectExecutionRequest{Inspect: target}); err == nil || got != nil {
		t.Fatal("inspect without execution")
	}
	if got, err := h.StopExecution(ctx, &operationsv1.StopExecutionRequest{Stop: target}); err == nil || got != nil {
		t.Fatal("stop without execution")
	}
	if got, err := h.ReadOutput(ctx, &operationsv1.ReadOutputRequest{Read: target}); err == nil || got != nil {
		t.Fatal("read without execution")
	}
	mixed := &operationsv1.ApplyPatchRequest{Apply: encodeInvocation(req.Invocation)}
	addFields(t, mixed, &operationsv1.StartExecutionRequest{Start: encodeTarget(req)})
	if got, err := h.ApplyPatch(ctx, mixed); err == nil || got != nil {
		t.Fatal("connector accepted execution on a patch")
	}
}

func TestWorkspaceOperationsRejectMixedPatchEvidence(t *testing.T) {
	t.Parallel()
	operation := testOperation()
	target := encodeInvocation(operation.Invocation)
	valid := &patch.Result{Changes: []patch.Change{{Operation: "add", Status: patch.Applied}}}
	for _, tc := range []struct {
		name   string
		result *patch.Result
		err    error
	}{
		{"absent", nil, nil},
		{"empty", &patch.Result{}, nil},
		{"out of range", &patch.Result{Changes: []patch.Change{{Operation: "delete", Status: patch.Applied, Removed: math.MaxInt}}}, nil},
		{"private diagnostics", valid, errors.New("private patch content")},
	} {
		h := handler{operations: patchStub{apply: func(context.Context, sessionpub.Invocation) (*patch.Result, error) { return tc.result, tc.err }}}
		if res, err := h.ApplyPatch(t.Context(), &operationsv1.ApplyPatchRequest{Apply: target}); err == nil || res != nil || strings.Contains(err.Error(), "private patch content") {
			t.Errorf("connector released %s", tc.name)
		}
	}
	process := &operationsv1.StartExecutionResponse{Start: encodeTarget(operation), Execution: &operationsv1.ExecutionSummary{Phase: workspacev1.ExecutionPhase_EXECUTION_PHASE_RUNNING}}
	addFields(t, process, &operationsv1.ApplyPatchResponse{Patch: encodePatch(valid)})
	c := deliverOnce(t, operationsv1connect.WorkspaceOperationsServiceStartExecutionProcedure, operationReply(t, process))
	if got, err := c.StartExecution(t.Context(), operation); err == nil || got != (sessionpub.ExecutionResult{}) {
		t.Fatal("worker accepted a patch with a process summary")
	}
}

func TestWorkspaceOperationsRejectInvalidPatchReplies(t *testing.T) {
	t.Parallel()
	operation := testOperation()
	target := encodeInvocation(operation.Invocation)
	unknown := []byte{0x50, 1}
	summary := func(s *operationsv1.ExecutionSummary) func(*operationsv1.ApplyPatchResponse) {
		return func(r *operationsv1.ApplyPatchResponse) {
			addFields(t, r, &operationsv1.StartExecutionResponse{Execution: s})
		}
	}
	for name, change := range map[string]func(*operationsv1.ApplyPatchResponse){
		"execution": func(r *operationsv1.ApplyPatchResponse) {
			addFields(t, r, &operationsv1.StartExecutionResponse{Start: encodeTarget(operation)})
		},
		"dispatch": func(r *operationsv1.ApplyPatchResponse) { r.Apply.DispatchId = testOperation().DispatchID },
		"other method": func(r *operationsv1.ApplyPatchResponse) {
			addFields(t, r, &operationsv1.InspectExecutionResponse{Inspect: encodeTarget(operation)})
		},
		"phase":              summary(&operationsv1.ExecutionSummary{Phase: workspacev1.ExecutionPhase_EXECUTION_PHASE_RUNNING}),
		"unrecognized phase": summary(&operationsv1.ExecutionSummary{Phase: 256}),
		"exit":               summary(&operationsv1.ExecutionSummary{ExitCode: new(int32)}),
		"signal":             summary(&operationsv1.ExecutionSummary{Signal: "SIGTERM"}),
		"output": func(r *operationsv1.ApplyPatchResponse) {
			addFields(t, r, &operationsv1.ReadOutputResponse{Output: &operationsv1.ClientOutput{}})
		},
		"missing patch":     func(r *operationsv1.ApplyPatchResponse) { r.Patch = nil },
		"missing change":    func(r *operationsv1.ApplyPatchResponse) { r.Patch.Changes[0] = nil },
		"negative count":    func(r *operationsv1.ApplyPatchResponse) { r.Patch.Changes[0].Added = -1 },
		"invalid operation": func(r *operationsv1.ApplyPatchResponse) { r.Patch.Changes[0].Operation = "copy" },
		"invalid status":    func(r *operationsv1.ApplyPatchResponse) { r.Patch.Changes[0].Status = "done" },
		"link error":        func(r *operationsv1.ApplyPatchResponse) { r.Patch.Failure = linkv1.FileStatus_FILE_STATUS_DENIED },
		"unknown target":    func(r *operationsv1.ApplyPatchResponse) { r.GetApply().ProtoReflect().SetUnknown(unknown) },
		"unknown reply":     func(r *operationsv1.ApplyPatchResponse) { r.ProtoReflect().SetUnknown(unknown) },
		"unknown patch":     func(r *operationsv1.ApplyPatchResponse) { r.GetPatch().ProtoReflect().SetUnknown(unknown) },
		"unknown change": func(r *operationsv1.ApplyPatchResponse) {
			r.GetPatch().GetChanges()[0].ProtoReflect().SetUnknown(unknown)
		},
	} {
		reply := &operationsv1.ApplyPatchResponse{Apply: proto.CloneOf(target), Patch: &linkv1.FilePatchResult{
			Changes: []*linkv1.FilePatchChange{{Operation: "add", Status: "applied", Added: 1}},
		}}
		change(reply)
		c := deliverOnce(t, operationsv1connect.WorkspaceOperationsServiceApplyPatchProcedure, operationReply(t, reply))
		if got, err := c.ApplyPatch(t.Context(), operation.Invocation); err == nil || got != nil {
			t.Errorf("worker accepted %s", name)
		}
	}
}
