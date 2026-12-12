// Package circuitbreaker provides domain-agnostic, in-memory three-state automatic circuit breakers
// with sliding-window failure tracking, consecutive-failure fast tripping, hot policy updates,
// manual force-open overrides, and OpenTelemetry instrumentation.
package circuitbreaker

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	// StateClosed indicates normal operation where calls pass through and outcomes are sampled.
	StateClosed State = 0
	// StateHalfOpen indicates cooldown elapsed and bounded probe calls test upstream recovery.
	StateHalfOpen State = 1
	// StateOpen indicates the circuit tripped and calls fail fast until Cooldown elapses.
	StateOpen State = 2

	// MinConsecutiveFailures is the minimum non-zero consecutive failure threshold allowed.
	MinConsecutiveFailures int32 = 2
	// MaxConsecutiveFailures is the maximum consecutive failure threshold allowed.
	MaxConsecutiveFailures int32 = 1000
	// MinFailureRateBasisPt is the minimum non-zero failure rate threshold (10%).
	MinFailureRateBasisPt uint16 = 1000
	// MaxFailureRateBasisPt is the maximum failure rate threshold (100%).
	MaxFailureRateBasisPt uint16 = 10_000
	// MinRequestsLower is the minimum request sample floor for failure-rate tripping.
	MinRequestsLower int32 = 5
	// MinRequestsUpper is the maximum request sample floor for failure-rate tripping.
	MinRequestsUpper int32 = 100_000
	// MinWindow is the shortest supported sliding observation window.
	MinWindow = 5 * time.Second
	// MaxWindow is the longest supported sliding observation window.
	MaxWindow = time.Hour
	// MinCooldown is the shortest supported open-state cooldown period.
	MinCooldown = 5 * time.Second
	// MaxCooldown is the longest supported open-state cooldown period.
	MaxCooldown = time.Hour
	// MinHalfOpenProbes is the minimum concurrent probe allowance in half-open state.
	MinHalfOpenProbes int32 = 1
	// MaxHalfOpenProbes is the maximum concurrent probe allowance in half-open state.
	MaxHalfOpenProbes int32 = 100

	defaultConsecutiveFailures int32  = 5
	defaultFailureRateBasisPt  uint16 = 5000
	defaultMinRequests         int32  = 20
	defaultWindow                     = 30 * time.Second
	defaultCooldown                   = 30 * time.Second
	defaultHalfOpenProbes      int32  = 2
	paramMin                          = "min"
	paramMax                          = "max"
)

var (
	reBreakerKey = regexp.MustCompile(`^[a-z][a-z0-9_.]{2,127}$`)

	// ErrOpen is returned when a call is rejected because the automatic circuit breaker is open or half-open probes are saturated.
	ErrOpen = errors.New("circuitbreaker: circuit is open")
	// ErrForcedOpen is returned when a call is rejected by a linked manual emergency kill switch.
	ErrForcedOpen = errors.New("circuitbreaker: circuit is forced open by kill switch")
	// ErrUnknownBreaker is returned when validating or looking up an unregistered circuit breaker key.
	ErrUnknownBreaker = errors.New("circuitbreaker: unknown breaker key")
	// ErrInvalidPolicy is returned when a circuit breaker definition or policy violates safety bounds.
	ErrInvalidPolicy = errors.New("circuitbreaker: invalid policy")
)

// State represents the lifecycle state of an automatic circuit breaker.
type State int32

// ValidationError wraps a sentinel circuit breaker error with structured field-level violations.
type ValidationError struct {
	// Sentinel is the underlying sentinel error (ErrUnknownBreaker or ErrInvalidPolicy).
	Sentinel error
	// Message is the safe human-readable validation summary.
	Message string
	// Violations lists the structured field-level validation failures.
	Violations []apperr.FieldViolation
}

// Policy defines automatic tripping and recovery thresholds for a circuit breaker.
type Policy struct {
	// AutoEnabled controls whether automatic tripping is active. When false, calls pass through while metrics remain observable.
	AutoEnabled bool `json:"auto_enabled"`
	// ConsecutiveFailures opens the circuit immediately after N consecutive tripping errors (0 disables this rule).
	ConsecutiveFailures int32 `json:"consecutive_failures"`
	// FailureRateBasisPt opens the circuit when the sliding-window failure rate reaches this threshold in 0..10000 basis points (0 disables this rule).
	FailureRateBasisPt uint16 `json:"failure_rate_basis_pt"`
	// MinRequests sets the minimum sampled calls inside Window required before FailureRateBasisPt can trip the circuit.
	MinRequests int32 `json:"min_requests"`
	// Window defines the sliding time window over which calls and failures are counted.
	Window time.Duration `json:"window"`
	// Cooldown defines how long the breaker stays Open before transitioning to HalfOpen to probe recovery.
	Cooldown time.Duration `json:"cooldown"`
	// HalfOpenMaxProbes bounds how many probe calls must succeed in HalfOpen state to close the circuit.
	HalfOpenMaxProbes int32 `json:"half_open_max_probes"`
}

// DefaultPolicy returns conservative production defaults for an external upstream dependency.
func DefaultPolicy() Policy {
	return Policy{
		AutoEnabled:         true,
		ConsecutiveFailures: defaultConsecutiveFailures,
		FailureRateBasisPt:  defaultFailureRateBasisPt,
		MinRequests:         defaultMinRequests,
		Window:              defaultWindow,
		Cooldown:            defaultCooldown,
		HalfOpenMaxProbes:   defaultHalfOpenProbes,
	}
}

// String returns the canonical lowercase name of s ("closed", "half_open", or "open").
func (s State) String() string {
	switch s {
	case StateClosed:
		return "closed"
	case StateHalfOpen:
		return "half_open"
	case StateOpen:
		return "open"
	default:
		return "unknown"
	}
}

// Error implements the standard error interface.
func (e *ValidationError) Error() string {
	if e == nil {
		return ""
	}
	if e.Sentinel == nil {
		return e.Message
	}
	return e.Sentinel.Error() + ": " + e.Message
}

// Unwrap returns the underlying sentinel error for errors.Is checks.
func (e *ValidationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Sentinel
}

// Validate verifies that p satisfies all numeric bounds and declares at least one trigger condition.
func (p Policy) Validate() error {
	var violations []apperr.FieldViolation
	violations = append(violations, validateTriggerBounds(p)...)
	violations = append(violations, validateTimingBounds(p)...)
	if p.ConsecutiveFailures == 0 && p.FailureRateBasisPt == 0 {
		violations = append(violations, apperr.FieldViolation{
			Field:       "consecutive_failures",
			Code:        apperr.ViolationRequired,
			Description: "at least one trigger condition (consecutive_failures or failure_rate_basis_pt) must be positive",
		})
	}
	if len(violations) > 0 {
		return newValidationError(ErrInvalidPolicy, violations[0].Description, violations...)
	}
	return nil
}

func rangeParams(minVal, maxVal int) map[string]string {
	return map[string]string{
		paramMin: strconv.Itoa(minVal),
		paramMax: strconv.Itoa(maxVal),
	}
}

func validateTriggerBounds(p Policy) []apperr.FieldViolation {
	var out []apperr.FieldViolation
	if p.ConsecutiveFailures != 0 && (p.ConsecutiveFailures < MinConsecutiveFailures || p.ConsecutiveFailures > MaxConsecutiveFailures) {
		out = append(out, apperr.FieldViolation{
			Field:       "consecutive_failures",
			Code:        apperr.ViolationOutOfRange,
			Description: "must be 0 or between 2 and 1000",
			Params:      rangeParams(int(MinConsecutiveFailures), int(MaxConsecutiveFailures)),
		})
	}
	if p.FailureRateBasisPt != 0 && (p.FailureRateBasisPt < MinFailureRateBasisPt || p.FailureRateBasisPt > MaxFailureRateBasisPt) {
		out = append(out, apperr.FieldViolation{
			Field:       "failure_rate_basis_pt",
			Code:        apperr.ViolationOutOfRange,
			Description: "must be 0 or between 1000 and 10000 basis points",
			Params:      rangeParams(int(MinFailureRateBasisPt), int(MaxFailureRateBasisPt)),
		})
	}
	if p.MinRequests < MinRequestsLower || p.MinRequests > MinRequestsUpper {
		out = append(out, apperr.FieldViolation{
			Field:       "min_requests",
			Code:        apperr.ViolationOutOfRange,
			Description: "must be between 5 and 100000",
			Params:      rangeParams(int(MinRequestsLower), int(MinRequestsUpper)),
		})
	}
	return out
}

func validateTimingBounds(p Policy) []apperr.FieldViolation {
	var out []apperr.FieldViolation
	if p.Window < MinWindow || p.Window > MaxWindow {
		out = append(out, apperr.FieldViolation{
			Field:       "window_seconds",
			Code:        apperr.ViolationOutOfRange,
			Description: "must be between 5 and 3600 seconds",
			Params:      rangeParams(int(MinWindow.Seconds()), int(MaxWindow.Seconds())),
		})
	}
	if p.Cooldown < MinCooldown || p.Cooldown > MaxCooldown {
		out = append(out, apperr.FieldViolation{
			Field:       "cooldown_seconds",
			Code:        apperr.ViolationOutOfRange,
			Description: "must be between 5 and 3600 seconds",
			Params:      rangeParams(int(MinCooldown.Seconds()), int(MaxCooldown.Seconds())),
		})
	}
	if p.HalfOpenMaxProbes < MinHalfOpenProbes || p.HalfOpenMaxProbes > MaxHalfOpenProbes {
		out = append(out, apperr.FieldViolation{
			Field:       "half_open_max_probes",
			Code:        apperr.ViolationOutOfRange,
			Description: "must be between 1 and 100",
			Params:      rangeParams(int(MinHalfOpenProbes), int(MaxHalfOpenProbes)),
		})
	}
	return out
}

func newValidationError(sentinel error, msg string, violations ...apperr.FieldViolation) *ValidationError {
	return &ValidationError{
		Sentinel:   sentinel,
		Message:    msg,
		Violations: violations,
	}
}

func validateBreakerKey(field, key string) error {
	if !reBreakerKey.MatchString(key) {
		return newValidationError(
			ErrInvalidPolicy,
			fmt.Sprintf("invalid %s %q", field, key),
			apperr.FieldViolation{
				Field:       field,
				Code:        apperr.ViolationInvalidFormat,
				Description: "must start with a lowercase letter and use 3 to 128 lowercase letters, digits, underscores, or dots",
			},
		)
	}
	return nil
}
