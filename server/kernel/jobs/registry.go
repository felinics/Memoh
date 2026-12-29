package jobs

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"go.opentelemetry.io/otel/metric"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

// Supported failure-recovery strategies declared via TaskSpec.Recovery.
const (
	// RecoverySweeper indicates a registered periodic scanner (ScannerID) re-discovers and re-enqueues failed work.
	RecoverySweeper RecoveryKind = "sweeper"
	// RecoveryOnDiscard indicates the task's OnDiscard callback performs compensating cleanup or alerts on final failure.
	RecoveryOnDiscard RecoveryKind = "on_discard"
	// RecoveryDisposable indicates permanent job loss is explicitly acceptable for the documented Reason.
	RecoveryDisposable RecoveryKind = "disposable"
)

// RecoveryKind classifies how a background task recovers when a job is permanently discarded.
type RecoveryKind string

// Recovery declares the mandatory failure-recovery strategy for a registered task's discarded jobs.
type Recovery struct {
	// Kind selects the recovery strategy (RecoverySweeper, RecoveryOnDiscard, or RecoveryDisposable).
	Kind RecoveryKind
	// ScannerID names the registered periodic scanner or ticker when Kind is RecoverySweeper.
	ScannerID string
	// Reason documents why permanent job loss is acceptable when Kind is RecoveryDisposable.
	Reason string
}

// TaskSpec configures a typed background task worker registered via RegisterTask.
// Target Queue, MaxAttempts, and optional Unique/Priority/Tags policy are declared on T.InsertPolicy().
type TaskSpec[T JobArgs] struct {
	// Timeout bounds execution duration for each attempt (must be positive and < RescueStuckJobsAfter).
	Timeout time.Duration
	// Recovery declares the mandatory failure-recovery strategy for discarded jobs of this task.
	Recovery Recovery
	// Handle executes a single job attempt.
	Handle func(ctx context.Context, job Job[T]) error
	// OnDiscard executes once with a detached 5s context when Handle returns Cancel(err),
	// exhausts MaxAttempts, or panics on its final attempt.
	OnDiscard func(ctx context.Context, job Job[T], lastErr error) error
	// NextRetry optionally overrides the retry backoff timestamp for failed attempts.
	// Returning a zero time.Time defers to River's default retry schedule.
	NextRetry func(job Job[T]) time.Time
}

// Registry tracks typed queues, guarded task workers, and periodic job primitives for validation and wiring.
type Registry struct {
	mu               sync.RWMutex
	workers          *river.Workers
	queues           map[string]QueueConfig
	kinds            []string
	kindSet          map[string]bool
	taskSpecs        []taskRecord
	taskDefaults     map[string]InsertOpts
	executors        map[string]func(ctx context.Context, args JobArgs, meta ExecMeta) error
	retryCalculators map[string]func(args JobArgs, meta ExecMeta) (time.Time, error)
	errorDiscarders  map[string]func(ctx context.Context, row *rivertype.JobRow, lastErr error) error
	panicDiscarders  map[string]func(ctx context.Context, row *rivertype.JobRow, panicVal any) error
	periodicEntries  []periodicScheduleEntry
	isolatedJobs     []*river.PeriodicJob
	periodicRecords  []periodicRecord
	periodicIDSet    map[string]bool
	periodicRunners  map[string]func(ctx context.Context) error
	fanoutRunners    map[string]periodicExecEntry
	cleanupRunners   map[string]periodicExecEntry
	tickerRunners    map[string]periodicExecEntry
	fanoutWired      bool
	cleanupWired     bool
	tickerWired      bool
	fanoutMetrics    *fanoutMetricsRecorder
	periodicMetrics  *periodicMetricsRecorder
	logger           atomic.Pointer[slog.Logger]
	registrationErrs []error
}

type taskRecord struct {
	kind        string
	queue       string
	timeout     time.Duration
	maxAttempts int
	recovery    Recovery
	hasHandle   bool
	hasDiscard  bool
}

type periodicRecord struct {
	id         string
	queue      string
	timeout    time.Duration
	targetKind string
}

type periodicExecEntry struct {
	timeout time.Duration
	run     func(ctx context.Context, logicalRunAt *time.Time) error
	resume  func(ctx context.Context, output []byte) error
}

type taskWorker[T JobArgs] struct {
	river.WorkerDefaults[T]
	timeout     time.Duration
	maxAttempts int
	handle      func(ctx context.Context, job Job[T]) error
	onDiscard   func(ctx context.Context, job Job[T], lastErr error) error
	nextRetry   func(job Job[T]) time.Time
}

// NewRegistry creates an empty worker Registry with zero pre-seeded queues.
// Callers declare queues explicitly via DefineQueue or DefineQueueWithConfig.
func NewRegistry() *Registry {
	return &Registry{
		workers:          river.NewWorkers(),
		queues:           make(map[string]QueueConfig),
		kindSet:          make(map[string]bool),
		taskDefaults:     make(map[string]InsertOpts),
		executors:        make(map[string]func(ctx context.Context, args JobArgs, meta ExecMeta) error),
		retryCalculators: make(map[string]func(args JobArgs, meta ExecMeta) (time.Time, error)),
		errorDiscarders:  make(map[string]func(ctx context.Context, row *rivertype.JobRow, lastErr error) error),
		panicDiscarders:  make(map[string]func(ctx context.Context, row *rivertype.JobRow, panicVal any) error),
		periodicIDSet:    make(map[string]bool),
		periodicRunners:  make(map[string]func(ctx context.Context) error),
		fanoutRunners:    make(map[string]periodicExecEntry),
		cleanupRunners:   make(map[string]periodicExecEntry),
		tickerRunners:    make(map[string]periodicExecEntry),
		fanoutMetrics:    newFanoutMetricsRecorder(),
		periodicMetrics:  newPeriodicMetricsRecorder(),
	}
}

// RegisterTask registers a strongly-typed background task worker with policy derived from
// T.InsertPolicy(), mandatory Recovery declaration, reflection-time secret/opaque field validation,
// automatic OnDiscard invocation, optional custom NextRetry backoff, and an in-memory executor for jobstest.Drain.
func RegisterTask[T JobArgs](reg *Registry, spec TaskSpec[T]) {
	if reg == nil {
		return
	}
	var zero T
	kind := strings.TrimSpace(zero.Kind())
	policy := zero.InsertPolicy()
	queueName := strings.TrimSpace(policy.Queue)
	maxAttempts := policy.MaxAttempts

	reg.mu.Lock()
	defer reg.mu.Unlock()

	reg.taskSpecs = append(reg.taskSpecs, taskRecord{
		kind:        kind,
		queue:       queueName,
		timeout:     spec.Timeout,
		maxAttempts: maxAttempts,
		recovery:    spec.Recovery,
		hasHandle:   spec.Handle != nil,
		hasDiscard:  spec.OnDiscard != nil,
	})
	if kind == "" {
		reg.registrationErrs = append(reg.registrationErrs, errors.New("jobs: task kind must not be empty"))
		return
	}
	if err := validateJobArgsType(reflect.TypeFor[T]()); err != nil {
		reg.registrationErrs = append(reg.registrationErrs, fmt.Errorf("jobs: task %q args type invalid: %w", kind, err))
	}
	if reg.kindSet[kind] {
		reg.registrationErrs = append(reg.registrationErrs, fmt.Errorf("jobs: duplicate task kind %q", kind))
		return
	}
	reg.kindSet[kind] = true
	reg.kinds = append(reg.kinds, kind)

	w := &taskWorker[T]{
		timeout:     spec.Timeout,
		maxAttempts: maxAttempts,
		handle:      spec.Handle,
		onDiscard:   spec.OnDiscard,
		nextRetry:   spec.NextRetry,
	}
	if err := river.AddWorkerSafely(reg.workers, w); err != nil {
		reg.registrationErrs = append(reg.registrationErrs, fmt.Errorf("jobs: register worker %q: %w", kind, err))
		return
	}

	reg.taskDefaults[kind] = InsertOpts{
		Queue:       queueName,
		Priority:    policy.Priority,
		MaxAttempts: maxAttempts,
		Tags:        slices.Clone(policy.Tags),
		Unique:      cloneUniqueOpts(policy.Unique),
	}
	registerTaskHooks(reg, kind, queueName, maxAttempts, w, spec)
}

// DefineQueue declares a named queue with a bounded max worker concurrency and returns its typed Queue handle.
func (r *Registry) DefineQueue(name string, maxWorkers int) Queue {
	return r.DefineQueueWithConfig(name, QueueConfig{MaxWorkers: maxWorkers})
}

// DefineQueueIfAbsent declares a named queue with maxWorkers only if not already registered,
// preserving any existing QueueConfig and always returning the valid Queue handle for non-empty names.
func (r *Registry) DefineQueueIfAbsent(name string, maxWorkers int) Queue {
	return r.DefineQueueWithConfigIfAbsent(name, QueueConfig{MaxWorkers: maxWorkers})
}

// DefineQueueWithConfig declares a named queue with worker concurrency and optional per-queue
// polling overrides, returning its typed Queue handle.
func (r *Registry) DefineQueueWithConfig(name string, cfg QueueConfig) Queue {
	trimmed := strings.TrimSpace(name)
	if r == nil {
		return Queue{name: trimmed}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if trimmed == "" {
		r.registrationErrs = append(r.registrationErrs, errors.New("jobs: queue name must not be empty"))
		return Queue{}
	}
	r.queues[trimmed] = cfg
	return Queue{name: trimmed}
}

// DefineQueueWithConfigIfAbsent declares a named queue with cfg only if not already registered,
// preserving any existing QueueConfig and always returning the valid Queue handle for non-empty names.
func (r *Registry) DefineQueueWithConfigIfAbsent(name string, cfg QueueConfig) Queue {
	trimmed := strings.TrimSpace(name)
	if r == nil {
		return Queue{name: trimmed}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if trimmed == "" {
		r.registrationErrs = append(r.registrationErrs, errors.New("jobs: queue name must not be empty"))
		return Queue{}
	}
	if _, exists := r.queues[trimmed]; !exists {
		r.queues[trimmed] = cfg
	}
	return Queue{name: trimmed}
}

// Validate checks all declared queues, task specs, fanout scanners, cleanups, and tickers for fail-fast startup safety.
func (r *Registry) Validate(rescueStuckJobsAfter time.Duration) error {
	if r == nil {
		return errors.New("jobs: registry must not be nil")
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	errs := slices.Clone(r.registrationErrs)
	errs = append(errs, r.validateQueuesLocked()...)
	errs = append(errs, r.validateTasksLocked(rescueStuckJobsAfter)...)
	errs = append(errs, r.validatePeriodicsLocked(rescueStuckJobsAfter)...)
	return errors.Join(errs...)
}

// Queues returns a copy of registered queue names and concurrency caps.
func (r *Registry) Queues() map[string]int {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]int, len(r.queues))
	for name, qc := range r.queues {
		out[name] = qc.MaxWorkers
	}
	return out
}

// QueueConfigs returns a copy of all registered queue configurations including per-queue polling overrides.
func (r *Registry) QueueConfigs() map[string]QueueConfig {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return maps.Clone(r.queues)
}

// Kinds returns a sorted list of registered job kinds.
func (r *Registry) Kinds() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := slices.Clone(r.kinds)
	slices.Sort(out)
	return out
}

// PeriodicIDs returns a sorted list of registered periodic scanner, cleanup, and ticker IDs.
func (r *Registry) PeriodicIDs() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.periodicIDSet))
	for id := range r.periodicIDSet {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// TaskDefaults returns the registered InsertPolicy defaults for kind, if registered.
func (r *Registry) TaskDefaults(kind string) (InsertOpts, bool) {
	if r == nil {
		return InsertOpts{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	opts, ok := r.taskDefaults[kind]
	if !ok {
		return InsertOpts{}, false
	}
	opts.Tags = slices.Clone(opts.Tags)
	opts.Unique = cloneUniqueOpts(opts.Unique)
	return opts, true
}

// Execute invokes a registered task's in-memory executor directly without PostgreSQL (used by jobstest.Drain).
func (r *Registry) Execute(ctx context.Context, args JobArgs, meta ExecMeta) error {
	if r == nil {
		return errors.New("jobs: Execute requires a non-nil registry")
	}
	if args == nil {
		return errors.New("jobs: Execute requires non-nil args")
	}
	kind := args.Kind()
	r.mu.RLock()
	fn, ok := r.executors[kind]
	r.mu.RUnlock()
	if !ok {
		return fmt.Errorf("jobs: no registered executor for kind %q", kind)
	}
	return fn(ctx, args, meta)
}

// NextRetry evaluates the registered TaskSpec.NextRetry hook for args in memory (used by jobstest.Drain).
// Reports ok=false when no custom NextRetry callback is registered for args.Kind().
func (r *Registry) NextRetry(args JobArgs, meta ExecMeta) (time.Time, bool) {
	if r == nil || args == nil {
		return time.Time{}, false
	}
	r.mu.RLock()
	fn, ok := r.retryCalculators[args.Kind()]
	r.mu.RUnlock()
	if !ok {
		return time.Time{}, false
	}
	ts, err := fn(args, meta)
	if err != nil {
		return time.Time{}, false
	}
	return ts, true
}

// RunPeriodic executes a registered fanout scanner, periodic cleanup, or periodic ticker by ID directly in memory.
func (r *Registry) RunPeriodic(ctx context.Context, id string) error {
	if r == nil {
		return errors.New("jobs: RunPeriodic requires a non-nil registry")
	}
	r.mu.RLock()
	fn, ok := r.periodicRunners[strings.TrimSpace(id)]
	r.mu.RUnlock()
	if !ok {
		return fmt.Errorf("jobs: unknown periodic job ID %q", id)
	}
	return fn(ctx)
}

// SetMeterProvider configures the OTel MeterProvider used by fanout, cleanup, and periodic metrics recorded through r.
func (r *Registry) SetMeterProvider(mp metric.MeterProvider) {
	if r == nil || mp == nil {
		return
	}
	r.fanoutMetrics.setMeterProvider(mp)
	r.periodicMetrics.setMeterProvider(mp)
}

// SetLogger configures the structured logger used by periodic fanout and cleanup budget warnings on r.
func (r *Registry) SetLogger(logger *slog.Logger) {
	if r == nil {
		return
	}
	r.logger.Store(logger)
}

func (r *Registry) currentLogger() *slog.Logger {
	if r == nil {
		return nil
	}
	return r.logger.Load()
}

func (r *Registry) snapshotPeriodicEntries() []periodicScheduleEntry {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.periodicEntries)
}

func (r *Registry) discardKinds() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.errorDiscarders) == 0 {
		return nil
	}
	out := make([]string, 0, len(r.errorDiscarders))
	for kind := range r.errorDiscarders {
		out = append(out, kind)
	}
	slices.Sort(out)
	return out
}

func (r *Registry) invokeErrorDiscard(ctx context.Context, row *rivertype.JobRow, lastErr error) (bool, error) {
	if r == nil || row == nil {
		return false, nil
	}
	r.mu.RLock()
	fn, ok := r.errorDiscarders[row.Kind]
	r.mu.RUnlock()
	if !ok {
		return false, nil
	}
	return true, fn(ctx, row, lastErr)
}

func (r *Registry) invokePanicDiscard(ctx context.Context, row *rivertype.JobRow, panicVal any) (bool, error) {
	if r == nil || row == nil {
		return false, nil
	}
	r.mu.RLock()
	fn, ok := r.panicDiscarders[row.Kind]
	r.mu.RUnlock()
	if !ok {
		return false, nil
	}
	return true, fn(ctx, row, panicVal)
}

func (r *Registry) validateQueuesLocked() []error {
	var errs []error
	for qName, qc := range r.queues {
		if strings.TrimSpace(qName) == "" {
			errs = append(errs, errors.New("jobs: registered queue name must not be empty"))
		}
		if qc.MaxWorkers <= 0 {
			errs = append(errs, fmt.Errorf("jobs: queue %q must have maxWorkers > 0 (got %d)", qName, qc.MaxWorkers))
		}
		if qc.FetchPollInterval < 0 {
			errs = append(errs, fmt.Errorf("jobs: queue %q fetch_poll_interval must not be negative (got %s)", qName, qc.FetchPollInterval))
		}
		if qc.FetchCooldown < 0 {
			errs = append(errs, fmt.Errorf("jobs: queue %q fetch_cooldown must not be negative (got %s)", qName, qc.FetchCooldown))
		}
	}
	return errs
}

func (r *Registry) validateTasksLocked(rescueStuckJobsAfter time.Duration) []error {
	var errs []error
	for _, rec := range r.taskSpecs {
		if rec.kind == "" {
			continue
		}
		if !rec.hasHandle {
			errs = append(errs, fmt.Errorf("jobs: task %q must provide a non-nil Handle", rec.kind))
		}
		if rec.maxAttempts <= 0 {
			errs = append(errs, fmt.Errorf("jobs: task %q InsertPolicy().MaxAttempts must be > 0 (got %d)", rec.kind, rec.maxAttempts))
		}
		errs = append(errs, r.validateQueueAndTimeoutLocked("task", rec.kind, rec.queue, rec.timeout, rescueStuckJobsAfter)...)
		errs = append(errs, r.validateTaskRecoveryLocked(rec)...)
	}
	return errs
}

func (r *Registry) validateTaskRecoveryLocked(rec taskRecord) []error {
	switch rec.recovery.Kind {
	case RecoverySweeper:
		scannerID := strings.TrimSpace(rec.recovery.ScannerID)
		if scannerID == "" {
			return []error{fmt.Errorf("jobs: task %q with RecoverySweeper must set non-empty Recovery.ScannerID", rec.kind)}
		}
		var errs []error
		if !r.periodicIDSet[scannerID] {
			errs = append(errs, fmt.Errorf("jobs: task %q Recovery.ScannerID %q is not a registered periodic job", rec.kind, scannerID))
		}
		errs = append(errs, validateSweeperCooldownUnique(rec.kind, r.taskDefaults[rec.kind].Unique)...)
		return errs
	case RecoveryOnDiscard:
		if !rec.hasDiscard {
			return []error{fmt.Errorf("jobs: task %q with RecoveryOnDiscard must provide a non-nil OnDiscard handler", rec.kind)}
		}
		return nil
	case RecoveryDisposable:
		if strings.TrimSpace(rec.recovery.Reason) == "" {
			return []error{fmt.Errorf("jobs: task %q with RecoveryDisposable must set non-empty Recovery.Reason", rec.kind)}
		}
		return nil
	default:
		return []error{fmt.Errorf("jobs: task %q must declare valid Recovery.Kind (got %q)", rec.kind, rec.recovery.Kind)}
	}
}

func (r *Registry) validatePeriodicsLocked(rescueStuckJobsAfter time.Duration) []error {
	var errs []error
	for _, rec := range r.periodicRecords {
		if rec.id == "" {
			continue
		}
		errs = append(errs, r.validateQueueAndTimeoutLocked("periodic job", rec.id, rec.queue, rec.timeout, rescueStuckJobsAfter)...)
		if rec.targetKind != "" && !r.kindSet[rec.targetKind] {
			errs = append(errs, fmt.Errorf("jobs: fanout scanner %q references unregistered target task kind %q", rec.id, rec.targetKind))
		}
	}
	return errs
}

func (r *Registry) validateQueueAndTimeoutLocked(
	label, name, queue string,
	timeout, rescueStuckJobsAfter time.Duration,
) []error {
	var errs []error
	if queue == "" {
		errs = append(errs, fmt.Errorf("jobs: %s %q must reference a declared Queue", label, name))
	} else if qc, ok := r.queues[queue]; !ok || qc.MaxWorkers <= 0 {
		errs = append(errs, fmt.Errorf("jobs: %s %q references undeclared or zero-worker queue %q", label, name, queue))
	}
	if timeout <= 0 {
		errs = append(errs, fmt.Errorf("jobs: %s %q Timeout must be > 0", label, name))
	} else if rescueStuckJobsAfter > 0 && timeout >= rescueStuckJobsAfter {
		errs = append(errs, fmt.Errorf("jobs: %s %q Timeout (%s) must be less than rescue_stuck_jobs_after (%s)", label, name, timeout, rescueStuckJobsAfter))
	}
	return errs
}

// Timeout returns the bounded execution timeout configured on the TaskSpec.
func (w *taskWorker[T]) Timeout(*river.Job[T]) time.Duration {
	return w.timeout
}

// NextRetry delegates to TaskSpec.NextRetry when configured, or returns zero time.Time{}
// to defer to River's default exponential retry schedule.
func (w *taskWorker[T]) NextRetry(rjob *river.Job[T]) time.Time {
	if w.nextRetry == nil || rjob == nil {
		return time.Time{}
	}
	return w.nextRetry(jobFromRiver(rjob))
}

// Work converts the River job row into a facade Job[T], populates ScopedJobArgs diagnostic
// tags, and runs Handle. Explicit Cancel(err) and remote cancellations trigger OnDiscard here
// because River skips ErrorHandler.HandleError for cancelled jobs; non-cancel final-attempt
// errors defer OnDiscard to riverErrorHandler.HandleError so River soft-stop interruptions never
// fire OnDiscard prematurely while preserving original panic unwinding.
func (w *taskWorker[T]) Work(ctx context.Context, rjob *river.Job[T]) error {
	applyScopedJobArgsTags(ctx, rjob.Args)
	return w.executeRiver(ctx, jobFromRiver(rjob))
}

func (w *taskWorker[T]) executeRiver(ctx context.Context, job Job[T]) error {
	if w.handle == nil {
		return errors.New("jobs: task handler must not be nil")
	}
	err := w.invokeRiverHandle(ctx, job)
	if err == nil {
		return nil
	}
	isCancel := IsCancel(err)
	isRemoteCancel := !isCancel && errors.Is(context.Cause(ctx), rivertype.ErrJobCancelledRemotely)
	if IsSnooze(err) && !isRemoteCancel {
		return err
	}
	if w.onDiscard != nil && (isCancel || isRemoteCancel) {
		causeErr := err
		if isRemoteCancel {
			causeErr = context.Cause(ctx)
		}
		discardErr := runOnDiscardError(ctx, job, causeErr, w.onDiscard)
		if discardErr == nil {
			_ = river.MetadataSet(ctx, metadataKeyOnDiscardDone, true)
			return err
		}
		_ = river.MetadataSet(ctx, metadataKeyOnDiscardPending, true)
		return errors.Join(err, fmt.Errorf("jobs: on_discard (%s): %w", job.Args.Kind(), discardErr))
	}
	// Pre-stage pending metadata before River's retried JobSetStateDiscarded commits so a
	// transient DB outage during HandleError still leaves the discarded row reconcilable.
	if w.onDiscard != nil && job.MaxAttempts > 0 && job.Attempt >= job.MaxAttempts {
		_ = river.MetadataSet(ctx, metadataKeyOnDiscardPending, true)
	}
	return err
}

func (w *taskWorker[T]) invokeRiverHandle(ctx context.Context, job Job[T]) error {
	if w.onDiscard == nil || job.MaxAttempts <= 0 || job.Attempt < job.MaxAttempts {
		return w.handle(ctx, job)
	}
	// Pre-stage pending metadata before a final-attempt panic unwinds so River's retried
	// JobSetStateDiscarded persists the marker even if HandlePanic hits a transient DB outage.
	completed := false
	defer func() {
		if !completed {
			_ = river.MetadataSet(ctx, metadataKeyOnDiscardPending, true)
		}
	}()
	err := w.handle(ctx, job)
	completed = true
	return err
}

func (w *taskWorker[T]) executeInMemory(ctx context.Context, job Job[T]) error {
	if w.handle == nil {
		return errors.New("jobs: task handler must not be nil")
	}
	err := w.handle(ctx, job)
	if err == nil || IsSnooze(err) {
		return err
	}
	if w.onDiscard != nil && shouldTriggerDiscard(err, job.Attempt, job.MaxAttempts) {
		if discardErr := runOnDiscardError(ctx, job, err, w.onDiscard); discardErr != nil {
			return errors.Join(err, fmt.Errorf("jobs: on_discard (%s): %w", job.Args.Kind(), discardErr))
		}
	}
	return err
}

func registerTaskHooks[T JobArgs](
	reg *Registry,
	kind, queueName string,
	maxAttempts int,
	w *taskWorker[T],
	spec TaskSpec[T],
) {
	reg.executors[kind] = func(ctx context.Context, args JobArgs, meta ExecMeta) error {
		typed, err := coerceJobArgs[T](args)
		if err != nil {
			return err
		}
		job := buildInMemoryJob(typed, meta, queueName, maxAttempts)
		return executeInMemoryTask(ctx, w, job)
	}
	if spec.NextRetry != nil {
		reg.retryCalculators[kind] = func(args JobArgs, meta ExecMeta) (time.Time, error) {
			typed, err := coerceJobArgs[T](args)
			if err != nil {
				return time.Time{}, err
			}
			return spec.NextRetry(buildInMemoryJob(typed, meta, queueName, maxAttempts)), nil
		}
	}
	if spec.OnDiscard != nil {
		onDiscard := spec.OnDiscard
		reg.errorDiscarders[kind] = func(ctx context.Context, row *rivertype.JobRow, lastErr error) error {
			args, err := decodeDiscardJobArgs[T](kind, "on_discard", row.EncodedArgs)
			if err != nil {
				return err
			}
			return runOnDiscardError(ctx, jobFromRow(row, args), lastErr, onDiscard)
		}
		reg.panicDiscarders[kind] = func(ctx context.Context, row *rivertype.JobRow, panicVal any) error {
			args, err := decodeDiscardJobArgs[T](kind, "panic on_discard", row.EncodedArgs)
			if err != nil {
				return err
			}
			return runOnDiscardOnPanic(ctx, jobFromRow(row, args), panicVal, onDiscard)
		}
	}
}

func decodeDiscardJobArgs[T JobArgs](kind, stage string, encoded []byte) (T, error) {
	var args T
	if len(encoded) == 0 {
		return args, nil
	}
	if err := json.Unmarshal(encoded, &args); err != nil {
		return args, fmt.Errorf("jobs: decode args for %s (%s): %w", stage, kind, err)
	}
	return args, nil
}

func executeInMemoryTask[T JobArgs](ctx context.Context, w *taskWorker[T], job Job[T]) error {
	applyScopedJobArgsTags(ctx, job.Args)
	if w.onDiscard == nil || job.MaxAttempts <= 0 || job.Attempt < job.MaxAttempts {
		return w.executeInMemory(ctx, job)
	}
	// In-memory Execute has no River JobExecutor to call riverErrorHandler.HandlePanic,
	// so invoke OnDiscard on final-attempt panic here while preserving untouched unwinding in River Work.
	returned := false
	defer func() {
		if returned {
			return
		}
		rec := recover()
		_ = runOnDiscardOnPanic(ctx, job, rec, w.onDiscard)
		panic(rec)
	}()
	err := w.executeInMemory(ctx, job)
	returned = true
	return err
}

func runOnDiscardError[T JobArgs](
	ctx context.Context,
	job Job[T],
	lastErr error,
	onDiscard func(ctx context.Context, job Job[T], lastErr error) error,
) error {
	discardCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultDiscardTimeout)
	defer cancel()
	return onDiscard(discardCtx, job, lastErr)
}

func runOnDiscardOnPanic[T JobArgs](
	ctx context.Context,
	job Job[T],
	panicVal any,
	onDiscard func(ctx context.Context, job Job[T], lastErr error) error,
) (retErr error) {
	discardCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultDiscardTimeout)
	defer cancel()
	defer func() {
		// Prevent a panicking OnDiscard callback from masking the original handler panic.
		if nested := recover(); nested != nil {
			retErr = fmt.Errorf("jobs: on_discard panicked (%s): %v", job.Args.Kind(), nested)
		}
	}()
	var panicErr error
	if recErr, ok := panicVal.(error); ok {
		panicErr = fmt.Errorf("jobs: task %s panicked: %w", job.Args.Kind(), recErr)
	} else {
		panicErr = fmt.Errorf("jobs: task %s panicked: %v", job.Args.Kind(), panicVal)
	}
	return onDiscard(discardCtx, job, panicErr)
}

func validateSweeperCooldownUnique(kind string, u *UniqueOpts) []error {
	if u == nil || !u.ByArgs || u.ByPeriod <= 0 {
		return []error{fmt.Errorf(
			"jobs: task %q with RecoverySweeper must configure InsertPolicy().Unique with ByArgs=true and ByPeriod > 0",
			kind,
		)}
	}
	if !slices.Contains(u.ByState, JobStateDiscarded) || !slices.Contains(u.ByState, JobStateCancelled) {
		return []error{fmt.Errorf(
			"jobs: task %q with RecoverySweeper must include JobStateDiscarded and JobStateCancelled in InsertPolicy().Unique.ByState",
			kind,
		)}
	}
	return nil
}

func applyScopedJobArgsTags[T JobArgs](ctx context.Context, args T) {
	scoped, ok := any(args).(ScopedJobArgs)
	if !ok {
		return
	}
	tenantID, userID := scoped.LogScope()
	tags := make(map[string]string, 2)
	if trimmed := strings.TrimSpace(tenantID); trimmed != "" {
		tags["tenant_id"] = trimmed
	}
	if trimmed := strings.TrimSpace(userID); trimmed != "" {
		tags["user_id"] = trimmed
	}
	if len(tags) > 0 {
		telemetry.SetDiagnosticTags(ctx, tags)
	}
}

func jobFromRiver[T JobArgs](rjob *river.Job[T]) Job[T] {
	return jobFromRow(rjob.JobRow, rjob.Args)
}

func jobFromRow[T JobArgs](row *rivertype.JobRow, args T) Job[T] {
	return Job[T]{
		ID:          row.ID,
		Args:        args,
		Attempt:     row.Attempt,
		MaxAttempts: row.MaxAttempts,
		Queue:       row.Queue,
		CreatedAt:   row.CreatedAt,
		ScheduledAt: row.ScheduledAt,
		AttemptedAt: normalizeOptionalUTC(row.AttemptedAt),
		Tags:        slices.Clone(row.Tags),
		Metadata:    slices.Clone(row.Metadata),
		Errors:      convertAttemptErrors(row.Errors),
	}
}

func shouldTriggerDiscard(err error, attempt, maxAttempts int) bool {
	if err == nil || IsSnooze(err) {
		return false
	}
	if IsCancel(err) {
		return true
	}
	return maxAttempts > 0 && attempt >= maxAttempts
}

func buildInMemoryJob[T JobArgs](args T, meta ExecMeta, defaultQueue string, defaultMaxAttempts int) Job[T] {
	attempt := meta.Attempt
	if attempt <= 0 {
		attempt = 1
	}
	maxAttempts := meta.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = defaultMaxAttempts
	}
	if maxAttempts <= 0 {
		maxAttempts = 1
	}
	queue := meta.Queue
	if queue == "" {
		queue = defaultQueue
	}
	createdAt := meta.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	scheduledAt := meta.ScheduledAt
	if scheduledAt.IsZero() {
		scheduledAt = createdAt
	}
	return Job[T]{
		ID:          meta.ID,
		Args:        args,
		Attempt:     attempt,
		MaxAttempts: maxAttempts,
		Queue:       queue,
		CreatedAt:   createdAt,
		ScheduledAt: scheduledAt,
		AttemptedAt: normalizeOptionalUTC(meta.AttemptedAt),
		Tags:        slices.Clone(meta.Tags),
		Metadata:    slices.Clone(meta.Metadata),
		Errors:      slices.Clone(meta.Errors),
	}
}

func coerceJobArgs[T JobArgs](args JobArgs) (T, error) {
	if typed, ok := args.(T); ok {
		return typed, nil
	}
	var out T
	rawBytes, err := json.Marshal(args)
	if err != nil {
		return out, fmt.Errorf("jobs: marshal args for %q: %w", args.Kind(), err)
	}
	if err := json.Unmarshal(rawBytes, &out); err != nil {
		return out, fmt.Errorf("jobs: unmarshal args for %q: %w", args.Kind(), err)
	}
	return out, nil
}

func buildRiverConfig(reg *Registry, cfg WorkerConfig) (*river.Config, error) {
	riverCfg, _, err := buildRiverConfigForWorker(nil, reg, cfg)
	return riverCfg, err
}

func buildRiverConfigWithSchemas(reg *Registry, cfg WorkerConfig) (*river.Config, string, error) {
	return buildRiverConfigForWorker(nil, reg, cfg)
}

func buildRiverConfigForWorker(pool *db.Pool, reg *Registry, cfg WorkerConfig) (*river.Config, string, error) {
	if err := cfg.Validate(); err != nil {
		return nil, "", err
	}
	if err := reg.Validate(cfg.RescueStuckJobsAfter); err != nil {
		return nil, "", err
	}
	riverSchema, err := validateSchemaName(cfg.Schema)
	if err != nil {
		return nil, "", err
	}
	periodicSchema, err := resolveWorkerPeriodicSchema(reg, cfg, riverSchema)
	if err != nil {
		return nil, "", err
	}
	reg.mu.RLock()
	isolatedJobs := slices.Clone(reg.isolatedJobs)
	mixed := len(reg.periodicEntries) > 0
	reg.mu.RUnlock()
	if len(isolatedJobs) > 0 && (riverSchema == defaultSchemaName || !cfg.PeriodicSchedulerDisabled ||
		cfg.PeriodicSchema != "" || cfg.LeaderElectionDisabled || mixed) {
		return nil, "", errors.New("jobs: isolated tickers require a non-public River leader without a platform periodic catalog")
	}
	if cfg.MeterProvider != nil {
		reg.SetMeterProvider(cfg.MeterProvider)
	}
	workerLogger := cfg.Logger
	if workerLogger != nil {
		reg.SetLogger(workerLogger)
	} else {
		workerLogger = reg.currentLogger()
	}

	qCfg, workersBundle, err := buildRiverQueueConfigs(reg, cfg)
	if err != nil {
		return nil, "", err
	}

	completedRetention := cfg.CompletedJobRetentionPeriod
	if completedRetention == 0 {
		completedRetention = defaultCompletedJobRetentionPeriod
	}

	return &river.Config{
		Schema:                      riverSchema,
		PeriodicJobs:                isolatedJobs,
		LeaderElectionDisabled:      cfg.LeaderElectionDisabled,
		FetchOnlyKnownKinds:         cfg.FetchOnlyKnownKinds,
		Queues:                      qCfg,
		Workers:                     workersBundle,
		Middleware:                  []rivertype.Middleware{newOTelWorkerMiddleware(cfg.MeterProvider, cfg.TracerProvider, workerLogger)},
		ErrorHandler:                &riverErrorHandler{reg: reg, pool: pool, riverSchema: riverSchema},
		PollOnly:                    true, // Avoids session-pinned LISTEN/NOTIFY; compatible with cloud-managed transaction pooling.
		FetchPollInterval:           cfg.FetchPollInterval,
		FetchCooldown:               cfg.FetchCooldown,
		JobTimeout:                  cfg.JobTimeout,
		RescueStuckJobsAfter:        cfg.RescueStuckJobsAfter,
		SoftStopTimeout:             cfg.DrainTimeout,
		CompletedJobRetentionPeriod: completedRetention,
		CancelledJobRetentionPeriod: cfg.CancelledJobRetentionPeriod,
		DiscardedJobRetentionPeriod: cfg.DiscardedJobRetentionPeriod,
	}, periodicSchema, nil
}

func resolveWorkerPeriodicSchema(reg *Registry, cfg WorkerConfig, riverSchema string) (string, error) {
	if cfg.PeriodicSchedulerDisabled {
		return defaultSchemaName, nil
	}
	entries := reg.snapshotPeriodicEntries()
	if len(entries) == 0 {
		return defaultSchemaName, nil
	}
	trimmedPeriodic := strings.TrimSpace(cfg.PeriodicSchema)
	if riverSchema != defaultSchemaName && trimmedPeriodic == "" {
		return "", fmt.Errorf(
			"jobs: periodic_schema must be explicitly configured when schema %q is non-public and periodic jobs are registered",
			riverSchema,
		)
	}
	return validateSchemaName(trimmedPeriodic)
}

func buildRiverQueueConfigs(reg *Registry, cfg WorkerConfig) (map[string]river.QueueConfig, *river.Workers, error) {
	reg.mu.RLock()
	qCfg := make(map[string]river.QueueConfig, len(reg.queues))
	for name, qc := range reg.queues {
		qCfg[name] = river.QueueConfig{
			MaxWorkers:        qc.MaxWorkers,
			FetchPollInterval: qc.FetchPollInterval,
			FetchCooldown:     qc.FetchCooldown,
		}
	}
	workersBundle := reg.workers
	reg.mu.RUnlock()

	for name, overrideW := range cfg.QueueWorkers {
		existing, ok := qCfg[name]
		if !ok {
			return nil, nil, fmt.Errorf("jobs: queue_workers configures unregistered queue %q", name)
		}
		existing.MaxWorkers = overrideW
		qCfg[name] = existing
	}
	for name, polling := range cfg.QueuePolling {
		existing, ok := qCfg[name]
		if !ok {
			return nil, nil, fmt.Errorf("jobs: queue_polling configures unregistered queue %q", name)
		}
		if polling.FetchPollInterval > 0 {
			existing.FetchPollInterval = polling.FetchPollInterval
		}
		if polling.FetchCooldown > 0 {
			existing.FetchCooldown = polling.FetchCooldown
		}
		qCfg[name] = existing
	}
	return qCfg, workersBundle, nil
}
