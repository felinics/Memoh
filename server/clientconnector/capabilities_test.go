package clientconnector

import (
	"context"
	"errors"
	"strings"
	"testing"
	"uuid"

	"google.golang.org/protobuf/proto"

	operationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1/operationsv1connect"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

type bindingStub struct {
	sessionpub.WorkspaceOperations
	resolve func(sessionpub.BindingRequest) (sessionpub.WorkspaceCapabilities, error)
}

func (s bindingStub) WorkspaceCapabilities(_ context.Context, b sessionpub.BindingRequest) (sessionpub.WorkspaceCapabilities, error) {
	return s.resolve(b)
}

func TestWorkspaceOperationsCapabilities(t *testing.T) {
	t.Parallel()
	req := sessionpub.BindingRequest{TenantID: uuid.NewV7(), SessionID: sessionpub.NewSessionID(), WorkspaceID: workspacepub.NewWorkspaceID(), WorkerFence: strings.Repeat("c", 64)}
	for _, want := range []sessionpub.WorkspaceCapabilities{
		{}, {CanPatch: true}, {CanStart: true, CanReadOutput: true}, {CanInspect: true, CanStop: true}, {CanWriteStdin: true},
	} {
		c := roundTripClient(t, bindingStub{resolve: func(got sessionpub.BindingRequest) (sessionpub.WorkspaceCapabilities, error) {
			if got != req {
				t.Error("binding changed during discovery")
			}
			return want, nil
		}})
		if got, err := c.WorkspaceCapabilities(t.Context(), req); err != nil || got != want {
			t.Fatalf("capabilities changed: %+v, %v", got, err)
		}
	}
	reject := func(c sessionpub.WorkspaceOperations, req sessionpub.BindingRequest) {
		t.Helper()
		got, err := c.WorkspaceCapabilities(t.Context(), req)
		if err == nil || got != (sessionpub.WorkspaceCapabilities{}) || strings.Contains(err.Error(), "private diagnostics") {
			t.Fatal("failed discovery exposed capabilities or diagnostics")
		}
	}
	reject(roundTripClient(t, bindingStub{resolve: func(sessionpub.BindingRequest) (sessionpub.WorkspaceCapabilities, error) {
		return sessionpub.WorkspaceCapabilities{CanPatch: true}, errors.New("private diagnostics")
	}}), req)
	for _, bad := range []sessionpub.BindingRequest{
		{SessionID: req.SessionID, WorkspaceID: req.WorkspaceID, WorkerFence: req.WorkerFence},
		{TenantID: req.TenantID, WorkspaceID: req.WorkspaceID, WorkerFence: req.WorkerFence},
		{TenantID: req.TenantID, SessionID: req.SessionID, WorkerFence: req.WorkerFence},
		{TenantID: req.TenantID, SessionID: req.SessionID, WorkspaceID: req.WorkspaceID},
	} {
		reject(client{}, bad)
	}
	mixed := &operationsv1.WorkspaceCapabilitiesRequest{Binding: encodeBinding(req)}
	addFields(t, mixed, &operationsv1.ApplyPatchRequest{Apply: encodeInvocation(testOperation().Invocation)})
	if got, err := (handler{}).WorkspaceCapabilities(t.Context(), mixed); err == nil || got != nil {
		t.Fatal("discovery accepted a pending dispatch")
	}
	for _, change := range []func(*operationsv1.WorkspaceCapabilitiesResponse){
		func(r *operationsv1.WorkspaceCapabilitiesResponse) { r.Binding.WorkerFence = strings.Repeat("a", 64) },
		func(r *operationsv1.WorkspaceCapabilitiesResponse) {
			r.Binding.WorkspaceId = workspacepub.NewWorkspaceID().String()
		},
		func(r *operationsv1.WorkspaceCapabilitiesResponse) { r.Capabilities = nil },
		func(r *operationsv1.WorkspaceCapabilitiesResponse) {
			r.GetCapabilities().ProtoReflect().SetUnknown([]byte{0x50, 1})
		},
		func(r *operationsv1.WorkspaceCapabilitiesResponse) {
			addFields(t, r, &operationsv1.ApplyPatchResponse{Apply: encodeInvocation(testOperation().Invocation)})
		},
	} {
		res := &operationsv1.WorkspaceCapabilitiesResponse{Binding: encodeBinding(req), Capabilities: &operationsv1.Capabilities{CanPatch: true}}
		change(res)
		reject(deliverOnce(t, operationsv1connect.WorkspaceOperationsServiceWorkspaceCapabilitiesProcedure, operationReply(t, res)), req)
	}
}

func TestWorkspaceOperationsRejectCrossMethodReplies(t *testing.T) {
	t.Parallel()
	req := testOperation()
	target := encodeTarget(req)
	summary := encodeSummary(req, sessionpub.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspacepub.ExecutionPhaseRunning})
	for _, tc := range []struct {
		path  string
		reply proto.Message
		call  func(sessionpub.WorkspaceOperations, context.Context, sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error)
	}{
		{operationsv1connect.WorkspaceOperationsServiceStopExecutionProcedure, &operationsv1.StartExecutionResponse{Start: target, Execution: summary}, sessionpub.WorkspaceOperations.StopExecution},
		{operationsv1connect.WorkspaceOperationsServiceInspectExecutionProcedure, &operationsv1.StopExecutionResponse{Stop: target, Execution: summary}, sessionpub.WorkspaceOperations.InspectExecution},
		{operationsv1connect.WorkspaceOperationsServiceStartExecutionProcedure, &operationsv1.StopExecutionResponse{Stop: target, Execution: summary}, sessionpub.WorkspaceOperations.StartExecution},
	} {
		c := deliverOnce(t, tc.path, operationReply(t, tc.reply))
		if got, err := tc.call(c, t.Context(), req); err == nil || got != (sessionpub.ExecutionResult{}) {
			t.Errorf("accepted another method's response on %s", tc.path)
		}
	}
	writeReply := &operationsv1.StartExecutionResponse{Start: target, Execution: summary}
	c := deliverOnce(t, operationsv1connect.WorkspaceOperationsServiceWriteStdinProcedure, operationReply(t, writeReply))
	if got, err := c.WriteStdin(t.Context(), req); err == nil || got != (sessionpub.InputResult{}) {
		t.Error("accepted another method's response on write_stdin")
	}
}
