package telemetry

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/getsentry/sentry-go"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
)

type (
	errorTracker struct {
		client             *sentry.Client
		serviceName        string
		environment        string
		release            string
		captureDep         bool
		customActive       bool
		firstPartyPrefixes []string
	}
	sinkTransport struct {
		sink ErrorSink
	}
)

func initErrorTracker(cfg Config, sOpts setupOptions) (*errorTracker, error) {
	dsn := strings.TrimSpace(cfg.SentryDSN.ExposeSecret())
	tr := sOpts.sentryTransport
	if tr == nil && sOpts.errorSink != nil {
		tr = &sinkTransport{sink: sOpts.errorSink}
	}

	env := resolveSentryEnvironment(cfg)
	release := strings.TrimSpace(cfg.SentryRelease)
	if release == "" {
		release = readVCSRevision()
	}

	pathRedactors := sanitizePathRedactors(sOpts.pathRedactors)
	clientOpts := sentry.ClientOptions{
		Dsn:              dsn,
		Environment:      env,
		Release:          release,
		SampleRate:       cfg.SentrySampleRate,
		ServerName:       strings.TrimSpace(cfg.InstanceID),
		AttachStacktrace: false,
		DataCollection: &sentry.DataCollection{
			UserInfo: sentry.Set(false),
			Cookies:  &sentry.KeyValueCollectionBehavior{Mode: sentry.CollectionOff},
			HTTPHeaders: &sentry.HeaderCollectionConfig{
				Request:  &sentry.KeyValueCollectionBehavior{Mode: sentry.CollectionOff},
				Response: &sentry.KeyValueCollectionBehavior{Mode: sentry.CollectionOff},
			},
			HTTPBodies:  []sentry.BodyType{},
			QueryParams: &sentry.KeyValueCollectionBehavior{Mode: sentry.CollectionOff},
		},
		BeforeSend: func(event *sentry.Event, hint *sentry.EventHint) *sentry.Event {
			return scrubSentryEvent(event, hint, pathRedactors)
		},
	}
	if tr != nil {
		clientOpts.Transport = tr
	} else {
		clientOpts.HTTPClient = httpclient.NewExternal(
			httpclient.DefaultTrustedConfig(),
			otelhttp.WithTracerProvider(tracenoop.NewTracerProvider()),
		)
	}

	client, err := sentry.NewClient(clientOpts)
	if err != nil {
		return nil, fmt.Errorf("telemetry: init sentry client: %w", err)
	}
	return &errorTracker{
		client:             client,
		serviceName:        strings.TrimSpace(cfg.ServiceName),
		environment:        env,
		release:            release,
		captureDep:         cfg.SentryCaptureDependencyErrors,
		customActive:       tr != nil,
		firstPartyPrefixes: normalizeFirstPartyPrefixes(sOpts.extraFirstPartyPrefixes),
	}, nil
}

func (t *errorTracker) Enabled() bool {
	return t != nil && t.client != nil && t.client.IsEnabled()
}

func (t *errorTracker) Flush(timeout time.Duration) {
	if t == nil || t.client == nil || timeout <= 0 {
		return
	}
	_ = t.client.Flush(timeout)
}

func (t *errorTracker) Close() {
	if t == nil || t.client == nil {
		return
	}
	t.client.Close()
}

func (t *errorTracker) CaptureFatalError(ctx context.Context, err error) {
	if !t.Enabled() || err == nil || errors.Is(err, context.Canceled) {
		return
	}
	ev := t.newBaseEvent(ctx, "process.fatal", "")
	ev.Level = sentry.LevelFatal
	code := apperr.CodeInternalError
	if ae, ok := errors.AsType[*apperr.Error](err); ok && strings.TrimSpace(ae.Code) != "" {
		code = ae.Code
		ev.Tags[tagAppErrCode] = ae.Code
		ev.Tags[tagAppErrKind] = ae.Kind.String()
	}
	ev.Fingerprint = []string{defaultFingerprint, code}
	attachException(ev, err, "", mechanismFatal, false, CaptureCallers(errorCallerSkip), t.firstPartyPrefixes)
	t.client.CaptureEvent(ev, nil, nil)
}

func (t *errorTracker) CaptureRequestError(ctx context.Context, report RequestErrorReport) {
	if !t.Enabled() || !shouldCaptureRequestError(report, t.captureDep) {
		return
	}
	op := report.Op
	if op == "" {
		op = "http.server"
	}
	ev := t.newBaseEvent(ctx, op, report.Route)
	ev.Level = sentry.LevelError

	code := strings.TrimSpace(report.Code)
	if code == "" {
		code = apperr.CodeInternalError
	}
	ev.Tags[tagAppErrCode] = code
	ev.Tags[tagAppErrKind] = report.Kind.String()
	if report.Route != "" {
		ev.Tags[tagHTTPRoute] = report.Route
	}
	if report.Method != "" {
		ev.Tags[tagHTTPMethod] = report.Method
	}
	if report.HTTPStatus > 0 {
		ev.Tags[tagHTTPStatusCode] = strconv.Itoa(report.HTTPStatus)
	}
	if report.RequestID != "" {
		ev.Tags[tagRequestID] = report.RequestID
	}
	if report.URL != "" || report.QueryString != "" || report.Method != "" {
		ev.Request = &sentry.Request{
			Method:      report.Method,
			URL:         report.URL,
			QueryString: report.QueryString,
		}
	}
	ev.Fingerprint = []string{defaultFingerprint, code}

	cause := report.Cause
	if cause == nil && report.InternalError != "" {
		cause = errors.New(report.InternalError)
	}
	attachException(ev, cause, report.InternalError, mechanismAppErr, true, CaptureCallers(errorCallerSkip), t.firstPartyPrefixes)
	t.client.CaptureEvent(ev, nil, nil)
}

func (t *errorTracker) CapturePanic(ctx context.Context, report PanicReport) {
	if !t.Enabled() || isAbortHandlerPanic(report.Panic) {
		return
	}
	op := report.Op
	if op == "" {
		op = "http.server"
	}
	ev := t.newBaseEvent(ctx, op, report.Route)
	ev.Level = sentry.LevelFatal
	ev.Fingerprint = []string{defaultFingerprint}

	if report.Route != "" {
		ev.Tags[tagHTTPRoute] = report.Route
	}
	if report.Method != "" {
		ev.Tags[tagHTTPMethod] = report.Method
	}
	if report.RequestID != "" {
		ev.Tags[tagRequestID] = report.RequestID
	}
	if report.Component != "" {
		ev.Tags[tagComponent] = report.Component
	}
	ev.Tags[tagAppErrCode] = apperr.CodeInternalError
	ev.Tags[tagAppErrKind] = apperr.KindInternal.String()

	panicErr := panicToError(report.Panic)
	pcs := report.PCs
	if len(pcs) == 0 {
		pcs = CaptureCallers(panicCallerSkip)
	}
	attachException(ev, panicErr, panicErr.Error(), mechanismPanic, false, pcs, t.firstPartyPrefixes)
	t.client.CaptureEvent(ev, nil, nil)
}

func (t *errorTracker) CaptureJobError(ctx context.Context, report JobErrorReport) {
	if !t.Enabled() || report.Err == nil || errors.Is(report.Err, context.Canceled) {
		return
	}
	ev := t.newBaseEvent(ctx, "queue.process", report.JobKind)
	ev.Level = sentry.LevelError

	code := apperr.CodeInternalError
	kind := apperr.KindInternal
	if ae, ok := errors.AsType[*apperr.Error](report.Err); ok {
		if strings.TrimSpace(ae.Code) != "" {
			code = ae.Code
		}
		kind = ae.Kind
	}

	ev.Tags[tagAppErrCode] = code
	ev.Tags[tagAppErrKind] = kind.String()
	if report.RequestID != "" {
		ev.Tags[tagRequestID] = report.RequestID
	}
	applyJobTags(ev.Tags, report.JobID, report.JobKind, report.Queue, report.Attempt, report.WillRetry, report.Tags)
	ev.Fingerprint = []string{defaultFingerprint, report.JobKind, code}
	attachException(ev, report.Err, "", mechanismRiver, true, CaptureCallers(errorCallerSkip), t.firstPartyPrefixes)
	t.client.CaptureEvent(ev, nil, nil)
}

func (t *errorTracker) CaptureJobPanic(ctx context.Context, report JobPanicReport) {
	if !t.Enabled() || isAbortHandlerPanic(report.Panic) {
		return
	}
	ev := t.newBaseEvent(ctx, "queue.process", report.JobKind)
	ev.Level = sentry.LevelFatal
	ev.Fingerprint = []string{defaultFingerprint}
	ev.Tags[tagAppErrCode] = apperr.CodeInternalError
	ev.Tags[tagAppErrKind] = apperr.KindInternal.String()
	if report.RequestID != "" {
		ev.Tags[tagRequestID] = report.RequestID
	}
	applyJobTags(ev.Tags, report.JobID, report.JobKind, report.Queue, report.Attempt, false, report.Tags)

	panicErr := panicToError(report.Panic)
	pcs := report.PCs
	if len(pcs) == 0 {
		pcs = CaptureCallers(panicCallerSkip)
	}
	attachException(ev, panicErr, panicErr.Error(), mechanismPanic, false, pcs, t.firstPartyPrefixes)
	t.client.CaptureEvent(ev, nil, nil)
}

func (t *errorTracker) newBaseEvent(ctx context.Context, op, desc string) *sentry.Event {
	ev := sentry.NewEvent()
	ev.Platform = "go"
	ev.Environment = t.environment
	ev.Release = t.release
	if t.serviceName != "" {
		ev.Tags[tagServiceName] = t.serviceName
	}

	sc := extractSpanContext(ctx)
	if sc.IsValid() {
		ev.Contexts["trace"] = sentry.TraceContext{
			TraceID:     sentry.TraceID(sc.TraceID()),
			SpanID:      sentry.SpanID(sc.SpanID()),
			Op:          op,
			Description: desc,
		}.Map()
		ev.Tags[tagTraceID] = sc.TraceID().String()
	}

	if reqID := RequestIDFromContext(ctx); reqID != "" {
		ev.Tags[tagRequestID] = reqID
	}
	attachPrincipalContext(ctx, ev)
	return ev
}

func (s *sinkTransport) Flush(time.Duration) bool              { return true }
func (s *sinkTransport) FlushWithContext(context.Context) bool { return true }
func (s *sinkTransport) Configure(sentry.ClientOptions)        {}
func (s *sinkTransport) Close()                                {}
func (s *sinkTransport) SendEvent(ev *sentry.Event)            { s.sink.SendErrorEvent(summarizeEvent(ev)) }

func resolveSentryEnvironment(cfg Config) string {
	if env := strings.TrimSpace(cfg.SentryEnvironment); env != "" {
		return env
	}
	if env := strings.TrimSpace(cfg.Environment); env != "" {
		return env
	}
	return strings.TrimSpace(os.Getenv(envOTELDeploymentEnvironment))
}

func attachPrincipalContext(ctx context.Context, ev *sentry.Event) {
	p := extractPrincipalContext(ctx)
	if p.plane != "" {
		ev.Tags[tagAuthPlane] = p.plane
	}
	if p.tenantID != "" {
		ev.Tags[tagTenantID] = p.tenantID
	}
	if p.actorID != "" {
		ev.User = sentry.User{ID: p.actorID}
	}
	if p.reqID != "" {
		ev.Tags[tagRequestID] = p.reqID
	}
	if p.route != "" {
		ev.Tags[tagHTTPRoute] = p.route
	}
	if p.method != "" {
		ev.Tags[tagHTTPMethod] = p.method
	}
}

func attachException(
	ev *sentry.Event,
	err error,
	overrideValue string,
	mechType string,
	handled bool,
	fallbackPCs []uintptr,
	firstPartyPrefixes []string,
) {
	exType, exValue, pcs := resolveExceptionDetails(ev, err, overrideValue, mechType, fallbackPCs)
	ev.Message = exValue
	ev.Exception = []sentry.Exception{{
		Type:  exType,
		Value: exValue,
		Mechanism: &sentry.Mechanism{
			Type:    mechType,
			Handled: new(handled),
		},
		Stacktrace: buildSentryStacktrace(pcs, firstPartyPrefixes),
	}}
}

func resolveExceptionDetails(
	ev *sentry.Event,
	err error,
	overrideValue string,
	mechType string,
	fallbackPCs []uintptr,
) (string, string, []uintptr) {
	if err == nil {
		exValue := overrideValue
		if exValue == "" {
			exValue = mechType
		}
		return mechType, exValue, fallbackPCs
	}

	ae, isAppErr := errors.AsType[*apperr.Error](err)
	if !isAppErr {
		exValue := overrideValue
		if exValue == "" {
			exValue = err.Error()
		}
		return fmt.Sprintf("%T", err), exValue, fallbackPCs
	}

	pcs := fallbackPCs
	if originPCs := ae.OriginPCs(); len(originPCs) > 0 {
		pcs = originPCs
	}
	attachSafeAppErrFields(ev, ae.Fields)
	if ae.Unwrap() != nil {
		exValue := overrideValue
		if exValue == "" {
			exValue = ae.Unwrap().Error()
		}
		return fmt.Sprintf("%T", ae.Unwrap()), exValue, pcs
	}
	exValue := overrideValue
	if exValue == "" {
		exValue = ae.Error()
	}
	return ae.Code, exValue, pcs
}

func attachSafeAppErrFields(ev *sentry.Event, fields map[string]any) {
	if len(fields) == 0 {
		return
	}
	safe := make(map[string]any, len(fields))
	for k, v := range fields {
		if isSensitiveKey(k) {
			safe[k] = redactedValue
			continue
		}
		safe[k] = v
	}
	ev.Contexts["apperr_fields"] = safe
}

func buildSentryStacktrace(pcs []uintptr, firstPartyPrefixes []string) *sentry.Stacktrace {
	if len(pcs) == 0 {
		return nil
	}
	cf := runtime.CallersFrames(pcs)
	frames := make([]sentry.Frame, 0, len(pcs))
	for {
		rf, more := cf.Next()
		if rf.Function != "" || rf.File != "" {
			sf := sentry.NewFrame(rf)
			sf.Filename = rf.File
			sf.AbsPath = rf.File
			sf.Lineno = rf.Line
			sf.InApp = isFirstPartyPackage(sf.Module, firstPartyPrefixes)
			frames = append(frames, sf)
		}
		if !more {
			break
		}
	}
	if len(frames) == 0 {
		return nil
	}
	// Sentry expects frames ordered oldest -> newest (origin callsite at frames[len-1]).
	slices.Reverse(frames)
	frames = trimGoPanicFrames(frames)
	if len(frames) == 0 {
		return nil
	}
	return &sentry.Stacktrace{Frames: frames}
}

func trimGoPanicFrames(frames []sentry.Frame) []sentry.Frame {
	for i, f := range slices.Backward(frames) {
		if f.Module == "runtime" && f.Function == "gopanic" {
			trimmed := frames[:i]
			for len(trimmed) > 0 && trimmed[len(trimmed)-1].Module == "runtime" {
				trimmed = trimmed[:len(trimmed)-1]
			}
			return trimmed
		}
	}
	return frames
}

func scrubSentryEvent(event *sentry.Event, _ *sentry.EventHint, redactors []PathRedactor) *sentry.Event {
	if event == nil {
		return nil
	}
	event.User.Email = ""
	event.User.IPAddress = ""
	event.User.Username = ""
	event.User.Name = ""
	event.User.Data = nil

	if event.Request != nil {
		event.Request.Cookies = ""
		event.Request.Data = ""
		event.Request.Env = nil
		event.Request.Headers = nil
		event.Request.URL = scrubURLFull(event.Request.URL, redactors)
		event.Request.QueryString = scrubURLQuery(event.Request.QueryString)
	}

	event.Message = scrubErrorText(event.Message, redactors)
	for i := range event.Exception {
		event.Exception[i].Value = scrubErrorText(event.Exception[i].Value, redactors)
	}
	for k, v := range event.Tags {
		if isSensitiveKey(k) {
			event.Tags[k] = redactedValue
		} else if v != "" {
			event.Tags[k] = scrubErrorText(v, redactors)
		}
	}
	if fields, ok := event.Contexts["apperr_fields"]; ok {
		for k, v := range fields {
			if isSensitiveKey(k) {
				fields[k] = redactedValue
			} else if str, isStr := v.(string); isStr {
				fields[k] = scrubErrorText(str, redactors)
			}
		}
	}
	return event
}

func summarizeEvent(ev *sentry.Event) ErrorEventSummary {
	if ev == nil {
		return ErrorEventSummary{}
	}
	summary := ErrorEventSummary{
		Level:       string(ev.Level),
		Message:     ev.Message,
		Tags:        maps.Clone(ev.Tags),
		UserID:      ev.User.ID,
		Fingerprint: slices.Clone(ev.Fingerprint),
	}
	if len(ev.Exception) > 0 {
		applyExceptionSummary(&summary, ev.Exception[len(ev.Exception)-1])
	}
	if tc, ok := ev.Contexts["trace"]; ok {
		switch v := tc["trace_id"].(type) {
		case sentry.TraceID:
			summary.TraceID = v.String()
		case string:
			summary.TraceID = v
		}
		switch v := tc["span_id"].(type) {
		case sentry.SpanID:
			summary.SpanID = v.String()
		case string:
			summary.SpanID = v
		}
	}
	return summary
}

func applyExceptionSummary(summary *ErrorEventSummary, ex sentry.Exception) {
	if ex.Value != "" {
		summary.Message = ex.Value
	}
	if ex.Mechanism != nil {
		summary.Mechanism = ex.Mechanism.Type
		if ex.Mechanism.Handled != nil {
			summary.Handled = *ex.Mechanism.Handled
		}
	}
	if ex.Stacktrace == nil || len(ex.Stacktrace.Frames) == 0 {
		return
	}
	frames := make([]ErrorFrameSummary, len(ex.Stacktrace.Frames))
	for i, f := range ex.Stacktrace.Frames {
		frames[i] = ErrorFrameSummary{
			Module:   f.Module,
			Function: f.Function,
			InApp:    f.InApp,
		}
	}
	summary.Frames = frames
}
