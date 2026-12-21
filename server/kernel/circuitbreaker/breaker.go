package circuitbreaker

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

const (
	basisPointsScale = 10_000

	reasonConsecutiveFailures = "consecutive_failures"
	reasonFailureRate         = "failure_rate"
	reasonCooldownElapsed     = "cooldown_elapsed"
	reasonProbeSucceeded      = "probe_succeeded"
	reasonProbeFailed         = "probe_failed"
	reasonProbePanic          = "half_open_probe_panic"
	reasonAutoDisabled        = "auto_disabled"
	reasonPolicyClosed        = "policy_probes_satisfied"

	outcomeAllowedOK          = "allowed_ok"
	outcomeAllowedErr         = "allowed_err"
	outcomeIgnoredErr         = "ignored_err"
	outcomeRejectedOpen       = "rejected_open"
	outcomeRejectedForcedOpen = "rejected_forced_open"
)

// Definition declares a compile-time automatic circuit breaker for an external upstream dependency.
type Definition struct {
	// Key is the unique dotted identifier of the circuit breaker.
	Key string
	// Description documents the protected upstream dependency and failure impact.
	Description string
	// DefaultPolicy specifies the baseline automatic tripping and recovery thresholds.
	DefaultPolicy Policy
	// LinkedKillSwitchKey optionally binds a manual emergency kill switch that forces the breaker open.
	LinkedKillSwitchKey string
	// ShouldTrip classifies whether an execution error indicates an upstream dependency failure.
	// Client 4xx errors and context.Canceled must never trip the circuit.
	ShouldTrip func(error) bool
}

// TransitionEvent describes a state transition emitted by a Breaker.
type TransitionEvent struct {
	// Key identifies the breaker that transitioned.
	Key string
	// From is the previous circuit state.
	From State
	// To is the new circuit state.
	To State
	// Reason describes the trigger causing the transition.
	Reason string
	// At is the UTC timestamp of the transition.
	At time.Time
	// OpenUntil records when an Open circuit becomes eligible for HalfOpen probing (zero when not Open).
	OpenUntil time.Time
}

// RuntimeSnapshot captures the point-in-time operational state of a single Breaker on the local node.
type RuntimeSnapshot struct {
	// Key identifies the circuit breaker.
	Key string `json:"key"`
	// State is the effective local state (Closed, HalfOpen, or Open).
	State State `json:"state"`
	// ConsecutiveFailures is the current count of consecutive tripping errors.
	ConsecutiveFailures int32 `json:"consecutive_failures"`
	// WindowRequests is the total sampled request count within the active sliding window.
	WindowRequests int64 `json:"window_requests"`
	// WindowFailures is the total tripping failure count within the active sliding window.
	WindowFailures int64 `json:"window_failures"`
	// FailureRateBasisPt is the current sliding-window failure rate in basis points (0..10000).
	FailureRateBasisPt uint16 `json:"failure_rate_basis_pt"`
	// LastTrippedAt records the most recent UTC timestamp when the breaker tripped Open.
	LastTrippedAt *time.Time `json:"last_tripped_at,omitempty"`
	// LastTransitionAt records the most recent UTC state transition timestamp.
	LastTransitionAt *time.Time `json:"last_transition_at,omitempty"`
	// OpenUntil records when the current Open cooldown ends (nil when not Open).
	OpenUntil *time.Time `json:"open_until,omitempty"`
	// LastTripReason records the trigger reason of the most recent trip.
	LastTripReason string `json:"last_trip_reason,omitzero"`
}

// Breaker enforces automatic three-state circuit breaking and optional manual kill-switch force-open.
type Breaker struct {
	def             Definition
	nowFn           func() time.Time
	logger          *slog.Logger
	forceOpenFn     func(context.Context, string) bool
	onStateChange   func(TransitionEvent)
	onCallOutcome   func(context.Context, string, string)
	onTransitionRec func(context.Context, TransitionEvent)

	mu                  sync.Mutex
	policy              Policy
	state               State
	generation          uint64
	window              slidingWindow
	consecutiveFailures int32
	halfOpenInFlight    int32
	halfOpenSuccesses   int32
	openUntil           time.Time
	lastTrippedAt       *time.Time
	lastTransitionAt    *time.Time
	lastTripReason      string
}

// Do executes fn through b when b is non-nil, returning fn's typed result or a fast-fail breaker error.
func Do[T any](ctx context.Context, b *Breaker, fn func(context.Context) (T, error)) (T, error) {
	if b == nil {
		return fn(ctx)
	}
	var out T
	err := b.Execute(ctx, func(callCtx context.Context) error {
		var callErr error
		out, callErr = fn(callCtx)
		return callErr
	})
	return out, err
}

// Key returns the canonical breaker identifier.
func (b *Breaker) Key() string {
	return b.def.Key
}

// Definition returns the immutable compile-time Definition backing b.
func (b *Breaker) Definition() Definition {
	return b.def
}

// Policy returns the active tripping Policy currently enforced by b.
func (b *Breaker) Policy() Policy {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.policy
}

// UpdatePolicy validates and atomically applies p to b.
func (b *Breaker) UpdatePolicy(p Policy) error {
	if err := p.Validate(); err != nil {
		return err
	}
	var transition *TransitionEvent
	b.mu.Lock()
	b.policy = p
	b.window.reconfigure(p.Window)
	now := b.now()
	switch {
	case !p.AutoEnabled:
		if b.state != StateClosed {
			ev := b.transitionLocked(StateClosed, reasonAutoDisabled, now)
			transition = &ev
		} else {
			b.generation++
			b.consecutiveFailures = 0
			b.halfOpenInFlight = 0
			b.halfOpenSuccesses = 0
			b.openUntil = time.Time{}
		}
		b.window.reset()
	case b.state == StateHalfOpen && b.halfOpenSuccesses >= p.HalfOpenMaxProbes:
		ev := b.transitionLocked(StateClosed, reasonPolicyClosed, now)
		b.window.reset()
		transition = &ev
	}
	b.mu.Unlock()
	if transition != nil {
		b.notifyTransition(context.Background(), *transition)
	}
	return nil
}

// Execute invokes fn under the breaker's manual force-open check and automatic three-state machine.
func (b *Breaker) Execute(ctx context.Context, fn func(context.Context) error) error {
	if b.isForcedOpen(ctx) {
		b.recordCall(ctx, outcomeRejectedForcedOpen)
		return ErrForcedOpen
	}
	gen, autoEnabled, probe, allowed, transition := b.beforeCall()
	if transition != nil {
		b.notifyTransition(ctx, *transition)
	}
	if !allowed {
		b.recordCall(ctx, outcomeRejectedOpen)
		return ErrOpen
	}
	completed := false
	defer func() {
		if completed || !autoEnabled {
			return
		}
		if panicTransition := b.afterPanic(gen, probe); panicTransition != nil {
			b.recordCall(ctx, outcomeAllowedErr)
			b.notifyTransition(ctx, *panicTransition)
		}
	}()
	err := fn(ctx)
	completed = true
	if !autoEnabled {
		b.recordPassthroughOutcome(ctx, err)
		return err
	}
	outcome, postTransition := b.afterCall(gen, probe, err)
	b.recordCall(ctx, outcome)
	if postTransition != nil {
		b.notifyTransition(ctx, *postTransition)
	}
	return err
}

// Snapshot returns a point-in-time RuntimeSnapshot of b's local state and sliding-window statistics.
func (b *Breaker) Snapshot() RuntimeSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	effectiveState := b.state
	var openUntilPtr *time.Time
	if effectiveState == StateOpen {
		if !now.Before(b.openUntil) {
			effectiveState = StateHalfOpen
		} else {
			t := b.openUntil
			openUntilPtr = &t
		}
	}
	reqs, fails := b.window.totals(now)
	rateBp := computeFailureRateBasisPt(reqs, fails)
	return RuntimeSnapshot{
		Key:                 b.def.Key,
		State:               effectiveState,
		ConsecutiveFailures: b.consecutiveFailures,
		WindowRequests:      reqs,
		WindowFailures:      fails,
		FailureRateBasisPt:  rateBp,
		LastTrippedAt:       cloneTimePtr(b.lastTrippedAt),
		LastTransitionAt:    cloneTimePtr(b.lastTransitionAt),
		OpenUntil:           openUntilPtr,
		LastTripReason:      b.lastTripReason,
	}
}

// IsForcedOpen reports whether b is currently forced open by its linked manual kill switch.
func (b *Breaker) IsForcedOpen(ctx context.Context) bool {
	if b == nil {
		return false
	}
	return b.isForcedOpen(ctx)
}

// IsOpenOrForcedOpen reports whether b is either manually forced open or currently in automatic StateOpen.
func (b *Breaker) IsOpenOrForcedOpen(ctx context.Context) bool {
	if b == nil {
		return false
	}
	return b.isForcedOpen(ctx) || b.Snapshot().State == StateOpen
}

func (b *Breaker) isForcedOpen(ctx context.Context) bool {
	if b.def.LinkedKillSwitchKey == "" || b.forceOpenFn == nil {
		return false
	}
	return b.forceOpenFn(ctx, b.def.LinkedKillSwitchKey)
}

func (b *Breaker) beforeCall() (uint64, bool, bool, bool, *TransitionEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.policy.AutoEnabled {
		return b.generation, false, false, true, nil
	}
	now := b.now()
	switch b.state {
	case StateClosed:
		return b.generation, true, false, true, nil
	case StateOpen:
		if now.Before(b.openUntil) {
			return b.generation, true, false, false, nil
		}
		ev := b.transitionLocked(StateHalfOpen, reasonCooldownElapsed, now)
		b.halfOpenInFlight = 1
		b.halfOpenSuccesses = 0
		return b.generation, true, true, true, &ev
	case StateHalfOpen:
		if b.halfOpenInFlight+b.halfOpenSuccesses >= b.policy.HalfOpenMaxProbes {
			return b.generation, true, false, false, nil
		}
		b.halfOpenInFlight++
		return b.generation, true, true, true, nil
	default:
		return b.generation, true, false, true, nil
	}
}

func (b *Breaker) afterPanic(gen uint64, probe bool) *TransitionEvent {
	b.mu.Lock()
	defer b.mu.Unlock()
	if gen != b.generation {
		return nil
	}
	if probe && b.halfOpenInFlight > 0 {
		b.halfOpenInFlight--
	}
	if !b.policy.AutoEnabled {
		return nil
	}
	if probe && b.state == StateHalfOpen {
		now := b.now()
		b.consecutiveFailures++
		b.window.record(now, true)
		ev := b.transitionLocked(StateOpen, reasonProbePanic, now)
		return &ev
	}
	return nil
}

func (b *Breaker) afterCall(gen uint64, probe bool, err error) (string, *TransitionEvent) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if probe && gen == b.generation && b.halfOpenInFlight > 0 {
		b.halfOpenInFlight--
	}
	if gen != b.generation || !b.policy.AutoEnabled {
		return classifyOutcome(err, b.def.ShouldTrip), nil
	}
	now := b.now()
	if err == nil {
		return outcomeAllowedOK, b.onSuccessLocked(probe, now)
	}
	if errors.Is(err, context.Canceled) || !b.shouldTrip(err) {
		return outcomeIgnoredErr, nil
	}
	return outcomeAllowedErr, b.onTrippingFailureLocked(probe, now)
}

func (b *Breaker) onSuccessLocked(probe bool, now time.Time) *TransitionEvent {
	b.consecutiveFailures = 0
	b.window.record(now, false)
	if !probe || b.state != StateHalfOpen {
		return nil
	}
	b.halfOpenSuccesses++
	if b.halfOpenSuccesses >= b.policy.HalfOpenMaxProbes {
		ev := b.transitionLocked(StateClosed, reasonProbeSucceeded, now)
		b.window.reset()
		return &ev
	}
	return nil
}

func (b *Breaker) onTrippingFailureLocked(probe bool, now time.Time) *TransitionEvent {
	b.consecutiveFailures++
	b.window.record(now, true)
	if probe && b.state == StateHalfOpen {
		ev := b.transitionLocked(StateOpen, reasonProbeFailed, now)
		return &ev
	}
	if b.state != StateClosed {
		return nil
	}
	if b.policy.ConsecutiveFailures > 0 && b.consecutiveFailures >= b.policy.ConsecutiveFailures {
		ev := b.transitionLocked(StateOpen, reasonConsecutiveFailures, now)
		return &ev
	}
	if b.policy.FailureRateBasisPt > 0 {
		reqs, fails := b.window.totals(now)
		if reqs >= int64(b.policy.MinRequests) && (fails*basisPointsScale) >= reqs*int64(b.policy.FailureRateBasisPt) {
			ev := b.transitionLocked(StateOpen, reasonFailureRate, now)
			return &ev
		}
	}
	return nil
}

func (b *Breaker) transitionLocked(to State, reason string, now time.Time) TransitionEvent {
	from := b.state
	b.state = to
	b.generation++
	b.halfOpenInFlight = 0
	b.halfOpenSuccesses = 0
	t := now.UTC()
	b.lastTransitionAt = &t
	var openUntil time.Time
	if to == StateOpen {
		openUntil = t.Add(b.policy.Cooldown)
		b.openUntil = openUntil
		b.lastTrippedAt = &t
		b.lastTripReason = reason
	} else {
		b.openUntil = time.Time{}
	}
	if to == StateClosed {
		b.consecutiveFailures = 0
	}
	return TransitionEvent{
		Key:       b.def.Key,
		From:      from,
		To:        to,
		Reason:    reason,
		At:        t,
		OpenUntil: openUntil,
	}
}

func (b *Breaker) recordPassthroughOutcome(ctx context.Context, err error) {
	b.recordCall(ctx, classifyOutcome(err, b.def.ShouldTrip))
}

func (b *Breaker) recordCall(ctx context.Context, outcome string) {
	if b.onCallOutcome != nil {
		b.onCallOutcome(ctx, b.def.Key, outcome)
	}
}

func (b *Breaker) notifyTransition(ctx context.Context, ev TransitionEvent) {
	if b.onTransitionRec != nil {
		b.onTransitionRec(ctx, ev)
	}
	if b.logger != nil {
		lvl := slog.LevelInfo
		if ev.To == StateOpen {
			lvl = slog.LevelWarn
		}
		b.logger.LogAttrs(ctx, lvl, "circuit_breaker_state_changed",
			slog.String("breaker", ev.Key),
			slog.String("from_state", ev.From.String()),
			slog.String("to_state", ev.To.String()),
			slog.String("reason", ev.Reason),
		)
	}
	if b.onStateChange != nil {
		b.onStateChange(ev)
	}
}

func (b *Breaker) shouldTrip(err error) bool {
	if b.def.ShouldTrip == nil {
		return err != nil
	}
	return b.def.ShouldTrip(err)
}

func (b *Breaker) now() time.Time {
	if b.nowFn != nil {
		return b.nowFn().UTC()
	}
	return time.Now().UTC()
}

func classifyOutcome(err error, shouldTrip func(error) bool) string {
	if err == nil {
		return outcomeAllowedOK
	}
	if errors.Is(err, context.Canceled) {
		return outcomeIgnoredErr
	}
	if shouldTrip != nil && !shouldTrip(err) {
		return outcomeIgnoredErr
	}
	return outcomeAllowedErr
}

func computeFailureRateBasisPt(reqs, fails int64) uint16 {
	if reqs <= 0 || fails <= 0 {
		return 0
	}
	clamped := min(max((fails*basisPointsScale)/reqs, 0), basisPointsScale)
	return uint16(clamped)
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}
