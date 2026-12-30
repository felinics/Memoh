package transport

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"math"
	"strings"
	"time"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

type processRequest interface {
	GetWorkspaceId() string
	GetExecutionId() string
}

func rpcError(err error) error {
	switch {
	case errors.Is(err, public.ErrProcessNotFound):
		return public.ErrNotFound()
	case errors.Is(err, public.ErrWorkspaceRestarted):
		return apperr.New(apperr.KindPrecondition, public.CodeWorkspaceRestarted, "workspace execution changed")
	case errors.Is(err, public.ErrWorkspaceOffline):
		return apperr.New(apperr.KindPrecondition, public.CodeWorkspaceOffline, "workspace offline")
	case errors.Is(err, public.ErrAccessRevoked):
		return apperr.New(apperr.KindPrecondition, public.CodeAccessRevoked, "process access revoked, outcome unknown")
	case errors.Is(err, public.ErrOutcomeUnknown):
		return apperr.New(apperr.KindPrecondition, public.CodeOutcomeUnknown, "process outcome unknown")
	case errors.Is(err, public.ErrUnsupported):
		return apperr.New(apperr.KindPrecondition, public.CodeProtocolUnsupported, "unsupported process operation")
	case errors.Is(err, public.ErrOutputLost):
		return apperr.New(apperr.KindPrecondition, public.CodeOutputLost, "output unavailable")
	case errors.Is(err, fs.ErrInvalid):
		return apperr.FieldError(public.CodeInvalidInput, "invalid output range", "byte_offset", apperr.ViolationInvalidFormat, "offset must be within the available output")
	case errors.Is(err, public.ErrStartFailed):
		if _, ok := errors.AsType[*apperr.Error](err); ok {
			return err
		}
		return apperr.New(apperr.KindPrecondition, public.CodeStartFailed, "process could not start")
	default:
		return err
	}
}

func (h *Handler) SpawnProcess(ctx context.Context, req *workspacev1.SpawnProcessRequest) (*workspacev1.SpawnProcessResponse, error) {
	id, err := public.ParseWorkspaceID(req.GetWorkspaceId())
	if err != nil {
		return nil, invalidID("workspace_id")
	}
	name, err := domain.ExecutionDisplayName(req.GetDisplayName())
	if err != nil {
		return nil, err
	}
	spec := public.CommandSpec{
		DisplayName: name,
		Script:      req.GetScript(),
		TTY:         req.GetTty(),
		Interpreter: strings.TrimSpace(req.GetExecutor()),
		Dir:         req.GetDir(),
		Env:         req.GetEnv(),
		Timeout:     time.Duration(req.GetTimeoutNanos()),
	}
	if strings.TrimSpace(spec.Script) == "" {
		return nil, apperr.FieldError(public.CodeInvalidInput, "script is required", "script", apperr.ViolationRequired, "script must not be empty")
	}
	if spec.Timeout < 0 {
		return nil, apperr.FieldError(public.CodeInvalidInput, "negative execution timeout", "timeout_nanos", apperr.ViolationMinValue, "timeout must be nonnegative")
	}
	start, cancel, err := process.SpawnContext(ctx)
	if err != nil {
		return nil, rpcError(err)
	}
	defer cancel()
	info, err := h.processes.SpawnProcess(start, id, spec)
	return spawnResponse(id, info, err)
}

func spawnResponse(id public.WorkspaceID, info spi.ProcessInfo, err error) (*workspacev1.SpawnProcessResponse, error) {
	if err != nil && (errors.Is(err, public.ErrAccessRevoked) || !errors.Is(err, public.ErrOutcomeUnknown)) {
		return nil, rpcError(err)
	}
	if info.ExecutionID.IsZero() || info.WorkspaceID != id {
		return nil, rpcError(public.ErrOutcomeUnknown)
	}
	outcome := workspacev1.OperationOutcome_OPERATION_OUTCOME_OK
	if err != nil {
		start, ok := errors.AsType[*public.StartUncertainError](err)
		if !ok || start == nil || start.ExecutionID != info.ExecutionID {
			return nil, rpcError(public.ErrOutcomeUnknown)
		}
		outcome = workspacev1.OperationOutcome_OPERATION_OUTCOME_UNKNOWN
	}
	return &workspacev1.SpawnProcessResponse{Process: toProtoProcess(info), Outcome: outcome}, nil
}

func processKey(ctx context.Context, req processRequest) (spi.ProcessKey, error) {
	id, err := executionWorkspace(ctx, req.GetWorkspaceId())
	if err != nil {
		return spi.ProcessKey{}, err
	}
	execution, err := public.ParseExecutionID(req.GetExecutionId())
	if err != nil {
		return spi.ProcessKey{}, invalidID("execution_id")
	}
	return spi.ProcessKey{WorkspaceID: id, ExecutionID: execution}, nil
}

func (h *Handler) GetProcess(ctx context.Context, req *workspacev1.GetProcessRequest) (*workspacev1.GetProcessResponse, error) {
	key, err := processKey(ctx, req)
	if err != nil {
		return nil, err
	}
	info, err := h.processes.GetProcess(ctx, key)
	if err != nil {
		return nil, rpcError(err)
	}
	if info.ProcessKey != key {
		return nil, rpcError(public.ErrOutcomeUnknown)
	}
	return &workspacev1.GetProcessResponse{Process: toProtoProcess(info)}, nil
}

func (h *Handler) KillProcess(ctx context.Context, req *workspacev1.KillProcessRequest) (*workspacev1.KillProcessResponse, error) {
	key, err := processKey(ctx, req)
	if err != nil {
		return nil, err
	}
	info, err := h.processes.RequestKill(ctx, key)
	if err != nil {
		return nil, rpcError(err)
	}
	if info.ProcessKey != key {
		return nil, rpcError(public.ErrOutcomeUnknown)
	}
	return &workspacev1.KillProcessResponse{Process: toProtoProcess(info)}, nil
}

func (h *Handler) ReadOutput(ctx context.Context, req *workspacev1.ReadOutputRequest) (*workspacev1.ReadOutputResponse, error) {
	offset, limit := req.GetByteOffset(), int64(req.GetMaxBytes())
	if limit <= 0 {
		return nil, apperr.FieldError(public.CodeInvalidInput, "invalid read limit", "max_bytes", apperr.ViolationMinValue, "use a positive read size")
	}
	if offset < 0 || offset > math.MaxInt64-limit {
		return nil, rpcError(fs.ErrInvalid)
	}
	key, err := processKey(ctx, req)
	if err != nil {
		return nil, err
	}
	history, ok := h.processes.(spi.OutputHistory)
	if !ok {
		return nil, rpcError(public.ErrUnsupported)
	}
	out, err := history.ReadOutput(ctx, key, offset, limit)
	return outputRange(out, err, offset, limit)
}

func outputRange(out public.Output, err error, offset, limit int64) (*workspacev1.ReadOutputResponse, error) {
	if errors.Is(err, public.ErrAccessRevoked) {
		return nil, rpcError(err)
	}
	// An RPC error discards the response. Deliver the retained tail first
	// and report any trailing loss when the caller resumes at its end.
	if len(out.Data) > 0 && (errors.Is(err, public.ErrOutputLost) || errors.Is(err, public.ErrOutcomeUnknown)) {
		out.EOF = false
	} else if err != nil {
		return nil, rpcError(err)
	}
	if out.Offset < offset || int64(len(out.Data)) > limit || (out.Lost > 0 && out.Offset == offset) ||
		!public.ValidSegments(out.Segments, len(out.Data)) {
		return nil, rpcError(public.ErrOutputLost)
	}
	segments := make([]*workspacev1.OutputSegment, len(out.Segments))
	for i, s := range out.Segments {
		segments[i] = &workspacev1.OutputSegment{Stream: workspacev1.OutputStream(s.Stream), Length: int32(s.Length)} //nolint:gosec // G115: a segment never exceeds the int32 read limit.
	}
	return &workspacev1.ReadOutputResponse{
		Segments:       segments,
		Data:           out.Data,
		ByteOffset:     out.Offset,
		NextByteOffset: out.Offset + int64(len(out.Data)),
		Eof:            out.EOF,
	}, nil
}

func (h *Handler) SendInput(ctx context.Context, req *workspacev1.SendInputRequest) (*workspacev1.SendInputResponse, error) {
	if (len(req.GetData()) == 0 && !req.GetCloseStdin()) || len(req.GetData()) > domain.MaxWriteBytes {
		return nil, apperr.FieldError(public.CodeInvalidInput, "invalid process input", "data", apperr.ViolationInvalidFormat, "expected 1 to 65536 bytes, or close_stdin with at most 65536 bytes")
	}
	key, err := processKey(ctx, req)
	if err != nil {
		return nil, err
	}
	out, err := inputOutcome(h.processes.SendInput(ctx, key, req.GetData(), req.GetCloseStdin()))
	if err != nil {
		return nil, rpcError(err)
	}
	return &workspacev1.SendInputResponse{Outcome: out}, nil
}

func inputOutcome(err error) (workspacev1.OperationOutcome, error) {
	switch {
	case err == nil:
		return workspacev1.OperationOutcome_OPERATION_OUTCOME_OK, nil
	case errors.Is(err, public.ErrAccessRevoked):
		return workspacev1.OperationOutcome_OPERATION_OUTCOME_UNSPECIFIED, err
	case errors.Is(err, public.ErrOutcomeUnknown):
		return workspacev1.OperationOutcome_OPERATION_OUTCOME_UNKNOWN, nil
	case errors.Is(err, io.ErrClosedPipe):
		return workspacev1.OperationOutcome_OPERATION_OUTCOME_FAILED, nil
	default:
		return workspacev1.OperationOutcome_OPERATION_OUTCOME_UNSPECIFIED, err
	}
}
