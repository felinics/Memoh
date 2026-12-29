package jobs

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

const (
	jobsInstrumentationName        = "github.com/felinics/memoh/v2/server/kernel/jobs"
	metricMessagingProcessDuration = "messaging.process.duration"
	metricMessagingProcessErrors   = "messaging.process.errors"
	metricRiverJobOutcomes         = "messaging.river.job.outcomes"
	metricUnitSeconds              = "s"
	metricUnitError                = "{error}"
	metricUnitJob                  = "{job}"
	messagingSystemRiver           = "river"
	messagingOpProcess             = "process"
	attrRiverJobKind               = "messaging.river.job.kind"
	attrOutcome                    = "outcome"
	attrPgxSQLState                = "pgx.sql_state"
	outcomeCompleted               = "completed"
	outcomeRetried                 = "retried"
	outcomeDiscarded               = "discarded"
	outcomeCancelled               = "cancelled"
	outcomeSnoozed                 = "snoozed"
	outcomePanicked                = "panicked"
	jobDecodeErrorPrefix           = "job row couldn't be decoded:"
	jobPanicCallerSkip             = 2
	millisecondsPerSecond          = 1000.0
)

var _ rivertype.WorkerMiddleware = (*otelWorkerMiddleware)(nil)

type otelWorkerMiddleware struct {
	river.MiddlewareDefaults
	tracerProvider trace.TracerProvider
	meterProvider  metric.MeterProvider
	logger         *slog.Logger
	initOnce       sync.Once
	durationHist   metric.Float64Histogram
	errorCounter   metric.Int64Counter
	outcomeCounter metric.Int64Counter
}

type riverErrorHandler struct {
	reg         *Registry
	pool        *db.Pool
	riverSchema string
}

type jobAttemptResult struct {
	durSeconds    float64
	err           error
	panicked      bool
	panicVal      any
	panicPCs      []uintptr
	tags          map[string]string
	requestID     string
	linkedTraceID string
}

type sqlStateError interface {
	error
	SQLState() string
}

type jobLogScope struct {
	tenantID string
	userID   string
}

func newOTelWorkerMiddleware(mp metric.MeterProvider, tp trace.TracerProvider, logger *slog.Logger) *otelWorkerMiddleware {
	return &otelWorkerMiddleware{
		tracerProvider: tp,
		meterProvider:  mp,
		logger:         logger,
	}
}

func (m *otelWorkerMiddleware) Work(ctx context.Context, job *rivertype.JobRow, doInner func(context.Context) error) error {
	producerSC, reqID := extractJobMetadata(ctx, job.Metadata)
	linkedTraceID := linkedTraceIDString(producerSC)
	metricAttrs := jobMetricAttrs(job)
	spanCtx, span := telemetry.StartLinkedRootSpan(
		ctx,
		m.tracer(),
		"river.work/"+job.Kind,
		producerSC,
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(jobSpanAttrs(metricAttrs, reqID)...),
	)
	if reqID != "" {
		spanCtx = telemetry.WithRequestID(spanCtx, reqID)
	}
	workCtx, tagBag := telemetry.WithDiagnosticTags(spanCtx)

	var err error
	panicked := true
	start := time.Now()
	defer func() {
		durSeconds := time.Since(start).Seconds()
		res := jobAttemptResult{
			durSeconds:    durSeconds,
			err:           err,
			tags:          tagBag.Snapshot(),
			requestID:     reqID,
			linkedTraceID: linkedTraceID,
		}
		if panicked {
			rec := recover()
			res.err = fmt.Errorf("river job %s panicked: %v", job.Kind, rec)
			res.panicked = true
			res.panicVal = rec
			res.panicPCs = telemetry.CaptureCallers(jobPanicCallerSkip)
			m.finishAttempt(workCtx, span, job, metricAttrs, res)
			panic(rec)
		}
		m.finishAttempt(workCtx, span, job, metricAttrs, res)
	}()

	err = doInner(workCtx)
	panicked = false
	return err
}

func jobMetricAttrs(job *rivertype.JobRow) []attribute.KeyValue {
	return []attribute.KeyValue{
		semconv.MessagingSystemNameKey.String(messagingSystemRiver),
		semconv.MessagingDestinationName(job.Queue),
		semconv.MessagingOperationName(messagingOpProcess),
		attribute.String(attrRiverJobKind, job.Kind),
	}
}

func jobSpanAttrs(metricAttrs []attribute.KeyValue, reqID string) []attribute.KeyValue {
	if reqID == "" {
		return metricAttrs
	}
	attrs := make([]attribute.KeyValue, 0, len(metricAttrs)+1)
	attrs = append(attrs, metricAttrs...)
	return append(attrs, attribute.String(telemetry.AttrRequestID, reqID))
}

func linkedTraceIDString(sc trace.SpanContext) string {
	if !sc.IsValid() {
		return ""
	}
	return sc.TraceID().String()
}

func (m *otelWorkerMiddleware) tracer() trace.Tracer {
	tp := m.tracerProvider
	if tp == nil {
		tp = otel.GetTracerProvider()
	}
	return tp.Tracer(jobsInstrumentationName)
}

func (m *otelWorkerMiddleware) finishAttempt(
	spanCtx context.Context,
	span trace.Span,
	job *rivertype.JobRow,
	attrs []attribute.KeyValue,
	res jobAttemptResult,
) {
	defer span.End()

	m.ensureInstruments()
	metricOpt := metric.WithAttributes(attrs...)
	if m.durationHist != nil {
		m.durationHist.Record(spanCtx, res.durSeconds, metricOpt)
	}

	outcome := outcomePanicked
	if !res.panicked {
		outcome = classifyJobOutcome(res.err, job)
	}
	if m.outcomeCounter != nil {
		m.outcomeCounter.Add(
			spanCtx,
			1,
			metric.WithAttributes(
				semconv.MessagingDestinationName(job.Queue),
				attribute.String(attrRiverJobKind, job.Kind),
				attribute.String(attrOutcome, outcome),
			),
		)
	}
	if res.err != nil && outcome != outcomeSnoozed {
		if m.errorCounter != nil {
			m.errorCounter.Add(spanCtx, 1, metricOpt)
		}
		recordJobSpanError(span, res.err, res.panicPCs)
	}
	scope := extractJobLogScope(res.tags)
	if scope.tenantID != "" && span != nil && span.IsRecording() {
		span.SetAttributes(attribute.String(telemetry.AttrTenantID, scope.tenantID))
	}
	m.logJobExecuted(spanCtx, job, outcome, res, scope)
	reportJobTelemetry(spanCtx, job, outcome, res)
}

func (m *otelWorkerMiddleware) logJobExecuted(
	ctx context.Context,
	job *rivertype.JobRow,
	outcome string,
	res jobAttemptResult,
	scope jobLogScope,
) {
	if m.logger == nil || job == nil {
		return
	}
	lvl := slog.LevelInfo
	switch outcome {
	case outcomeDiscarded, outcomePanicked:
		lvl = slog.LevelError
	case outcomeRetried, outcomeCancelled:
		lvl = slog.LevelWarn
	}
	attrs := make([]slog.Attr, 0, 12)
	attrs = append(attrs,
		slog.String("job_kind", job.Kind),
		slog.Int64("job_id", job.ID),
		slog.String("queue", job.Queue),
		slog.Int("attempt", job.Attempt),
		slog.Float64("duration_ms", res.durSeconds*millisecondsPerSecond),
		slog.String("outcome", outcome),
	)
	if res.requestID != "" {
		attrs = append(attrs, slog.String("request_id", res.requestID))
	}
	if res.linkedTraceID != "" {
		attrs = append(attrs, slog.String("linked_trace_id", res.linkedTraceID))
	}
	if scope.tenantID != "" {
		attrs = append(attrs, slog.String("tenant_id", scope.tenantID))
	}
	if scope.userID != "" {
		attrs = append(attrs, slog.String("user_id", scope.userID))
	}
	if res.err != nil && outcome != outcomeSnoozed {
		attrs = append(attrs, slog.String("error", res.err.Error()))
		if sqlState := extractSQLState(res.err); sqlState != "" {
			attrs = append(attrs, slog.String("sql_state", sqlState))
		}
	}
	m.logger.LogAttrs(context.WithoutCancel(ctx), lvl, "river_job_executed", attrs...)
}

func (m *otelWorkerMiddleware) ensureInstruments() {
	m.initOnce.Do(func() {
		mp := m.meterProvider
		if mp == nil {
			mp = otel.GetMeterProvider()
		}
		meter := mp.Meter(jobsInstrumentationName)
		var err error
		if m.durationHist, err = meter.Float64Histogram(
			metricMessagingProcessDuration,
			metric.WithUnit(metricUnitSeconds),
			metric.WithDescription("Duration of River background job execution in seconds."),
		); err != nil {
			otel.Handle(fmt.Errorf("jobs: create duration histogram: %w", err))
		}
		if m.errorCounter, err = meter.Int64Counter(
			metricMessagingProcessErrors,
			metric.WithUnit(metricUnitError),
			metric.WithDescription("Count of failed River background job executions."),
		); err != nil {
			otel.Handle(fmt.Errorf("jobs: create error counter: %w", err))
		}
		if m.outcomeCounter, err = meter.Int64Counter(
			metricRiverJobOutcomes,
			metric.WithUnit(metricUnitJob),
			metric.WithDescription("Count of River background job executions by outcome."),
		); err != nil {
			otel.Handle(fmt.Errorf("jobs: create outcome counter: %w", err))
		}
	})
}

func (h *riverErrorHandler) HandleError(ctx context.Context, job *rivertype.JobRow, err error) *river.ErrorHandlerResult {
	if job == nil {
		return nil
	}
	if isPreMiddlewareRiverError(err) {
		_, reqID := extractJobMetadata(ctx, job.Metadata)
		telemetry.CaptureJobError(ctx, telemetry.JobErrorReport{
			JobID:       job.ID,
			JobKind:     job.Kind,
			Queue:       job.Queue,
			Attempt:     job.Attempt,
			MaxAttempts: job.MaxAttempts,
			WillRetry:   job.MaxAttempts > 0 && job.Attempt < job.MaxAttempts,
			Err:         err,
			RequestID:   reqID,
		})
	}
	if h != nil && h.reg != nil && !IsSnooze(err) && !IsCancel(err) && job.MaxAttempts > 0 && job.Attempt >= job.MaxAttempts {
		if handled, discardErr := h.reg.invokeErrorDiscard(ctx, job, err); handled {
			h.recordDiscardOutcome(ctx, job, discardErr)
		}
	}
	return nil
}

// HandlePanic invokes a task's OnDiscard callback when a job panics on its final attempt,
// keeping the original business panic unwinding untouched through otelWorkerMiddleware and River JobExecutor.
func (h *riverErrorHandler) HandlePanic(ctx context.Context, job *rivertype.JobRow, panicVal any, _ string) *river.ErrorHandlerResult {
	if h == nil || h.reg == nil || job == nil {
		return nil
	}
	if job.MaxAttempts > 0 && job.Attempt >= job.MaxAttempts {
		if handled, discardErr := h.reg.invokePanicDiscard(ctx, job, panicVal); handled {
			h.recordDiscardOutcome(ctx, job, discardErr)
		}
	}
	return nil
}

func (h *riverErrorHandler) recordDiscardOutcome(ctx context.Context, job *rivertype.JobRow, discardErr error) {
	logger := h.reg.currentLogger()
	if discardErr != nil && logger != nil {
		logger.ErrorContext(context.WithoutCancel(ctx), "jobs_on_discard_failed",
			slog.String("job_kind", job.Kind),
			slog.Int64("job_id", job.ID),
			slog.Int("attempt", job.Attempt),
			slog.String("error", discardErr.Error()),
		)
	}
	if markErr := markRiverJobDiscardMetadata(ctx, h.pool, h.riverSchema, job.ID, discardErr); markErr != nil && logger != nil {
		logger.WarnContext(context.WithoutCancel(ctx), "jobs_on_discard_metadata_mark_failed",
			slog.String("job_kind", job.Kind),
			slog.Int64("job_id", job.ID),
			slog.String("error", markErr.Error()),
		)
	}
}

func extractJobMetadata(ctx context.Context, rawMetadata []byte) (trace.SpanContext, string) {
	if len(rawMetadata) == 0 {
		return trace.SpanContext{}, ""
	}
	var meta struct {
		TraceParent string `json:"traceparent"`
		TraceState  string `json:"tracestate"`
		RequestID   string `json:"request_id"`
	}
	if err := json.Unmarshal(rawMetadata, &meta); err != nil {
		return trace.SpanContext{}, ""
	}
	reqID := strings.TrimSpace(meta.RequestID)
	tp := strings.TrimSpace(meta.TraceParent)
	if tp == "" {
		return trace.SpanContext{}, reqID
	}
	carrier := propagation.MapCarrier{traceParentHeader: tp}
	if ts := strings.TrimSpace(meta.TraceState); ts != "" {
		carrier[traceStateHeader] = ts
	}
	// Start from a span-free derived context so an invalid traceparent never falls back to a local span on ctx.
	cleanCtx := trace.ContextWithSpanContext(ctx, trace.SpanContext{})
	extracted := propagation.TraceContext{}.Extract(cleanCtx, carrier)
	return trace.SpanContextFromContext(extracted), reqID
}

func classifyJobOutcome(err error, job *rivertype.JobRow) string {
	if err == nil {
		return outcomeCompleted
	}
	if IsSnooze(err) {
		return outcomeSnoozed
	}
	if IsCancel(err) || errors.Is(err, context.Canceled) {
		return outcomeCancelled
	}
	if job != nil && job.MaxAttempts > 0 && job.Attempt >= job.MaxAttempts {
		return outcomeDiscarded
	}
	return outcomeRetried
}

func recordJobSpanError(span trace.Span, err error, panicPCs []uintptr) {
	var recOpts []trace.EventOption
	if len(panicPCs) > 0 {
		if stack := apperr.FormatStackFrames(panicPCs); stack != "" {
			recOpts = append(recOpts, trace.WithAttributes(semconv.ExceptionStacktrace(stack)))
		}
	} else if ae, ok := errors.AsType[*apperr.Error](err); ok && len(ae.OriginPCs()) > 0 {
		if stack := apperr.FormatStackFrames(ae.OriginPCs()); stack != "" {
			recOpts = append(recOpts, trace.WithAttributes(semconv.ExceptionStacktrace(stack)))
		}
	}
	if sqlState := extractSQLState(err); sqlState != "" {
		span.SetAttributes(attribute.String(attrPgxSQLState, sqlState))
	}
	span.RecordError(err, recOpts...)
	span.SetStatus(codes.Error, err.Error())
}

func extractSQLState(err error) string {
	if pgErr, ok := errors.AsType[sqlStateError](err); ok {
		return strings.TrimSpace(pgErr.SQLState())
	}
	return ""
}

func extractJobLogScope(tags map[string]string) jobLogScope {
	return jobLogScope{
		tenantID: firstNonNilUUID(
			tags["tenant_id"],
			tags[telemetry.AttrTenantID],
		),
		userID: firstNonNilUUID(
			tags["user_id"],
		),
	}
}

func firstNonNilUUID(candidates ...string) string {
	for _, raw := range candidates {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		parsed, err := uuid.Parse(trimmed)
		if err == nil && parsed != uuid.Nil() {
			return parsed.String()
		}
	}
	return ""
}

func reportJobTelemetry(ctx context.Context, job *rivertype.JobRow, outcome string, res jobAttemptResult) {
	if job == nil {
		return
	}
	if res.panicked {
		telemetry.CaptureJobPanic(ctx, telemetry.JobPanicReport{
			JobID:       job.ID,
			JobKind:     job.Kind,
			Queue:       job.Queue,
			Attempt:     job.Attempt,
			MaxAttempts: job.MaxAttempts,
			Panic:       res.panicVal,
			PCs:         res.panicPCs,
			RequestID:   res.requestID,
			Tags:        res.tags,
		})
		return
	}
	if !shouldCaptureJobError(ctx, job, outcome, res.err) {
		return
	}
	telemetry.CaptureJobError(ctx, telemetry.JobErrorReport{
		JobID:       job.ID,
		JobKind:     job.Kind,
		Queue:       job.Queue,
		Attempt:     job.Attempt,
		MaxAttempts: job.MaxAttempts,
		WillRetry:   outcome == outcomeRetried,
		Err:         res.err,
		RequestID:   res.requestID,
		Tags:        res.tags,
	})
}

func shouldCaptureJobError(ctx context.Context, job *rivertype.JobRow, outcome string, err error) bool {
	if err == nil || outcome == outcomeSnoozed {
		return false
	}
	if errors.Is(err, context.Canceled) && (ctx == nil || ctx.Err() != nil) {
		return false
	}
	if IsCancel(err) {
		ae, ok := errors.AsType[*apperr.Error](err)
		return ok && ae.Kind == apperr.KindInternal
	}
	if outcome == outcomeDiscarded {
		return true
	}
	ae, ok := errors.AsType[*apperr.Error](err)
	return ok && ae.Kind == apperr.KindInternal && job.Attempt == 1
}

func isPreMiddlewareRiverError(err error) bool {
	if err == nil {
		return false
	}
	if _, isUnknown := errors.AsType[*rivertype.UnknownJobKindError](err); isUnknown {
		return true
	}
	return strings.HasPrefix(err.Error(), jobDecodeErrorPrefix)
}
