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

// CleanupSpec configures a Type 2 periodic local DB batch cleanup task on the isolated maintenance queue.
type CleanupSpec struct {
	// ID uniquely identifies this periodic cleanup across the Registry.
	ID string
	// Interval sets the periodic cadence (and UniqueOpts.ByPeriod when Timeout < Interval).
	Interval time.Duration
	// Timeout bounds a single cleanup execution (must be positive and < RescueStuckJobsAfter).
	Timeout time.Duration
	// BatchLimit bounds rows deleted per DeleteBatch call (must be positive).
	BatchLimit int
	// MaxBatches caps total batch iterations per run (must be positive).
	MaxBatches int
	// RunOnStart controls whether an immediate run is scheduled on leader start (defaults to true when nil).
	RunOnStart *bool
	// Now optionally overrides the clock passed to DeleteBatch (defaults to time.Now().UTC).
	Now func() time.Time
	// DeleteBatch deletes up to limit expired rows in a bounded statement and returns rows deleted.
	DeleteBatch func(ctx context.Context, now time.Time, limit int) (deleted int64, err error)
}

type (
	periodicCleanupJobArgs struct {
		CleanupID string `json:"cleanup_id"`
	}

	cleanupDispatcherWorker struct {
		river.WorkerDefaults[periodicCleanupJobArgs]
		reg *Registry
	}
)

// RegisterPeriodicCleanup registers a Type 2 bounded batch deletion job on the maintenance queue
// with RunOnStart defaulting to true and automatic deduplication (ByArgs + ByPeriod when Timeout < Interval,
// or active-state ByArgs uniqueness without ByPeriod when Timeout >= Interval).
func RegisterPeriodicCleanup(reg *Registry, spec CleanupSpec) {
	if reg == nil {
		return
	}
	id := strings.TrimSpace(spec.ID)

	reg.mu.Lock()
	defer reg.mu.Unlock()

	if errs := validateCleanupRegistration(id, spec); len(errs) > 0 {
		reg.registrationErrs = append(reg.registrationErrs, errs...)
	}
	if !reg.claimPeriodicIDLocked(id, QueueMaintenance, spec.Timeout, "") {
		return
	}
	reg.ensureCleanupDispatcherLocked()

	runFn := func(ctx context.Context) error {
		return executePeriodicCleanup(ctx, id, spec, reg.currentLogger())
	}
	reg.cleanupRunners[id] = periodicExecEntry{timeout: spec.Timeout, run: runFn}
	reg.periodicRunners[id] = runFn

	if spec.Interval <= 0 {
		return
	}
	runOnStart := true
	if spec.RunOnStart != nil {
		runOnStart = *spec.RunOnStart
	}
	period := spec.Interval
	timeout := spec.Timeout
	pj := river.NewPeriodicJob(
		river.PeriodicInterval(period),
		func() (river.JobArgs, *river.InsertOpts) {
			return periodicCleanupJobArgs{CleanupID: id}, cleanupInsertOpts(timeout, period)
		},
		&river.PeriodicJobOpts{ID: id, RunOnStart: runOnStart},
	)
	reg.periodicJobs = append(reg.periodicJobs, pj)
}

func cleanupInsertOpts(timeout, period time.Duration) *river.InsertOpts {
	return &river.InsertOpts{
		Queue:       QueueMaintenance,
		MaxAttempts: periodicMaxAttempts,
		UniqueOpts:  periodicUniqueOpts(timeout, period),
	}
}

func (periodicCleanupJobArgs) Kind() string { return periodicCleanupJobKind }

func (periodicCleanupJobArgs) InsertPolicy() InsertOpts {
	return InsertOpts{Queue: QueueMaintenance, MaxAttempts: periodicMaxAttempts}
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
	return entry.run(ctx)
}

func (r *Registry) ensureCleanupDispatcherLocked() {
	if r.cleanupWired {
		return
	}
	r.cleanupWired = true
	if !r.kindSet[periodicCleanupJobKind] {
		r.kindSet[periodicCleanupJobKind] = true
		r.kinds = append(r.kinds, periodicCleanupJobKind)
	}
	w := &cleanupDispatcherWorker{reg: r}
	if err := river.AddWorkerSafely(r.workers, w); err != nil {
		r.registrationErrs = append(r.registrationErrs, fmt.Errorf("jobs: wire cleanup dispatcher: %w", err))
		return
	}
	r.executors[periodicCleanupJobKind] = func(ctx context.Context, args JobArgs, _ ExecMeta) error {
		typed, err := coerceJobArgs[periodicCleanupJobArgs](args)
		if err != nil {
			return err
		}
		return r.RunPeriodic(ctx, typed.CleanupID)
	}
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

func executePeriodicCleanup(ctx context.Context, id string, spec CleanupSpec, logger *slog.Logger) error {
	now := resolveClock(spec.Now)
	var totalDeleted int64
	for range spec.MaxBatches {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("jobs: periodic cleanup %q stopped: %w", id, err)
		}
		deleted, err := spec.DeleteBatch(ctx, now, spec.BatchLimit)
		if err != nil {
			return fmt.Errorf("jobs: periodic cleanup %q: %w", id, err)
		}
		totalDeleted += deleted
		if deleted < int64(spec.BatchLimit) {
			return nil
		}
	}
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
