package jobs_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	agentjobs "github.com/felinics/memoh/v2/server/domains/agentsession/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
)

type recoveringQueue struct{ jobstest.FakeEnqueuer }

type stalledWakeups struct {
	jobstest.FakeEnqueuer
	calls atomic.Int32
}

type alwaysRunningQueue struct {
	jobstest.FakeEnqueuer
	calls int
}

func (q *stalledWakeups) Insert(ctx context.Context, _ kerneljobs.JobArgs, _ *kerneljobs.InsertOpts) (kerneljobs.InsertResult, error) {
	if q.calls.Add(1) == 1 {
		time.Sleep(time.Millisecond)
		return kerneljobs.InsertResult{JobID: 1, State: kerneljobs.JobStateAvailable}, nil
	}
	<-ctx.Done()
	return kerneljobs.InsertResult{}, ctx.Err()
}

func (q *alwaysRunningQueue) Insert(_ context.Context, _ kerneljobs.JobArgs, _ *kerneljobs.InsertOpts) (kerneljobs.InsertResult, error) {
	q.calls++
	return kerneljobs.InsertResult{JobID: 42, State: kerneljobs.JobStateRunning, Deduplicated: true}, nil
}

func (q *recoveringQueue) Insert(ctx context.Context, args kerneljobs.JobArgs, opts *kerneljobs.InsertOpts) (kerneljobs.InsertResult, error) {
	res, err := q.FakeEnqueuer.Insert(ctx, args, opts)
	q.Err = nil
	return res, err
}

func TestHandoffRetriesOnlyTheSignal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		queue := &recoveringQueue{}
		queue.Err = errors.New("queue unavailable")
		wakes := agentjobs.NewWakeupEnqueuer(queue, public.DefaultWakeupMaxAttempts)
		req := domain.WakeupRequest{TenantID: uuid.NewV7(), SessionID: public.NewSessionID(), Reason: domain.WakeupReasonHandoff}
		if err := wakes.Dispatch(ctx, req); err != nil {
			t.Fatal(err)
		}
		want := agentjobs.WakeupJobArgs{TenantID: req.TenantID.String(), SessionID: req.SessionID.String(), Reason: req.Reason}
		if queue.InsertCalls != 2 || len(queue.Items) != 1 || queue.Items[0].Args != want {
			t.Fatalf("inserts=%d jobs=%v", queue.InsertCalls, queue.Items)
		}
	})
}

func TestWorkerDispatchKeepsDeadlineUnderContention(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		queue := &stalledWakeups{}
		wakes := agentjobs.NewWakeupEnqueuer(queue, public.DefaultWakeupMaxAttempts).WithoutBatching()
		req := domain.WakeupRequest{TenantID: uuid.NewV7(), SessionID: public.NewSessionID(), Reason: domain.WakeupReasonHandoff}
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		var wg sync.WaitGroup
		// The same key forces contention on one shard, including the
		// single-item deduplication path of a shared batch.
		var results [3]error
		for i := range results {
			wg.Go(func() { results[i] = wakes.Dispatch(ctx, req) })
			synctest.Wait()
		}
		wg.Wait()
		if results[0] != nil || !errors.Is(results[1], context.DeadlineExceeded) || !errors.Is(results[2], context.DeadlineExceeded) {
			t.Fatalf("dispatch results: %v", results)
		}
		if elapsed := time.Since(start); elapsed != time.Second {
			t.Fatalf("dispatch elapsed = %v, want original 1s deadline", elapsed)
		}
	})
}

func TestDispatchBoundsUnboundedContextOnPersistentRunningJob(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		queue := &alwaysRunningQueue{}
		wakes := agentjobs.NewWakeupEnqueuer(queue, public.DefaultWakeupMaxAttempts)
		req := domain.WakeupRequest{TenantID: uuid.NewV7(), SessionID: public.NewSessionID(), Reason: domain.WakeupReasonSteer}

		start := time.Now()
		err := wakes.Dispatch(t.Context(), req)
		elapsed := time.Since(start)
		ae, ok := errors.AsType[*apperr.Error](err)
		if !ok || ae.Kind != apperr.KindTimeout || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Dispatch(unbounded) = %v, want KindTimeout wrapping DeadlineExceeded", err)
		}
		if elapsed < 9*time.Second || elapsed > 11*time.Second || queue.calls < 2 {
			t.Fatalf("Dispatch elapsed=%v calls=%d, want bounded ~10s timeout", elapsed, queue.calls)
		}
	})
}

func TestDispatchRespectsCallerCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		queue := &alwaysRunningQueue{}
		wakes := agentjobs.NewWakeupEnqueuer(queue, public.DefaultWakeupMaxAttempts)
		req := domain.WakeupRequest{TenantID: uuid.NewV7(), SessionID: public.NewSessionID(), Reason: domain.WakeupReasonSteer}

		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			time.Sleep(25 * time.Millisecond)
			cancel()
		}()
		err := wakes.Dispatch(ctx, req)
		ae, ok := errors.AsType[*apperr.Error](err)
		if !ok || ae.Kind != apperr.KindCanceled || !errors.Is(err, context.Canceled) {
			t.Fatalf("Dispatch(canceled) = %v, want KindCanceled wrapping context.Canceled", err)
		}
	})
}
