package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

const (
	firstPartyModulePrefix = "github.com/felinics/memoh/v2"
	generatedPathSegment   = "/gen/"
	generatedPathSuffix    = "/gen"
	sqlcPathSegment        = "/sqlcgen/"
	sqlcPathSuffix         = "/sqlcgen"

	maxSentryFlushTimeout = 2 * time.Second
	maxCapturePCs         = 32
	panicCallerSkip       = 2
	errorCallerSkip       = 3

	mechanismPanic     = "memoh.panic"
	mechanismAppErr    = "memoh.apperr"
	mechanismRiver     = "memoh.river"
	mechanismFatal     = "memoh.fatal"
	defaultFingerprint = "{{ default }}"

	tagServiceName    = "service.name"
	tagAuthPlane      = "auth.plane"
	tagTenantID       = "tenant.id"
	tagRequestID      = "request.id"
	tagHTTPRoute      = "http.route"
	tagHTTPMethod     = "http.method"
	tagHTTPStatusCode = "http.status_code"
	tagAppErrCode     = "apperr.code"
	tagAppErrKind     = "apperr.kind"
	tagRiverQueue     = "river.queue"
	tagRiverJobKind   = "river.job_kind"
	tagRiverJobID     = "river.job_id"
	tagRiverAttempt   = "river.attempt"
	tagRiverWillRetry = "river.will_retry"
	tagTraceID        = "trace_id"
	tagComponent      = "component"

	redactedValue = "[REDACTED]"
)

var (
	defaultErrorTracker atomic.Pointer[errorReporterSlot]

	errTextURLPattern      = regexp.MustCompile(`https?://[^\s"'<>]+`)
	errTextRelQueryPattern = regexp.MustCompile(`(?:^|\s)(/[^\s"'<>?]+\?[^\s"'<>]+)`)
	errTextBearerPattern   = regexp.MustCompile(`(?i)Bearer\s+[^\s"'<>]+`)
	sensitiveFieldTerms    = []string{
		"password",
		"secret",
		"token",
		"cookie",
		"authorization",
		"email",
		"otp",
		"totp",
		"credential",
		"dsn",
		"api_key",
		"private_key",
	}
)

// ErrorFrameSummary is a transport-neutral stack frame recorded in ErrorEventSummary for tests.
type ErrorFrameSummary struct {
	// Module is the Go import path or package name of the frame.
	Module string
	// Function is the function name reported for the frame.
	Function string
	// InApp reports whether the frame matched a configured first-party module prefix.
	InApp bool
}

// ErrorEventSummary is a transport-neutral representation of a scrubbed error-tracking event for tests.
type ErrorEventSummary struct {
	// Level is the event severity level (e.g. "error" or "fatal").
	Level string
	// Message is the scrubbed event or primary exception message.
	Message string
	// Mechanism is the exception mechanism identifier (e.g. "memoh.panic", "memoh.apperr", "memoh.river").
	Mechanism string
	// Handled reports whether the error was handled (false for unhandled panics and fatal errors).
	Handled bool
	// TraceID is the correlated OpenTelemetry trace identifier when present.
	TraceID string
	// SpanID is the correlated OpenTelemetry span identifier when present.
	SpanID string
	// Tags contains safe non-PII event tags after BeforeSend scrubbing.
	Tags map[string]string
	// UserID contains the scrubbed principal UUID when authenticated.
	UserID string
	// Fingerprint contains the event grouping fingerprint.
	Fingerprint []string
	// Frames contains stacktrace frames ordered oldest to newest when an exception stacktrace is attached.
	Frames []ErrorFrameSummary
}

// ErrorSink receives scrubbed error-tracking events without performing network I/O (intended for tests).
type ErrorSink interface {
	// SendErrorEvent records a single post-BeforeSend error-tracking event summary.
	SendErrorEvent(summary ErrorEventSummary)
}

// ErrorReporter is a vendor-neutral backend error-tracking driver interface.
// The built-in Sentry driver implements ErrorReporter, and custom drivers may be injected via WithErrorReporter.
type ErrorReporter interface {
	// Enabled reports whether the error reporter is active and accepting events.
	Enabled() bool
	// CaptureRequestError reports a qualifying server-side request error.
	CaptureRequestError(ctx context.Context, report RequestErrorReport)
	// CapturePanic reports an unhandled recovered panic as a fatal event.
	CapturePanic(ctx context.Context, report PanicReport)
	// CaptureJobError reports a qualifying background job failure.
	CaptureJobError(ctx context.Context, report JobErrorReport)
	// CaptureJobPanic reports a recovered background job panic.
	CaptureJobPanic(ctx context.Context, report JobPanicReport)
	// CaptureFatalError reports a fatal startup or process termination error.
	CaptureFatalError(ctx context.Context, err error)
	// Flush blocks until buffered error events are delivered or timeout elapses.
	Flush(timeout time.Duration)
	// Close releases resources held by the error reporter.
	Close()
}

// RequestErrorReport carries request-scoped error metadata for CaptureRequestError.
type RequestErrorReport struct {
	// Code is the canonical machine-readable apperr code.
	Code string
	// Kind is the semantic apperr classification.
	Kind apperr.Kind
	// HTTPStatus is the mapped HTTP status code.
	HTTPStatus int
	// Message is the safe client-facing error message.
	Message string
	// InternalError is the server-side cause description when present.
	InternalError string
	// Cause is the underlying Go error value.
	Cause error
	// Route is the low-cardinality HTTP route or ConnectRPC procedure pattern.
	Route string
	// Method is the HTTP method if applicable.
	Method string
	// RequestID is the inbound request correlation identifier.
	RequestID string
	// Op is the Sentry trace context operation name (e.g. "http.server" or "rpc.server").
	Op string
	// URL is the raw request URL (scrubbed before sending).
	URL string
	// QueryString is the raw request query string (scrubbed before sending).
	QueryString string
}

// PanicReport carries recovered panic metadata for CapturePanic.
type PanicReport struct {
	// Panic is the recovered panic value.
	Panic any
	// PCs holds captured program counters at the panic site.
	PCs []uintptr
	// Op is the Sentry trace context operation name.
	Op string
	// Route is the low-cardinality HTTP route or ConnectRPC procedure pattern.
	Route string
	// Method is the HTTP method if applicable.
	Method string
	// RequestID is the inbound request correlation identifier.
	RequestID string
	// Component identifies a background component when outside a request.
	Component string
}

// JobErrorReport carries River background job failure metadata for CaptureJobError.
type JobErrorReport struct {
	// JobID is the River job row identifier.
	JobID int64
	// JobKind is the River job kind string.
	JobKind string
	// Queue is the River queue name.
	Queue string
	// Attempt is the current execution attempt number.
	Attempt int
	// MaxAttempts is the configured maximum attempts for the job.
	MaxAttempts int
	// WillRetry reports whether River will schedule another attempt.
	WillRetry bool
	// Err is the job failure error.
	Err error
	// RequestID is the originating req_ correlation identifier propagated via River metadata, when present.
	RequestID string
	// Tags holds optional non-PII diagnostic tags (such as events.consumer or events.type).
	Tags map[string]string
}

// JobPanicReport carries River background job panic metadata for CaptureJobPanic.
type JobPanicReport struct {
	// JobID is the River job row identifier.
	JobID int64
	// JobKind is the River job kind string.
	JobKind string
	// Queue is the River queue name.
	Queue string
	// Attempt is the current execution attempt number.
	Attempt int
	// MaxAttempts is the configured maximum attempts for the job.
	MaxAttempts int
	// Panic is the recovered panic value.
	Panic any
	// PCs holds captured program counters at the panic site before re-panicking.
	PCs []uintptr
	// RequestID is the originating req_ correlation identifier propagated via River metadata, when present.
	RequestID string
	// Tags holds optional non-PII diagnostic tags.
	Tags map[string]string
}

// DiagnosticTags is a concurrency-safe per-execution tag bag attached to a context so downstream
// components can propagate diagnostic metadata (such as event consumer tags) up to an enclosing boundary.
type DiagnosticTags struct {
	mu   sync.Mutex
	tags map[string]string
}

type (
	diagnosticTagsKey struct{}
	errorReporterSlot struct {
		reporter ErrorReporter
	}
	principalContext struct {
		plane    string
		actorID  string
		tenantID string
		reqID    string
		route    string
		method   string
	}
)

// WithErrorSink registers a pure-Go ErrorSink for testing error-tracking capture without network I/O
// and activates the error tracker even when SentryDSN and OTLPEndpoint are empty.
func WithErrorSink(sink ErrorSink) SetupOption {
	return func(o *setupOptions) {
		if sink != nil {
			o.errorSink = sink
		}
	}
}

// WithErrorReporter injects a custom vendor-neutral ErrorReporter driver instead of initializing the built-in Sentry adapter.
func WithErrorReporter(reporter ErrorReporter) SetupOption {
	return func(o *setupOptions) {
		if reporter != nil {
			o.errorReporter = reporter
		}
	}
}

// WithDiagnosticTags attaches a fresh DiagnosticTags bag to ctx and returns the derived context and bag.
func WithDiagnosticTags(ctx context.Context) (context.Context, *DiagnosticTags) {
	if ctx == nil {
		ctx = context.Background()
	}
	bag := &DiagnosticTags{tags: make(map[string]string)}
	return context.WithValue(ctx, diagnosticTagsKey{}, bag), bag
}

// SetDiagnosticTags merges non-empty key/value pairs into any DiagnosticTags bag bound to ctx.
func SetDiagnosticTags(ctx context.Context, tags map[string]string) {
	if ctx == nil || len(tags) == 0 {
		return
	}
	bag, ok := ctx.Value(diagnosticTagsKey{}).(*DiagnosticTags)
	if !ok || bag == nil {
		return
	}
	bag.mu.Lock()
	defer bag.mu.Unlock()
	for k, v := range tags {
		if k != "" && v != "" {
			bag.tags[k] = v
		}
	}
}

// Snapshot returns a cloned map of recorded diagnostic tags (nil if empty or nil receiver).
func (d *DiagnosticTags) Snapshot() map[string]string {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.tags) == 0 {
		return nil
	}
	return maps.Clone(d.tags)
}

// CaptureCallers captures up to 32 live program counters skipping skip frames.
func CaptureCallers(skip int) []uintptr {
	var pcs [maxCapturePCs]uintptr
	n := runtime.Callers(max(skip, 0)+1, pcs[:])
	if n == 0 {
		return nil
	}
	return slices.Clone(pcs[:n])
}

// CaptureRequestError reports a qualifying server-side request error to the active error reporter.
func CaptureRequestError(ctx context.Context, report RequestErrorReport) {
	slot := defaultErrorTracker.Load()
	if slot == nil || slot.reporter == nil || !slot.reporter.Enabled() {
		return
	}
	slot.reporter.CaptureRequestError(ctx, report)
}

// CapturePanic reports an unhandled recovered panic to the active error reporter as a fatal event.
func CapturePanic(ctx context.Context, report PanicReport) {
	slot := defaultErrorTracker.Load()
	if slot == nil || slot.reporter == nil || !slot.reporter.Enabled() {
		return
	}
	if isAbortHandlerPanic(report.Panic) {
		return
	}
	slot.reporter.CapturePanic(ctx, report)
}

// CaptureJobError reports a qualifying background job failure to the active error reporter.
func CaptureJobError(ctx context.Context, report JobErrorReport) {
	slot := defaultErrorTracker.Load()
	if slot == nil || slot.reporter == nil || !slot.reporter.Enabled() {
		return
	}
	if report.Err == nil || errors.Is(report.Err, context.Canceled) {
		return
	}
	slot.reporter.CaptureJobError(ctx, report)
}

// CaptureJobPanic reports a recovered background job panic to the active error reporter.
func CaptureJobPanic(ctx context.Context, report JobPanicReport) {
	slot := defaultErrorTracker.Load()
	if slot == nil || slot.reporter == nil || !slot.reporter.Enabled() {
		return
	}
	if isAbortHandlerPanic(report.Panic) {
		return
	}
	slot.reporter.CaptureJobPanic(ctx, report)
}

// RecoverGoroutine recovers a panic in a deferred background goroutine call, logs it with trace
// correlation, and reports a fatal unhandled panic event to the active error reporter.
func RecoverGoroutine(ctx context.Context, logger *slog.Logger, component string) {
	rec := recover()
	if rec == nil {
		return
	}
	if isAbortHandlerPanic(rec) {
		panic(rec)
	}
	pcs := CaptureCallers(panicCallerSkip)
	if logger != nil {
		logger.ErrorContext(ctx, "background_goroutine_panicked",
			slog.String(tagComponent, component),
			slog.Any("panic", rec),
		)
	}
	CapturePanic(ctx, PanicReport{
		Panic:     rec,
		PCs:       pcs,
		Op:        "goroutine.panic",
		Component: component,
	})
	if slot := defaultErrorTracker.Load(); slot != nil && slot.reporter != nil {
		slot.reporter.Flush(maxSentryFlushTimeout)
	}
}

func hasErrorTrackerConfig(cfg Config, sOpts setupOptions) bool {
	return sOpts.errorReporter != nil ||
		strings.TrimSpace(cfg.SentryDSN.ExposeSecret()) != "" ||
		sOpts.sentryTransport != nil ||
		sOpts.errorSink != nil
}

func initErrorReporter(cfg Config, sOpts setupOptions) (ErrorReporter, error) {
	if sOpts.errorReporter != nil {
		return sOpts.errorReporter, nil
	}
	return initErrorTracker(cfg, sOpts)
}

func shouldCaptureRequestError(report RequestErrorReport, captureDep bool) bool {
	if report.HTTPStatus < http.StatusInternalServerError {
		return false
	}
	if errors.Is(report.Cause, context.Canceled) ||
		errors.Is(report.Cause, context.DeadlineExceeded) ||
		errors.Is(report.Cause, http.ErrAbortHandler) {
		return false
	}
	switch report.Kind {
	case apperr.KindInternal:
		return true
	case apperr.KindDependency:
		return captureDep
	default:
		return false
	}
}

func isAbortHandlerPanic(v any) bool {
	err, ok := v.(error)
	return ok && errors.Is(err, http.ErrAbortHandler)
}

func extractSpanContext(ctx context.Context) trace.SpanContext {
	if we := WideEventFromContext(ctx); we != nil {
		if sc := we.spanContext(); sc.IsValid() {
			return sc
		}
	}
	if ctx != nil {
		return trace.SpanFromContext(ctx).SpanContext()
	}
	return trace.SpanContext{}
}

func extractPrincipalContext(ctx context.Context) principalContext {
	var p principalContext
	if ctx == nil {
		return p
	}
	if ac, ok := authctx.FromContext(ctx); ok {
		p.plane = string(ac.Plane)
		if ac.ActorID != uuid.Nil() {
			p.actorID = ac.ActorID.String()
		}
		if ac.TenantID != uuid.Nil() {
			p.tenantID = ac.TenantID.String()
		}
	}
	if we := WideEventFromContext(ctx); we != nil {
		attrs, _ := we.Snapshot()
		mergeWideEventPrincipal(&p, attrs)
	}
	return p
}

func mergeWideEventPrincipal(p *principalContext, attrs map[string]any) {
	if p.plane == "" {
		p.plane, _ = attrs[logFieldPlane].(string)
	}
	if p.actorID == "" {
		p.actorID, _ = attrs[logFieldActorID].(string)
	}
	if p.tenantID == "" {
		p.tenantID, _ = attrs[logFieldTenantID].(string)
	}
	p.reqID, _ = attrs["request_id"].(string)
	p.route, _ = attrs["http_route"].(string)
	p.method, _ = attrs["method"].(string)
}

func applyJobTags(
	tags map[string]string,
	jobID int64,
	jobKind, queue string,
	attempt int,
	willRetry bool,
	extra map[string]string,
) {
	if jobID > 0 {
		tags[tagRiverJobID] = strconv.FormatInt(jobID, 10)
	}
	if jobKind != "" {
		tags[tagRiverJobKind] = jobKind
	}
	if queue != "" {
		tags[tagRiverQueue] = queue
	}
	if attempt > 0 {
		tags[tagRiverAttempt] = strconv.Itoa(attempt)
	}
	if willRetry {
		tags[tagRiverWillRetry] = "true"
	}
	for k, v := range extra {
		if k != "" && v != "" && !isSensitiveKey(k) {
			tags[k] = v
		}
	}
}

func normalizeFirstPartyPrefixes(extra []string) []string {
	prefixes := make([]string, 0, 1+len(extra))
	prefixes = append(prefixes, firstPartyModulePrefix)
	for _, raw := range extra {
		normalized := strings.TrimRight(strings.TrimSpace(raw), "/")
		if normalized == "" || slices.Contains(prefixes, normalized) {
			continue
		}
		prefixes = append(prefixes, normalized)
	}
	return prefixes
}

func isFirstPartyPackage(module string, prefixes []string) bool {
	if !matchesModulePrefix(module, prefixes) {
		return false
	}
	return !isGeneratedPackage(module)
}

func matchesModulePrefix(module string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if prefix == "" {
			continue
		}
		if module == prefix || strings.HasPrefix(module, prefix+"/") {
			return true
		}
	}
	return false
}

func isGeneratedPackage(module string) bool {
	return strings.Contains(module, generatedPathSegment) ||
		strings.HasSuffix(module, generatedPathSuffix) ||
		strings.Contains(module, sqlcPathSegment) ||
		strings.HasSuffix(module, sqlcPathSuffix)
}

func panicToError(v any) error {
	if err, ok := v.(error); ok {
		return err
	}
	return fmt.Errorf("panic: %v", v)
}

func scrubErrorText(raw string, redactors []PathRedactor) string {
	if raw == "" {
		return ""
	}
	scrubbed := errTextURLPattern.ReplaceAllStringFunc(raw, func(match string) string {
		return scrubURLFull(match, redactors)
	})
	scrubbed = errTextRelQueryPattern.ReplaceAllStringFunc(scrubbed, func(match string) string {
		trimmed := strings.TrimLeft(match, " \t\r\n")
		prefix := match[:len(match)-len(trimmed)]
		return prefix + scrubURLFull(trimmed, redactors)
	})
	scrubbed = errTextBearerPattern.ReplaceAllString(scrubbed, "Bearer "+redactedValue)
	return scrubPathTokens(scrubbed, redactors)
}

func isSensitiveKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	for _, term := range sensitiveFieldTerms {
		if strings.Contains(lower, term) {
			return true
		}
	}
	return false
}
