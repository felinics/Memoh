// Package telemetry provides OpenTelemetry SDK setup, attribute privacy filtering,
// trace-correlated structured slog initialization, and canonical per-request Wide Events.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/getsentry/sentry-go"
	otelruntime "go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

const (
	envOTELMetricsExporter       = "OTEL_METRICS_EXPORTER"
	envOTELDeploymentEnvironment = "OTEL_DEPLOYMENT_ENVIRONMENT"
	metricsExporterNone          = "none"
	logFieldServiceName          = "service_name"
	logFieldServiceInstanceID    = "service_instance_id"
	logFieldServiceVersion       = "service_version"
	logAttrOTLPEndpoint          = "telemetry_otlp_endpoint"
	defaultShutdownTimeout       = 5 * time.Second
)

// ExtendedLatencyBuckets defines explicit histogram bucket boundaries (in seconds) up to 300s (5m)
// so long-running streaming, RPC, background job, and object storage operations retain accurate P95/P99 quantiles.
var ExtendedLatencyBuckets = []float64{
	0.005, 0.01, 0.025, 0.05, 0.075, 0.1,
	0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10,
	15, 30, 60, 120, 300,
}

// SLADurationBuckets defines explicit histogram bucket boundaries (in seconds) from 1m to 7d
// for long-running SLA response and resolution duration histograms.
var SLADurationBuckets = []float64{
	60, 300, 900, 1800, 3600, 7200,
	14400, 28800, 43200, 86400, 172800, 604800,
}

// DBOperationDurationBuckets defines explicit histogram bucket boundaries (in seconds) from 1ms to 15s
// matching the PostgreSQL pool statement_timeout guardrail while keeping sub-10ms query resolution.
var DBOperationDurationBuckets = []float64{
	0.001, 0.005, 0.01, 0.025, 0.05, 0.1,
	0.25, 0.5, 1, 2.5, 5, 10, 15,
}

var defaultExtendedLatencyInstruments = []string{
	"http.server.request.duration",
	"http.client.request.duration",
	"rpc.server.duration",
	"rpc.client.duration",
	"rpc.server.call.duration",
	"rpc.client.call.duration",
	"messaging.process.duration",
	"blob.operation.duration",
	"events.subscriber.duration",
}

// SetupOption customizes OpenTelemetry SDK initialization (e.g. injecting exporters, readers, histogram views, or privacy allowlist extensions).
type SetupOption func(*setupOptions)

// Runtime binds the process logger, OpenTelemetry TracerProvider/MeterProvider, error tracker, and OTLP collector target.
type Runtime struct {
	logger         *slog.Logger
	otlpURL        string
	exportEnabled  bool
	tracerProvider *sdktrace.TracerProvider
	meterProvider  *sdkmetric.MeterProvider
	errSlot        *errorReporterSlot
}

type histogramViewSpec struct {
	name   string
	bounds []float64
}

type setupOptions struct {
	spanExporters           []sdktrace.SpanExporter
	metricReaders           []sdkmetric.Reader
	histogramViews          []histogramViewSpec
	traceAttrPrefixes       []string
	extraFirstPartyPrefixes []string
	pathRedactors           []PathRedactor
	sentryTransport         sentry.Transport
	errorSink               ErrorSink
	errorReporter           ErrorReporter
}

type traceLogHandler struct {
	next    slog.Handler
	preKeys map[string]bool
	inGroup bool
}

// WithSpanExporter registers an additional sdktrace.SpanExporter (wrapped with NewAllowlistExporter)
// and activates the SDK TracerProvider even when OTLPEndpoint is empty (unless OTEL_SDK_DISABLED=true).
func WithSpanExporter(exp sdktrace.SpanExporter) SetupOption {
	return func(o *setupOptions) {
		if exp != nil {
			o.spanExporters = append(o.spanExporters, exp)
		}
	}
}

// WithMetricReader registers an additional sdkmetric.Reader and activates the SDK MeterProvider
// even when OTLPEndpoint is empty (unless OTEL_SDK_DISABLED=true or OTEL_METRICS_EXPORTER=none).
func WithMetricReader(reader sdkmetric.Reader) SetupOption {
	return func(o *setupOptions) {
		if reader != nil {
			o.metricReaders = append(o.metricReaders, reader)
		}
	}
}

// WithHistogramViews binds explicit histogram bucket boundaries to the named instruments.
func WithHistogramViews(bounds []float64, names ...string) SetupOption {
	clonedBounds := slices.Clone(bounds)
	return func(o *setupOptions) {
		if len(clonedBounds) == 0 {
			return
		}
		for _, raw := range names {
			if name := strings.TrimSpace(raw); name != "" {
				o.histogramViews = append(o.histogramViews, histogramViewSpec{
					name:   name,
					bounds: clonedBounds,
				})
			}
		}
	}
}

// WithExtraExtendedLatencyInstruments binds additional histogram instruments to ExtendedLatencyBuckets.
func WithExtraExtendedLatencyInstruments(names ...string) SetupOption {
	return WithHistogramViews(ExtendedLatencyBuckets, names...)
}

// WithExtraSLALatencyInstruments binds additional histogram instruments to SLADurationBuckets.
func WithExtraSLALatencyInstruments(names ...string) SetupOption {
	return WithHistogramViews(SLADurationBuckets, names...)
}

// WithExtraTraceAttrPrefixes extends the OpenTelemetry span, event, and link attribute allowlist with additional key prefixes.
func WithExtraTraceAttrPrefixes(prefixes ...string) SetupOption {
	return func(o *setupOptions) {
		o.traceAttrPrefixes = append(o.traceAttrPrefixes, prefixes...)
	}
}

// WithExtraFirstPartyModulePrefixes registers additional Go module import path prefixes
// whose non-generated packages are marked as in-app stack frames during error tracking.
func WithExtraFirstPartyModulePrefixes(prefixes ...string) SetupOption {
	return func(o *setupOptions) {
		o.extraFirstPartyPrefixes = append(o.extraFirstPartyPrefixes, prefixes...)
	}
}

// WithExtraPathRedactors registers additional PathRedactor rules applied to exported trace URL attributes and error-tracking events.
func WithExtraPathRedactors(redactors ...PathRedactor) SetupOption {
	return func(o *setupOptions) {
		o.pathRedactors = append(o.pathRedactors, redactors...)
	}
}

// WithPathRedactionPattern registers a single regular expression and safe replacement string to scrub sensitive path tokens
// from exported trace URL attributes and error-tracking events.
func WithPathRedactionPattern(pattern *regexp.Regexp, replacement string) SetupOption {
	return WithExtraPathRedactors(PathRedactor{
		Pattern:     pattern,
		Replacement: replacement,
	})
}

// NewLogger constructs a trace-correlated structured JSON slog.Logger writing to w (defaults to os.Stdout if nil).
func NewLogger(w io.Writer, level slog.Level) *slog.Logger {
	if w == nil {
		w = os.Stdout
	}
	base := slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: level,
	})
	return slog.New(&traceLogHandler{next: base})
}

// NewLoggerFromConfig constructs a trace-correlated structured JSON or text slog.Logger honoring Config
// level, format, source attribution, OTLP collector metadata, and canonical snake_case service attributes.
func NewLoggerFromConfig(w io.Writer, cfg Config) *slog.Logger {
	if w == nil {
		w = os.Stdout
	}
	lvl, ok := parseLogLevel(cfg.LogLevel)
	if !ok {
		lvl = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{
		Level:     lvl,
		AddSource: cfg.AddSource,
	}
	var base slog.Handler
	if strings.EqualFold(strings.TrimSpace(cfg.LogFormat), logFormatText) {
		base = slog.NewTextHandler(w, opts)
	} else {
		base = slog.NewJSONHandler(w, opts)
	}
	handler := &traceLogHandler{next: base}

	baseAttrs := make([]any, 0, 4)
	if svcName := strings.TrimSpace(cfg.ServiceName); svcName != "" {
		baseAttrs = append(baseAttrs, slog.String(logFieldServiceName, svcName))
	}
	if instanceID := resolveInstanceID(cfg); instanceID != "" {
		baseAttrs = append(baseAttrs, slog.String(logFieldServiceInstanceID, instanceID))
	}
	if version := resolveServiceVersion(cfg); version != "" {
		baseAttrs = append(baseAttrs, slog.String(logFieldServiceVersion, version))
	}
	if strings.TrimSpace(cfg.OTLPEndpoint) != "" {
		if resolved, err := resolveOTLPURL(cfg.OTLPEndpoint, cfg.OTLPInsecure); err == nil {
			baseAttrs = append(baseAttrs, slog.String(logAttrOTLPEndpoint, resolved))
		}
	}
	return slog.New(handler).With(baseAttrs...)
}

// Setup validates cfg (with standard OTEL_* env overrides), initializes the OpenTelemetry SDK or zero-cost noop
// providers when off, installs the strict W3C TraceContext-only propagator, and returns the process Runtime.
func Setup(ctx context.Context, cfg Config, opts ...SetupOption) (*Runtime, error) {
	return SetupWithWriter(ctx, os.Stdout, cfg, opts...)
}

// SetupWithWriter initializes the OpenTelemetry SDK and writes structured logs to w (defaults to os.Stdout if nil).
func SetupWithWriter(ctx context.Context, w io.Writer, cfg Config, opts ...SetupOption) (*Runtime, error) {
	effectiveCfg, sdkDisabled := ApplyStandardOTelEnv(cfg)
	if err := effectiveCfg.Validate(); err != nil {
		return nil, err
	}

	sOpts := collectSetupOptions(opts)

	var errSlot *errorReporterSlot
	if hasErrorTrackerConfig(effectiveCfg, sOpts) {
		reporter, err := initErrorReporter(effectiveCfg, sOpts)
		if err != nil {
			return nil, err
		}
		errSlot = &errorReporterSlot{reporter: reporter}
		defaultErrorTracker.Store(errSlot)
	}

	// Strictly register W3C TraceContext ONLY — never Baggage — unconditionally, even in off-mode,
	// so propagation is always on while tenant or PII attributes cannot leak across hops.
	otel.SetTextMapPropagator(propagation.TraceContext{})

	if sdkDisabled {
		return disabledRuntime(w, effectiveCfg, errSlot), nil
	}

	otlpURL, err := resolveOptionalOTLPURL(effectiveCfg)
	if err != nil {
		if errSlot != nil {
			defaultErrorTracker.CompareAndSwap(errSlot, nil)
			errSlot.reporter.Close()
		}
		return nil, err
	}

	metricsDisabledByEnv := strings.EqualFold(strings.TrimSpace(os.Getenv(envOTELMetricsExporter)), metricsExporterNone)
	enableTraces := otlpURL != "" || len(sOpts.spanExporters) > 0
	enableMetrics := !metricsDisabledByEnv && (otlpURL != "" || len(sOpts.metricReaders) > 0)

	// Local-only off-mode: when no collector endpoint and no custom test exporters/readers are configured,
	// install an export-free NeverSample SDK TracerProvider so every request still mints valid W3C trace/span IDs
	// with zero recording or export overhead, while metrics stay noop.
	if !enableTraces && !enableMetrics {
		return localTraceRuntime(w, effectiveCfg, errSlot), nil
	}

	rt, err := activeRuntime(ctx, w, effectiveCfg, otlpURL, sOpts, enableTraces, enableMetrics, errSlot)
	if err != nil && errSlot != nil {
		defaultErrorTracker.CompareAndSwap(errSlot, nil)
		errSlot.reporter.Close()
	}
	return rt, err
}

// NewRuntime validates cfg and initializes the process OpenTelemetry Runtime writing logs to w.
func NewRuntime(w io.Writer, cfg Config, opts ...SetupOption) (*Runtime, error) {
	return SetupWithWriter(context.Background(), w, cfg, opts...)
}

// Logger returns the configured process *slog.Logger.
func (r *Runtime) Logger() *slog.Logger {
	return r.logger
}

// OTLPURL returns the resolved OTLP collector URL (empty when OTLP export is disabled).
func (r *Runtime) OTLPURL() string {
	return r.otlpURL
}

// Enabled reports whether telemetry export (OTLP or custom exporters/readers) is active on Runtime.
func (r *Runtime) Enabled() bool {
	return r != nil && r.exportEnabled
}

// ErrorTrackingEnabled reports whether backend error tracking is initialized and active on Runtime.
func (r *Runtime) ErrorTrackingEnabled() bool {
	return r != nil && r.errSlot != nil && r.errSlot.reporter != nil && r.errSlot.reporter.Enabled()
}

// CaptureFatalError reports a fatal startup or process termination error to the Runtime's error reporter.
func (r *Runtime) CaptureFatalError(ctx context.Context, err error) {
	if r == nil || r.errSlot == nil || r.errSlot.reporter == nil {
		return
	}
	r.errSlot.reporter.CaptureFatalError(ctx, err)
}

// TracerProvider returns the managed OpenTelemetry TracerProvider, or an untyped nil when OTEL_SDK_DISABLED=true.
func (r *Runtime) TracerProvider() trace.TracerProvider {
	if r == nil || r.tracerProvider == nil {
		return nil
	}
	return r.tracerProvider
}

// MeterProvider returns the managed OpenTelemetry MeterProvider, or an untyped nil when off-mode noop is active.
func (r *Runtime) MeterProvider() metric.MeterProvider {
	if r == nil || r.meterProvider == nil {
		return nil
	}
	return r.meterProvider
}

// Shutdown flushes and shuts down OpenTelemetry providers and error tracking cleanly during process exit.
// When ctx has no deadline, a bounded 5s default timeout is applied so an unreachable collector cannot stall exit.
func (r *Runtime) Shutdown(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultShutdownTimeout)
		defer cancel()
	}
	var errs []error
	if r.tracerProvider != nil {
		if err := r.tracerProvider.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("telemetry: shutdown tracer provider: %w", err))
		}
	}
	if r.meterProvider != nil {
		if err := r.meterProvider.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("telemetry: shutdown meter provider: %w", err))
		}
	}
	r.shutdownErrorTracker(ctx)
	return errors.Join(errs...)
}

func (r *Runtime) shutdownErrorTracker(ctx context.Context) {
	if r.errSlot == nil || r.errSlot.reporter == nil {
		return
	}
	flushTimeout := maxSentryFlushTimeout
	if ctx != nil {
		if deadline, ok := ctx.Deadline(); ok {
			if remaining := time.Until(deadline); remaining < flushTimeout {
				flushTimeout = max(remaining, 0)
			}
		}
	}
	r.errSlot.reporter.Flush(flushTimeout)
	r.errSlot.reporter.Close()
	defaultErrorTracker.CompareAndSwap(r.errSlot, nil)
}

func (h *traceLogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *traceLogHandler) Handle(ctx context.Context, rec slog.Record) error {
	if ctx != nil {
		rec = h.attachContextAttrs(ctx, rec)
	}
	return h.next.Handle(ctx, rec)
}

func (h *traceLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	nextKeys := h.preKeys
	if !h.inGroup {
		nextKeys = recordCorrelationPreKeys(h.preKeys, attrs)
	}
	return &traceLogHandler{
		next:    h.next.WithAttrs(attrs),
		preKeys: nextKeys,
		inGroup: h.inGroup,
	}
}

func (h *traceLogHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return &traceLogHandler{
		next:    h.next.WithGroup(name),
		preKeys: h.preKeys,
		inGroup: true,
	}
}

func (h *traceLogHandler) attachContextAttrs(ctx context.Context, rec slog.Record) slog.Record {
	candidates := collectContextLogAttrs(ctx)
	if len(candidates) == 0 {
		return rec
	}

	present := make(map[string]bool, len(candidates))
	if !h.inGroup {
		maps.Copy(present, h.preKeys)
	}
	rec.Attrs(func(a slog.Attr) bool {
		markPresentAttrKeys(present, a)
		return true
	})

	var missing []slog.Attr
	for _, cand := range candidates {
		if !present[cand.Key] {
			present[cand.Key] = true
			missing = append(missing, cand)
		}
	}
	if len(missing) == 0 {
		return rec
	}
	cloned := rec.Clone()
	cloned.AddAttrs(missing...)
	return cloned
}

func collectContextLogAttrs(ctx context.Context) []slog.Attr {
	var out []slog.Attr
	if sc := trace.SpanFromContext(ctx).SpanContext(); sc.IsValid() {
		out = append(out,
			slog.String(logFieldTraceID, sc.TraceID().String()),
			slog.String(logFieldSpanID, sc.SpanID().String()),
		)
	}
	if reqID := RequestIDFromContext(ctx); reqID != "" {
		out = append(out, slog.String(logFieldRequestID, reqID))
	}
	if we := WideEventFromContext(ctx); we != nil {
		out = append(out, we.logCorrelationAttrs()...)
	}
	return out
}

func recordCorrelationPreKeys(existing map[string]bool, attrs []slog.Attr) map[string]bool {
	var out map[string]bool
	var visit func([]slog.Attr)
	visit = func(list []slog.Attr) {
		for _, a := range list {
			if a.Key == "" && a.Value.Kind() == slog.KindGroup {
				visit(a.Value.Group())
				continue
			}
			if !isCorrelationLogKey(a.Key) {
				continue
			}
			if out == nil {
				out = maps.Clone(existing)
				if out == nil {
					out = make(map[string]bool, 4)
				}
			}
			out[a.Key] = true
		}
	}
	visit(attrs)
	if out == nil {
		return existing
	}
	return out
}

func markPresentAttrKeys(dst map[string]bool, a slog.Attr) {
	if a.Key == "" && a.Value.Kind() == slog.KindGroup {
		for _, child := range a.Value.Group() {
			markPresentAttrKeys(dst, child)
		}
		return
	}
	if isCorrelationLogKey(a.Key) {
		dst[a.Key] = true
	}
}

func isCorrelationLogKey(key string) bool {
	switch key {
	case logFieldTraceID, logFieldSpanID, logFieldRequestID, logFieldPlane, logFieldActorID, logFieldTenantID, logFieldCredentialKind:
		return true
	default:
		return false
	}
}

func collectSetupOptions(opts []SetupOption) setupOptions {
	var sOpts setupOptions
	for _, fn := range opts {
		if fn != nil {
			fn(&sOpts)
		}
	}
	return sOpts
}

func disabledRuntime(w io.Writer, cfg Config, errSlot *errorReporterSlot) *Runtime {
	otel.SetTracerProvider(noop.NewTracerProvider())
	otel.SetMeterProvider(metricnoop.NewMeterProvider())
	disabledLogCfg := cfg
	disabledLogCfg.OTLPEndpoint = ""
	disabledLogCfg.OTLPInsecure = false
	return &Runtime{
		logger:  NewLoggerFromConfig(w, disabledLogCfg),
		errSlot: errSlot,
	}
}

func localTraceRuntime(w io.Writer, cfg Config, errSlot *errorReporterSlot) *Runtime {
	tp := newLocalTracerProvider()
	otel.SetMeterProvider(metricnoop.NewMeterProvider())
	return &Runtime{
		logger:         NewLoggerFromConfig(w, cfg),
		tracerProvider: tp,
		errSlot:        errSlot,
	}
}

func newLocalTracerProvider() *sdktrace.TracerProvider {
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(NewSuppressionSampler(sdktrace.NeverSample())),
	)
	otel.SetTracerProvider(tp)
	return tp
}

func resolveOptionalOTLPURL(cfg Config) (string, error) {
	if strings.TrimSpace(cfg.OTLPEndpoint) == "" {
		return "", nil
	}
	return resolveOTLPURL(cfg.OTLPEndpoint, cfg.OTLPInsecure)
}

func activeRuntime(
	ctx context.Context,
	w io.Writer,
	cfg Config,
	otlpURL string,
	sOpts setupOptions,
	enableTraces, enableMetrics bool,
	errSlot *errorReporterSlot,
) (*Runtime, error) {
	res, err := buildResource(cfg)
	if err != nil {
		return nil, fmt.Errorf("telemetry: build resource: %w", err)
	}

	var (
		traceOpts  []otlptracehttp.Option
		metricOpts []otlpmetrichttp.Option
	)
	if otlpURL != "" {
		traceOpts, metricOpts, err = buildOTLPHTTPOptions(otlpURL)
		if err != nil {
			return nil, err
		}
	}

	var (
		tp *sdktrace.TracerProvider
		mp *sdkmetric.MeterProvider
	)
	if enableTraces {
		tp, err = initTracerProvider(ctx, res, cfg.TraceSampleRatio, otlpURL, traceOpts, sOpts)
		if err != nil {
			return nil, err
		}
	} else {
		tp = newLocalTracerProvider()
	}

	if enableMetrics {
		mp, err = initMeterProvider(ctx, res, otlpURL, metricOpts, sOpts, tp)
		if err != nil {
			return nil, err
		}
	} else {
		otel.SetMeterProvider(metricnoop.NewMeterProvider())
	}

	return &Runtime{
		logger:         NewLoggerFromConfig(w, cfg),
		otlpURL:        otlpURL,
		exportEnabled:  enableTraces || enableMetrics,
		tracerProvider: tp,
		meterProvider:  mp,
		errSlot:        errSlot,
	}, nil
}

func initTracerProvider(
	ctx context.Context,
	res *resource.Resource,
	sampleRatio float64,
	otlpURL string,
	traceOpts []otlptracehttp.Option,
	sOpts setupOptions,
) (*sdktrace.TracerProvider, error) {
	sampler := NewSuppressionSampler(
		sdktrace.ParentBased(sdktrace.TraceIDRatioBased(sampleRatio)),
	)
	tpOpts := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sampler),
	}
	allowlistOpts := buildAllowlistOptions(sOpts.traceAttrPrefixes, sOpts.pathRedactors)
	if otlpURL != "" {
		traceExp, err := otlptracehttp.New(ctx, traceOpts...)
		if err != nil {
			return nil, fmt.Errorf("telemetry: create otlp trace exporter: %w", err)
		}
		tpOpts = append(tpOpts, sdktrace.WithSpanProcessor(
			sdktrace.NewBatchSpanProcessor(NewAllowlistExporter(traceExp, allowlistOpts...)),
		))
	}
	for _, exp := range sOpts.spanExporters {
		tpOpts = append(tpOpts, sdktrace.WithSyncer(NewAllowlistExporter(exp, allowlistOpts...)))
	}
	tp := sdktrace.NewTracerProvider(tpOpts...)
	otel.SetTracerProvider(tp)
	return tp, nil
}

func initMeterProvider(
	ctx context.Context,
	res *resource.Resource,
	otlpURL string,
	metricOpts []otlpmetrichttp.Option,
	sOpts setupOptions,
	tp *sdktrace.TracerProvider,
) (*sdkmetric.MeterProvider, error) {
	mpOpts := []sdkmetric.Option{
		sdkmetric.WithResource(res),
		sdkmetric.WithView(buildExtendedLatencyViews(sOpts.histogramViews)...),
	}
	if otlpURL != "" {
		metricExp, err := otlpmetrichttp.New(ctx, metricOpts...)
		if err != nil {
			if tp != nil {
				_ = tp.Shutdown(ctx)
			}
			return nil, fmt.Errorf("telemetry: create otlp metric exporter: %w", err)
		}
		mpOpts = append(mpOpts, sdkmetric.WithReader(
			sdkmetric.NewPeriodicReader(metricExp, sdkmetric.WithProducer(otelruntime.NewProducer())),
		))
	}
	for _, reader := range sOpts.metricReaders {
		mpOpts = append(mpOpts, sdkmetric.WithReader(reader))
	}
	mp := sdkmetric.NewMeterProvider(mpOpts...)
	otel.SetMeterProvider(mp)
	if err := otelruntime.Start(otelruntime.WithMeterProvider(mp)); err != nil {
		if tp != nil {
			_ = tp.Shutdown(ctx)
		}
		_ = mp.Shutdown(ctx)
		return nil, fmt.Errorf("telemetry: start go runtime metrics: %w", err)
	}
	return mp, nil
}

func buildExtendedLatencyViews(extraViews []histogramViewSpec) []sdkmetric.View {
	views := make([]sdkmetric.View, 0, len(defaultExtendedLatencyInstruments)+len(extraViews)+1)
	for _, name := range defaultExtendedLatencyInstruments {
		views = append(views, buildHistogramBucketView(name, ExtendedLatencyBuckets))
	}
	views = append(views, buildHistogramBucketView("db.client.operation.duration", DBOperationDurationBuckets))
	for _, spec := range extraViews {
		views = append(views, buildHistogramBucketView(spec.name, spec.bounds))
	}
	return views
}

func buildHistogramBucketView(name string, buckets []float64) sdkmetric.View {
	return sdkmetric.NewView(
		sdkmetric.Instrument{
			Name: name,
			Kind: sdkmetric.InstrumentKindHistogram,
		},
		sdkmetric.Stream{
			Aggregation: sdkmetric.AggregationExplicitBucketHistogram{
				Boundaries: slices.Clone(buckets),
			},
		},
	)
}

func buildResource(cfg Config) (*resource.Resource, error) {
	envName := strings.TrimSpace(cfg.Environment)
	if envName == "" {
		envName = strings.TrimSpace(os.Getenv(envOTELDeploymentEnvironment))
	}

	instanceID := resolveInstanceID(cfg)
	attrs := make([]attribute.KeyValue, 0, 4)
	attrs = append(attrs,
		semconv.ServiceName(strings.TrimSpace(cfg.ServiceName)),
		semconv.ServiceInstanceID(instanceID),
	)
	if version := resolveServiceVersion(cfg); version != "" {
		attrs = append(attrs, semconv.ServiceVersion(version))
	}
	if envName != "" {
		attrs = append(attrs, semconv.DeploymentEnvironmentNameKey.String(envName))
	}

	svcRes := resource.NewWithAttributes(semconv.SchemaURL, attrs...)
	return resource.Merge(resource.Default(), svcRes)
}

func resolveInstanceID(cfg Config) string {
	if instanceID := strings.TrimSpace(cfg.InstanceID); instanceID != "" {
		return instanceID
	}
	if host, err := os.Hostname(); err == nil && strings.TrimSpace(host) != "" {
		return strings.TrimSpace(host)
	}
	return uuid.NewV7().String()
}

func resolveServiceVersion(cfg Config) string {
	if rel := strings.TrimSpace(cfg.SentryRelease); rel != "" {
		return rel
	}
	return readVCSRevision()
}
