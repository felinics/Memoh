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
	_ kerneljobs.JobArgs       = DynamicEventRelayJobArgs{}
	_ kerneljobs.ScopedJobArgs = DynamicEventRelayJobArgs{}
)

// DynamicEventRelayJobArgs is the thin River job payload that drives immediate
// publication and owner notification for one durable dynamic event intent.
type DynamicEventRelayJobArgs struct {
	TenantID string `json:"tenant_id" river:"unique"`
	EventID  string `json:"event_id" river:"unique"`
}

// DynamicEventRelayWorkerOptions configures worker concurrency, timeout, and handler
// for dynamic event relay jobs.
type DynamicEventRelayWorkerOptions struct {
	Workers int
	Timeout time.Duration
	Handler domain.DynamicEventRelayHandler
	Logger  *slog.Logger
}

// DynamicEventRelayEnqueuer inserts deduplicated dynamic event relay jobs into the isolated River schema.
type DynamicEventRelayEnqueuer struct {
	enqueuer    kerneljobs.Enqueuer
	maxAttempts int
}

// NewDynamicEventRelayEnqueuer wraps an isolated-schema kerneljobs.Enqueuer for dynamic event relay jobs.
func NewDynamicEventRelayEnqueuer(enqueuer kerneljobs.Enqueuer) *DynamicEventRelayEnqueuer {
	return &DynamicEventRelayEnqueuer{
		enqueuer:    enqueuer,
		maxAttempts: domain.DefaultDynamicEventRelayMaxAttempts,
	}
}

// Kind returns the canonical River job kind for dynamic event relays.
func (DynamicEventRelayJobArgs) Kind() string { return domain.DynamicEventRelayJobKind }

// InsertPolicy declares the isolated wakeup queue, retry budget, and active-state uniqueness
// keyed by (tenant_id, event_id).
func (DynamicEventRelayJobArgs) InsertPolicy() kerneljobs.InsertOpts {
	return kerneljobs.InsertOpts{
		Queue:       public.WakeupQueueName,
		MaxAttempts: domain.DefaultDynamicEventRelayMaxAttempts,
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
func (a DynamicEventRelayJobArgs) LogScope() (string, string) { return a.TenantID, "" }

// Enqueue inserts a deduplicated dynamic event relay job outside an explicit transaction.
func (e *DynamicEventRelayEnqueuer) Enqueue(ctx context.Context, req domain.DynamicEventRelayRequest) (kerneljobs.InsertResult, error) {
	if e == nil || e.enqueuer == nil {
		return kerneljobs.InsertResult{}, apperr.New(apperr.KindPrecondition, public.CodeWakeupEnqueueFailed, "dynamic event relay enqueuer is not configured")
	}
	args, opts, err := e.buildInsert(req)
	if err != nil {
		return kerneljobs.InsertResult{}, err
	}
	res, err := e.enqueuer.Insert(ctx, args, opts)
	if err != nil {
		return kerneljobs.InsertResult{}, apperr.Wrap(err, apperr.KindInternal, public.CodeWakeupEnqueueFailed, "failed to enqueue dynamic event relay job")
	}
	return res, nil
}

// EnqueueTx inserts a deduplicated dynamic event relay job atomically inside tx.
func (e *DynamicEventRelayEnqueuer) EnqueueTx(ctx context.Context, tx db.WriteTx, req domain.DynamicEventRelayRequest) (kerneljobs.InsertResult, error) {
	if e == nil || e.enqueuer == nil {
		return kerneljobs.InsertResult{}, apperr.New(apperr.KindPrecondition, public.CodeWakeupEnqueueFailed, "dynamic event relay enqueuer is not configured")
	}
	args, opts, err := e.buildInsert(req)
	if err != nil {
		return kerneljobs.InsertResult{}, err
	}
	res, err := e.enqueuer.InsertTx(ctx, tx, args, opts)
	if err != nil {
		return kerneljobs.InsertResult{}, apperr.Wrap(err, apperr.KindInternal, public.CodeWakeupEnqueueFailed, "failed to enqueue transactional dynamic event relay job")
	}
	return res, nil
}

// RegisterDynamicEventRelayWorkers registers the thin dynamic event relay River task on reg.
func RegisterDynamicEventRelayWorkers(reg *kerneljobs.Registry, opts DynamicEventRelayWorkerOptions) {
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

	var handle func(ctx context.Context, job kerneljobs.Job[DynamicEventRelayJobArgs]) error
	if opts.Handler != nil {
		handle = func(ctx context.Context, job kerneljobs.Job[DynamicEventRelayJobArgs]) error {
			req, err := parseDynamicEventRelayJobArgs(job.Args)
			if err != nil {
				return kerneljobs.Cancel(err)
			}
			return opts.Handler(ctx, req)
		}
	}

	reg.DefineQueueIfAbsent(public.WakeupQueueName, workers)
	kerneljobs.RegisterTask(reg, kerneljobs.TaskSpec[DynamicEventRelayJobArgs]{
		Timeout: timeout,
		Recovery: kerneljobs.Recovery{
			Kind: kerneljobs.RecoveryOnDiscard,
		},
		Handle: handle,
		OnDiscard: func(ctx context.Context, job kerneljobs.Job[DynamicEventRelayJobArgs], _ error) error {
			logger.WarnContext(ctx, "discarded agentcore dynamic event relay job; fallback sweep retains intent",
				slog.Int64("job_id", job.ID),
				slog.String("tenant_id", job.Args.TenantID),
				slog.String("event_id", job.Args.EventID),
			)
			return nil
		},
	})
}

func (e *DynamicEventRelayEnqueuer) buildInsert(req domain.DynamicEventRelayRequest) (DynamicEventRelayJobArgs, *kerneljobs.InsertOpts, error) {
	if err := req.Validate(); err != nil {
		return DynamicEventRelayJobArgs{}, nil, apperr.WrapFieldError(
			err,
			public.CodeInvalidInput,
			"invalid dynamic event relay request",
			"dynamic_event_relay",
			"INVALID_DYNAMIC_EVENT_RELAY_REQUEST",
			"dynamic event relay request must provide valid tenant_id and canonical external event_id",
		)
	}
	return DynamicEventRelayJobArgs{
		TenantID: req.TenantID.String(),
		EventID:  req.EventID,
	}, &kerneljobs.InsertOpts{
		MaxAttempts: e.maxAttempts,
	}, nil
}

func parseDynamicEventRelayJobArgs(args DynamicEventRelayJobArgs) (domain.DynamicEventRelayRequest, error) {
	tenantID, err := uuid.Parse(args.TenantID)
	if err != nil {
		return domain.DynamicEventRelayRequest{}, err
	}
	req := domain.DynamicEventRelayRequest{
		TenantID: tenantID,
		EventID:  args.EventID,
	}
	if err := req.Validate(); err != nil {
		return domain.DynamicEventRelayRequest{}, err
	}
	return req, nil
}
