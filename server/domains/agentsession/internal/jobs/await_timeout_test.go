package jobs

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
)

func TestAwaitTimeoutRetryWindow(t *testing.T) {
	t.Parallel()
	reg := kerneljobs.NewRegistry()
	RegisterAwaitTimeoutWorkers(reg, AwaitTimeoutWorkerOptions{Handler: func(context.Context, domain.AwaitTimeoutRequest) error { return nil }})
	for attempt := 1; attempt <= domain.DefaultAwaitTimeoutMaxAttempts; attempt++ {
		before := time.Now()
		next, ok := reg.NextRetry(AwaitTimeoutJobArgs{}, kerneljobs.ExecMeta{Attempt: attempt})
		if !ok || !next.After(before) || next.After(time.Now().Add(5*time.Second)) {
			t.Fatalf("attempt %d: retry in %v, registered=%t", attempt, next.Sub(before), ok)
		}
	}
}

func TestSchedulingCheckPreservesWaitIdentityAndDeadline(t *testing.T) {
	t.Parallel()
	timeoutAt := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	req := domain.AwaitTimeoutRequest{
		TenantID:   uuid.NewV7(),
		SessionID:  public.NewSessionID(),
		InstanceID: "ti-1",
		TimeoutAt:  timeoutAt,
	}
	for _, at := range []time.Time{timeoutAt.Add(-time.Hour), timeoutAt, timeoutAt.Add(5 * time.Second)} {
		rec := &jobstest.FakeEnqueuer{}
		enq := NewAwaitTimeoutEnqueuer(rec)
		if _, err := enq.EnqueueScheduledAt(t.Context(), req, at); err != nil {
			t.Fatal(err)
		}
		jobs := rec.Enqueued()
		if len(jobs) != 1 {
			t.Fatalf("expected one scheduled check, got %d", len(jobs))
		}
		args, ok := jobs[0].Args.(AwaitTimeoutJobArgs)
		if !ok || args.TenantID != req.TenantID.String() || args.SessionID != req.SessionID.String() ||
			args.InstanceID != req.InstanceID || !args.TimeoutAt.Equal(timeoutAt) || jobs[0].Opts == nil || !jobs[0].Opts.ScheduledAt.Equal(at) {
			t.Fatalf("check at %v: %+v", at, jobs[0])
		}
	}
}

func TestCompletionRelayJobPolicyAndEnqueuer(t *testing.T) {
	t.Parallel()

	policy := (CompletionRelayJobArgs{}).InsertPolicy()
	if policy.Queue != public.WakeupQueueName {
		t.Fatalf("Queue = %q, want %q", policy.Queue, public.WakeupQueueName)
	}
	if policy.Unique == nil || !policy.Unique.ByArgs || !policy.Unique.ByQueue || len(policy.Unique.ByState) != 5 {
		t.Fatalf("unexpected CompletionRelay Unique policy: %+v", policy.Unique)
	}

	rec := &jobstest.FakeEnqueuer{}
	enq := NewCompletionRelayEnqueuer(rec)
	req := domain.CompletionRelayRequest{
		TenantID:  uuid.NewV7(),
		SessionID: public.NewSessionID(),
	}
	for range 2 {
		if _, err := enq.EnqueueTx(t.Context(), nil, req); err != nil {
			t.Fatal(err)
		}
	}
	jobs := rec.Enqueued()
	if len(jobs) != 1 {
		t.Fatalf("expected one active relay, got %d", len(jobs))
	}
	args, ok := jobs[0].Args.(CompletionRelayJobArgs)
	if !ok || args.TenantID != req.TenantID.String() || args.SessionID != req.SessionID.String() {
		t.Fatalf("captured completion relay args = %+v", jobs[0].Args)
	}
}
