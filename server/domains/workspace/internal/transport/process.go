package transport

import (
	"context"
	"errors"
	"io/fs"
	"math"
	"time"
	"uuid"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

type processRequest interface {
	GetWorkspaceId() string
	GetProcessRef() string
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
		return apperr.FieldError(public.CodeInvalidInput, "invalid output range", "byte_offset", apperr.ViolationInvalidFormat, "offset must be within the selected stream")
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
	size := fromSize(req.GetPtySize())
	if req.GetPtySize() != nil && !size.Valid() {
		return nil, apperr.FieldError(public.CodeInvalidInput, "invalid terminal size", "pty_size", apperr.ViolationInvalidFormat, "rows and columns must be between 1 and 32767")
	}
	spec := public.CommandSpec{Args: req.GetArgv(), Dir: req.GetDir(), Env: req.GetEnv(), Timeout: time.Duration(req.GetTimeoutNanos()), Stdin: req.GetPipe().GetStdin(), Terminal: public.TerminalSize{Rows: int(size.Rows), Columns: int(size.Cols)}}
	record, err := h.svc.SpawnProcess(ctx, id, spec)
	if err != nil {
		failure, ok := errors.AsType[*apperr.Error](err)
		if !ok || failure.Code != public.CodeOutcomeUnknown || record.Ref == "" {
			return nil, rpcError(err)
		}
	}
	return &workspacev1.SpawnProcessResponse{Process: toProtoProcess(record), OutcomeUnknown: err != nil}, nil
}

func (h *Handler) resolve(ctx context.Context, req processRequest) (domain.Terminal, error) {
	t, err := h.lookup(ctx, req)
	if err == nil && t.AccessRevokedAt != nil {
		return domain.Terminal{}, rpcError(public.ErrAccessRevoked)
	}
	return t, err
}

func (h *Handler) lookup(ctx context.Context, req processRequest) (domain.Terminal, error) {
	id, err := public.ParseWorkspaceID(req.GetWorkspaceId())
	if err != nil {
		return domain.Terminal{}, invalidID("workspace_id")
	}
	if req.GetProcessRef() == "" {
		return domain.Terminal{}, invalidID("process_ref")
	}
	t, err := h.svc.LookupProcess(ctx, id, public.ProcessRef(req.GetProcessRef()))
	return t, rpcError(err)
}

func (h *Handler) GetProcess(ctx context.Context, req *workspacev1.GetProcessRequest) (*workspacev1.GetProcessResponse, error) {
	t, err := h.lookup(ctx, req)
	if err != nil {
		return nil, err
	}
	return &workspacev1.GetProcessResponse{Process: toProtoProcess(t)}, nil
}

func (h *Handler) KillProcess(ctx context.Context, req *workspacev1.KillProcessRequest) (*workspacev1.KillProcessResponse, error) {
	t, err := h.resolve(ctx, req)
	if err != nil {
		return nil, err
	}
	killed, err := h.svc.KillProcess(ctx, t)
	if err != nil {
		return nil, rpcError(err)
	}
	return &workspacev1.KillProcessResponse{Process: toProtoProcess(killed)}, nil
}

func (h *Handler) ReadOutput(ctx context.Context, req *workspacev1.ReadOutputRequest) (*workspacev1.ReadOutputResponse, error) {
	t, err := h.resolve(ctx, req)
	if err != nil {
		return nil, err
	}
	stream := public.Stream(req.GetChannel())
	offset, limit := req.GetByteOffset(), int64(req.GetMaxBytes())
	if stream != public.StreamStdout && stream != public.StreamStderr {
		return nil, apperr.FieldError(public.CodeInvalidInput, "invalid output stream", "channel", apperr.ViolationInvalidEnum, "expected stdout or stderr")
	}
	if limit <= 0 {
		return nil, apperr.FieldError(public.CodeInvalidInput, "invalid read limit", "max_bytes", apperr.ViolationMinValue, "use a positive read size")
	}
	if offset < 0 || offset > math.MaxInt64-limit {
		return nil, rpcError(fs.ErrInvalid)
	}
	out, err := h.svc.ReadProcessOutput(ctx, t, stream, offset, limit)
	// An RPC error discards the response. Deliver the retained tail first
	// and report the gap when the caller resumes at its end.
	if errors.Is(err, public.ErrOutputLost) && len(out.Data) > 0 {
		out.EOF = false
	} else if err != nil {
		return nil, rpcError(err)
	}
	return &workspacev1.ReadOutputResponse{Data: out.Data, NextByteOffset: offset + int64(len(out.Data)), Eof: out.EOF}, nil
}

func (h *Handler) SendInput(ctx context.Context, req *workspacev1.SendInputRequest) (*workspacev1.SendInputResponse, error) {
	t, err := h.resolve(ctx, req)
	if err != nil {
		return nil, err
	}
	if len(req.GetData()) == 0 || len(req.GetData()) > domain.MaxWriteBytes {
		return nil, apperr.FieldError(public.CodeInvalidInput, "invalid process input", "data", apperr.ViolationInvalidFormat, "expected 1 to 65536 bytes")
	}
	out, err := h.svc.ProcessInput(ctx, t, req.GetData(), false)
	if err != nil {
		return nil, rpcError(err)
	}
	return &workspacev1.SendInputResponse{Outcome: string(out)}, nil
}

func (h *Handler) CloseStdin(ctx context.Context, req *workspacev1.CloseStdinRequest) (*workspacev1.CloseStdinResponse, error) {
	t, err := h.resolve(ctx, req)
	if err != nil {
		return nil, err
	}
	out, err := h.svc.ProcessInput(ctx, t, nil, true)
	if err != nil {
		return nil, rpcError(err)
	}
	return &workspacev1.CloseStdinResponse{Outcome: string(out)}, nil
}

func (h *Handler) UpdatePtyViewer(ctx context.Context, req *workspacev1.UpdatePtyViewerRequest) (*workspacev1.UpdatePtyViewerResponse, error) {
	t, err := h.resolve(ctx, req)
	if err != nil {
		return nil, err
	}
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	viewer, err := uuid.Parse(req.GetViewerId())
	if err != nil || viewer == uuid.Nil() {
		return nil, invalidID("viewer_id")
	}
	if req.GetDetach() && req.GetSize() != nil {
		return nil, apperr.FieldError(public.CodeInvalidInput, "unexpected size", "size", apperr.ViolationInvalidFormat, "omit size on detach")
	}
	principal := authctx.ResolveTenantAuditActor(ctx, ac.ActorID).ActorID
	err = h.svc.UpdateProcessViewer(ctx, t, domain.UpdateViewerInput{TenantID: ac.TenantID, TerminalID: t.ID, PrincipalID: principal, ViewerID: viewer, Session: req.GetSession(), Seq: req.GetSeq(), Detach: req.GetDetach(), Size: fromSize(req.GetSize())})
	if err != nil {
		return nil, rpcError(err)
	}
	return &workspacev1.UpdatePtyViewerResponse{}, nil
}

func (h *Handler) ReadPtyViewer(ctx context.Context, req *workspacev1.ReadPtyViewerRequest) (*workspacev1.ReadPtyViewerResponse, error) {
	t, err := h.resolve(ctx, req)
	if err != nil {
		return nil, err
	}
	f, err := h.svc.ReadProcessViewer(ctx, t, req.GetAfterSeq())
	if err != nil {
		return nil, rpcError(err)
	}
	return &workspacev1.ReadPtyViewerResponse{Seq: f.Seq, Output: f.Output, Size: toSize(f.Size), Eof: f.EOF, SnapshotRequired: f.SnapshotRequired}, nil
}
