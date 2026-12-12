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
	// OnDiscard executes once with a detached 5s context when Handle returns Cancel(err) or exhausts MaxAttempts.
	OnDiscard func(ctx context.Context, job Job[T], lastErr error) error
}

// Registry tracks typed queues, guarded task workers, and periodic job primitives for validation and wiring.
type Registry struct {
	mu               sync.RWMutex
	workers          *river.Workers
	queues           map[string]int
	explicitQueues   map[string]bool
	kinds            []string
	kindSet          map[string]bool
	taskSpecs        []taskRecord
	taskDefaults     map[string]InsertOpts
	executors        map[string]func(ctx context.Context, args JobArgs, meta ExecMeta) error
	periodicJobs     []*river.PeriodicJob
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
	run     func(ctx context.Context) error
}

type taskWorker[T JobArgs] struct {
	river.WorkerDefaults[T]
	timeout     time.Duration
	maxAttempts int
	handle      func(ctx context.Context, job Job[T]) error
	onDiscard   func(ctx context.Context, job Job[T], lastErr error) error
}

// NewRegistry creates a worker Registry pre-seeded with the standard platform queues
// (default, scheduler, maintenance, domain_events).
func NewRegistry() *Registry {
	reg := &Registry{
		workers:         river.NewWorkers(),
		queues:          make(map[string]int, 4),
		explicitQueues:  make(map[string]bool, 4),
		kindSet:         make(map[string]bool),
		taskDefaults:    make(map[string]InsertOpts),
		executors:       make(map[string]func(ctx context.Context, args JobArgs, meta ExecMeta) error),
		periodicIDSet:   make(map[string]bool),
		periodicRunners: make(map[string]func(ctx context.Context) error),
		fanoutRunners:   make(map[string]periodicExecEntry),
		cleanupRunners:  make(map[string]periodicExecEntry),
		tickerRunners:   make(map[string]periodicExecEntry),
		fanoutMetrics:   newFanoutMetricsRecorder(),
	}
	reg.queues[QueueDefault] = defaultWorkerQueueWorkers
	reg.queues[QueueScheduler] = defaultSchedulerQueueWorkers
	reg.queues[QueueMaintenance] = defaultMaintenanceQueueWorkers
	reg.queues[QueueDomainEvents] = defaultDomainEventsQueueWorkers
	return reg
}

// RegisterStandardQueues ensures the standard platform queues (default, scheduler, maintenance, domain_events)
// are declared on reg and returns their strongly-typed Queue handles.
func RegisterStandardQueues(reg *Registry) StandardQueues {
	if reg == nil {
		return StandardQueues{}
	}
	reg.mu.Lock()
	defer reg.mu.Unlock()
	ensureStandardQueueLocked(reg, QueueDefault, defaultWorkerQueueWorkers)
	ensureStandardQueueLocked(reg, QueueScheduler, defaultSchedulerQueueWorkers)
	ensureStandardQueueLocked(reg, QueueMaintenance, defaultMaintenanceQueueWorkers)
	ensureStandardQueueLocked(reg, QueueDomainEvents, defaultDomainEventsQueueWorkers)
	return StandardQueues{
		Default:      Queue{name: QueueDefault},
		Scheduler:    Queue{name: QueueScheduler},
		Maintenance:  Queue{name: QueueMaintenance},
		DomainEvents: Queue{name: QueueDomainEvents},
	}
}

// RegisterTask registers a strongly-typed background task worker with policy derived from
// T.InsertPolicy(), mandatory Recovery declaration, reflection-time secret/opaque field validation,
// automatic OnDiscard invocation, and an in-memory executor for jobstest.Drain.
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
	reg.executors[kind] = func(ctx context.Context, args JobArgs, meta ExecMeta) error {
		typed, err := coerceJobArgs[T](args)
		if err != nil {
			return err
		}
		return w.execute(ctx, buildInMemoryJob(typed, meta, queueName, maxAttempts))
	}
}

// DefineQueue declares a named queue with a bounded max worker concurrency and returns its typed Queue handle.
func (r *Registry) DefineQueue(name string, maxWorkers int) Queue {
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
	r.queues[trimmed] = maxWorkers
	r.explicitQueues[trimmed] = true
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

// TaskDefaults returns the registered InsertPolicy defaults (Queue, Priority, MaxAttempts, Tags, Unique) for kind, if registered.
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

// SetMeterProvider configures the OTel MeterProvider used by fanout scanner metrics recorded through r.
func (r *Registry) SetMeterProvider(mp metric.MeterProvider) {
	if r == nil || mp == nil {
		return
	}
	r.fanoutMetrics.setMeterProvider(mp)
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

func (r *Registry) validateQueuesLocked() []error {
	var errs []error
	for qName, maxW := range r.queues {
		if strings.TrimSpace(qName) == "" {
			errs = append(errs, errors.New("jobs: registered queue name must not be empty"))
		}
		if maxW <= 0 {
			errs = append(errs, fmt.Errorf("jobs: queue %q must have maxWorkers > 0 (got %d)", qName, maxW))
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
		if !r.periodicIDSet[scannerID] {
			return []error{fmt.Errorf("jobs: task %q Recovery.ScannerID %q is not a registered periodic job", rec.kind, scannerID)}
		}
		return nil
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
	} else if maxW, ok := r.queues[queue]; !ok || maxW <= 0 {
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

// Work converts the River job row into a facade Job[T] and runs Handle plus automatic OnDiscard handling.
func (w *taskWorker[T]) Work(ctx context.Context, rjob *river.Job[T]) error {
	job := Job[T]{
		ID:          rjob.ID,
		Args:        rjob.Args,
		Attempt:     rjob.Attempt,
		MaxAttempts: rjob.MaxAttempts,
		Queue:       rjob.Queue,
		CreatedAt:   rjob.CreatedAt,
		ScheduledAt: rjob.ScheduledAt,
	}
	return w.execute(ctx, job)
}

func (w *taskWorker[T]) execute(ctx context.Context, job Job[T]) error {
	if w.handle == nil {
		return errors.New("jobs: task handler must not be nil")
	}
	err := w.handle(ctx, job)
	if err == nil || IsSnooze(err) {
		return err
	}
	if w.onDiscard != nil && shouldTriggerDiscard(err, job.Attempt, job.MaxAttempts) {
		discardCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultDiscardTimeout)
		defer cancel()
		if discardErr := w.onDiscard(discardCtx, job, err); discardErr != nil {
			return errors.Join(err, fmt.Errorf("jobs: on_discard (%s): %w", job.Args.Kind(), discardErr))
		}
	}
	return err
}

func ensureStandardQueueLocked(reg *Registry, name string, defaultWorkers int) {
	if _, exists := reg.queues[name]; !exists {
		reg.queues[name] = defaultWorkers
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
	}
}

func coerceJobArgs[T JobArgs](args JobArgs) (T, error) {
	if typed, ok := args.(T); ok {
		return typed, nil
	}
	var out T
	raw, err := json.Marshal(args)
	if err != nil {
		return out, fmt.Errorf("jobs: marshal args for %q: %w", args.Kind(), err)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("jobs: unmarshal args for %q: %w", args.Kind(), err)
	}
	return out, nil
}

func buildRiverConfig(reg *Registry, cfg WorkerConfig) (*river.Config, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := reg.Validate(cfg.RescueStuckJobsAfter); err != nil {
		return nil, err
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

	reg.mu.RLock()
	qCfg := make(map[string]river.QueueConfig, len(reg.queues))
	for name, maxW := range reg.queues {
		workers := maxW
		if name == QueueDefault && !reg.explicitQueues[QueueDefault] {
			workers = cfg.DefaultQueueWorkers
		}
		qCfg[name] = river.QueueConfig{MaxWorkers: workers}
	}
	workersBundle := reg.workers
	periodics := slices.Clone(reg.periodicJobs)
	reg.mu.RUnlock()

	for name, overrideW := range cfg.QueueWorkers {
		if _, ok := qCfg[name]; !ok {
			return nil, fmt.Errorf("jobs: queue_workers configures unregistered queue %q", name)
		}
		qCfg[name] = river.QueueConfig{MaxWorkers: overrideW}
	}

	completedRetention := cfg.CompletedJobRetentionPeriod
	if completedRetention == 0 {
		completedRetention = defaultCompletedJobRetentionPeriod
	}

	return &river.Config{
		Queues:                      qCfg,
		Workers:                     workersBundle,
		PeriodicJobs:                periodics,
		Middleware:                  []rivertype.Middleware{newOTelWorkerMiddleware(cfg.MeterProvider, cfg.TracerProvider, workerLogger)},
		ErrorHandler:                &riverErrorHandler{},
		PollOnly:                    true, // Avoids session-pinned LISTEN/NOTIFY; compatible with cloud-managed transaction pooling.
		FetchPollInterval:           cfg.FetchPollInterval,
		FetchCooldown:               cfg.FetchCooldown,
		JobTimeout:                  cfg.JobTimeout,
		RescueStuckJobsAfter:        cfg.RescueStuckJobsAfter,
		SoftStopTimeout:             cfg.DrainTimeout,
		CompletedJobRetentionPeriod: completedRetention,
	}, nil
}
