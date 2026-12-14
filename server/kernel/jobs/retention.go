package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/riverqueue/river"
)

const periodicCleanupJobKind = "kernel.periodic_cleanup"

// CleanupSpec configures a periodic local DB batch cleanup task.
type CleanupSpec struct {
	// ID uniquely identifies this periodic cleanup across the Registry.
	ID string
	// Queue names the target River queue for scheduled and manual runs (defaults to QueueDefault when empty).
	Queue string
	// Interval sets the periodic cadence (and UniqueOpts.ByPeriod when Timeout < Interval).
	Interval time.Duration
	// Timeout bounds a single cleanup execution (must be positive and < RescueStuckJobsAfter).
	Timeout time.Duration
	// BatchLimit bounds rows deleted per DeleteBatch call (must be positive).
	BatchLimit int
	// MaxBatches caps total batch iterations per run (must be positive).
	MaxBatches int
	// RunOnStart controls whether an immediate run is scheduled on initial registration (defaults to true when nil).
	RunOnStart *bool
	// MissedRunPolicy controls overdue recovery (defaults to MissedRunSkip; MissedRunCatchUp replays missed logical timestamps).
	MissedRunPolicy MissedRunPolicy
	// MaxCatchUpPerTick bounds how many overdue logical runs MissedRunCatchUp enqueues per tick (defaults to 10 when 0).
	MaxCatchUpPerTick int
	// Now optionally overrides the clock passed to DeleteBatch (defaults to time.Now().UTC).
	Now func() time.Time
	// DeleteBatch deletes up to limit expired rows in a bounded statement and returns rows deleted.
	DeleteBatch func(ctx context.Context, now time.Time, limit int) (deleted int64, err error)
}

type (
	periodicCleanupJobArgs struct {
		CleanupID    string     `json:"cleanup_id"`
		LogicalRunAt *time.Time `json:"logical_run_at,omitzero"`
	}

	cleanupDispatcherWorker struct {
		river.WorkerDefaults[periodicCleanupJobArgs]
		reg *Registry
	}
)

// RegisterPeriodicCleanup registers a bounded batch deletion job on spec.Queue (or QueueDefault when empty)
// with RunOnStart defaulting to true and automatic deduplication (ByArgs + ByPeriod when Timeout < Interval,
// or active-state ByArgs uniqueness without ByPeriod when Timeout >= Interval).
func RegisterPeriodicCleanup(reg *Registry, spec CleanupSpec) {
	if reg == nil {
		return
	}
	id := strings.TrimSpace(spec.ID)
	queueName := resolvePeriodicQueue(spec.Queue)

	reg.mu.Lock()
	defer reg.mu.Unlock()

	if errs := validateCleanupRegistration(id, spec); len(errs) > 0 {
		reg.registrationErrs = append(reg.registrationErrs, errs...)
	}
	policy, maxCatchUp := reg.validatePeriodicPolicyLocked("periodic cleanup", id, spec.MissedRunPolicy, spec.MaxCatchUpPerTick)
	if !reg.claimPeriodicIDLocked(id, queueName, spec.Timeout, "") {
		return
	}
	ensurePeriodicDispatcherLocked(
		reg,
		&reg.cleanupWired,
		periodicCleanupJobKind,
		"periodic cleanup",
		&cleanupDispatcherWorker{reg: reg},
		reg.cleanupRunners,
		func(a periodicCleanupJobArgs) (string, *time.Time) { return a.CleanupID, a.LogicalRunAt },
	)

	runFn := func(ctx context.Context, logicalRunAt *time.Time) error {
		return observePeriodicRun(ctx, reg.periodicMetrics, id, PeriodicKindCleanup, func() error {
			return executePeriodicCleanup(ctx, id, spec, logicalRunAt, reg.periodicMetrics, reg.currentLogger())
		})
	}
	reg.cleanupRunners[id] = periodicExecEntry{timeout: spec.Timeout, run: runFn}
	reg.periodicRunners[id] = func(ctx context.Context) error { return runFn(ctx, nil) }

	if spec.Interval <= 0 {
		return
	}
	runOnStart := spec.RunOnStart == nil || *spec.RunOnStart
	reg.periodicEntries = append(reg.periodicEntries, buildCleanupScheduleEntry(id, queueName, spec.Timeout, spec.Interval, policy, maxCatchUp, runOnStart))
}

func buildCleanupScheduleEntry(
	id, queueName string,
	timeout, period time.Duration,
	policy MissedRunPolicy,
	maxCatchUp int,
	runOnStart bool,
) periodicScheduleEntry {
	return periodicScheduleEntry{
		id:              id,
		kind:            PeriodicKindCleanup,
		queue:           queueName,
		scheduleSpec:    formatIntervalScheduleSpec(period),
		interval:        period,
		schedule:        river.PeriodicInterval(period),
		missedRunPolicy: policy,
		maxCatchUp:      maxCatchUp,
		runOnStart:      runOnStart,
		buildScheduled: func(logicalRunAt *time.Time) (JobArgs, *river.InsertOpts) {
			return periodicCleanupJobArgs{CleanupID: id, LogicalRunAt: logicalRunAt}, cleanupInsertOpts(queueName, timeout, period)
		},
		buildManual: func() (JobArgs, *river.InsertOpts) {
			return periodicCleanupJobArgs{CleanupID: id}, &river.InsertOpts{
				Queue:       queueName,
				MaxAttempts: periodicMaxAttempts,
				UniqueOpts:  activeStateUniqueOpts(),
			}
		},
	}
}

func cleanupInsertOpts(queueName string, timeout, period time.Duration) *river.InsertOpts {
	return &river.InsertOpts{
		Queue:       queueName,
		MaxAttempts: periodicMaxAttempts,
		UniqueOpts:  periodicUniqueOpts(timeout, period),
	}
}

func (periodicCleanupJobArgs) Kind() string { return periodicCleanupJobKind }

func (periodicCleanupJobArgs) InsertPolicy() InsertOpts {
	return InsertOpts{Queue: QueueDefault, MaxAttempts: periodicMaxAttempts}
}

func (w *cleanupDispatcherWorker) Timeout(job *river.Job[periodicCleanupJobArgs]) time.Duration {
	if job == nil || w.reg == nil {
		return 0
	}
	w.reg.mu.RLock()
	entry := w.reg.cleanupRunners[job.Args.CleanupID]
	w.reg.mu.RUnlock()
	return entry.timeout
}

func (w *cleanupDispatcherWorker) Work(ctx context.Context, job *river.Job[periodicCleanupJobArgs]) error {
	w.reg.mu.RLock()
	entry, ok := w.reg.cleanupRunners[job.Args.CleanupID]
	w.reg.mu.RUnlock()
	if !ok {
		return Cancel(fmt.Errorf("jobs: unknown periodic cleanup %q", job.Args.CleanupID))
	}
	return entry.run(ctx, job.Args.LogicalRunAt)
}

func validateCleanupRegistration(id string, spec CleanupSpec) []error {
	var errs []error
	if spec.Interval <= 0 {
		errs = append(errs, fmt.Errorf("jobs: periodic cleanup %q Interval must be > 0", id))
	}
	if spec.BatchLimit <= 0 {
		errs = append(errs, fmt.Errorf("jobs: periodic cleanup %q BatchLimit must be > 0", id))
	}
	if spec.MaxBatches <= 0 {
		errs = append(errs, fmt.Errorf("jobs: periodic cleanup %q MaxBatches must be > 0", id))
	}
	if spec.DeleteBatch == nil {
		errs = append(errs, fmt.Errorf("jobs: periodic cleanup %q must provide a non-nil DeleteBatch", id))
	}
	return errs
}

func executePeriodicCleanup(
	ctx context.Context,
	id string,
	spec CleanupSpec,
	logicalRunAt *time.Time,
	metrics *periodicMetricsRecorder,
	logger *slog.Logger,
) error {
	now := resolveExecutionClock(spec.Now, logicalRunAt)
	var totalDeleted int64
	for range spec.MaxBatches {
		if err := ctx.Err(); err != nil {
			metrics.recordCleanup(ctx, id, totalDeleted, false)
			return fmt.Errorf("jobs: periodic cleanup %q stopped: %w", id, err)
		}
		deleted, err := spec.DeleteBatch(ctx, now, spec.BatchLimit)
		if err != nil {
			metrics.recordCleanup(ctx, id, totalDeleted, false)
			return fmt.Errorf("jobs: periodic cleanup %q: %w", id, err)
		}
		totalDeleted += deleted
		if deleted < int64(spec.BatchLimit) {
			metrics.recordCleanup(ctx, id, totalDeleted, false)
			return nil
		}
	}
	metrics.recordCleanup(ctx, id, totalDeleted, true)
	if logger != nil {
		logger.WarnContext(ctx, "jobs_cleanup_budget_hit",
			slog.String("cleanup_id", id),
			slog.Int("max_batches", spec.MaxBatches),
			slog.Int("batch_limit", spec.BatchLimit),
			slog.Int64("deleted", totalDeleted),
		)
	}
	return nil
}
