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

	if ce, ok := errors.AsType[*connect.Error](err); ok && !ce.IsRemote() {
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

// ExtractErrorDetail extracts the first memoh.common.v1.ErrorDetail payload from err if err is a *connect.Error.
func ExtractErrorDetail(err error) (*commonv1.ErrorDetail, bool) {
	ce, ok := errors.AsType[*connect.Error](err)
	if !ok {
		return nil, false
	}
	for _, detail := range ce.Details() {
		msg, valErr := connectproto.UnmarshalErrorDetail(detail)
		if valErr != nil {
			continue
		}
		if ed, isED := msg.(*commonv1.ErrorDetail); isED {
			return ed, true
		}
	}
	return nil, false
}

// Validate enforces internal RPC HTTP listener configuration invariants when enabled.
func (c ServerConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	return c.HTTP.Validate()
}

func enrichConnectError(ctx context.Context, ce *connect.Error) *connect.Error {
	var traceID string
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		traceID = sc.TraceID().String()
	}
	reqID := telemetry.RequestIDFromContext(ctx)
	if reqID == "" {
		reqID = httpkit.RequestMetaFromContext(ctx).RequestID
	}

	fallbackKind := kindFromConnectCode(ce.Code())
	if existing, ok := ExtractErrorDetail(ce); ok {
		return enrichExistingConnectError(ctx, ce, existing, reqID, traceID, fallbackKind)
	}
	return enrichBareConnectError(ctx, ce, reqID, traceID, fallbackKind)
}

func enrichExistingConnectError(
	ctx context.Context,
	ce *connect.Error,
	existing *commonv1.ErrorDetail,
	reqID, traceID string,
	fallbackKind apperr.Kind,
) *connect.Error {
	kind := parseEnvelopeKind(existing.GetKind(), fallbackKind)
	mutated := backfillErrorDetail(existing, reqID, traceID, kind)
	httpStatus := int(existing.GetHttpStatus())
	if httpStatus <= 0 {
		httpStatus = kind.HTTPStatus()
	}
	cause := ce.Unwrap()
	safeMsg := ce.Message()
	var internalErr string
	if kind == apperr.KindInternal || httpStatus >= http.StatusInternalServerError {
		if cause == nil {
			cause = ce
		}
		internalErr = cause.Error()
		if kind == apperr.KindInternal {
			safeMsg = sanitizedInternalMsg
		}
	}
	httpkit.RecordErrorTelemetry(ctx, apperr.Envelope{
		Code:          existing.GetCode(),
		Kind:          kind,
		HTTPStatus:    httpStatus,
		Message:       safeMsg,
		InternalError: internalErr,
		Retryable:     existing.GetRetryable(),
		RequestID:     existing.GetRequestId(),
		TraceID:       existing.GetTraceId(),
	}, cause)
	if mutated || safeMsg != ce.Message() {
		return rebuildConnectErrorWithDetail(ce, safeMsg, ce.Unwrap(), existing)
	}
	return ce
}

func enrichBareConnectError(
	ctx context.Context,
	ce *connect.Error,
	reqID, traceID string,
	kind apperr.Kind,
) *connect.Error {
	code := rpcCodePrefix + ce.Code().String()
	safeMsg := ce.Message()
	cause := ce.Unwrap()
	var internalErr string
	if kind == apperr.KindInternal {
		if cause == nil {
			cause = ce
		}
		internalErr = cause.Error()
		safeMsg = sanitizedInternalMsg
	}
	env := apperr.Envelope{
		Code:          code,
		Kind:          kind,
		HTTPStatus:    kind.HTTPStatus(),
		Message:       safeMsg,
		InternalError: internalErr,
		RequestID:     reqID,
		TraceID:       traceID,
	}
	applyServerRetryAfterHeader(ctx, &env)
	httpkit.RecordErrorTelemetry(ctx, env, cause)
	ed := httpkit.ToCommonErrorDetail(env)
	if safeMsg != ce.Message() {
		return rebuildConnectErrorWithDetail(ce, safeMsg, cause, ed)
	}
	if detail, detailErr := connectproto.NewErrorDetail(ed); detailErr == nil {
		ce = ce.WithDetail(detail)
	}
	return ce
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

func rebuildConnectErrorWithDetail(ce *connect.Error, msg string, cause error, updated *commonv1.ErrorDetail) *connect.Error {
	newDetail, err := connectproto.NewErrorDetail(updated)
	if err != nil {
		return ce
	}
	rebuilt := connect.NewError(ce.Code(), msg)
	if cause != nil {
		rebuilt = rebuilt.WithCause(cause)
	}
	replaced := false
	for _, detail := range ce.Details() {
		if !replaced {
			if unmarshaled, uErr := connectproto.UnmarshalErrorDetail(detail); uErr == nil {
				if _, isED := unmarshaled.(*commonv1.ErrorDetail); isED {
					rebuilt = rebuilt.WithDetail(newDetail)
					replaced = true
					continue
				}
			}
		}
		rebuilt = rebuilt.WithDetail(detail)
	}
	if !replaced {
		rebuilt = rebuilt.WithDetail(newDetail)
	}
	return rebuilt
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
