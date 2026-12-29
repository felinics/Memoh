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
	_ kerneljobs.JobArgs       = SubagentNotificationRelayJobArgs{}
	_ kerneljobs.ScopedJobArgs = SubagentNotificationRelayJobArgs{}
)

// SubagentNotificationRelayJobArgs drives immediate delivery of one durable subagent
// lifecycle or ask notification to its direct parent session.
type SubagentNotificationRelayJobArgs struct {
	TenantID        string `json:"tenant_id" river:"unique"`
	ParentSessionID string `json:"parent_session_id" river:"unique"`
	SourceEventID   string `json:"source_event_id" river:"unique"`
}

// SubagentNotificationRelayWorkerOptions configures worker concurrency, timeout, and handler.
type SubagentNotificationRelayWorkerOptions struct {
	Workers int
	Timeout time.Duration
	Handler domain.SubagentNotificationRelayHandler
	Logger  *slog.Logger
}

// SubagentNotificationRelayEnqueuer inserts deduplicated subagent notification relay jobs.
type SubagentNotificationRelayEnqueuer struct {
	enqueuer    kerneljobs.Enqueuer
	maxAttempts int
}

// NewSubagentNotificationRelayEnqueuer wraps an isolated-schema kerneljobs.Enqueuer.
func NewSubagentNotificationRelayEnqueuer(enqueuer kerneljobs.Enqueuer) *SubagentNotificationRelayEnqueuer {
	return &SubagentNotificationRelayEnqueuer{
		enqueuer:    enqueuer,
		maxAttempts: domain.DefaultSubagentNotificationRelayMaxAttempts,
	}
}

// Kind returns the canonical River job kind for subagent notification relays.
func (SubagentNotificationRelayJobArgs) Kind() string { return domain.SubagentNotificationRelayJobKind }

// InsertPolicy declares the isolated wakeup queue, retry budget, and active-state uniqueness.
func (SubagentNotificationRelayJobArgs) InsertPolicy() kerneljobs.InsertOpts {
	return kerneljobs.InsertOpts{
		Queue:       public.WakeupQueueName,
		MaxAttempts: domain.DefaultSubagentNotificationRelayMaxAttempts,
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

// LogScope exposes tenant and parent session scope for structured telemetry.
func (a SubagentNotificationRelayJobArgs) LogScope() (string, string) {
	return a.TenantID, a.ParentSessionID
}

// EnqueueTx inserts a deduplicated subagent notification relay job atomically inside tx.
func (e *SubagentNotificationRelayEnqueuer) EnqueueTx(ctx context.Context, tx db.WriteTx, req domain.SubagentNotificationRelayRequest) (kerneljobs.InsertResult, error) {
	if e == nil || e.enqueuer == nil {
		return kerneljobs.InsertResult{}, apperr.New(apperr.KindPrecondition, public.CodeWakeupEnqueueFailed, "subagent notification relay enqueuer is not configured")
	}
	args, opts, err := e.buildInsert(req)
	if err != nil {
		return kerneljobs.InsertResult{}, err
	}
	res, err := e.enqueuer.InsertTx(ctx, tx, args, opts)
	if err != nil {
		return kerneljobs.InsertResult{}, apperr.Wrap(err, apperr.KindInternal, public.CodeWakeupEnqueueFailed, "failed to enqueue transactional subagent notification relay job")
	}
	return res, nil
}

// RegisterSubagentNotificationRelayWorkers registers the thin subagent notification relay River task.
func RegisterSubagentNotificationRelayWorkers(reg *kerneljobs.Registry, opts SubagentNotificationRelayWorkerOptions) {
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
	var handle func(ctx context.Context, job kerneljobs.Job[SubagentNotificationRelayJobArgs]) error
	if opts.Handler != nil {
		handle = func(ctx context.Context, job kerneljobs.Job[SubagentNotificationRelayJobArgs]) error {
			req, err := parseSubagentNotificationRelayJobArgs(job.Args)
			if err != nil {
				return kerneljobs.Cancel(err)
			}
			return opts.Handler(ctx, req)
		}
	}
	reg.DefineQueueIfAbsent(public.WakeupQueueName, workers)
	kerneljobs.RegisterTask(reg, kerneljobs.TaskSpec[SubagentNotificationRelayJobArgs]{
		Timeout: timeout,
		Recovery: kerneljobs.Recovery{
			Kind: kerneljobs.RecoveryOnDiscard,
		},
		Handle: handle,
		OnDiscard: func(ctx context.Context, job kerneljobs.Job[SubagentNotificationRelayJobArgs], _ error) error {
			logger.WarnContext(ctx, "discarded agentcore subagent notification relay job; fallback sweep retains notification",
				slog.Int64("job_id", job.ID),
				slog.String("tenant_id", job.Args.TenantID),
				slog.String("parent_session_id", job.Args.ParentSessionID),
				slog.String("source_event_id", job.Args.SourceEventID),
			)
			return nil
		},
	})
}

func (e *SubagentNotificationRelayEnqueuer) buildInsert(req domain.SubagentNotificationRelayRequest) (SubagentNotificationRelayJobArgs, *kerneljobs.InsertOpts, error) {
	if err := req.Validate(); err != nil {
		return SubagentNotificationRelayJobArgs{}, nil, apperr.WrapFieldError(
			err,
			public.CodeInvalidInput,
			"invalid subagent notification relay request",
			"subagent_notification_relay",
			"INVALID_SUBAGENT_NOTIFICATION_RELAY_REQUEST",
			"subagent notification relay request must provide valid tenant_id, parent_session_id, and source_event_id",
		)
	}
	return SubagentNotificationRelayJobArgs{
		TenantID:        req.TenantID.String(),
		ParentSessionID: req.ParentSessionID.String(),
		SourceEventID:   req.SourceEventID,
	}, &kerneljobs.InsertOpts{
		MaxAttempts: e.maxAttempts,
	}, nil
}

func parseSubagentNotificationRelayJobArgs(args SubagentNotificationRelayJobArgs) (domain.SubagentNotificationRelayRequest, error) {
	tenantID, err := uuid.Parse(args.TenantID)
	if err != nil {
		return domain.SubagentNotificationRelayRequest{}, err
	}
	parentID, err := public.ParseSessionID(args.ParentSessionID)
	if err != nil {
		return domain.SubagentNotificationRelayRequest{}, err
	}
	req := domain.SubagentNotificationRelayRequest{
		TenantID:        tenantID,
		ParentSessionID: parentID,
		SourceEventID:   args.SourceEventID,
	}
	if err := req.Validate(); err != nil {
		return domain.SubagentNotificationRelayRequest{}, err
	}
	return req, nil
}
