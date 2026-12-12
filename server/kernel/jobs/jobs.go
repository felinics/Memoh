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

// Standard platform River queue names.
const (
	// QueueDefault is the general-purpose fallback River queue.
	QueueDefault = river.QueueDefault
	// QueueScheduler is the isolated queue for lightweight read-only fanout scanners and periodic tickers.
	QueueScheduler = "scheduler"
	// QueueMaintenance is the isolated low-priority queue for bounded batch cleanup tasks.
	QueueMaintenance = "maintenance"
	// QueueDomainEvents is the dedicated queue for transactional domain event subscriber deliveries.
	QueueDomainEvents = "domain_events"
)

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
	defaultWorkerEventDeliverTimeout   = 30 * time.Second
	defaultWorkerRescueStuckJobsAfter  = 10 * time.Minute
	defaultWorkerQueueWorkers          = 8
	defaultSchedulerQueueWorkers       = 2
	defaultMaintenanceQueueWorkers     = 2
	defaultDomainEventsQueueWorkers    = 12
	defaultWorkerDrainTimeout          = 15 * time.Second
	defaultCompletedJobRetentionPeriod = 24 * time.Hour
	defaultDiscardTimeout              = 5 * time.Second
	defaultIdleRecheckInterval         = 50 * time.Millisecond
	defaultWaitIdleTimeout             = 10 * time.Second
)

var _ Enqueuer = (*Client)(nil)

// JobState identifies a River job lifecycle state without requiring callers to import rivertype.
type JobState string

// Queue is a strongly-typed handle to a River queue declared on a Registry.
type Queue struct {
	name string
}

// StandardQueues holds strongly-typed Queue handles for the standard platform queues.
type StandardQueues struct {
	// Default is the general-purpose fallback queue.
	Default Queue
	// Scheduler is the isolated queue for fanout scanners and periodic tickers.
	Scheduler Queue
	// Maintenance is the isolated low-priority queue for bounded batch cleanup tasks.
	Maintenance Queue
	// DomainEvents is the queue for transactional domain event subscriber deliveries.
	DomainEvents Queue
}

// WorkerConfig configures PollOnly River worker polling, timeouts, and queue concurrency.
type WorkerConfig struct {
	// FetchPollInterval sets how often PollOnly workers poll PostgreSQL for available jobs.
	FetchPollInterval time.Duration `json:"fetch_poll_interval"`
	// FetchCooldown sets the minimum delay between consecutive fetch cycles.
	FetchCooldown time.Duration `json:"fetch_cooldown"`
	// JobTimeout bounds execution duration for each background job attempt.
	JobTimeout time.Duration `json:"job_timeout"`
	// EventDeliverTimeout bounds domain event subscriber delivery attempts when positive.
	EventDeliverTimeout time.Duration `json:"event_deliver_timeout"`
	// RescueStuckJobsAfter defines when crashed jobs become eligible for rescue (must exceed JobTimeout).
	RescueStuckJobsAfter time.Duration `json:"rescue_stuck_jobs_after"`
	// DefaultQueueWorkers sets worker concurrency for queues without an explicit override.
	DefaultQueueWorkers int `json:"default_queue_workers"`
	// QueueWorkers maps registered queue names to explicit worker concurrency overrides.
	QueueWorkers map[string]int `json:"queue_workers,omitzero"`
	// DrainTimeout bounds graceful worker shutdown while draining active jobs.
	DrainTimeout time.Duration `json:"drain_timeout"`
	// CompletedJobRetentionPeriod sets how long River retains completed jobs before pruning (defaults to 24h; -1 disables pruning).
	CompletedJobRetentionPeriod time.Duration `json:"completed_job_retention_period,omitzero"`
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
	// Tags attaches optional River filter tags to the inserted job.
	Tags []string
	// Unique configures job deduplication constraints.
	Unique *UniqueOpts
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
}

// BatchItem pairs JobArgs with optional InsertOpts for batch job insertion.
type BatchItem struct {
	// Args holds the typed job payload.
	Args JobArgs
	// Opts holds optional per-item insertion overrides.
	Opts *InsertOpts
}

// BatchResult summarizes how many jobs in a non-transactional batch were newly inserted vs deduplicated.
type BatchResult struct {
	// Inserted is the number of newly enqueued jobs.
	Inserted int
	// Deduplicated is the number of jobs skipped due to UniqueOpts deduplication.
	Deduplicated int
}

// Enqueuer is the minimal port domain services and fanout scanners use to enqueue background jobs.
type Enqueuer interface {
	// Insert enqueues a single job outside an explicit caller transaction.
	Insert(ctx context.Context, args JobArgs, opts *InsertOpts) error
	// InsertTx enqueues a single job inside an active read-write transaction (db.Tx or db.GlobalTx).
	InsertTx(ctx context.Context, tx db.WriteTx, args JobArgs, opts *InsertOpts) error
	// InsertMany enqueues a batch of jobs outside an explicit caller transaction and reports inserted vs deduplicated counts.
	InsertMany(ctx context.Context, items []BatchItem) (BatchResult, error)
	// InsertManyTx enqueues a batch of jobs inside an active read-write transaction (db.Tx or db.GlobalTx).
	InsertManyTx(ctx context.Context, tx db.WriteTx, items []BatchItem) error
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
}

// ClientOption customizes Client construction.
type ClientOption func(*Client)

// Client wraps a *river.Client[pgx.Tx] bound to the primary OLTP database pool.
type Client struct {
	river        *river.Client[pgx.Tx]
	drainTimeout time.Duration
}

// DefaultWorkerConfig returns production-hardened River polling, rescue, retention, and drain defaults.
func DefaultWorkerConfig() WorkerConfig {
	return WorkerConfig{
		FetchPollInterval:           defaultWorkerFetchPollInterval,
		FetchCooldown:               defaultWorkerFetchCooldown,
		JobTimeout:                  defaultWorkerJobTimeout,
		EventDeliverTimeout:         defaultWorkerEventDeliverTimeout,
		RescueStuckJobsAfter:        defaultWorkerRescueStuckJobsAfter,
		DefaultQueueWorkers:         defaultWorkerQueueWorkers,
		DrainTimeout:                defaultWorkerDrainTimeout,
		CompletedJobRetentionPeriod: defaultCompletedJobRetentionPeriod,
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
	return newInsertOnlyClient(pool, opts...)
}

func newInsertOnlyClient(pool *db.Pool, opts ...ClientOption) (*Client, error) {
	rc, err := river.NewClient(riverpgxv5.New(pool.RawPool()), &river.Config{})
	if err != nil {
		return nil, fmt.Errorf("jobs: new insert-only river client: %w", err)
	}
	c := &Client{river: rc, drainTimeout: DefaultWorkerConfig().DrainTimeout}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c, nil
}

// NewWorkerClient creates a PollOnly River worker client with startup Registry validation,
// all WorkerConfig fields, and OpenTelemetry consumer tracing/metrics middleware wired.
func NewWorkerClient(pool *db.Pool, reg *Registry, cfg WorkerConfig) (*Client, error) {
	riverCfg, err := buildRiverConfig(reg, cfg)
	if err != nil {
		return nil, err
	}
	rc, err := river.NewClient(riverpgxv5.New(pool.RawPool()), riverCfg)
	if err != nil {
		return nil, fmt.Errorf("jobs: new worker river client: %w", err)
	}
	return &Client{
		river:        rc,
		drainTimeout: cfg.DrainTimeout,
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

// Validate rejects rescue windows that could restart a job before its execution timeout.
func (c WorkerConfig) Validate() error {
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
	if c.EventDeliverTimeout < 0 {
		errs = append(errs, errors.New("jobs: event_deliver_timeout must not be negative"))
	}
	if c.RescueStuckJobsAfter <= 0 {
		errs = append(errs, errors.New("jobs: rescue_stuck_jobs_after must be positive"))
	} else if c.JobTimeout > 0 && c.RescueStuckJobsAfter <= c.JobTimeout {
		errs = append(errs, errors.New("jobs: rescue_stuck_jobs_after must be greater than job_timeout"))
	}
	if c.DefaultQueueWorkers < 1 {
		errs = append(errs, errors.New("jobs: default_queue_workers must be >= 1"))
	}
	errs = append(errs, validateQueueWorkerOverrides(c.QueueWorkers)...)
	if c.DrainTimeout <= 0 {
		errs = append(errs, errors.New("jobs: drain_timeout must be positive"))
	}
	if c.CompletedJobRetentionPeriod < 0 && c.CompletedJobRetentionPeriod != -1 {
		errs = append(errs, errors.New("jobs: completed_job_retention_period must be >= 0 or -1"))
	}
	return errors.Join(errs...)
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
