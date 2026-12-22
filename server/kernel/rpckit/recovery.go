package rpckit

import (
	"context"

	"connectrpc.com/connect/v2"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

const (
	rpcRecoveryCallerSkip = 2
	rpcOpServer           = "rpc.server"
	sanitizedInternalMsg  = "internal server error"
)

// NewRecoveryInterceptor returns a Connect ServerInterceptor that recovers unary and streaming handler panics
// (re-panicking http.ErrAbortHandler), records panic metrics/span/error-tracking telemetry, and returns
// a sanitized Internal *connect.Error carrying memoh.common.v1.ErrorDetail.
func NewRecoveryInterceptor() connect.ServerInterceptor {
	return recoveryServerInterceptor
}

func recoveryServerInterceptor(next connect.ServerFunc) connect.ServerFunc {
	return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) (retErr error) {
		panicked := true
		defer func() {
			if !panicked {
				return
			}
			httpkit.DiscardSessionActivity(ctx)
			recovered := recover()
			if httpkit.IsAbortHandlerPanic(recovered) {
				panic(recovered)
			}
			retErr = handleRPCPanic(ctx, spec.Procedure, recovered)
		}()

		retErr = next(ctx, spec, stream)
		panicked = false
		return retErr
	}
}

func handleRPCPanic(ctx context.Context, procedure string, recovered any) error {
	pcs := telemetry.CaptureCallers(rpcRecoveryCallerSkip)
	httpkit.RecordPanicTelemetry(ctx, rpcOpServer, procedure, "", recovered, pcs)
	return buildRecoveredConnectError(ctx)
}

func buildRecoveredConnectError(ctx context.Context) *connect.Error {
	markConnectErrorHandled(ctx)
	var traceID string
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		traceID = sc.TraceID().String()
	}
	reqID := httpkit.RequestMetaFromContext(ctx).RequestID
	env := apperr.Resolve(
		apperr.New(apperr.KindInternal, apperr.CodeInternalError, sanitizedInternalMsg),
		reqID,
		traceID,
	)
	return httpkit.BuildConnectErrorFromEnvelope(env)
}
