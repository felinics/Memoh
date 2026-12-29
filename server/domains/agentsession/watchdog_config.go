package agentsession

import (
	"errors"
	"fmt"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/watchdog"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
)

// WatchdogConfig bounds recovery sweeps and wakeup retries.
type WatchdogConfig struct {
	WakeupMaxAttempts int           `json:"wakeup_max_attempts" schema:"range=1..8" doc:"Total attempts per new wakeup job including the first (1..8; defaults to 5)"`
	Interval          time.Duration `json:"interval" doc:"Delay between recovery sweeps (defaults to 15s; interval + max_backoff + probe_timeout must be <= 1h)"`
	BaseBackoff       time.Duration `json:"base_backoff" doc:"Initial retry delay after a wakeup without session progress (defaults to 15s)"`
	MaxBackoff        time.Duration `json:"max_backoff" doc:"Maximum retry delay for a session without progress (defaults to 5m)"`
	ProbeTimeout      time.Duration `json:"probe_timeout" doc:"Per-entry deadline for Redis claim, PostgreSQL inspection, Redis CAS and wakeup enqueue (defaults to 10s)"`
	ClaimTTL          time.Duration `json:"claim_ttl" doc:"How long a replica owns a recovery entry (defaults to 15s; must exceed probe_timeout at millisecond precision)"`
}

// DefaultWatchdogConfig returns the recovery loop defaults.
func DefaultWatchdogConfig() WatchdogConfig {
	return WatchdogConfig{
		WakeupMaxAttempts: public.DefaultWakeupMaxAttempts,
		Interval:          watchdog.DefaultInterval,
		BaseBackoff:       watchdog.DefaultBaseBackoff,
		MaxBackoff:        watchdog.DefaultMaxBackoff,
		ProbeTimeout:      watchdog.DefaultProbeTimeout,
		ClaimTTL:          watchdog.DefaultClaimTTL,
	}
}

// Validate leaves at least half of the session safety TTL for recovery retries.
func (c WatchdogConfig) Validate() error {
	var errs []error
	if c.WakeupMaxAttempts < 1 || c.WakeupMaxAttempts > maxWakeupAttempts {
		errs = append(errs, errors.New("agent_watchdog.wakeup_max_attempts must be 1..8 including the initial attempt"))
	}
	for _, field := range []struct {
		name  string
		value time.Duration
	}{
		{"interval", c.Interval},
		{"base_backoff", c.BaseBackoff},
		{"max_backoff", c.MaxBackoff},
		{"probe_timeout", c.ProbeTimeout},
		{"claim_ttl", c.ClaimTTL},
	} {
		if field.value <= 0 || field.value > watchdog.MaxRecoveryWindow {
			errs = append(errs, fmt.Errorf("agentcore: watchdog %s must be > 0 and <= %s", field.name, watchdog.MaxRecoveryWindow))
		}
	}
	if c.MaxBackoff < c.BaseBackoff {
		errs = append(errs, errors.New("agentcore: watchdog max_backoff must be >= base_backoff"))
	}
	if c.ClaimTTL.Truncate(time.Millisecond) <= c.ProbeTimeout {
		errs = append(errs, errors.New("agentcore: watchdog claim_ttl must exceed probe_timeout at millisecond precision"))
	}
	// Bound each duration before adding them so an oversized input cannot overflow the sum.
	if len(errs) == 0 && c.Interval+c.MaxBackoff+c.ProbeTimeout > watchdog.MaxRecoveryWindow {
		errs = append(errs, fmt.Errorf("agentcore: watchdog interval + max_backoff + probe_timeout must be <= %s (half of Redis session safety TTL)", watchdog.MaxRecoveryWindow))
	}
	return errors.Join(errs...)
}
