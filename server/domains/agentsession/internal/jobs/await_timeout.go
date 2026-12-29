package jobs

import (
	"context"
	"crypto/rand"
	"math/big"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
)

var (
	_ kerneljobs.JobArgs       = AwaitTimeoutJobArgs{}
	_ kerneljobs.ScopedJobArgs = AwaitTimeoutJobArgs{}
)

// AwaitTimeoutJobArgs is the thin River job payload for scheduled await_event deadlines.
// Deduplication is scoped strictly to (tenant_id, session_id, instance_id) across active
// River states so discarded jobs can be re-enqueued by the primary-PG fallback scanner.
type AwaitTimeoutJobArgs struct {
	TenantID   string    `json:"tenant_id" river:"unique"`
	SessionID  string    `json:"session_id" river:"unique"`
	InstanceID string    `json:"instance_id" river:"unique"`
	TimeoutAt  time.Time `json:"timeout_at"`
}

// AwaitTimeoutWorkerOptions configures worker concurrency, attempt timeout, and injected callback
// for scheduled await timeout jobs.
type AwaitTimeoutWorkerOptions struct {
	Workers int
	Timeout time.Duration
	Handler domain.AwaitTimeoutHandler
}

// AwaitTimeoutEnqueuer inserts scheduled await timeout jobs into the isolated River schema.
type AwaitTimeoutEnqueuer struct {
	enqueuer    kerneljobs.Enqueuer
	maxAttempts int
}

// NewAwaitTimeoutEnqueuer wraps an isolated-schema kerneljobs.Enqueuer for await timeout jobs.
func NewAwaitTimeoutEnqueuer(enqueuer kerneljobs.Enqueuer) *AwaitTimeoutEnqueuer {
	return &AwaitTimeoutEnqueuer{
		enqueuer:    enqueuer,
		maxAttempts: domain.DefaultAwaitTimeoutMaxAttempts,
	}
}

// Kind returns the canonical River job kind for scheduled await timeouts.
func (AwaitTimeoutJobArgs) Kind() string { return domain.AwaitTimeoutJobKind }

// InsertPolicy declares the isolated wakeup queue, 25-attempt retry budget, and active-state
// uniqueness keyed by (tenant_id, session_id, instance_id).
// Discarded, cancelled, and completed states are excluded so the primary-PG fallback scanner
// can re-insert a timeout job if a prior River job was permanently discarded.
func (AwaitTimeoutJobArgs) InsertPolicy() kerneljobs.InsertOpts {
	return kerneljobs.InsertOpts{
		Queue:       public.WakeupQueueName,
		MaxAttempts: domain.DefaultAwaitTimeoutMaxAttempts,
		Unique: &kerneljobs.UniqueOpts{
			ByArgs:  true,
			ByQueue: true,
			ByState: []kerneljobs.JobState{
				kerneljobs.JobStateAvailable,
				kerneljobs.JobStateScheduled,
				kerneljobs.JobStatePending,
				kerneljobs.JobStateRetryable,
				kerneljobs.JobStateRunning,
			},
		},
	}
}

// LogScope exposes tenant scope for structured River job telemetry without inspecting payloads.
func (a AwaitTimeoutJobArgs) LogScope() (string, string) { return a.TenantID, "" }

// Enqueue inserts a deduplicated scheduled await timeout job outside an explicit transaction.
func (e *AwaitTimeoutEnqueuer) Enqueue(ctx context.Context, req domain.AwaitTimeoutRequest) (kerneljobs.InsertResult, error) {
	return e.EnqueueScheduledAt(ctx, req, req.TimeoutAt)
}

// EnqueueScheduledAt inserts a deduplicated await timeout job scheduled at scheduledAt
// (while preserving the authoritative req.TimeoutAt inside job args).
func (e *AwaitTimeoutEnqueuer) EnqueueScheduledAt(ctx context.Context, req domain.AwaitTimeoutRequest, scheduledAt time.Time) (kerneljobs.InsertResult, error) {
	if e == nil || e.enqueuer == nil {
		return kerneljobs.InsertResult{}, apperr.New(apperr.KindPrecondition, public.CodeWakeupEnqueueFailed, "await timeout enqueuer is not configured")
	}
	args, opts, err := e.buildInsert(req, scheduledAt)
	if err != nil {
		return kerneljobs.InsertResult{}, err
	}
	res, err := e.enqueuer.Insert(ctx, args, opts)
	if err != nil {
		return kerneljobs.InsertResult{}, apperr.Wrap(err, apperr.KindInternal, public.CodeWakeupEnqueueFailed, "failed to enqueue await timeout job")
	}
	return res, nil
}

// EnqueueTx replaces the registration check with the deadline only when parking commits.
func (e *AwaitTimeoutEnqueuer) EnqueueTx(ctx context.Context, tx db.WriteTx, req domain.AwaitTimeoutRequest) (kerneljobs.InsertResult, error) {
	return e.enqueueTx(ctx, tx, req, req.TimeoutAt, true)
}

// EnqueueScheduledAtTx arms a registration retry without changing the wait's deadline.
func (e *AwaitTimeoutEnqueuer) EnqueueScheduledAtTx(ctx context.Context, tx db.WriteTx, req domain.AwaitTimeoutRequest, scheduledAt time.Time) (kerneljobs.InsertResult, error) {
	return e.enqueueTx(ctx, tx, req, scheduledAt, false)
}

func (e *AwaitTimeoutEnqueuer) enqueueTx(ctx context.Context, tx db.WriteTx, req domain.AwaitTimeoutRequest, scheduledAt time.Time, parked bool) (kerneljobs.InsertResult, error) {
	if e == nil || e.enqueuer == nil {
		return kerneljobs.InsertResult{}, apperr.New(apperr.KindPrecondition, public.CodeWakeupEnqueueFailed, "await timeout enqueuer is not configured")
	}
	args, opts, err := e.buildInsert(req, scheduledAt)
	if err != nil {
		return kerneljobs.InsertResult{}, err
	}
	opts.PostponeScheduledDuplicate = parked
	res, err := e.enqueuer.InsertTx(ctx, tx, args, opts)
	if err != nil {
		return kerneljobs.InsertResult{}, apperr.Wrap(err, apperr.KindInternal, public.CodeWakeupEnqueueFailed, "failed to enqueue transactional await timeout job")
	}
	return res, nil
}

// The scanner cannot replace a retryable job. Bound its own backoff until
// the attempt budget expires and the scanner can reinsert a discarded job.
func nextAwaitRetry(job kerneljobs.Job[AwaitTimeoutJobArgs]) time.Time {
	window := min(5*time.Second, time.Second<<min(max(job.Attempt-1, 0), 3))
	jitter, err := rand.Int(rand.Reader, big.NewInt(int64(window/2)))
	if err != nil {
		return time.Now().Add(window)
	}
	return time.Now().Add(window/2 + time.Duration(jitter.Int64()))
}

// RegisterAwaitTimeoutWorkers registers the thin await timeout River task on reg.
// Business handling (primary-PG TimeoutAt lookup, lookahead Snooze, and SystemDelivery) is
// injected via opts.Handler from the harness layer so internal/jobs never imports internal/store.
func RegisterAwaitTimeoutWorkers(reg *kerneljobs.Registry, opts AwaitTimeoutWorkerOptions) {
	if reg == nil {
		return
	}
	workers := max(opts.Workers, 1)
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultWakeupTimeout
	}
	var handle func(ctx context.Context, job kerneljobs.Job[AwaitTimeoutJobArgs]) error
	if opts.Handler != nil {
		handle = func(ctx context.Context, job kerneljobs.Job[AwaitTimeoutJobArgs]) error {
			req, err := parseAwaitTimeoutJobArgs(job.Args)
			if err != nil {
				return kerneljobs.Cancel(err)
			}
			return opts.Handler(ctx, req)
		}
	}

	reg.DefineQueueIfAbsent(public.WakeupQueueName, workers)
	kerneljobs.RegisterTask(reg, kerneljobs.TaskSpec[AwaitTimeoutJobArgs]{
		Timeout:   timeout,
		NextRetry: nextAwaitRetry,
		Recovery:  kerneljobs.Recovery{Kind: kerneljobs.RecoveryDisposable, Reason: "The primary session index retains open wait checks and parked deadlines independently of River."},
		Handle:    handle,
	})
}

func (e *AwaitTimeoutEnqueuer) buildInsert(req domain.AwaitTimeoutRequest, scheduledAt time.Time) (AwaitTimeoutJobArgs, *kerneljobs.InsertOpts, error) {
	if err := req.Validate(); err != nil {
		return AwaitTimeoutJobArgs{}, nil, apperr.WrapFieldError(
			err,
			public.CodeInvalidInput,
			"invalid await timeout request",
			"await_timeout",
			"INVALID_AWAIT_TIMEOUT_REQUEST",
			"await timeout request must provide valid tenant_id, session_id, instance_id, and timeout_at",
		)
	}
	inst, err := domain.NormalizeWaitInstanceID(req.InstanceID)
	if err != nil {
		return AwaitTimeoutJobArgs{}, nil, apperr.WrapFieldError(
			err,
			public.CodeInvalidInput,
			"invalid await timeout instance_id",
			"instance_id",
			apperr.ViolationInvalidFormat,
			"instance_id must be valid",
		)
	}
	timeoutAt := req.TimeoutAt.UTC()
	if scheduledAt.IsZero() {
		scheduledAt = timeoutAt
	} else {
		scheduledAt = scheduledAt.UTC()
	}
	args := AwaitTimeoutJobArgs{
		TenantID:   req.TenantID.String(),
		SessionID:  req.SessionID.String(),
		InstanceID: inst,
		TimeoutAt:  timeoutAt,
	}
	opts := &kerneljobs.InsertOpts{
		MaxAttempts: e.maxAttempts,
		ScheduledAt: scheduledAt,
	}
	return args, opts, nil
}

func parseAwaitTimeoutJobArgs(args AwaitTimeoutJobArgs) (domain.AwaitTimeoutRequest, error) {
	tenantID, err := uuid.Parse(args.TenantID)
	if err != nil {
		return domain.AwaitTimeoutRequest{}, err
	}
	sessionID, err := public.ParseSessionID(args.SessionID)
	if err != nil {
		return domain.AwaitTimeoutRequest{}, err
	}
	inst, err := domain.NormalizeWaitInstanceID(args.InstanceID)
	if err != nil {
		return domain.AwaitTimeoutRequest{}, err
	}
	req := domain.AwaitTimeoutRequest{
		TenantID:   tenantID,
		SessionID:  sessionID,
		InstanceID: inst,
		TimeoutAt:  args.TimeoutAt.UTC(),
	}
	if err := req.Validate(); err != nil {
		return domain.AwaitTimeoutRequest{}, err
	}
	return req, nil
}
