package benchlib

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

const (
	// DefaultMaxGoroutineDelta is the default maximum permitted post-cooldown goroutine growth in embedded mode.
	DefaultMaxGoroutineDelta = 32
)

// P1Check records the outcome of one P1 stability gate invariant.
type P1Check struct {
	// Name identifies the invariant (e.g., "unexpected_5xx_zero", "river_drained_zero_dlq").
	Name string `json:"name"`
	// Passed reports whether the invariant succeeded.
	Passed bool `json:"passed"`
	// Actual summarizes the observed measurement.
	Actual string `json:"actual"`
	// Expected summarizes the required threshold.
	Expected string `json:"expected"`
	// Detail carries optional diagnostic context when Passed is false or noteworthy.
	Detail string `json:"detail,omitzero"`
}

// DomainAssertion evaluates additional domain-specific P1 invariants against telemetry and scenario results.
type DomainAssertion func(ctx context.Context, tc *TelemetryCollector, res *ScenarioResult) ([]P1Check, error)

// P1Assertions configures and evaluates the embedded P1 stability gate for a scenario result.
type P1Assertions struct {
	// MaxGoroutineDelta bounds goroutine growth after cooldown when embedded Go runtime telemetry is enabled.
	MaxGoroutineDelta int
	// Extra registers optional scenario or host-module assertions (e.g., idle-tenant write amplification or ledger balance).
	Extra []DomainAssertion
}

// DefaultP1Assertions returns the standard P1 stability gate with DefaultMaxGoroutineDelta.
func DefaultP1Assertions(extra ...DomainAssertion) P1Assertions {
	return P1Assertions{
		MaxGoroutineDelta: DefaultMaxGoroutineDelta,
		Extra:             extra,
	}
}

// Evaluate populates res.P1Checks and res.P1Passed, returning a descriptive error when any check fails.
func (p P1Assertions) Evaluate(ctx context.Context, tc *TelemetryCollector, res *ScenarioResult) error {
	maxG := p.MaxGoroutineDelta
	if maxG <= 0 {
		maxG = DefaultMaxGoroutineDelta
	}

	checks := []P1Check{
		checkUnexpectedErrorsZero(res),
		checkIdleInTxZero(res),
		checkRiverDrainedZeroDLQ(res),
	}
	if res.Telemetry.GoRuntime.Enabled {
		checks = append(checks, checkGoroutineDeltaBounded(res, maxG))
	}

	for _, fn := range p.Extra {
		if fn == nil {
			continue
		}
		extraChecks, err := fn(ctx, tc, res)
		if err != nil {
			checks = append(checks, P1Check{
				Name:     "domain_assertion_error",
				Passed:   false,
				Actual:   err.Error(),
				Expected: "nil error",
			})
			continue
		}
		checks = append(checks, extraChecks...)
	}

	allPassed := true
	var failed []string
	for _, c := range checks {
		if !c.Passed {
			allPassed = false
			failed = append(failed, fmt.Sprintf("%s (got %s, want %s)", c.Name, c.Actual, c.Expected))
		}
	}
	res.P1Checks = checks
	res.P1Passed = allPassed
	if !allPassed {
		return fmt.Errorf("scenario %s failed P1 gate: %s", res.ID, strings.Join(failed, "; "))
	}
	return nil
}

func checkUnexpectedErrorsZero(res *ScenarioResult) P1Check {
	detail := ""
	if len(res.Stats.ErrorSamples) > 0 {
		detail = strings.Join(res.Stats.ErrorSamples, " | ")
	}
	return P1Check{
		Name:     "unexpected_5xx_zero",
		Passed:   res.Stats.UnexpectedErr.Count == 0,
		Actual:   strconv.FormatInt(res.Stats.UnexpectedErr.Count, 10),
		Expected: "0",
		Detail:   detail,
	}
}

func checkIdleInTxZero(res *ScenarioResult) P1Check {
	return P1Check{
		Name:     "idle_in_transaction_zero",
		Passed:   res.Telemetry.IdleInTransaction == 0,
		Actual:   strconv.FormatInt(res.Telemetry.IdleInTransaction, 10),
		Expected: "0",
	}
}

func checkRiverDrainedZeroDLQ(res *ScenarioResult) P1Check {
	rj := res.Telemetry.RiverJobs
	ok := rj.Pending == 0 && rj.Running == 0 && rj.Discarded == 0
	return P1Check{
		Name:     "river_drained_zero_dead_letter",
		Passed:   ok,
		Actual:   fmt.Sprintf("pending=%d running=%d discarded=%d", rj.Pending, rj.Running, rj.Discarded),
		Expected: "pending=0 running=0 discarded=0",
	}
}

func checkGoroutineDeltaBounded(res *ScenarioResult, maxDelta int) P1Check {
	delta := res.Telemetry.GoRuntime.GoroutineDelta
	return P1Check{
		Name:     "goroutine_delta_bounded",
		Passed:   delta <= maxDelta,
		Actual:   fmt.Sprintf("%+d (before=%d after=%d)", delta, res.Telemetry.GoRuntime.GoroutinesBefore, res.Telemetry.GoRuntime.GoroutinesAfter),
		Expected: fmt.Sprintf("<= +%d", maxDelta),
	}
}
