package clientconnector

import (
	"context"

	"google.golang.org/protobuf/proto"

	operationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
)

func (h handler) WorkspaceCapabilities(ctx context.Context, req *operationsv1.WorkspaceCapabilitiesRequest) (*operationsv1.WorkspaceCapabilitiesResponse, error) {
	binding, ok := decodeBinding(req.GetBinding())
	if err := checkRequest(ctx, req, ok); err != nil {
		return nil, err
	}
	caps, err := h.operations.WorkspaceCapabilities(ctx, binding)
	if err != nil {
		return nil, serviceFailure(err, unavailable)
	}
	return &operationsv1.WorkspaceCapabilitiesResponse{Binding: req.GetBinding(), Capabilities: &operationsv1.Capabilities{
		CanStart: caps.CanStart, CanInspect: caps.CanInspect, CanReadOutput: caps.CanReadOutput, CanStop: caps.CanStop, CanWriteStdin: caps.CanWriteStdin, CanPatch: caps.CanPatch,
	}}, nil
}

func (h handler) StartExecution(ctx context.Context, req *operationsv1.StartExecutionRequest) (*operationsv1.StartExecutionResponse, error) {
	target, ok := decodeTarget(req.GetStart())
	if err := checkRequest(ctx, req, ok); err != nil {
		return nil, err
	}
	result, err := h.operations.StartExecution(ctx, target)
	if err != nil {
		return nil, serviceFailure(err, unavailable)
	}
	summary := encodeSummary(target, result)
	if summary == nil {
		return nil, unavailable()
	}
	return &operationsv1.StartExecutionResponse{Start: req.GetStart(), Execution: summary}, nil
}

func (h handler) InspectExecution(ctx context.Context, req *operationsv1.InspectExecutionRequest) (*operationsv1.InspectExecutionResponse, error) {
	target, ok := decodeTarget(req.GetInspect())
	if err := checkRequest(ctx, req, ok); err != nil {
		return nil, err
	}
	result, err := h.operations.InspectExecution(ctx, target)
	if err != nil {
		return nil, serviceFailure(err, unavailable)
	}
	summary := encodeSummary(target, result)
	if summary == nil {
		return nil, unavailable()
	}
	return &operationsv1.InspectExecutionResponse{Inspect: req.GetInspect(), Execution: summary}, nil
}

func (h handler) StopExecution(ctx context.Context, req *operationsv1.StopExecutionRequest) (*operationsv1.StopExecutionResponse, error) {
	target, ok := decodeTarget(req.GetStop())
	if err := checkRequest(ctx, req, ok); err != nil {
		return nil, err
	}
	result, err := h.operations.StopExecution(ctx, target)
	if err != nil {
		if result != (sessionpub.ExecutionResult{}) {
			return nil, denied()
		}
		return nil, serviceFailure(err, denied)
	}
	summary := encodeSummary(target, result)
	if summary == nil {
		return nil, denied()
	}
	return &operationsv1.StopExecutionResponse{Stop: req.GetStop(), Execution: summary}, nil
}

func (h handler) WriteStdin(ctx context.Context, req *operationsv1.WriteStdinRequest) (*operationsv1.WriteStdinResponse, error) {
	target, ok := decodeTarget(req.GetWrite())
	if err := checkRequest(ctx, req, ok); err != nil {
		return nil, err
	}
	result, err := h.operations.WriteStdin(ctx, target)
	if err != nil {
		return nil, serviceFailure(err, unavailable)
	}
	if !result.Valid(target.ExecutionID) {
		return nil, unavailable()
	}
	return &operationsv1.WriteStdinResponse{Write: req.GetWrite(), Outcome: result.Outcome}, nil
}

func (h handler) ReadOutput(ctx context.Context, req *operationsv1.ReadOutputRequest) (*operationsv1.ReadOutputResponse, error) {
	target, ok := decodeTarget(req.GetRead())
	if err := checkRequest(ctx, req, ok); err != nil {
		return nil, err
	}
	result, err := h.operations.ReadOutput(ctx, target)
	if err != nil {
		return nil, serviceFailure(err, unavailable)
	}
	summary := encodeSummary(target, result.Execution)
	if summary == nil || !result.Output.Valid() {
		return nil, unavailable()
	}
	return &operationsv1.ReadOutputResponse{Read: req.GetRead(), Execution: summary, Output: encodeOutput(result.Output)}, nil
}

func (h handler) ApplyPatch(ctx context.Context, req *operationsv1.ApplyPatchRequest) (*operationsv1.ApplyPatchResponse, error) {
	invocation, ok := decodeInvocation(req.GetApply())
	if err := checkRequest(ctx, req, ok); err != nil {
		return nil, err
	}
	result, err := h.operations.ApplyPatch(ctx, invocation)
	if err != nil {
		return nil, serviceFailure(err, unavailable)
	}
	changes := encodePatch(result)
	if changes == nil {
		return nil, unavailable()
	}
	return &operationsv1.ApplyPatchResponse{Apply: req.GetApply(), Patch: changes}, nil
}

func checkRequest(ctx context.Context, req proto.Message, valid bool) error {
	if !valid || !clean(req) {
		return invalidRequest()
	}
	return ctx.Err()
}
