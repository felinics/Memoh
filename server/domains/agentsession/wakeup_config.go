package agentsession

import (
	"cmp"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
)

const (
	defaultWakeupWorkers      = 16
	defaultMaxActiveTurns     = 1024
	defaultWakeupTimeout      = 10 * time.Second
	defaultTurnHandoffTimeout = 5 * time.Second
	maxWakeupAttempts         = 8
)

var pgSchemaIdentPattern = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// WakeupConfig configures the isolated-schema River wakeup queue for AgentCore.
// WakeupRiverSchema is fixed to agentcore_jobs for YAML/env/JSON Schema configuration so
// migrations, API enqueuers, workers, and observability queries remain aligned.
type WakeupConfig struct {
	WakeupRiverSchema  string        `json:"-"`
	WakeupWorkers      int           `json:"wakeup_workers"`
	MaxActiveTurns     int           `json:"max_active_turns,omitzero"`
	WakeupTimeout      time.Duration `json:"wakeup_timeout"`
	WakeupMaxAttempts  int           `json:"wakeup_max_attempts"`
	TurnHandoffTimeout time.Duration `json:"-"`
}

// DefaultWakeupConfig returns fail-safe defaults for isolated wakeup workers.
func DefaultWakeupConfig() WakeupConfig {
	return WakeupConfig{
		WakeupRiverSchema:  public.DefaultWakeupRiverSchema,
		WakeupWorkers:      defaultWakeupWorkers,
		MaxActiveTurns:     defaultMaxActiveTurns,
		WakeupTimeout:      defaultWakeupTimeout,
		WakeupMaxAttempts:  public.DefaultWakeupMaxAttempts,
		TurnHandoffTimeout: defaultTurnHandoffTimeout,
	}
}

// Validate enforces dedicated non-public River schema isolation and positive wakeup worker
// concurrency, active turn capacity, timeout, and total attempt settings.
func (c WakeupConfig) Validate() error {
	var errs []error
	schema := strings.TrimSpace(c.WakeupRiverSchema)
	if schema == "" || schema == "public" || !pgSchemaIdentPattern.MatchString(schema) {
		errs = append(errs, errors.New("agentcore: wakeup_river_schema must be a valid non-public PostgreSQL identifier"))
	}
	if c.WakeupWorkers < 1 {
		errs = append(errs, errors.New("agentcore: wakeup_workers must be >= 1"))
	}
	if c.MaxActiveTurns < 1 {
		errs = append(errs, errors.New("agentcore: max_active_turns must be >= 1"))
	}
	if c.WakeupTimeout <= 0 {
		errs = append(errs, errors.New("agentcore: wakeup_timeout must be > 0"))
	}
	if c.WakeupMaxAttempts < 1 || c.WakeupMaxAttempts > maxWakeupAttempts {
		errs = append(errs, errors.New("agent_worker.wakeup_max_attempts must be 1..8 including the initial attempt"))
	}
	if c.TurnHandoffTimeout <= 0 {
		errs = append(errs, errors.New("agentcore: turn_handoff_timeout must be > 0"))
	}
	return errors.Join(errs...)
}

// Normalized returns a copy of c with zero or blank fields filled from DefaultWakeupConfig.
// Explicit non-empty invalid schemas (such as "public") are preserved so Validate rejects them fail-closed.
func (c WakeupConfig) Normalized() WakeupConfig {
	def := DefaultWakeupConfig()
	c.WakeupRiverSchema = cmp.Or(strings.TrimSpace(c.WakeupRiverSchema), def.WakeupRiverSchema)
	if c.WakeupWorkers <= 0 {
		c.WakeupWorkers = def.WakeupWorkers
	}
	if c.MaxActiveTurns <= 0 {
		c.MaxActiveTurns = def.MaxActiveTurns
	}
	if c.WakeupTimeout <= 0 {
		c.WakeupTimeout = def.WakeupTimeout
	}
	if c.WakeupMaxAttempts <= 0 {
		c.WakeupMaxAttempts = def.WakeupMaxAttempts
	}
	if c.TurnHandoffTimeout <= 0 {
		c.TurnHandoffTimeout = def.TurnHandoffTimeout
	}
	return c
}

func normalizeWakeupConfig(cfg WakeupConfig) WakeupConfig {
	return cfg.Normalized()
}

func applyIsolatedWakeupWorkerConfig(base kerneljobs.WorkerConfig, cfg WakeupConfig) kerneljobs.WorkerConfig {
	out := fillWorkerConfigDefaults(base)
	out.Schema = cfg.WakeupRiverSchema
	out.PeriodicSchema = ""
	// Scheduled waits, rescue and event maintenance need the isolated River leader.
	out.LeaderElectionDisabled = false
	out.PeriodicSchedulerDisabled = true
	out.FetchOnlyKnownKinds = true
	out.JobTimeout = cfg.WakeupTimeout
	out.RescueStuckJobsAfter = max(cfg.WakeupTimeout*wakeupRescueTimeoutMultiple, minWakeupRescueStuckAfter)
	if out.RescueStuckJobsAfter <= out.JobTimeout {
		out.RescueStuckJobsAfter = out.JobTimeout + minWakeupRescueStuckAfter
	}
	out.QueueWorkers = map[string]int{
		public.WakeupQueueName: cfg.WakeupWorkers,
	}
	if polling, ok := base.QueuePolling[public.WakeupQueueName]; ok {
		out.QueuePolling = map[string]kerneljobs.QueuePollingConfig{
			public.WakeupQueueName: polling,
		}
	} else {
		out.QueuePolling = nil
	}
	return out
}
