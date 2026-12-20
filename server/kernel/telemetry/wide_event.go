package telemetry

import (
	"context"
	"log/slog"
	"maps"
	"net/http"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	logFieldTraceID           = "trace_id"
	logFieldSpanID            = "span_id"
	logFieldRequestID         = "request_id"
	logFieldPlane             = "plane"
	logFieldActorID           = "actor_id"
	logFieldTenantID          = "tenant_id"
	logFieldCredentialKind    = "credential_kind" //nolint:gosec // G101: structured log attribute key name, not credential material.
	logFieldErrorCode         = "error_code"
	logFieldErrorKind         = "error_kind"
	logFieldHTTPStatus        = "http_status"
	logFieldDurationMs        = "duration_ms"
	logFieldErrorHTTPStatus   = "error_http_status"
	logFieldFlags             = "flags"
	logFieldKillSwitches      = "kill_switches"
	logFieldAdminTargetType   = "admin_target_type"
	logFieldAdminTargetID     = "admin_target_id"
	logFieldAdminTargetTenant = "admin_target_tenant_id"

	microsecondsPerMillisecond = 1000.0
	initialWideEventAttrsCap   = 8
)

// WideEvent accumulates request-scoped attributes, operational kill-switch checks, and feature flag evaluations for a single summary log.
type WideEvent struct {
	mu              sync.Mutex
	attrs           map[string]any
	flags           map[string]any
	killSwitches    map[string]bool
	rootSpan        trace.Span
	errorHTTPStatus int
	errorRecorded   bool
}

type wideEventKey struct{}

// NewWideEvent creates and attaches a WideEvent collector to ctx.
func NewWideEvent(ctx context.Context) (context.Context, *WideEvent) {
	we := &WideEvent{
		attrs:        make(map[string]any, initialWideEventAttrsCap),
		flags:        make(map[string]any),
		killSwitches: make(map[string]bool),
	}
	return context.WithValue(ctx, wideEventKey{}, we), we
}

// WideEventFromContext retrieves the active WideEvent from ctx if present.
func WideEventFromContext(ctx context.Context) *WideEvent {
	if ctx == nil {
		return nil
	}
	we, _ := ctx.Value(wideEventKey{}).(*WideEvent)
	return we
}

// SetRootSpan binds the active root server span so downstream auth/error hooks can annotate it and Emit can extract trace IDs.
func (w *WideEvent) SetRootSpan(span trace.Span) {
	if w == nil || span == nil {
		return
	}
	w.mu.Lock()
	w.rootSpan = span
	if sc := span.SpanContext(); sc.IsValid() {
		w.attrs[logFieldTraceID] = sc.TraceID().String()
		w.attrs[logFieldSpanID] = sc.SpanID().String()
	}
	w.mu.Unlock()
}

// StampSpanAttributes sets allowlisted correlation attributes on the bound rootSpan (if recording).
func (w *WideEvent) StampSpanAttributes(attrs ...attribute.KeyValue) {
	if w == nil || len(attrs) == 0 {
		return
	}
	w.mu.Lock()
	span := w.rootSpan
	w.mu.Unlock()
	if span != nil && span.IsRecording() {
		span.SetAttributes(attrs...)
	}
}

// SetAuth records verified principal metadata onto the WideEvent log and bound root OTel span.
func (w *WideEvent) SetAuth(plane, actorID, tenantID string) {
	if w == nil {
		return
	}
	spanAttrs := make([]attribute.KeyValue, 0, 3)
	w.mu.Lock()
	if plane != "" {
		w.attrs[logFieldPlane] = plane
		spanAttrs = append(spanAttrs, attribute.String(AttrAuthPlane, plane))
	}
	if actorID != "" {
		w.attrs[logFieldActorID] = actorID
		spanAttrs = append(spanAttrs, attribute.String(AttrActorID, actorID))
	}
	if tenantID != "" {
		w.attrs[logFieldTenantID] = tenantID
		spanAttrs = append(spanAttrs, attribute.String(AttrTenantID, tenantID))
	}
	span := w.rootSpan
	w.mu.Unlock()
	if span != nil && span.IsRecording() && len(spanAttrs) > 0 {
		span.SetAttributes(spanAttrs...)
	}
}

// SetCredentialKind records the authenticated credential kind (e.g. session, pat, tenant_api_key, staff_session) on the WideEvent.
func (w *WideEvent) SetCredentialKind(kind string) {
	if w == nil || kind == "" {
		return
	}
	w.mu.Lock()
	w.attrs[logFieldCredentialKind] = kind
	w.mu.Unlock()
}

// SetError records structured error metadata and elevates Emit log level for mid-stream ConnectRPC 5xx errors.
func (w *WideEvent) SetError(code, kind string, httpStatus int) {
	if w == nil {
		return
	}
	w.mu.Lock()
	if code != "" {
		w.attrs[logFieldErrorCode] = code
	}
	if kind != "" {
		w.attrs[logFieldErrorKind] = kind
	}
	if httpStatus > w.errorHTTPStatus {
		w.errorHTTPStatus = httpStatus
	}
	w.mu.Unlock()
}

// TryMarkErrorRecorded marks this request's error or panic as recorded for error tracking,
// returning true only for the first caller so wrapped interceptors never double-report.
func (w *WideEvent) TryMarkErrorRecorded() bool {
	if w == nil {
		return true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.errorRecorded {
		return false
	}
	w.errorRecorded = true
	return true
}

// Set records a safe scalar attribute on the current request's WideEvent.
func (w *WideEvent) Set(key string, val any) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.attrs[key] = val
}

// RecordAdminReadTarget attaches safe, non-PII target correlation attributes for staff-plane
// reads onto the active WideEvent (no-op when no WideEvent is bound to ctx).
func RecordAdminReadTarget(ctx context.Context, targetType, targetID, targetTenantID string) {
	we := WideEventFromContext(ctx)
	if we == nil {
		return
	}
	we.mu.Lock()
	defer we.mu.Unlock()
	if targetType != "" {
		we.attrs[logFieldAdminTargetType] = targetType
	}
	if targetID != "" {
		we.attrs[logFieldAdminTargetID] = targetID
	}
	if targetTenantID != "" {
		we.attrs[logFieldAdminTargetTenant] = targetTenantID
	}
}

// RecordFlag records a gradual release flag evaluation on the current request's WideEvent for A/B analysis.
func (w *WideEvent) RecordFlag(flagKey string, value any) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.flags[flagKey] = value
}

// RecordKillSwitch records an operational kill-switch check on the current request's WideEvent,
// keeping incident cutoffs distinct from A/B release flags.
func (w *WideEvent) RecordKillSwitch(key string, active bool) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.killSwitches[key] = active
}

// Snapshot returns copies of collected attributes and release flag evaluations.
func (w *WideEvent) Snapshot() (map[string]any, map[string]any) {
	if w == nil {
		return nil, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return maps.Clone(w.attrs), maps.Clone(w.flags)
}

// SnapshotKillSwitches returns a copy of collected operational kill-switch checks.
func (w *WideEvent) SnapshotKillSwitches() map[string]bool {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return maps.Clone(w.killSwitches)
}

// Emit writes the canonical request summary log line to logger, automatically including trace_id and span_id if active.
func (w *WideEvent) Emit(ctx context.Context, logger *slog.Logger, msg string, status int, dur time.Duration) {
	if logger == nil || w == nil {
		return
	}
	w.mu.Lock()
	attrs := maps.Clone(w.attrs)
	flags := maps.Clone(w.flags)
	killSwitches := maps.Clone(w.killSwitches)
	errHTTPStatus := w.errorHTTPStatus
	rootSpan := w.rootSpan
	w.mu.Unlock()

	logAttrs := make([]slog.Attr, 0, len(attrs)+6)
	logAttrs = append(logAttrs,
		slog.Int(logFieldHTTPStatus, status),
		slog.Float64(logFieldDurationMs, float64(dur.Microseconds())/microsecondsPerMillisecond),
	)
	if errHTTPStatus >= http.StatusBadRequest && status < http.StatusBadRequest {
		logAttrs = append(logAttrs, slog.Int(logFieldErrorHTTPStatus, errHTTPStatus))
	}

	logAttrs = appendWideEventCorrelationAttrs(ctx, rootSpan, attrs, logAttrs)
	for k, v := range attrs {
		logAttrs = append(logAttrs, slog.Any(k, v))
	}
	if len(flags) > 0 {
		logAttrs = append(logAttrs, slog.Any(logFieldFlags, flags))
	}
	if len(killSwitches) > 0 {
		logAttrs = append(logAttrs, slog.Any(logFieldKillSwitches, killSwitches))
	}
	lvl := slog.LevelInfo
	if max(status, errHTTPStatus) >= http.StatusInternalServerError {
		lvl = slog.LevelError
	}
	logger.LogAttrs(ctx, lvl, msg, logAttrs...) //nolint:sloglint // Emit forwards the caller's static wide-event name (e.g. "http_request", "river_job_executed").
}

func appendWideEventCorrelationAttrs(
	ctx context.Context,
	rootSpan trace.Span,
	attrs map[string]any,
	logAttrs []slog.Attr,
) []slog.Attr {
	var sc trace.SpanContext
	if rootSpan != nil {
		sc = rootSpan.SpanContext()
	}
	if !sc.IsValid() && ctx != nil {
		sc = trace.SpanFromContext(ctx).SpanContext()
	}
	if sc.IsValid() {
		if _, ok := attrs[logFieldTraceID]; !ok {
			logAttrs = append(logAttrs, slog.String(logFieldTraceID, sc.TraceID().String()))
		}
		if _, ok := attrs[logFieldSpanID]; !ok {
			logAttrs = append(logAttrs, slog.String(logFieldSpanID, sc.SpanID().String()))
		}
	}
	if _, ok := attrs[logFieldRequestID]; !ok {
		if reqID := RequestIDFromContext(ctx); reqID != "" {
			logAttrs = append(logAttrs, slog.String(logFieldRequestID, reqID))
		}
	}
	return logAttrs
}

func (w *WideEvent) spanContext() trace.SpanContext {
	if w == nil {
		return trace.SpanContext{}
	}
	w.mu.Lock()
	span := w.rootSpan
	w.mu.Unlock()
	if span == nil {
		return trace.SpanContext{}
	}
	return span.SpanContext()
}

func (w *WideEvent) logCorrelationAttrs() []slog.Attr {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	var out []slog.Attr
	for _, key := range [...]string{
		logFieldRequestID,
		logFieldPlane,
		logFieldActorID,
		logFieldTenantID,
		logFieldCredentialKind,
	} {
		if val, ok := w.attrs[key].(string); ok && val != "" {
			out = append(out, slog.String(key, val))
		}
	}
	return out
}
