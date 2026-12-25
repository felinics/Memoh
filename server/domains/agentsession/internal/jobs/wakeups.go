// Package jobs wires lightweight deduplicated AgentCore session wakeup jobs on an isolated River schema.
package jobs

import (
	"context"
	"errors"
	"log/slog"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
)

const defaultWakeupTimeout = 10 * time.Second

var (
	_ kerneljobs.JobArgs       = WakeupJobArgs{}
	_ kerneljobs.ScopedJobArgs = WakeupJobArgs{}
)

// WakeupJobArgs is the River job payload for agentcore.session.wakeup.
// Only TenantID and SessionID carry river:"unique" tags so heterogeneous wakeup reasons
// coalesce for the same session across River's five active states.
type WakeupJobArgs struct {
	TenantID  string              `json:"tenant_id" river:"unique"`
	SessionID string              `json:"session_id" river:"unique"`
	Reason    domain.WakeupReason `json:"reason,omitzero"`
}

// WakeupWorkerOptions configures queue capacity, timeout, and handler for wakeup workers.
type WakeupWorkerOptions struct {
	Workers int
	Timeout time.Duration
	Handler domain.WakeupHandler
	Logger  *slog.Logger
}

// WakeupEnqueuer inserts session wakeups into the isolated River schema.
type WakeupEnqueuer struct {
	enqueuer    kerneljobs.Enqueuer
	maxAttempts int
}

// NewWakeupEnqueuer constructs a WakeupEnqueuer wrapping an isolated-schema kerneljobs.Enqueuer.
func NewWakeupEnqueuer(enqueuer kerneljobs.Enqueuer, maxAttempts int) *WakeupEnqueuer {
	if maxAttempts < 1 {
		maxAttempts = public.DefaultWakeupMaxAttempts
	}
	return &WakeupEnqueuer{
		enqueuer:    enqueuer,
		maxAttempts: maxAttempts,
	}
}

// Kind returns the canonical River job kind for session wakeups.
func (WakeupJobArgs) Kind() string { return public.WakeupJobKind }

// InsertPolicy declares the isolated wakeup queue, default attempts, and active-state uniqueness.
// Only TenantID and SessionID carry river:"unique" tags so heterogeneous wakeup reasons coalesce.
// Running is required by River. The Redis control queue, not the wakeup reason,
// determines what the lease owner must consume.
func (WakeupJobArgs) InsertPolicy() kerneljobs.InsertOpts {
	return kerneljobs.InsertOpts{
		Queue:       public.WakeupQueueName,
		MaxAttempts: public.DefaultWakeupMaxAttempts,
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

// LogScope exposes tenant scope for structured River job telemetry without inspecting raw JSON payloads.
func (a WakeupJobArgs) LogScope() (string, string) { return a.TenantID, "" }

// Enqueue inserts a deduplicated session wakeup job outside an explicit caller transaction.
func (e *WakeupEnqueuer) Enqueue(ctx context.Context, req domain.WakeupRequest) (kerneljobs.InsertResult, error) {
	if e == nil || e.enqueuer == nil {
		return kerneljobs.InsertResult{}, apperr.New(apperr.KindPrecondition, public.CodeWakeupEnqueueFailed, "wakeup enqueuer is not configured")
	}
	args, opts, err := e.buildInsert(req)
	if err != nil {
		return kerneljobs.InsertResult{}, err
	}
	res, err := e.enqueuer.Insert(ctx, args, opts)
	if err != nil {
		return kerneljobs.InsertResult{}, apperr.Wrap(err, apperr.KindInternal, public.CodeWakeupEnqueueFailed, "failed to enqueue session wakeup")
	}
	return res, nil
}

// Dispatch signals an already admitted control. A running job may have checked
// Redis before admission. Retry only the signal until that job leaves Running
// or a successor has taken its place. A departing worker has no caller to
// retry a failed insert, so use the same bounded backoff for that signal.
// Callers without a deadline receive defaultWakeupTimeout so Dispatch never
// spins indefinitely against PostgreSQL.
func (e *WakeupEnqueuer) Dispatch(ctx context.Context, req domain.WakeupRequest) error {
	if _, bounded := ctx.Deadline(); !bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultWakeupTimeout)
		defer cancel()
	}
	var runningID int64
	for delay := 10 * time.Millisecond; ; delay = min(2*delay, 250*time.Millisecond) {
		if err := ctx.Err(); err != nil {
			return dispatchContextErr(err)
		}
		res, err := e.Enqueue(ctx, req)
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return dispatchContextErr(ctx.Err())
			}
			ae, ok := errors.AsType[*apperr.Error](err)
			if req.Reason != domain.WakeupReasonHandoff || !ok || ae.Kind != apperr.KindInternal {
				return err
			}
		case !res.Deduplicated || res.State != kerneljobs.JobStateRunning, runningID != 0 && runningID != res.JobID:
			return nil
		default:
			runningID = res.JobID
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return dispatchContextErr(ctx.Err())
		case <-timer.C:
		}
	}
}

func dispatchContextErr(err error) error {
	if errors.Is(err, context.Canceled) {
		return apperr.Wrap(err, apperr.KindCanceled, public.CodeWakeupEnqueueFailed, "session wakeup dispatch canceled")
	}
	return apperr.Wrap(err, apperr.KindTimeout, public.CodeWakeupEnqueueFailed, "session wakeup dispatch timed out")
}

// EnqueueTx inserts a deduplicated session wakeup job atomically inside tx.
func (e *WakeupEnqueuer) EnqueueTx(ctx context.Context, tx db.WriteTx, req domain.WakeupRequest) (kerneljobs.InsertResult, error) {
	if e == nil || e.enqueuer == nil {
		return kerneljobs.InsertResult{}, apperr.New(apperr.KindPrecondition, public.CodeWakeupEnqueueFailed, "wakeup enqueuer is not configured")
	}
	args, opts, err := e.buildInsert(req)
	if err != nil {
		return kerneljobs.InsertResult{}, err
	}
	res, err := e.enqueuer.InsertTx(ctx, tx, args, opts)
	if err != nil {
		return kerneljobs.InsertResult{}, apperr.Wrap(err, apperr.KindInternal, public.CodeWakeupEnqueueFailed, "failed to enqueue transactional session wakeup")
	}
	return res, nil
}

// RegisterWakeupWorkers defines the dedicated agentcore_wakeups queue and registers the wakeup task on reg.
func RegisterWakeupWorkers(reg *kerneljobs.Registry, opts WakeupWorkerOptions) {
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

	var handle func(ctx context.Context, job kerneljobs.Job[WakeupJobArgs]) error
	if opts.Handler != nil {
		handle = func(ctx context.Context, job kerneljobs.Job[WakeupJobArgs]) error {
			req, err := parseWakeupJobArgs(job.Args)
			if err != nil {
				return kerneljobs.Cancel(err)
			}
			return opts.Handler(ctx, req)
		}
	}

	reg.DefineQueueIfAbsent(public.WakeupQueueName, workers)
	kerneljobs.RegisterTask(reg, kerneljobs.TaskSpec[WakeupJobArgs]{
		Timeout: timeout,
		Recovery: kerneljobs.Recovery{
			Kind: kerneljobs.RecoveryOnDiscard,
		},
		Handle: handle,
		OnDiscard: func(ctx context.Context, job kerneljobs.Job[WakeupJobArgs], _ error) error {
			if req, parseErr := parseWakeupJobArgs(job.Args); parseErr == nil {
				logger.WarnContext(ctx, "discarded agentcore session wakeup job",
					slog.Int64("job_id", job.ID),
					slog.String("tenant_id", req.TenantID.String()),
					slog.String("session_id", req.SessionID.String()),
					slog.String("reason", string(req.Reason)),
				)
				return nil
			}
			logger.WarnContext(ctx, "discarded malformed agentcore wakeup job",
				slog.Int64("job_id", job.ID),
				slog.String("tenant_id", job.Args.TenantID),
				slog.String("session_id", job.Args.SessionID),
			)
			return nil
		},
	})
}

func (e *WakeupEnqueuer) buildInsert(req domain.WakeupRequest) (WakeupJobArgs, *kerneljobs.InsertOpts, error) {
	if err := req.Validate(); err != nil {
		return WakeupJobArgs{}, nil, apperr.WrapFieldError(
			err,
			public.CodeInvalidInput,
			"invalid wakeup request",
			"wakeup",
			"INVALID_WAKEUP_REQUEST",
			"wakeup request must provide valid tenant_id, session_id, and reason",
		)
	}
	args := WakeupJobArgs{
		TenantID:  req.TenantID.String(),
		SessionID: req.SessionID.String(),
		Reason:    req.Reason,
	}
	var opts *kerneljobs.InsertOpts
	if e.maxAttempts != public.DefaultWakeupMaxAttempts {
		opts = &kerneljobs.InsertOpts{MaxAttempts: e.maxAttempts}
	}
	return args, opts, nil
}

func parseWakeupJobArgs(args WakeupJobArgs) (domain.WakeupRequest, error) {
	tenantID, err := uuid.Parse(args.TenantID)
	if err != nil {
		return domain.WakeupRequest{}, err
	}
	sessionID, err := public.ParseSessionID(args.SessionID)
	if err != nil {
		return domain.WakeupRequest{}, err
	}
	req := domain.WakeupRequest{
		TenantID:  tenantID,
		SessionID: sessionID,
		Reason:    args.Reason,
	}
	if err := req.Validate(); err != nil {
		return domain.WakeupRequest{}, err
	}
	return req, nil
}
