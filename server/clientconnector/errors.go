package clientconnector

import (
	"context"
	"errors"

	"connectrpc.com/connect/v2"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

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
