// Package jobs wires lightweight deduplicated AgentCore session wakeup jobs on an isolated River schema.
package jobs

import (
	"context"
	"errors"
	"hash/fnv"
	"log/slog"
	"sync"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
)

const (
	defaultWakeupTimeout = 10 * time.Second
	maxWakeupBatchSize   = 128
	numWakeupShards      = 8
)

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

type wakeupBatchKey struct {
	tenantID  string
	sessionID string
}

type wakeupOutcome struct {
	res kerneljobs.InsertResult
	err error
}

type wakeupWaiter struct {
	args     WakeupJobArgs
	opts     *kerneljobs.InsertOpts
	key      wakeupBatchKey
	lead     chan struct{}
	done     chan wakeupOutcome
	promoted bool
	handled  bool
	canceled bool
}

type wakeupShard struct {
	mu       sync.Mutex
	inFlight bool
	pending  []*wakeupWaiter
}

// WakeupEnqueuer inserts session wakeups into the isolated River schema.
// Concurrent non-transactional Enqueue calls are partitioned across independent
// session-keyed shards and coalesce into deduplicated InsertMany batches without
// adding idle latency or cross-shard unique-key contention.
type WakeupEnqueuer struct {
	enqueuer    kerneljobs.Enqueuer
	maxAttempts int
	nudger      func(context.Context, domain.WakeupRequest)
	direct      bool
	shards      [numWakeupShards]wakeupShard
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

// WithNudger registers an optional best-effort wakeup nudge invoked after durable Dispatch succeeds.
func (e *WakeupEnqueuer) WithNudger(fn func(context.Context, domain.WakeupRequest)) *WakeupEnqueuer {
	if e != nil {
		e.nudger = fn
	}
	return e
}

// WithoutBatching keeps each worker-owned insert on its own deadline.
// A shared batch deliberately outlives any one request's cancellation.
func (e *WakeupEnqueuer) WithoutBatching() *WakeupEnqueuer {
	e.direct = true
	return e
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
// When idle it dispatches immediately via Insert; concurrent callers arriving while an insert is
// in flight coalesce into a single deduplicated InsertMany batch.
func (e *WakeupEnqueuer) Enqueue(ctx context.Context, req domain.WakeupRequest) (kerneljobs.InsertResult, error) {
	if e == nil || e.enqueuer == nil {
		return kerneljobs.InsertResult{}, apperr.New(apperr.KindPrecondition, public.CodeWakeupEnqueueFailed, "wakeup enqueuer is not configured")
	}
	args, opts, err := e.buildInsert(req)
	if err != nil {
		return kerneljobs.InsertResult{}, err
	}
	if err = ctx.Err(); err != nil {
		return kerneljobs.InsertResult{}, wrapEnqueueErr(err)
	}
	if e.direct {
		return e.insertOne(ctx, args, opts)
	}
	key := wakeupBatchKey{tenantID: args.TenantID, sessionID: args.SessionID}
	shard := e.shardFor(key)
	w := &wakeupWaiter{
		args: args,
		opts: opts,
		key:  key,
		lead: make(chan struct{}),
		done: make(chan wakeupOutcome, 1),
	}
	shard.mu.Lock()
	if !shard.inFlight {
		shard.inFlight = true
		shard.mu.Unlock()
		defer shard.finishLeader()
		return e.insertOne(ctx, args, opts)
	}
	shard.pending = append(shard.pending, w)
	shard.mu.Unlock()

	select {
	case out := <-w.done:
		return out.res, out.err
	case <-w.lead:
		return e.runBatchAsLeader(ctx, shard, w)
	case <-ctx.Done():
		shard.cancelWaiter(w)
		return kerneljobs.InsertResult{}, wrapEnqueueErr(ctx.Err())
	}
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
		done, err := e.dispatchOnce(ctx, req, &runningID)
		if err != nil {
			return err
		}
		if done {
			e.notifyNudger(ctx, req)
			return nil
		}
		if err = sleepDispatchDelay(ctx, delay); err != nil {
			return err
		}
	}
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

func (e *WakeupEnqueuer) insertOne(ctx context.Context, args kerneljobs.JobArgs, opts *kerneljobs.InsertOpts) (kerneljobs.InsertResult, error) {
	res, err := e.enqueuer.Insert(ctx, args, opts)
	if err != nil {
		return kerneljobs.InsertResult{}, wrapEnqueueErr(err)
	}
	return res, nil
}

func (e *WakeupEnqueuer) dispatchOnce(ctx context.Context, req domain.WakeupRequest, runningID *int64) (bool, error) {
	res, err := e.Enqueue(ctx, req)
	if err != nil {
		if ctx.Err() != nil {
			return false, dispatchContextErr(ctx.Err())
		}
		ae, ok := errors.AsType[*apperr.Error](err)
		if req.Reason != domain.WakeupReasonHandoff || !ok || ae.Kind != apperr.KindInternal {
			return false, err
		}
		return false, nil
	}
	if !res.Deduplicated || res.State != kerneljobs.JobStateRunning || (*runningID != 0 && *runningID != res.JobID) {
		return true, nil
	}
	*runningID = res.JobID
	return false, nil
}

func (e *WakeupEnqueuer) notifyNudger(ctx context.Context, req domain.WakeupRequest) {
	if e.nudger != nil {
		e.nudger(ctx, req)
	}
}

func sleepDispatchDelay(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	select {
	case <-ctx.Done():
		timer.Stop()
		return dispatchContextErr(ctx.Err())
	case <-timer.C:
		return nil
	}
}

func (e *WakeupEnqueuer) shardFor(key wakeupBatchKey) *wakeupShard {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key.tenantID))
	_, _ = h.Write([]byte{':'})
	_, _ = h.Write([]byte(key.sessionID))
	return &e.shards[h.Sum32()%numWakeupShards]
}

func (s *wakeupShard) finishLeader() {
	s.mu.Lock()
	s.handoffLocked()
	s.mu.Unlock()
}

func (s *wakeupShard) handoffLocked() {
	for len(s.pending) > 0 {
		next := s.pending[0]
		if next.canceled || next.handled {
			s.pending[0] = nil
			s.pending = s.pending[1:]
			continue
		}
		if !next.promoted {
			next.promoted = true
			close(next.lead)
		}
		return
	}
	s.pending = nil
	s.inFlight = false
}

func (s *wakeupShard) cancelWaiter(w *wakeupWaiter) {
	s.mu.Lock()
	w.canceled = true
	if w.promoted && !w.handled {
		w.handled = true
		s.handoffLocked()
	}
	s.mu.Unlock()
}

func (e *WakeupEnqueuer) runBatchAsLeader(ctx context.Context, shard *wakeupShard, leader *wakeupWaiter) (kerneljobs.InsertResult, error) {
	batch := shard.takeBatch(leader)
	if len(batch) == 0 {
		return kerneljobs.InsertResult{}, wrapEnqueueErr(ctx.Err())
	}
	defer shard.finishLeader()

	items, groups := deduplicateWakeupBatch(batch)
	if len(items) == 1 {
		runCtx := ctx
		var cancel context.CancelFunc
		if len(batch) > 1 {
			runCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), defaultWakeupTimeout)
			defer cancel()
		}
		res, err := e.insertOne(runCtx, items[0].Args, items[0].Opts)
		return deliverSingleBatchOutcome(leader, groups[0], wakeupOutcome{res: res, err: err})
	}

	batchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultWakeupTimeout)
	defer cancel()
	batchRes, err := e.enqueuer.InsertMany(batchCtx, items)
	if err != nil {
		wrapped := wrapEnqueueErr(err)
		for _, grp := range groups {
			for _, w := range grp {
				if w != leader {
					w.done <- wakeupOutcome{err: wrapped}
				}
			}
		}
		return kerneljobs.InsertResult{}, wrapped
	}
	return deliverMultiBatchOutcomes(leader, groups, batchRes)
}

func (s *wakeupShard) takeBatch(leader *wakeupWaiter) []*wakeupWaiter {
	s.mu.Lock()
	defer s.mu.Unlock()
	if leader.handled {
		return nil
	}
	leader.handled = true
	batch := make([]*wakeupWaiter, 0, min(len(s.pending)+1, maxWakeupBatchSize))
	batch = append(batch, leader)
	i := 0
	for i < len(s.pending) && len(batch) < maxWakeupBatchSize {
		w := s.pending[i]
		s.pending[i] = nil
		i++
		if w == leader || w.canceled || w.handled {
			continue
		}
		w.handled = true
		batch = append(batch, w)
	}
	if i >= len(s.pending) {
		s.pending = nil
	} else {
		s.pending = s.pending[i:]
	}
	return batch
}

func deduplicateWakeupBatch(batch []*wakeupWaiter) ([]kerneljobs.BatchItem, [][]*wakeupWaiter) {
	items := make([]kerneljobs.BatchItem, 0, len(batch))
	groups := make([][]*wakeupWaiter, 0, len(batch))
	indexByKey := make(map[wakeupBatchKey]int, len(batch))
	for _, w := range batch {
		if idx, ok := indexByKey[w.key]; ok {
			groups[idx] = append(groups[idx], w)
			continue
		}
		indexByKey[w.key] = len(items)
		items = append(items, kerneljobs.BatchItem{Args: w.args, Opts: w.opts})
		groups = append(groups, []*wakeupWaiter{w})
	}
	return items, groups
}

func deliverSingleBatchOutcome(leader *wakeupWaiter, group []*wakeupWaiter, out wakeupOutcome) (kerneljobs.InsertResult, error) {
	for _, w := range group {
		if w != leader {
			w.done <- out
		}
	}
	return out.res, out.err
}

func deliverMultiBatchOutcomes(
	leader *wakeupWaiter,
	groups [][]*wakeupWaiter,
	batchRes kerneljobs.BatchResult,
) (kerneljobs.InsertResult, error) {
	var leaderOut wakeupOutcome
	for i, grp := range groups {
		var out wakeupOutcome
		if i < len(batchRes.Results) {
			out.res = batchRes.Results[i]
		} else {
			out.err = apperr.New(apperr.KindInternal, public.CodeWakeupEnqueueFailed, "wakeup batch insert result truncated")
		}
		for _, w := range grp {
			if w == leader {
				leaderOut = out
			} else {
				w.done <- out
			}
		}
	}
	return leaderOut.res, leaderOut.err
}

func wrapEnqueueErr(err error) error {
	return apperr.Wrap(err, apperr.KindInternal, public.CodeWakeupEnqueueFailed, "failed to enqueue session wakeup")
}

func dispatchContextErr(err error) error {
	if errors.Is(err, context.Canceled) {
		return apperr.Wrap(err, apperr.KindCanceled, public.CodeWakeupEnqueueFailed, "session wakeup dispatch canceled")
	}
	return apperr.Wrap(err, apperr.KindTimeout, public.CodeWakeupEnqueueFailed, "session wakeup dispatch timed out")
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
