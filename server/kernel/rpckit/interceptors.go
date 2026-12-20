package rpckit

import (
	"context"
	"crypto/subtle"
	"strings"

	"connectrpc.com/connect/v2"
	"connectrpc.com/otelconnect"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

const (
	internalTokenHeader       = "X-Memoh-Internal-Token"
	planeInternal             = "internal"
	credentialInternalToken   = "internal_token"
	codeUnannotatedProcedure  = "rpc.unannotated_procedure"
	codeInvalidInternalPolicy = "rpc.invalid_internal_policy"
	codeInvalidCustomerPolicy = "rpc.invalid_customer_policy"
	codeUnsupportedPlane      = "rpc.unsupported_plane"
	codeDeadlineRequired      = "rpc.deadline_required"
)

type (
	internalVerifiedKey   struct{}
	preservedSpanKey      struct{}
	authRegistrarProbeKey struct{}
	authRegistrarProbe    struct {
		reg *ServiceRegistrar
	}
)

// CaptchaVerifier validates a captcha challenge token for an annotated customer-plane unary RPC action.
type CaptchaVerifier interface {
	// VerifyRequest verifies token with provider for action using client network metadata.
	VerifyRequest(ctx context.Context, provider, token, action, clientIP, hostname string) error
}

// NewAuthInterceptor returns a Connect ServerInterceptor enforcing complete-mediation 4-axis
// memoh.common.v1.service_auth / memoh.common.v1.method_auth rules, protobuf string hygiene,
// and apperr -> ConnectError + memoh.common.v1.ErrorDetail translation across Unary and Streaming RPCs.
func NewAuthInterceptor(reg *ServiceRegistrar) connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			if probe, ok := ctx.Value(authRegistrarProbeKey{}).(*authRegistrarProbe); ok && probe != nil {
				probe.reg = reg
				return nil
			}
			if err := authorizeProcedure(ctx, reg, spec.Procedure); err != nil {
				return err
			}
			wrapped := &hygieneServerStream{
				ServerStream: stream,
				ctx:          ctx,
				spec:         spec,
			}
			if err := next(ctx, spec, wrapped); err != nil {
				return ToConnectError(ctx, err)
			}
			return nil
		}
	}
}

// NewCaptchaInterceptor returns a Connect ServerInterceptor enforcing optional memoh.common.v1.captcha
// rules declared on non-machine customer-plane unary procedures registered on reg.
func NewCaptchaInterceptor(reg *ServiceRegistrar, verifier CaptchaVerifier) connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			if reg == nil || verifier == nil {
				return next(ctx, spec, stream)
			}
			rule, ok := reg.RuleForProcedure(spec.Procedure)
			if !ok || rule.CaptchaAction == "" {
				return next(ctx, spec, stream)
			}
			var provider, token string
			if info, hasInfo := connect.CallInfoForServerContext(ctx); hasInfo {
				hdr := info.RequestHeader()
				provider = strings.TrimSpace(hdr.Get(httpkit.HeaderCaptchaProvider))
				token = strings.TrimSpace(hdr.Get(httpkit.HeaderCaptchaToken))
			}
			meta := httpkit.RequestMetaFromContext(ctx)
			if err := verifier.VerifyRequest(ctx, provider, token, rule.CaptchaAction, meta.ClientIP, meta.Host); err != nil {
				return ToConnectError(ctx, err)
			}
			return next(ctx, spec, stream)
		}
	}
}

// NewOTelInterceptor constructs an OpenTelemetry ConnectRPC server interceptor for tracing and metrics.
// Set trustRemote=true ONLY on trusted internal listeners (:19090); leave false on internet-facing servers.
func NewOTelInterceptor(trustRemote bool, opts ...otelconnect.Option) (connect.ServerInterceptor, error) {
	allOpts := make([]otelconnect.Option, 0, len(opts)+1)
	if trustRemote {
		allOpts = append(allOpts, otelconnect.WithTrustRemote())
	}
	allOpts = append(allOpts, opts...)
	inner, err := otelconnect.NewServerInterceptor(allOpts...)
	if err != nil {
		return nil, err
	}
	return wrapOTelServerInterceptor(inner), nil
}

// NewMetricsOnlyOTelInterceptor constructs a ConnectRPC metrics-only OpenTelemetry server interceptor
// initialized with otelconnect.WithoutTracing() while preserving any active recording trace.Span
// from the upstream edge HTTP handler so downstream apperr attributes and span events are never lost.
func NewMetricsOnlyOTelInterceptor(opts ...otelconnect.Option) (connect.ServerInterceptor, error) {
	allOpts := make([]otelconnect.Option, 0, len(opts)+1)
	allOpts = append(allOpts, opts...)
	allOpts = append(allOpts, otelconnect.WithoutTracing())
	inner, err := otelconnect.NewServerInterceptor(allOpts...)
	if err != nil {
		return nil, err
	}
	return wrapPreserveRecordingSpan(inner), nil
}

// NewInternalServerInterceptor enforces explicit deadlines, constant-time X-Memoh-Internal-Token verification,
// and structured apperr translation across BOTH Unary and Streaming internal RPCs.
func NewInternalServerInterceptor(sharedSecret config.Secret) connect.ServerInterceptor {
	expected := []byte(sharedSecret.ExposeSecret())
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			verifiedCtx, err := verifyInternalCall(ctx, expected)
			if err != nil {
				return err
			}
			if callErr := next(verifiedCtx, spec, stream); callErr != nil {
				return ToConnectError(verifiedCtx, callErr)
			}
			return nil
		}
	}
}

func withInternalVerified(ctx context.Context) context.Context {
	return context.WithValue(ctx, internalVerifiedKey{}, true)
}

func isInternalVerified(ctx context.Context) bool {
	ok, _ := ctx.Value(internalVerifiedKey{}).(bool)
	return ok
}

func authorizeProcedure(ctx context.Context, reg *ServiceRegistrar, procedure string) error {
	rule, ok := reg.RuleForProcedure(procedure)
	if !ok || !isValidServicePlane(rule.Plane) || rule.Auth == commonv1.AuthRequirement_AUTH_REQUIREMENT_UNSPECIFIED {
		return ToConnectError(ctx, apperr.New(apperr.KindPermissionDenied, codeUnannotatedProcedure, "procedure missing authorization policy"))
	}

	recordProcedureTelemetry(ctx, procedure, rule.Plane)

	switch rule.Plane {
	case commonv1.Plane_PLANE_INTERNAL:
		if rule.Auth != commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED {
			return ToConnectError(ctx, apperr.New(apperr.KindPermissionDenied, codeInvalidInternalPolicy, "internal procedure requires authentication"))
		}
		return authorizeInternalProcedure(ctx)
	case commonv1.Plane_PLANE_STAFF:
		return authorizeStaffProcedure(ctx, rule)
	case commonv1.Plane_PLANE_CUSTOMER:
		return authorizeCustomerProcedure(ctx, rule)
	case commonv1.Plane_PLANE_UNSPECIFIED:
		return ToConnectError(ctx, apperr.New(apperr.KindPermissionDenied, codeUnannotatedProcedure, "procedure missing authorization policy"))
	default:
		return ToConnectError(ctx, apperr.New(apperr.KindPermissionDenied, codeUnsupportedPlane, "unsupported authorization plane"))
	}
}

func recordProcedureTelemetry(ctx context.Context, procedure string, plane commonv1.Plane) {
	httpkit.RecordRoute(ctx, "", procedure)
	if we := telemetry.WideEventFromContext(ctx); we != nil {
		we.Set("rpc_procedure", procedure)
		we.Set("rpc_plane", plane.String())
	}
	if plane == commonv1.Plane_PLANE_INTERNAL {
		bindInternalSpanTelemetry(ctx)
	}
}

func bindInternalSpanTelemetry(ctx context.Context) {
	span := trace.SpanFromContext(ctx)
	sc := span.SpanContext()
	if sc.IsValid() {
		if we := telemetry.WideEventFromContext(ctx); we != nil {
			we.SetRootSpan(span)
		}
		if info, ok := connect.CallInfoForServerContext(ctx); ok {
			info.ResponseHeader().Set(httpkit.HeaderTraceID, sc.TraceID().String())
		}
	}
	if !span.IsRecording() {
		return
	}
	attrs := []attribute.KeyValue{attribute.String(telemetry.AttrAuthPlane, planeInternal)}
	meta := httpkit.RequestMetaFromContext(ctx)
	reqID := telemetry.RequestIDFromContext(ctx)
	if reqID == "" {
		reqID = meta.RequestID
	}
	if reqID != "" {
		attrs = append(attrs, attribute.String(telemetry.AttrRequestID, reqID))
	}
	if meta.UpstreamRequestID != "" {
		attrs = append(attrs, attribute.String(telemetry.AttrUpstreamRequestID, meta.UpstreamRequestID))
	}
	span.SetAttributes(attrs...)
}

func authorizeCustomerProcedure(ctx context.Context, rule MethodRule) error {
	if rule.Auth == commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC {
		return nil
	}
	if rule.Auth != commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED {
		return ToConnectError(ctx, apperr.New(apperr.KindPermissionDenied, codeUnannotatedProcedure, "procedure missing authorization policy"))
	}
	switch rule.Scope {
	case commonv1.AuthScope_AUTH_SCOPE_ACCOUNT:
		if err := authctx.AuthorizeAccount(ctx, rule.AllowMachine, rule.Permission); err != nil {
			return ToConnectError(ctx, err)
		}
		return nil
	case commonv1.AuthScope_AUTH_SCOPE_TENANT:
		if err := authctx.AuthorizeTenant(ctx, rule.AllowMachine, rule.Permission); err != nil {
			return ToConnectError(ctx, err)
		}
		return nil
	case commonv1.AuthScope_AUTH_SCOPE_UNSPECIFIED:
		return ToConnectError(ctx, apperr.New(apperr.KindPermissionDenied, codeInvalidCustomerPolicy, "customer procedure requires explicit auth scope"))
	default:
		return ToConnectError(ctx, apperr.New(apperr.KindPermissionDenied, codeInvalidCustomerPolicy, "unsupported customer auth scope"))
	}
}

func authorizeStaffProcedure(ctx context.Context, rule MethodRule) error {
	if rule.Auth == commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC {
		return nil
	}
	if rule.Auth != commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED {
		return ToConnectError(ctx, apperr.New(apperr.KindPermissionDenied, codeUnannotatedProcedure, "procedure missing authorization policy"))
	}
	if err := authctx.AuthorizeStaff(ctx, rule.Permission); err != nil {
		return ToConnectError(ctx, err)
	}
	return nil
}

func authorizeInternalProcedure(ctx context.Context) error {
	if isInternalVerified(ctx) {
		return nil
	}
	return ToConnectError(ctx, apperr.New(apperr.KindPermissionDenied, authctx.CodeInternalOnly, "internal workload identity required"))
}

func verifyInternalCall(ctx context.Context, expected []byte) (context.Context, error) {
	bindInternalSpanTelemetry(ctx)
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		return ctx, ToConnectError(ctx, apperr.FieldError(codeDeadlineRequired, "explicit deadline required on internal RPC", "grpc.deadline", apperr.ViolationRequired, "explicit deadline is required on internal RPC"))
	}
	if len(expected) == 0 {
		return ctx, ToConnectError(ctx, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidInternalToken, "internal workload secret is not configured"))
	}
	var token string
	if info, ok := connect.CallInfoForServerContext(ctx); ok {
		token = info.RequestHeader().Get(internalTokenHeader)
	}
	if subtle.ConstantTimeCompare([]byte(token), expected) != 1 {
		return ctx, ToConnectError(ctx, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidInternalToken, "invalid internal workload token"))
	}
	if we := telemetry.WideEventFromContext(ctx); we != nil {
		we.SetAuth(planeInternal, "", "")
		we.SetCredentialKind(credentialInternalToken)
	}
	return withInternalVerified(ctx), nil
}

func wrapOTelServerInterceptor(inner connect.ServerInterceptor) connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return inner(next)
	}
}

func wrapPreserveRecordingSpan(inner connect.ServerInterceptor) connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		wrapped := inner(func(innerCtx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			return next(restorePreservedSpan(innerCtx), spec, stream)
		})
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			return wrapped(stashRecordingSpan(ctx), spec, stream)
		}
	}
}

func stashRecordingSpan(ctx context.Context) context.Context {
	if parentSpan := trace.SpanFromContext(ctx); parentSpan.SpanContext().IsValid() {
		return context.WithValue(ctx, preservedSpanKey{}, parentSpan)
	}
	return ctx
}

func restorePreservedSpan(ctx context.Context) context.Context {
	cur := trace.SpanFromContext(ctx)
	if cur.IsRecording() {
		return ctx
	}
	parentSpan, ok := ctx.Value(preservedSpanKey{}).(trace.Span)
	if !ok || parentSpan == nil || !parentSpan.SpanContext().IsValid() {
		return ctx
	}
	if parentSpan.IsRecording() || !cur.SpanContext().IsValid() {
		return trace.ContextWithSpan(ctx, parentSpan)
	}
	return ctx
}
