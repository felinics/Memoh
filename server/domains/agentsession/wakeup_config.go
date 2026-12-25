package agentsession

import (
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
)

const (
	defaultWakeupWorkers = 16
	defaultWakeupTimeout = 10 * time.Second
)

var pgSchemaIdentPattern = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// WakeupConfig configures the isolated-schema River wakeup queue for AgentCore.
// WakeupRiverSchema is fixed to agentcore_jobs for YAML/env/JSON Schema configuration so
// migrations, API enqueuers, workers, and observability queries remain aligned.
type WakeupConfig struct {
	WakeupRiverSchema string        `json:"-"`
	WakeupWorkers     int           `json:"wakeup_workers" doc:"Maximum concurrent River workers processing agentcore_wakeups (defaults to 16)"`
	WakeupTimeout     time.Duration `json:"wakeup_timeout" doc:"Per-attempt timeout for AgentCore session wakeup jobs (defaults to 10s)"`
	WakeupMaxAttempts int           `json:"wakeup_max_attempts" doc:"Maximum total attempts including the initial attempt for AgentCore session wakeup jobs (defaults to 5)"`
}

// DefaultWakeupConfig returns fail-safe defaults for isolated wakeup workers.
func DefaultWakeupConfig() WakeupConfig {
	return WakeupConfig{
		WakeupRiverSchema: public.DefaultWakeupRiverSchema,
		WakeupWorkers:     defaultWakeupWorkers,
		WakeupTimeout:     defaultWakeupTimeout,
		WakeupMaxAttempts: public.DefaultWakeupMaxAttempts,
	}
}

// Validate enforces dedicated non-public River schema isolation and positive wakeup worker
// concurrency, timeout, and total attempt settings.
func (c WakeupConfig) Validate() error {
	var errs []error
	schema := strings.TrimSpace(c.WakeupRiverSchema)
	if schema == "" || schema == "public" || !pgSchemaIdentPattern.MatchString(schema) {
		errs = append(errs, errors.New("agentcore: wakeup_river_schema must be a valid non-public PostgreSQL identifier"))
	}
	if c.WakeupWorkers < 1 {
		errs = append(errs, errors.New("agentcore: wakeup_workers must be >= 1"))
	}
	if c.WakeupTimeout <= 0 {
		errs = append(errs, errors.New("agentcore: wakeup_timeout must be > 0"))
	}
	if c.WakeupMaxAttempts < 1 {
		errs = append(errs, errors.New("agentcore: wakeup_max_attempts must be >= 1"))
	}
	return errors.Join(errs...)
}

// Normalized returns a copy of c with zero or blank fields filled from DefaultWakeupConfig.
// Explicit non-empty invalid schemas (such as "public") are preserved so Validate rejects them fail-closed.
func (c WakeupConfig) Normalized() WakeupConfig {
	def := DefaultWakeupConfig()
	if strings.TrimSpace(c.WakeupRiverSchema) == "" {
		c.WakeupRiverSchema = def.WakeupRiverSchema
	} else {
		c.WakeupRiverSchema = strings.TrimSpace(c.WakeupRiverSchema)
	}
	if c.WakeupWorkers <= 0 {
		c.WakeupWorkers = def.WakeupWorkers
	}
	if c.WakeupTimeout <= 0 {
		c.WakeupTimeout = def.WakeupTimeout
	}
	if c.WakeupMaxAttempts <= 0 {
		c.WakeupMaxAttempts = def.WakeupMaxAttempts
	}
	return c
}

func normalizeWakeupConfig(cfg WakeupConfig) WakeupConfig {
	return cfg.Normalized()
}
