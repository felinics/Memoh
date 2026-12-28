package clientconnector

import (
	"context"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	operationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
)

func (c client) WorkspaceCapabilities(ctx context.Context, req sessionpub.BindingRequest) (sessionpub.WorkspaceCapabilities, error) {
	if !req.Valid() {
		return sessionpub.WorkspaceCapabilities{}, invalidRequest()
	}
	binding := encodeBinding(req)
	res, err := c.rpc.WorkspaceCapabilities(outbound(ctx), &operationsv1.WorkspaceCapabilitiesRequest{Binding: binding})
	if err != nil {
		return sessionpub.WorkspaceCapabilities{}, rpcFailure(ctx, err, unavailable)
	}
	caps := res.GetCapabilities()
	if !clean(res) || !proto.Equal(binding, res.GetBinding()) || !clean(caps) {
		return sessionpub.WorkspaceCapabilities{}, unavailable()
	}
	return sessionpub.WorkspaceCapabilities{
		CanStart: caps.GetCanStart(), CanInspect: caps.GetCanInspect(), CanReadOutput: caps.GetCanReadOutput(), CanStop: caps.GetCanStop(), CanWriteStdin: caps.GetCanWriteStdin(), CanPatch: caps.GetCanPatch(),
	}, nil
}

func (c client) StartExecution(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error) {
	if !req.Valid() {
		return sessionpub.ExecutionResult{}, invalidRequest()
	}
	target := encodeTarget(req)
	res, err := c.rpc.StartExecution(outbound(ctx), &operationsv1.StartExecutionRequest{Start: target})
	if err != nil {
		return sessionpub.ExecutionResult{}, rpcFailure(ctx, err, unavailable)
	}
	result, ok := decodeSummary(req.ExecutionID, res.GetExecution())
	if !ok || !clean(res) || !proto.Equal(target, res.GetStart()) {
		return sessionpub.ExecutionResult{}, unavailable()
	}
	return result, nil
}

func (c client) InspectExecution(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error) {
	if !req.Valid() {
		return sessionpub.ExecutionResult{}, invalidRequest()
	}
	target := encodeTarget(req)
	res, err := c.rpc.InspectExecution(outbound(ctx), &operationsv1.InspectExecutionRequest{Inspect: target})
	if err != nil {
		return sessionpub.ExecutionResult{}, rpcFailure(ctx, err, unavailable)
	}
	result, ok := decodeSummary(req.ExecutionID, res.GetExecution())
	if !ok || !clean(res) || !proto.Equal(target, res.GetInspect()) {
		return sessionpub.ExecutionResult{}, unavailable()
	}
	return result, nil
}

func (c client) StopExecution(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error) {
	if !req.Valid() {
		return sessionpub.ExecutionResult{}, invalidRequest()
	}
	target := encodeTarget(req)
	res, err := c.rpc.StopExecution(outbound(ctx), &operationsv1.StopExecutionRequest{Stop: target})
	if err != nil {
		return sessionpub.ExecutionResult{}, rpcFailure(ctx, err, denied)
	}
	result, ok := decodeSummary(req.ExecutionID, res.GetExecution())
	if !ok || !clean(res) || !proto.Equal(target, res.GetStop()) {
		return sessionpub.ExecutionResult{}, denied()
	}
	return result, nil
}

func (c client) WriteStdin(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.InputResult, error) {
	if !req.Valid() {
		return sessionpub.InputResult{}, invalidRequest()
	}
	target := encodeTarget(req)
	res, err := c.rpc.WriteStdin(outbound(ctx), &operationsv1.WriteStdinRequest{Write: target})
	if err != nil {
		return sessionpub.InputResult{}, rpcFailure(ctx, err, unavailable)
	}
	result, ok := decodeInputResult(req.ExecutionID, res.GetOutcome())
	if !ok || !clean(res) || !proto.Equal(target, res.GetWrite()) {
		return sessionpub.InputResult{}, unavailable()
	}
	return result, nil
}

func (c client) ReadOutput(ctx context.Context, req sessionpub.ExecutionRequest) (sessionpub.OutputResult, error) {
	if !req.Valid() {
		return sessionpub.OutputResult{}, invalidRequest()
	}
	target := encodeTarget(req)
	res, err := c.rpc.ReadOutput(outbound(ctx), &operationsv1.ReadOutputRequest{Read: target})
	if err != nil {
		return sessionpub.OutputResult{}, rpcFailure(ctx, err, unavailable)
	}
	if !clean(res) || !proto.Equal(target, res.GetRead()) {
		return sessionpub.OutputResult{}, unavailable()
	}
	result, summaryOK := decodeSummary(req.ExecutionID, res.GetExecution())
	output, outputOK := decodeOutput(res.GetOutput())
	if !summaryOK || !outputOK {
		return sessionpub.OutputResult{}, unavailable()
	}
	return sessionpub.OutputResult{Execution: result, Output: output}, nil
}

func (c client) ApplyPatch(ctx context.Context, req sessionpub.Invocation) (*patch.Result, error) {
	if !req.Valid() {
		return nil, invalidRequest()
	}
	invocation := encodeInvocation(req)
	res, err := c.rpc.ApplyPatch(outbound(ctx), &operationsv1.ApplyPatchRequest{Apply: invocation})
	if err != nil {
		return nil, rpcFailure(ctx, err, unavailable)
	}
	if !clean(res) || !proto.Equal(invocation, res.GetApply()) {
		return nil, unavailable()
	}
	return decodePatch(res.GetPatch())
}

// Do not inherit inbound credentials, routing hints or idempotency headers.
func outbound(ctx context.Context) context.Context {
	ctx, _ = connect.NewClientContext(ctx)
	return ctx
}
