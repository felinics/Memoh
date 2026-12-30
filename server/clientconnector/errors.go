package clientconnector

import (
	"context"
	"errors"

	"connectrpc.com/connect/v2"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const codeACPSessionFailed = "agentcore.acp_session_failed"

// Never send diagnostics or tool arguments across the connector boundary.
func serviceFailure(err error, invalid func() error) error {
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok {
		return unavailable()
	}
	switch ae.Kind {
	case apperr.KindPermissionDenied, apperr.KindNotFound, apperr.KindUnauthenticated:
		return denied()
	case apperr.KindPrecondition, apperr.KindDependency, apperr.KindTimeout:
		return unavailable()
	default:
		return invalid()
	}
}

// Invalid stop evidence must be denied, not reported as a lost reply that
// would cause the worker to inspect after a failed identity check.
func rpcFailure(ctx context.Context, err error, invalid func() error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	switch connect.CodeOf(err) {
	case connect.CodePermissionDenied:
		return denied()
	case connect.CodeUnavailable, connect.CodeFailedPrecondition, connect.CodeDeadlineExceeded, connect.CodeCanceled:
		return unavailable()
	case connect.CodeUnknown:
		// A failed body read has a local cause. An unexpected HTTP status does not.
		if ce, ok := errors.AsType[*connect.Error](err); ok && ce.Unwrap() != nil {
			return unavailable()
		}
		return invalid()
	default:
		return invalid()
	}
}

func invalidRequest() error {
	return apperr.FieldError(sessionpub.CodeInvalidInput, "invalid workspace operation target", "target", apperr.ViolationInvalidFormat, "a complete identity and worker fence are required")
}

func denied() error {
	return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "workspace operation denied")
}

func unavailable() error {
	return apperr.New(apperr.KindPrecondition, "agentcore.workspace_operation_unavailable", "workspace operation result unavailable")
}

func invalidACPRequest() error {
	return apperr.FieldError(sessionpub.CodeInvalidInput, "invalid ACP bridge request", "target", apperr.ViolationInvalidFormat, "a complete binding, expected provider, and valid JSON-RPC line are required")
}

func acpSessionFailed() error {
	return apperr.New(apperr.KindDependency, codeACPSessionFailed, "ACP session failed")
}

func acpOffline() error {
	return apperr.New(apperr.KindPrecondition, workspacepub.CodeWorkspaceOffline, "workspace is offline")
}

func acpUnsupported() error {
	return apperr.New(apperr.KindPrecondition, workspacepub.CodeProtocolUnsupported, "workspace does not support ACP")
}

// Scrub raw subprocess errors, JSON-RPC lines, and credentials before crossing the connector boundary.
func acpServiceFailure(err error) error {
	switch {
	case errors.Is(err, workspacepub.ErrWorkspaceOffline):
		return acpOffline()
	case errors.Is(err, workspacepub.ErrUnsupported):
		return acpUnsupported()
	}
	if ae, ok := errors.AsType[*apperr.Error](err); ok {
		switch ae.Kind {
		case apperr.KindPermissionDenied, apperr.KindNotFound, apperr.KindUnauthenticated:
			return denied()
		case apperr.KindInvalidInput:
			return invalidACPRequest()
		case apperr.KindPrecondition:
			switch ae.Code {
			case workspacepub.CodeWorkspaceOffline:
				return acpOffline()
			case workspacepub.CodeProtocolUnsupported:
				return acpUnsupported()
			default:
				return unavailable()
			}
		default:
			return acpSessionFailed()
		}
	}
	return acpSessionFailed()
}

func acpRPCFailure(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	switch connect.CodeOf(err) {
	case connect.CodeInvalidArgument, connect.CodeResourceExhausted:
		return invalidACPRequest()
	case connect.CodePermissionDenied, connect.CodeUnauthenticated:
		return denied()
	case connect.CodeUnavailable, connect.CodeFailedPrecondition, connect.CodeDeadlineExceeded, connect.CodeCanceled:
		return acpDetailFailure(err)
	case connect.CodeUnknown:
		if ce, ok := errors.AsType[*connect.Error](err); ok && ce.Unwrap() != nil {
			return unavailable()
		}
		return acpSessionFailed()
	default:
		return acpSessionFailed()
	}
}

func acpDetailFailure(err error) error {
	ed, ok := rpckit.ExtractErrorDetail(err)
	if !ok {
		return unavailable()
	}
	switch ed.GetCode() {
	case workspacepub.CodeWorkspaceOffline:
		return acpOffline()
	case workspacepub.CodeProtocolUnsupported:
		return acpUnsupported()
	case authctx.CodeForbidden:
		return denied()
	case sessionpub.CodeInvalidInput:
		return invalidACPRequest()
	case codeACPSessionFailed:
		return acpSessionFailed()
	default:
		return unavailable()
	}
}

func acpServerReceiveError(err error) error {
	switch connect.CodeOf(err) {
	case connect.CodeInvalidArgument, connect.CodeResourceExhausted:
		return invalidACPRequest()
	case connect.CodeCanceled, connect.CodeDeadlineExceeded:
		return err
	default:
		return unavailable()
	}
}
