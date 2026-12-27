// Package rpckit provides ConnectRPC service registration, complete-mediation auth interceptors,
// OpenTelemetry instrumentation, structured ErrorDetail translation, and internal workload clients/servers.
package rpckit

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"go.opentelemetry.io/otel/trace"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

const (
	rpcCodePrefix     = "rpc."
	retryAfterBase    = 10
	retryAfterBitSize = 64
	millisPerSecond   = 1000
)

var envelopeKindsByName = map[string]apperr.Kind{
	apperr.KindInternal.String():          apperr.KindInternal,
	apperr.KindInvalidInput.String():      apperr.KindInvalidInput,
	apperr.KindUnauthenticated.String():   apperr.KindUnauthenticated,
	apperr.KindPermissionDenied.String():  apperr.KindPermissionDenied,
	apperr.KindNotFound.String():          apperr.KindNotFound,
	apperr.KindConflict.String():          apperr.KindConflict,
	apperr.KindPrecondition.String():      apperr.KindPrecondition,
	apperr.KindRateLimited.String():       apperr.KindRateLimited,
	apperr.KindResourceExhausted.String(): apperr.KindResourceExhausted,
	apperr.KindSoftLocked.String():        apperr.KindSoftLocked,
	apperr.KindDependency.String():        apperr.KindDependency,
	apperr.KindCanceled.String():          apperr.KindCanceled,
	apperr.KindTimeout.String():           apperr.KindTimeout,
}

// ServerConfig configures an optional internal ConnectRPC H2C listener and shared workload secret.
type ServerConfig struct {
	// Enabled controls whether the internal ConnectRPC H2C listener (:19090) is mounted and started.
	Enabled bool `json:"enabled,omitzero" doc:"Enable the internal ConnectRPC H2C listener (:19090); defaults to false in standalone OSS"`
	// HTTP configures the internal H2C HTTP server listener and timeouts.
	HTTP httpkit.ServerConfig `json:"http"`
	// SharedSecret holds the shared token required from internal callers.
	SharedSecret config.Secret `json:"shared_secret,omitzero"`
}

// DefaultServerConfig returns production-safe H2C ConnectRPC server defaults for addr (disabled by default).
func DefaultServerConfig(addr string) ServerConfig {
	return ServerConfig{
		Enabled: false,
		HTTP:    httpkit.DefaultServerConfig(addr),
	}
}

// ToConnectError translates *apperr.Error, *connect.Error, context signals, and unexpected Go errors into canonical
// *connect.Error values with full memoh.common.v1.ErrorDetail attached, recording telemetry without leaking internal causes.
func ToConnectError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if _, isPre := errors.AsType[*preInterceptorReceiveError](err); isPre {
		return err
	}
	markConnectErrorHandled(ctx)

	if ce, _ := firstConnectError(err); ce != nil && !ce.IsRemote() {
		return enrichConnectError(ctx, ce)
	}

	env := httpkit.ResolveAndRecordError(ctx, err)
	if env.RetryAfterSecondsHeader != "" {
		if info, ok := connect.CallInfoForServerContext(ctx); ok {
			info.ResponseHeader().Set(httpkit.HeaderRetryAfter, env.RetryAfterSecondsHeader)
		}
	}
	return httpkit.BuildConnectErrorFromEnvelope(env)
}

// Follow errors.As order. An application error owns the public response for
// its cause, but not for an independent sibling in an errors.Join tree.
func firstConnectError(err error) (*connect.Error, bool) {
	for ; err != nil; err = errors.Unwrap(err) {
		// Inspect only this node: searching its descendants here would skip
		// the application error that owns a nested Connect error.
		switch e := any(err).(type) {
		case *connect.Error:
			return e, true
		case *apperr.Error:
			if e == nil {
				return nil, false
			}
			_, found := errors.AsType[*connect.Error](e)
			return nil, found
		case interface{ Unwrap() []error }:
			for _, child := range e.Unwrap() {
				if ce, found := firstConnectError(child); found {
					return ce, true
				}
			}
		}
	}
	return nil, false
}

// ExtractErrorDetail extracts the first memoh.common.v1.ErrorDetail payload from err if err is a *connect.Error.
func ExtractErrorDetail(err error) (*commonv1.ErrorDetail, bool) {
	ce, _ := errors.AsType[*connect.Error](err)
	if ce == nil {
		return nil, false
	}
	ed, _ := findErrorDetail(ce.Details())
	return ed, ed != nil
}

func findErrorDetail(details []*connect.ErrorDetail) (*commonv1.ErrorDetail, int) {
	for i, detail := range details {
		msg, valErr := connectproto.UnmarshalErrorDetail(detail)
		if valErr != nil {
			continue
		}
		if ed, isED := msg.(*commonv1.ErrorDetail); isED {
			return ed, i
		}
	}
	return nil, -1
}

// Validate enforces internal RPC HTTP listener configuration invariants when enabled.
func (c ServerConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	return c.HTTP.Validate()
}

func enrichConnectError(ctx context.Context, ce *connect.Error) *connect.Error {
	env := apperr.Envelope{
		Kind:      kindFromConnectCode(ce.Code()),
		Message:   ce.Message(),
		RequestID: telemetry.RequestIDFromContext(ctx),
	}
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		env.TraceID = sc.TraceID().String()
	}
	if env.RequestID == "" {
		env.RequestID = httpkit.RequestMetaFromContext(ctx).RequestID
	}

	// An explicit detail owns its classification and retry policy. Only bare
	// errors derive those fields from the transport.
	details := ce.Details()
	ed, index := findErrorDetail(details)
	changed := false
	if ed == nil {
		env.Code = rpcCodePrefix + ce.Code().String()
		applyServerRetryAfterHeader(ctx, &env)
	} else {
		env.Kind = parseEnvelopeKind(ed.GetKind(), env.Kind)
		changed = backfillErrorDetail(ed, env.RequestID, env.TraceID, env.Kind)
		env.Code, env.HTTPStatus = ed.GetCode(), int(ed.GetHttpStatus())
		env.RequestID, env.TraceID = ed.GetRequestId(), ed.GetTraceId()
		env.Retryable = ed.GetRetryable()
	}
	if env.HTTPStatus <= 0 {
		env.HTTPStatus = env.Kind.HTTPStatus()
	}
	cause := ce.Unwrap()
	if env.Kind == apperr.KindInternal || (ed != nil && env.HTTPStatus >= http.StatusInternalServerError) {
		if cause == nil {
			cause = ce
		}
		env.InternalError = cause.Error()
	}
	if env.Kind == apperr.KindInternal {
		env.Message = sanitizedInternalMsg
	}
	httpkit.RecordErrorTelemetry(ctx, env, cause)

	switch {
	case ed == nil:
		ed = httpkit.ToCommonErrorDetail(env)
	case !changed && env.Message == ce.Message():
		return ce
	default:
		cause = ce.Unwrap()
	}
	return attachErrorDetail(ce, env.Message, cause, ed, details, index)
}

func attachErrorDetail(ce *connect.Error, message string, cause error, ed *commonv1.ErrorDetail, details []*connect.ErrorDetail, index int) *connect.Error {
	detail, err := connectproto.NewErrorDetail(ed)
	if err != nil {
		return ce
	}
	if index < 0 {
		if message == ce.Message() {
			return ce.WithDetail(detail)
		}
		details = append(details, detail)
	} else {
		details[index] = detail
	}
	result := connect.NewError(ce.Code(), message).WithCause(cause)
	for _, d := range details {
		result = result.WithDetail(d)
	}
	return result
}

func parseEnvelopeKind(raw string, fallback apperr.Kind) apperr.Kind {
	if kind, ok := envelopeKindsByName[strings.TrimSpace(raw)]; ok {
		return kind
	}
	return fallback
}

func backfillErrorDetail(ed *commonv1.ErrorDetail, reqID, traceID string, kind apperr.Kind) bool {
	mutated := false
	if ed.GetRequestId() == "" && reqID != "" {
		ed.RequestId = reqID
		mutated = true
	}
	if ed.GetTraceId() == "" && traceID != "" {
		ed.TraceId = traceID
		mutated = true
	}
	if ed.GetKind() == "" {
		ed.Kind = kind.String()
		mutated = true
	}
	if ed.GetHttpStatus() == 0 {
		ed.HttpStatus = int32(kind.HTTPStatus()) //nolint:gosec // G115: HTTP status codes are bounded in 100..599
		mutated = true
	}
	return mutated
}

func applyServerRetryAfterHeader(ctx context.Context, env *apperr.Envelope) {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return
	}
	rawRetry := strings.TrimSpace(info.ResponseHeader().Get(httpkit.HeaderRetryAfter))
	if rawRetry == "" {
		return
	}
	if secs, parseErr := strconv.ParseInt(rawRetry, retryAfterBase, retryAfterBitSize); parseErr == nil && secs > 0 {
		env.RetryAfterMs = secs * millisPerSecond
		env.RetryAfterSecondsHeader = rawRetry
		env.Retryable = true
	}
}

func kindFromConnectCode(code connect.Code) apperr.Kind {
	switch code {
	case connect.CodeInvalidArgument:
		return apperr.KindInvalidInput
	case connect.CodeUnauthenticated:
		return apperr.KindUnauthenticated
	case connect.CodePermissionDenied:
		return apperr.KindPermissionDenied
	case connect.CodeNotFound, connect.CodeUnimplemented:
		return apperr.KindNotFound
	case connect.CodeAlreadyExists:
		return apperr.KindConflict
	case connect.CodeFailedPrecondition:
		return apperr.KindPrecondition
	case connect.CodeResourceExhausted:
		return apperr.KindResourceExhausted
	case connect.CodeUnavailable:
		return apperr.KindDependency
	case connect.CodeCanceled:
		return apperr.KindCanceled
	case connect.CodeDeadlineExceeded:
		return apperr.KindTimeout
	default:
		return apperr.KindInternal
	}
}
