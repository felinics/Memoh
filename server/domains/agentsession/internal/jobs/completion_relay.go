package jobs

import (
	"context"
	"log/slog"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
)

var (
	_ kerneljobs.JobArgs       = CompletionRelayJobArgs{}
	_ kerneljobs.ScopedJobArgs = CompletionRelayJobArgs{}
)

// CompletionRelayJobArgs is the thin River job payload that triggers fast sequential relay
// of committed primary-DB session completion intents to the dedicated events database.
type CompletionRelayJobArgs struct {
	TenantID  string `json:"tenant_id" river:"unique"`
	SessionID string `json:"session_id" river:"unique"`
}

// CompletionRelayWorkerOptions configures worker concurrency, attempt timeout, and handler
// for completion lifecycle relay jobs.
type CompletionRelayWorkerOptions struct {
	Workers int
	Timeout time.Duration
	Handler domain.CompletionRelayHandler
	Logger  *slog.Logger
}

// CompletionRelayEnqueuer inserts deduplicated completion relay jobs into the isolated River schema.
type CompletionRelayEnqueuer struct {
	enqueuer    kerneljobs.Enqueuer
	maxAttempts int
}

// NewCompletionRelayEnqueuer wraps an isolated-schema kerneljobs.Enqueuer for completion relay jobs.
func NewCompletionRelayEnqueuer(enqueuer kerneljobs.Enqueuer) *CompletionRelayEnqueuer {
	return &CompletionRelayEnqueuer{
		enqueuer:    enqueuer,
		maxAttempts: domain.DefaultCompletionRelayMaxAttempts,
	}
}

// Kind returns the canonical River job kind for session completion intent relays.
func (CompletionRelayJobArgs) Kind() string { return domain.CompletionRelayJobKind }

// InsertPolicy declares the isolated wakeup queue, retry budget, and active-state uniqueness
// keyed by (tenant_id, session_id). Any intent committed during a running pass is either
// drained in the same loop or picked up by CompletionRelay's bounded fallback sweep.
func (CompletionRelayJobArgs) InsertPolicy() kerneljobs.InsertOpts {
	return kerneljobs.InsertOpts{
		Queue:       public.WakeupQueueName,
		MaxAttempts: domain.DefaultCompletionRelayMaxAttempts,
		Unique: &kerneljobs.UniqueOpts{
			ByArgs:  true,
			ByQueue: true,
			ByState: []kerneljobs.JobState{
				kerneljobs.JobStateAvailable,
				kerneljobs.JobStatePending,
				kerneljobs.JobStateRetryable,
				kerneljobs.JobStateRunning,
				kerneljobs.JobStateScheduled,
			},
		},
	}
}

// LogScope exposes tenant scope for structured River job telemetry without inspecting payloads.
func (a CompletionRelayJobArgs) LogScope() (string, string) { return a.TenantID, "" }

// Enqueue inserts a deduplicated completion relay job outside an explicit transaction.
func (e *CompletionRelayEnqueuer) Enqueue(ctx context.Context, req domain.CompletionRelayRequest) (kerneljobs.InsertResult, error) {
	if e == nil || e.enqueuer == nil {
		return kerneljobs.InsertResult{}, apperr.New(apperr.KindPrecondition, public.CodeWakeupEnqueueFailed, "completion relay enqueuer is not configured")
	}
	args, opts, err := e.buildInsert(req)
	if err != nil {
		return kerneljobs.InsertResult{}, err
	}
	res, err := e.enqueuer.Insert(ctx, args, opts)
	if err != nil {
		return kerneljobs.InsertResult{}, apperr.Wrap(err, apperr.KindInternal, public.CodeWakeupEnqueueFailed, "failed to enqueue completion relay job")
	}
	return res, nil
}

// EnqueueTx inserts a deduplicated completion relay job atomically inside tx.
func (e *CompletionRelayEnqueuer) EnqueueTx(ctx context.Context, tx db.WriteTx, req domain.CompletionRelayRequest) (kerneljobs.InsertResult, error) {
	if e == nil || e.enqueuer == nil {
		return kerneljobs.InsertResult{}, apperr.New(apperr.KindPrecondition, public.CodeWakeupEnqueueFailed, "completion relay enqueuer is not configured")
	}
	args, opts, err := e.buildInsert(req)
	if err != nil {
		return kerneljobs.InsertResult{}, err
	}
	res, err := e.enqueuer.InsertTx(ctx, tx, args, opts)
	if err != nil {
		return kerneljobs.InsertResult{}, apperr.Wrap(err, apperr.KindInternal, public.CodeWakeupEnqueueFailed, "failed to enqueue transactional completion relay job")
	}
	return res, nil
}

// RegisterCompletionRelayWorkers registers the thin completion relay River task on reg.
func RegisterCompletionRelayWorkers(reg *kerneljobs.Registry, opts CompletionRelayWorkerOptions) {
	if reg == nil {
		return
	}
	workers := max(opts.Workers, 1)
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultWakeupTimeout
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	var handle func(ctx context.Context, job kerneljobs.Job[CompletionRelayJobArgs]) error
	if opts.Handler != nil {
		handle = func(ctx context.Context, job kerneljobs.Job[CompletionRelayJobArgs]) error {
			req, err := parseCompletionRelayJobArgs(job.Args)
			if err != nil {
				return kerneljobs.Cancel(err)
			}
			return opts.Handler(ctx, req)
		}
	}

	reg.DefineQueueIfAbsent(public.WakeupQueueName, workers)
	kerneljobs.RegisterTask(reg, kerneljobs.TaskSpec[CompletionRelayJobArgs]{
		Timeout: timeout,
		Recovery: kerneljobs.Recovery{
			Kind: kerneljobs.RecoveryOnDiscard,
		},
		Handle: handle,
		OnDiscard: func(ctx context.Context, job kerneljobs.Job[CompletionRelayJobArgs], _ error) error {
			if req, parseErr := parseCompletionRelayJobArgs(job.Args); parseErr == nil {
				logger.WarnContext(ctx, "discarded agentcore completion relay job; fallback sweep retains intent",
					slog.Int64("job_id", job.ID),
					slog.String("tenant_id", req.TenantID.String()),
					slog.String("session_id", req.SessionID.String()),
				)
				return nil
			}
			logger.WarnContext(ctx, "discarded malformed agentcore completion relay job",
				slog.Int64("job_id", job.ID),
				slog.String("tenant_id", job.Args.TenantID),
				slog.String("session_id", job.Args.SessionID),
			)
			return nil
		},
	})
}

func (e *CompletionRelayEnqueuer) buildInsert(req domain.CompletionRelayRequest) (CompletionRelayJobArgs, *kerneljobs.InsertOpts, error) {
	if err := req.Validate(); err != nil {
		return CompletionRelayJobArgs{}, nil, apperr.WrapFieldError(
			err,
			public.CodeInvalidInput,
			"invalid completion relay request",
			"completion_relay",
			"INVALID_COMPLETION_RELAY_REQUEST",
			"completion relay request must provide valid tenant_id and session_id",
		)
	}
	args := CompletionRelayJobArgs{
		TenantID:  req.TenantID.String(),
		SessionID: req.SessionID.String(),
	}
	opts := &kerneljobs.InsertOpts{
		MaxAttempts: e.maxAttempts,
	}
	return args, opts, nil
}

func parseCompletionRelayJobArgs(args CompletionRelayJobArgs) (domain.CompletionRelayRequest, error) {
	tenantID, err := uuid.Parse(args.TenantID)
	if err != nil {
		return domain.CompletionRelayRequest{}, err
	}
	sessionID, err := public.ParseSessionID(args.SessionID)
	if err != nil {
		return domain.CompletionRelayRequest{}, err
	}
	req := domain.CompletionRelayRequest{
		TenantID:  tenantID,
		SessionID: sessionID,
	}
	if err := req.Validate(); err != nil {
		return domain.CompletionRelayRequest{}, err
	}
	return req, nil
}
