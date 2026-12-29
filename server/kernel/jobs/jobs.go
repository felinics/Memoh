// Package jobs wraps River transactional queues behind opaque db.Tx tokens, typed queues,
// automatic W3C trace metadata propagation, and guarded task/scanner/cleanup/ticker primitives.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/db"
)

// QueueDefault is the River default fallback queue name.
const QueueDefault = river.QueueDefault

// Supported River job lifecycle states for UniqueOpts.ByState and job queries.
const (
	// JobStateAvailable marks jobs immediately eligible to be worked.
	JobStateAvailable JobState = JobState(rivertype.JobStateAvailable)
	// JobStateCancelled marks jobs permanently terminated via Cancel.
	JobStateCancelled JobState = JobState(rivertype.JobStateCancelled)
	// JobStateCompleted marks jobs finished successfully.
	JobStateCompleted JobState = JobState(rivertype.JobStateCompleted)
	// JobStateDiscarded marks jobs that exhausted all retry attempts.
	JobStateDiscarded JobState = JobState(rivertype.JobStateDiscarded)
	// JobStatePending marks jobs parked awaiting external activation.
	JobStatePending JobState = JobState(rivertype.JobStatePending)
	// JobStateRetryable marks jobs scheduled for retry after a transient error.
	JobStateRetryable JobState = JobState(rivertype.JobStateRetryable)
	// JobStateRunning marks jobs currently executing in a worker.
	JobStateRunning JobState = JobState(rivertype.JobStateRunning)
	// JobStateScheduled marks jobs deferred until a future ScheduledAt timestamp.
	JobStateScheduled JobState = JobState(rivertype.JobStateScheduled)
)

const (
	defaultWorkerFetchPollInterval     = 250 * time.Millisecond
	defaultWorkerFetchCooldown         = 15 * time.Millisecond
	defaultWorkerJobTimeout            = 5 * time.Minute
	defaultWorkerRescueStuckJobsAfter  = 10 * time.Minute
	defaultWorkerQueueWorkers          = 8
	defaultWorkerDrainTimeout          = 15 * time.Second
	defaultCompletedJobRetentionPeriod = 24 * time.Hour
	defaultDiscardTimeout              = 5 * time.Second
	defaultIdleRecheckInterval         = 50 * time.Millisecond
	defaultWaitIdleTimeout             = 10 * time.Second
)

var (
	_                     Enqueuer = (*Client)(nil)
	errPostponeRequiresTx          = errors.New("jobs: PostponeScheduledDuplicate requires single-job InsertTx")
)

// JobState identifies a River job lifecycle state without requiring callers to import rivertype.
type JobState string

// Queue is a strongly-typed handle to a River queue declared on a Registry.
type Queue struct {
	name string
}

// QueueConfig configures worker concurrency and optional per-queue polling overrides for a registered queue.
type QueueConfig struct {
	// MaxWorkers bounds concurrent job executions on this queue (must be >= 1).
	MaxWorkers int
	// FetchPollInterval optionally overrides WorkerConfig.FetchPollInterval for this queue when positive.
	FetchPollInterval time.Duration
	// FetchCooldown optionally overrides WorkerConfig.FetchCooldown for this queue when positive.
	FetchCooldown time.Duration
}

// QueuePollingConfig overrides per-queue PollOnly fetch cadence via WorkerConfig.QueuePolling.
type QueuePollingConfig struct {
	// FetchPollInterval optionally overrides WorkerConfig.FetchPollInterval for this queue when positive.
	FetchPollInterval time.Duration `json:"fetch_poll_interval,omitzero"`
	// FetchCooldown optionally overrides WorkerConfig.FetchCooldown for this queue when positive.
	FetchCooldown time.Duration `json:"fetch_cooldown,omitzero"`
}

// WorkerConfig configures PollOnly River worker polling, timeouts, schema targeting,
// retention, and per-queue concurrency/polling overrides.
type WorkerConfig struct {
	// Schema targets the PostgreSQL schema containing River tables (defaults to "public" when empty).
	Schema string `json:"schema,omitzero"`
	// PeriodicSchema targets the PostgreSQL schema containing sys_periodic_schedules.
	// Defaults to "public" when Schema is empty or "public"; must be explicitly set when
	// Schema is non-public and periodic jobs are registered on the worker Registry.
	PeriodicSchema string `json:"periodic_schema,omitzero"`
	// LeaderElectionDisabled disables River leader election and maintenance services on this worker client.
	// Internal assembly-only knob; hidden from external YAML/JSON config decoding and schema export.
	LeaderElectionDisabled bool `json:"-"`
	// PeriodicSchedulerDisabled disables the durable PostgreSQL periodic job dispatch loop on this worker
	// client while keeping registered job handlers active for enqueued work.
	// Internal assembly-only knob; hidden from external YAML/JSON config decoding and schema export.
	PeriodicSchedulerDisabled bool `json:"-"`
	// FetchOnlyKnownKinds restricts job fetching to kinds registered on the worker Registry.
	// Internal assembly-only knob; hidden from external YAML/JSON config decoding and schema export.
	FetchOnlyKnownKinds bool `json:"-"`
	// FetchPollInterval sets how often PollOnly workers poll PostgreSQL for available jobs.
	FetchPollInterval time.Duration `json:"fetch_poll_interval"`
	// FetchCooldown sets the minimum delay between consecutive fetch cycles.
	FetchCooldown time.Duration `json:"fetch_cooldown"`
	// JobTimeout bounds execution duration for each background job attempt.
	JobTimeout time.Duration `json:"job_timeout"`
	// RescueStuckJobsAfter defines when crashed jobs become eligible for rescue (must exceed JobTimeout).
	RescueStuckJobsAfter time.Duration `json:"rescue_stuck_jobs_after"`
	// DefaultQueueWorkers sets the baseline worker concurrency for bootstrap queue assembly.
	DefaultQueueWorkers int `json:"default_queue_workers"`
	// QueueWorkers maps registered queue names to explicit worker concurrency overrides.
	QueueWorkers map[string]int `json:"queue_workers,omitzero"`
	// QueuePolling maps registered queue names to per-queue PollOnly fetch interval/cooldown overrides.
	QueuePolling map[string]QueuePollingConfig `json:"queue_polling,omitzero"`
	// DrainTimeout bounds graceful worker shutdown while draining active jobs.
	DrainTimeout time.Duration `json:"drain_timeout"`
	// CompletedJobRetentionPeriod sets how long River retains completed jobs before pruning (defaults to 24h; -1 disables pruning).
	CompletedJobRetentionPeriod time.Duration `json:"completed_job_retention_period,omitzero" doc:"Go duration string for retaining completed jobs before pruning (defaults to 24h; use '-1ns' in YAML to disable pruning)"`
	// CancelledJobRetentionPeriod sets how long River retains cancelled jobs before pruning (0 uses River default 24h; -1 disables pruning).
	CancelledJobRetentionPeriod time.Duration `json:"cancelled_job_retention_period,omitzero" doc:"Go duration string for retaining cancelled jobs before pruning (0s uses River default 24h; use '-1ns' in YAML to disable pruning)"`
	// DiscardedJobRetentionPeriod sets how long River retains discarded jobs before pruning (0 uses River default 7d; -1 disables pruning).
	DiscardedJobRetentionPeriod time.Duration `json:"discarded_job_retention_period,omitzero" doc:"Go duration string for retaining discarded jobs before pruning (0s uses River default 7d; use '-1ns' in YAML to disable pruning)"`
	// MeterProvider optionally overrides the OTel MeterProvider used by worker middleware and fanout metrics.
	MeterProvider metric.MeterProvider `json:"-"`
	// TracerProvider optionally overrides the OTel TracerProvider used by worker middleware.
	TracerProvider trace.TracerProvider `json:"-"`
	// Logger optionally configures the structured logger used for job WideEvents and periodic budget warnings.
	Logger *slog.Logger `json:"-"`
}

// JobArgs identifies a JSON-serializable background job payload and its canonical River insertion
// policy without forcing callers to import River.
type JobArgs interface {
	// Kind returns the unique River job kind string identifier.
	Kind() string
	// InsertPolicy returns the job type's canonical River insertion policy (Queue, MaxAttempts,
	// and optional Unique, Priority, or Tags).
	InsertPolicy() InsertOpts
}

// ScopedJobArgs may optionally be implemented by JobArgs types to expose structured
// tenant and user identifiers for job execution logs and trace attributes without
// inspecting raw encoded JSON payloads.
type ScopedJobArgs interface {
	// LogScope returns optional tenant and user identifiers recorded on job WideEvents
	// and consumer span attributes.
	LogScope() (tenantID, userID string)
}

// UniqueOpts configures River job deduplication behavior without importing River.
type UniqueOpts struct {
	// ByArgs enforces uniqueness per encoded job argument payload.
	ByArgs bool
	// ByPeriod enforces uniqueness within UTC buckets of the specified duration.
	ByPeriod time.Duration
	// ByQueue enforces uniqueness independently per target queue.
	ByQueue bool
	// ByState restricts which job states participate in uniqueness checks (uses River defaults when empty).
	ByState []JobState
}

// InsertOpts configures River job insertion options.
type InsertOpts struct {
	// Queue specifies the target River queue name (declared on JobArgs.InsertPolicy()).
	Queue string
	// Priority sets the River job scheduling priority (1 is highest, 4 is lowest).
	Priority int
	// MaxAttempts sets the maximum retry attempts for the job (declared on JobArgs.InsertPolicy()).
	MaxAttempts int
	// ScheduledAt defers job eligibility until the specified timestamp.
	ScheduledAt time.Time
	// PostponeScheduledDuplicate lets InsertTx defer an unclaimed duplicate to a
	// later ScheduledAt. Requires uniqueness by arguments and queue. Batch and
	// nontransactional inserts reject this option.
	PostponeScheduledDuplicate bool
	// Tags attaches optional River filter tags to the inserted job.
	Tags []string
	// Unique configures job deduplication constraints.
	Unique *UniqueOpts
}

// AttemptError records a single failed or panicked execution attempt on a job.
type AttemptError struct {
	// At is when the attempt error occurred.
	At time.Time `json:"at"`
	// Attempt is the 1-based attempt number that failed.
	Attempt int `json:"attempt"`
	// Error is the stringified error or panic value.
	Error string `json:"error"`
	// Trace holds the stack trace captured when the attempt panicked, if any.
	Trace string `json:"trace"`
}

// Job represents a single typed background job attempt delivered to a task handler.
type Job[T JobArgs] struct {
	// ID is the unique River job identifier.
	ID int64
	// Args holds the decoded typed job payload.
	Args T
	// Attempt is the 1-based execution attempt number.
	Attempt int
	// MaxAttempts is the total attempt budget before the job is discarded.
	MaxAttempts int
	// Queue is the queue name from which this job was fetched.
	Queue string
	// CreatedAt is when the job was first enqueued.
	CreatedAt time.Time
	// ScheduledAt is when the job became eligible to run.
	ScheduledAt time.Time
	// AttemptedAt is when this execution attempt began, if available.
	AttemptedAt *time.Time
	// Tags holds River filter tags attached to the job.
	Tags []string
	// Metadata holds the job's raw JSON metadata object.
	Metadata []byte
	// Errors records errors from prior failed attempts in chronological order.
	Errors []AttemptError
}

// InsertResult reports the River job identifier and whether insertion was deduplicated.
type InsertResult struct {
	// JobID is the River job ID (either newly inserted or the existing duplicate job).
	JobID int64
	// Deduplicated reports whether insertion was skipped due to UniqueOpts deduplication.
	Deduplicated bool
	// State is the returned row's state at insertion, including on a uniqueness conflict.
	State JobState
}

// BatchItem pairs JobArgs with optional InsertOpts for batch job insertion.
type BatchItem struct {
	// Args holds the typed job payload.
	Args JobArgs
	// Opts holds optional per-item insertion overrides.
	Opts *InsertOpts
}

// BatchResult summarizes per-item outcomes and aggregate counts for a batch job insertion.
type BatchResult struct {
	// Inserted is the number of newly enqueued jobs.
	Inserted int
	// Deduplicated is the number of jobs skipped due to UniqueOpts deduplication.
	Deduplicated int
	// Results holds per-item InsertResult entries matching the input BatchItem order.
	Results []InsertResult
}

// Enqueuer is the minimal port domain services and fanout scanners use to enqueue background jobs.
type Enqueuer interface {
	// Insert enqueues a single job outside an explicit caller transaction.
	Insert(ctx context.Context, args JobArgs, opts *InsertOpts) (InsertResult, error)
	// InsertTx enqueues a single job inside an active read-write transaction (db.Tx or db.GlobalTx).
	InsertTx(ctx context.Context, tx db.WriteTx, args JobArgs, opts *InsertOpts) (InsertResult, error)
	// InsertMany enqueues a batch of jobs outside an explicit caller transaction and reports per-item results.
	InsertMany(ctx context.Context, items []BatchItem) (BatchResult, error)
	// InsertManyTx enqueues a batch of jobs inside an active read-write transaction (db.Tx or db.GlobalTx).
	InsertManyTx(ctx context.Context, tx db.WriteTx, items []BatchItem) (BatchResult, error)
}

// ExecMeta carries synthetic job metadata when invoking a registered task directly in memory (e.g. jobstest.Drain).
type ExecMeta struct {
	// ID is the synthetic job identifier.
	ID int64
	// Attempt is the 1-based attempt number.
	Attempt int
	// MaxAttempts is the attempt budget before discard.
	MaxAttempts int
	// Queue is the target queue name.
	Queue string
	// CreatedAt is the enqueue timestamp.
	CreatedAt time.Time
	// ScheduledAt is the scheduled timestamp.
	ScheduledAt time.Time
	// AttemptedAt is the optional attempt start timestamp.
	AttemptedAt *time.Time
	// Tags holds optional filter tags attached to the synthetic job.
	Tags []string
	// Metadata holds optional JSON metadata for the synthetic job.
	Metadata []byte
	// Errors holds prior attempt errors in chronological order.
	Errors []AttemptError
}

type clientOptions struct {
	schema string
}

// ClientOption customizes insert-only Client construction in NewEnqueuer.
type ClientOption func(*clientOptions)

// Client wraps a *river.Client[pgx.Tx] bound to the primary OLTP database pool
// along with the optional PostgreSQL-backed durable periodic scheduler and discard reconciler.
type Client struct {
	pool         *db.Pool
	river        *river.Client[pgx.Tx]
	scheduler    *periodicScheduler
	reconciler   *discardReconciler
	drainTimeout time.Duration
	schema       string
}

// SweeperCooldownUniqueStates returns the canonical River uniqueness states for RecoverySweeper tasks:
// all active states plus JobStateDiscarded and JobStateCancelled (excluding JobStateCompleted) so
// poison-pill failures enter a bounded ByPeriod cooldown instead of re-enqueuing on every sweeper tick.
func SweeperCooldownUniqueStates() []JobState {
	return []JobState{
		JobStateAvailable,
		JobStatePending,
		JobStateRunning,
		JobStateRetryable,
		JobStateScheduled,
		JobStateDiscarded,
		JobStateCancelled,
	}
}

// DefaultWorkerConfig returns production-hardened River polling, rescue, retention, and drain defaults.
func DefaultWorkerConfig() WorkerConfig {
	return WorkerConfig{
		FetchPollInterval:           defaultWorkerFetchPollInterval,
		FetchCooldown:               defaultWorkerFetchCooldown,
		JobTimeout:                  defaultWorkerJobTimeout,
		RescueStuckJobsAfter:        defaultWorkerRescueStuckJobsAfter,
		DefaultQueueWorkers:         defaultWorkerQueueWorkers,
		DrainTimeout:                defaultWorkerDrainTimeout,
		CompletedJobRetentionPeriod: defaultCompletedJobRetentionPeriod,
	}
}

// WithSchema configures the PostgreSQL schema containing River tables for NewEnqueuer.
// Defaults to "public" when empty.
func WithSchema(schema string) ClientOption {
	return func(o *clientOptions) {
		o.schema = schema
	}
}

// Snooze reschedules the current job after d without consuming a retry attempt.
func Snooze(d time.Duration) error {
	if d < 0 {
		d = 0
	}
	return river.JobSnooze(d)
}

// Cancel permanently stops retrying the current job with err and triggers any configured OnDiscard callback.
func Cancel(err error) error {
	if err == nil {
		err = errors.New("jobs: cancelled")
	}
	return river.JobCancel(err)
}

// IsSnooze reports whether err is a job snooze control-flow error.
func IsSnooze(err error) bool {
	if err == nil {
		return false
	}
	_, ok := errors.AsType[*rivertype.JobSnoozeError](err)
	return ok
}

// IsCancel reports whether err is a job cancel control-flow error.
func IsCancel(err error) bool {
	if err == nil {
		return false
	}
	_, ok := errors.AsType[*rivertype.JobCancelError](err)
	return ok
}

// NewEnqueuer creates a lightweight insert-only River job Enqueuer bound to pool.
func NewEnqueuer(pool *db.Pool, opts ...ClientOption) (*Client, error) {
	if pool == nil {
		return nil, errors.New("jobs: NewEnqueuer requires a non-nil pool")
	}
	var co clientOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&co)
		}
	}
	schema, err := validateSchemaName(co.schema)
	if err != nil {
		return nil, err
	}
	rc, err := river.NewClient(riverpgxv5.New(pool.RawPool()), &river.Config{
		Schema: schema,
	})
	if err != nil {
		return nil, fmt.Errorf("jobs: new insert-only river client: %w", err)
	}
	return &Client{
		pool:         pool,
		river:        rc,
		drainTimeout: DefaultWorkerConfig().DrainTimeout,
		schema:       schema,
	}, nil
}

// NewWorkerClient creates a PollOnly River worker client with startup Registry validation,
// all WorkerConfig fields, and OpenTelemetry consumer tracing/metrics middleware wired.
func NewWorkerClient(pool *db.Pool, reg *Registry, cfg WorkerConfig) (*Client, error) {
	if pool == nil {
		return nil, errors.New("jobs: NewWorkerClient requires a non-nil pool")
	}
	riverCfg, periodicSchema, err := buildRiverConfigForWorker(pool, reg, cfg)
	if err != nil {
		return nil, err
	}
	rc, err := river.NewClient(riverpgxv5.New(pool.RawPool()), riverCfg)
	if err != nil {
		return nil, fmt.Errorf("jobs: new worker river client: %w", err)
	}
	workerLogger := cfg.Logger
	if workerLogger == nil && reg != nil {
		workerLogger = reg.currentLogger()
	}
	var scheduler *periodicScheduler
	if !cfg.PeriodicSchedulerDisabled {
		scheduler = newPeriodicScheduler(pool, rc, periodicSchema, riverCfg.Schema, reg.snapshotPeriodicEntries(), reg.periodicMetrics, workerLogger, nil)
	}
	return &Client{
		pool:         pool,
		river:        rc,
		scheduler:    scheduler,
		reconciler:   newDiscardReconciler(pool, reg, riverCfg.Schema, resolveDiscardLookback(cfg.DiscardedJobRetentionPeriod), workerLogger, nil),
		drainTimeout: cfg.DrainTimeout,
		schema:       riverCfg.Schema,
	}, nil
}

// Name returns the underlying River queue name.
func (q Queue) Name() string {
	return q.name
}

// IsZero reports whether the queue handle is uninitialized.
func (q Queue) IsZero() bool {
	return strings.TrimSpace(q.name) == ""
}

// Validate rejects invalid schema names, rescue windows, retention durations,
// and per-queue concurrency or polling overrides.
func (c WorkerConfig) Validate() error {
	var errs []error
	if _, err := validateSchemaName(c.Schema); err != nil {
		errs = append(errs, err)
	}
	if _, err := validateSchemaName(c.PeriodicSchema); err != nil {
		errs = append(errs, fmt.Errorf("jobs: periodic_schema: %w", err))
	}
	errs = append(errs, validateWorkerTiming(c)...)
	if c.DefaultQueueWorkers < 1 {
		errs = append(errs, errors.New("jobs: default_queue_workers must be >= 1"))
	}
	errs = append(errs, validateQueueWorkerOverrides(c.QueueWorkers)...)
	errs = append(errs, validateQueuePollingOverrides(c.QueuePolling)...)
	errs = append(errs, validateRetentionDurations(c)...)
	return errors.Join(errs...)
}

func validateWorkerTiming(c WorkerConfig) []error {
	var errs []error
	if c.FetchPollInterval <= 0 {
		errs = append(errs, errors.New("jobs: fetch_poll_interval must be positive"))
	}
	if c.FetchCooldown <= 0 {
		errs = append(errs, errors.New("jobs: fetch_cooldown must be positive"))
	}
	if c.JobTimeout <= 0 {
		errs = append(errs, errors.New("jobs: job_timeout must be positive"))
	}
	if c.RescueStuckJobsAfter <= 0 {
		errs = append(errs, errors.New("jobs: rescue_stuck_jobs_after must be positive"))
	} else if c.JobTimeout > 0 && c.RescueStuckJobsAfter <= c.JobTimeout {
		errs = append(errs, errors.New("jobs: rescue_stuck_jobs_after must be greater than job_timeout"))
	}
	if c.DrainTimeout <= 0 {
		errs = append(errs, errors.New("jobs: drain_timeout must be positive"))
	}
	return errs
}

func validateRetentionDurations(c WorkerConfig) []error {
	var errs []error
	if c.CompletedJobRetentionPeriod < 0 && c.CompletedJobRetentionPeriod != -1 {
		errs = append(errs, errors.New("jobs: completed_job_retention_period must be >= 0 or -1"))
	}
	if c.CancelledJobRetentionPeriod < 0 && c.CancelledJobRetentionPeriod != -1 {
		errs = append(errs, errors.New("jobs: cancelled_job_retention_period must be >= 0 or -1"))
	}
	if c.DiscardedJobRetentionPeriod < 0 && c.DiscardedJobRetentionPeriod != -1 {
		errs = append(errs, errors.New("jobs: discarded_job_retention_period must be >= 0 or -1"))
	}
	return errs
}

func validateQueueWorkerOverrides(overrides map[string]int) []error {
	var errs []error
	for qName, workers := range overrides {
		if strings.TrimSpace(qName) == "" {
			errs = append(errs, errors.New("jobs: queue_workers key must not be empty"))
			continue
		}
		if workers < 1 {
			errs = append(errs, fmt.Errorf("jobs: queue_workers[%q] must be >= 1", qName))
		}
	}
	return errs
}

func validateQueuePollingOverrides(overrides map[string]QueuePollingConfig) []error {
	var errs []error
	for qName, cfg := range overrides {
		if strings.TrimSpace(qName) == "" {
			errs = append(errs, errors.New("jobs: queue_polling key must not be empty"))
			continue
		}
		if cfg.FetchPollInterval < 0 {
			errs = append(errs, fmt.Errorf("jobs: queue_polling[%q].fetch_poll_interval must not be negative", qName))
		}
		if cfg.FetchCooldown < 0 {
			errs = append(errs, fmt.Errorf("jobs: queue_polling[%q].fetch_cooldown must not be negative", qName))
		}
	}
	return errs
}
