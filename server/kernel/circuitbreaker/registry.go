package circuitbreaker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	// MeterScope is the canonical OpenTelemetry instrumentation scope for circuitbreaker.
	MeterScope = "github.com/felinics/memoh/v2/server/kernel/circuitbreaker"

	// MetricState observes local breaker state (0=closed, 1=half_open, 2=open) per breaker key.
	MetricState = "circuit_breaker.state"
	// MetricTransitions counts breaker state transitions by breaker, from, to, and reason.
	MetricTransitions = "circuit_breaker.transitions"
	// MetricCalls counts breaker execution outcomes by breaker and outcome.
	MetricCalls = "circuit_breaker.calls"

	unitBreaker               = "{breaker}"
	unitTransition            = "{transition}"
	unitCall                  = "{call}"
	maxWarnedUnregisteredKeys = 256
)

// Option customizes Registry construction.
type Option func(*registryOptions)

type registryOptions struct {
	meterProvider metric.MeterProvider
	logger        *slog.Logger
	nowFn         func() time.Time
}

// Registry manages compile-time registered automatic circuit breakers, policy overrides,
// manual kill-switch bindings, and OpenTelemetry instrumentation.
type Registry struct {
	logger *slog.Logger
	nowFn  func() time.Time

	mu                 sync.RWMutex
	breakers           map[string]*Breaker
	warnedUnregistered map[string]struct{}
	killSwitchChecker  func(context.Context, string) bool
	onStateChange      func(TransitionEvent)

	transitions metric.Int64Counter
	calls       metric.Int64Counter
	regMu       sync.Mutex
	metricReg   metric.Registration
}

// WithMeterProvider configures the OpenTelemetry MeterProvider used for breaker metrics.
func WithMeterProvider(mp metric.MeterProvider) Option {
	return func(o *registryOptions) {
		o.meterProvider = mp
	}
}

// WithLogger configures the structured logger used for breaker state transition warnings.
func WithLogger(logger *slog.Logger) Option {
	return func(o *registryOptions) {
		o.logger = logger
	}
}

// WithClock overrides the clock used for sliding windows and cooldown timing (primarily for tests).
func WithClock(nowFn func() time.Time) Option {
	return func(o *registryOptions) {
		o.nowFn = nowFn
	}
}

// NewRegistry creates a Registry initialized with OTel metrics and optional runtime hooks.
func NewRegistry(opts ...Option) *Registry {
	var cfg registryOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	mp := cfg.meterProvider
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	logger := cfg.logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	nowFn := cfg.nowFn
	if nowFn == nil {
		nowFn = time.Now
	}

	r := &Registry{
		logger:   logger,
		nowFn:    nowFn,
		breakers: make(map[string]*Breaker),
	}
	r.initMetrics(mp)
	return r
}

// DoKey looks up key in reg and executes fn through the corresponding Breaker.
// If reg is nil, fn executes directly so offline unit tests remain frictionless.
// If reg is non-nil and key is unregistered, fn executes fail-open while emitting a one-time warning per missing key.
func DoKey[T any](ctx context.Context, reg *Registry, key string, fn func(context.Context) (T, error)) (T, error) {
	if reg == nil {
		return fn(ctx)
	}
	b, ok := reg.Breaker(key)
	if !ok {
		reg.warnUnregisteredKey(ctx, key)
		return fn(ctx)
	}
	return Do(ctx, b, fn)
}

// Register validates and adds one or more circuit breaker definitions to r.
func (r *Registry) Register(defs ...Definition) error {
	if r == nil {
		return errors.New("circuitbreaker: registry is nil")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, def := range defs {
		if err := validateDefinition(def); err != nil {
			return err
		}
		if _, exists := r.breakers[def.Key]; exists {
			return newValidationError(
				ErrInvalidPolicy,
				fmt.Sprintf("duplicate circuit breaker %q", def.Key),
				apperr.FieldViolation{
					Field:       "key",
					Code:        apperr.ViolationDuplicate,
					Description: "circuit breaker key is already registered",
				},
			)
		}
		r.breakers[def.Key] = r.newBreakerLocked(def)
		delete(r.warnedUnregistered, def.Key)
	}
	return nil
}

// MustRegister registers defs and panics on invalid or duplicate definitions.
func (r *Registry) MustRegister(defs ...Definition) {
	if err := r.Register(defs...); err != nil {
		panic(err)
	}
}

// BindKillSwitchChecker wires a manual kill-switch evaluator consulted before executing linked breakers.
func (r *Registry) BindKillSwitchChecker(fn func(ctx context.Context, key string) bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.killSwitchChecker = fn
}

// SetOnStateChange registers a callback notified whenever any registered breaker changes state.
func (r *Registry) SetOnStateChange(fn func(TransitionEvent)) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onStateChange = fn
}

// Breaker returns the registered Breaker instance for key if present.
func (r *Registry) Breaker(key string) (*Breaker, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	b, ok := r.breakers[key]
	return b, ok
}

// Execute invokes fn through the registered breaker for key, or executes fn directly when r is nil
// or key is unregistered (emitting a one-time warning per missing key when r is non-nil).
func (r *Registry) Execute(ctx context.Context, key string, fn func(context.Context) error) error {
	if r == nil {
		return fn(ctx)
	}
	b, ok := r.Breaker(key)
	if !ok {
		r.warnUnregisteredKey(ctx, key)
		return fn(ctx)
	}
	return b.Execute(ctx, fn)
}

// Lookup returns the compile-time Definition registered for key.
func (r *Registry) Lookup(key string) (Definition, bool) {
	b, ok := r.Breaker(key)
	if !ok {
		return Definition{}, false
	}
	return b.Definition(), true
}

// Definitions returns all registered breaker definitions sorted by key.
func (r *Registry) Definitions() []Definition {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Definition, 0, len(r.breakers))
	for _, b := range r.breakers {
		out = append(out, b.Definition())
	}
	slices.SortFunc(out, func(a, b Definition) int { return cmp.Compare(a.Key, b.Key) })
	return out
}

// ValidatePolicy verifies that key is registered and p satisfies all policy bounds.
func (r *Registry) ValidatePolicy(key string, p Policy) (Policy, error) {
	if err := validateBreakerKey("key", key); err != nil {
		return Policy{}, err
	}
	if r == nil {
		return Policy{}, unknownBreakerError(key)
	}
	if _, ok := r.Lookup(key); !ok {
		return Policy{}, unknownBreakerError(key)
	}
	if err := p.Validate(); err != nil {
		return Policy{}, err
	}
	return p, nil
}

// ApplyPolicies synchronizes persisted policy overrides onto all registered breakers,
// reverting any breaker absent from overrides back to its compile-time DefaultPolicy.
func (r *Registry) ApplyPolicies(overrides map[string]Policy) {
	if r == nil {
		return
	}
	r.mu.RLock()
	snapshot := make([]*Breaker, 0, len(r.breakers))
	for _, b := range r.breakers {
		snapshot = append(snapshot, b)
	}
	r.mu.RUnlock()

	for _, b := range snapshot {
		next := b.def.DefaultPolicy
		if override, ok := overrides[b.def.Key]; ok && override.Validate() == nil {
			next = override
		}
		_ = b.UpdatePolicy(next)
	}
}

// RuntimeSnapshots returns point-in-time local snapshots of all registered breakers sorted by key.
func (r *Registry) RuntimeSnapshots() []RuntimeSnapshot {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	breakers := make([]*Breaker, 0, len(r.breakers))
	for _, b := range r.breakers {
		breakers = append(breakers, b)
	}
	r.mu.RUnlock()

	out := make([]RuntimeSnapshot, 0, len(breakers))
	for _, b := range breakers {
		out = append(out, b.Snapshot())
	}
	slices.SortFunc(out, func(a, b RuntimeSnapshot) int { return cmp.Compare(a.Key, b.Key) })
	return out
}

// Close unregisters observable OpenTelemetry gauge callbacks idempotently.
func (r *Registry) Close() error {
	if r == nil {
		return nil
	}
	r.regMu.Lock()
	defer r.regMu.Unlock()
	if r.metricReg == nil {
		return nil
	}
	err := r.metricReg.Unregister()
	r.metricReg = nil
	return err
}

func (r *Registry) newBreakerLocked(def Definition) *Breaker {
	return &Breaker{
		def:             def,
		nowFn:           r.nowFn,
		logger:          r.logger,
		forceOpenFn:     r.checkKillSwitch,
		onStateChange:   r.dispatchStateChange,
		onCallOutcome:   r.recordCallOutcome,
		onTransitionRec: r.recordTransitionMetric,
		policy:          def.DefaultPolicy,
		state:           StateClosed,
		window:          newSlidingWindow(def.DefaultPolicy.Window),
	}
}

func (r *Registry) checkKillSwitch(ctx context.Context, key string) bool {
	r.mu.RLock()
	fn := r.killSwitchChecker
	r.mu.RUnlock()
	if fn == nil {
		return false
	}
	return fn(ctx, key)
}

func (r *Registry) dispatchStateChange(ev TransitionEvent) {
	r.mu.RLock()
	fn := r.onStateChange
	r.mu.RUnlock()
	if fn != nil {
		fn(ev)
	}
}

func (r *Registry) recordCallOutcome(ctx context.Context, key, outcome string) {
	if r.calls == nil {
		return
	}
	r.calls.Add(ctx, 1, metric.WithAttributes(
		attribute.String("breaker", key),
		attribute.String("outcome", outcome),
	))
}

func (r *Registry) recordTransitionMetric(ctx context.Context, ev TransitionEvent) {
	if r.transitions == nil {
		return
	}
	r.transitions.Add(ctx, 1, metric.WithAttributes(
		attribute.String("breaker", ev.Key),
		attribute.String("from", ev.From.String()),
		attribute.String("to", ev.To.String()),
		attribute.String("reason", ev.Reason),
	))
}

func (r *Registry) initMetrics(mp metric.MeterProvider) {
	meter := mp.Meter(MeterScope)
	var err error
	r.transitions, err = meter.Int64Counter(
		MetricTransitions,
		metric.WithUnit(unitTransition),
		metric.WithDescription("Count of automatic circuit breaker state transitions."),
	)
	r.logInitErr(MetricTransitions, err)

	r.calls, err = meter.Int64Counter(
		MetricCalls,
		metric.WithUnit(unitCall),
		metric.WithDescription("Count of calls evaluated by automatic circuit breakers by outcome."),
	)
	r.logInitErr(MetricCalls, err)

	stateGauge, gaugeErr := meter.Int64ObservableGauge(
		MetricState,
		metric.WithUnit(unitBreaker),
		metric.WithDescription("Current local automatic circuit breaker state (0=closed, 1=half_open, 2=open)."),
	)
	if gaugeErr != nil {
		r.logInitErr(MetricState, gaugeErr)
		return
	}
	reg, regErr := meter.RegisterCallback(
		func(_ context.Context, obs metric.Observer) error {
			for _, snap := range r.RuntimeSnapshots() {
				obs.ObserveInt64(stateGauge, int64(snap.State), metric.WithAttributes(
					attribute.String("breaker", snap.Key),
				))
			}
			return nil
		},
		stateGauge,
	)
	if regErr != nil {
		r.logInitErr(MetricState, regErr)
		return
	}
	r.regMu.Lock()
	r.metricReg = reg
	r.regMu.Unlock()
}

func (r *Registry) logInitErr(name string, err error) {
	if err != nil && r.logger != nil {
		r.logger.Warn(
			"circuit_breaker_metric_init_failed",
			slog.String("instrument", name),
			slog.String("error", err.Error()),
		)
	}
}

func (r *Registry) warnUnregisteredKey(ctx context.Context, key string) {
	if r == nil || r.logger == nil {
		return
	}
	r.mu.Lock()
	if _, seen := r.warnedUnregistered[key]; seen || len(r.warnedUnregistered) >= maxWarnedUnregisteredKeys {
		r.mu.Unlock()
		return
	}
	if r.warnedUnregistered == nil {
		r.warnedUnregistered = make(map[string]struct{})
	}
	r.warnedUnregistered[key] = struct{}{}
	r.mu.Unlock()

	r.logger.LogAttrs(ctx, slog.LevelWarn, "circuit_breaker_unregistered_key",
		slog.String("breaker", key),
	)
}

func validateDefinition(def Definition) error {
	if err := validateBreakerKey("key", def.Key); err != nil {
		return err
	}
	if def.LinkedKillSwitchKey != "" {
		if err := validateBreakerKey("linked_kill_switch_key", def.LinkedKillSwitchKey); err != nil {
			return err
		}
	}
	return def.DefaultPolicy.Validate()
}

func unknownBreakerError(key string) error {
	return newValidationError(
		ErrUnknownBreaker,
		fmt.Sprintf("%q", key),
		apperr.FieldViolation{
			Field:       "key",
			Code:        apperr.ViolationInvalidReference,
			Description: "circuit breaker key is not registered",
		},
	)
}
