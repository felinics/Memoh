package jobs_test

import (
	"context"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	agentjobs "github.com/felinics/memoh/v2/server/domains/agentsession/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
)

type gatedBatchQueue struct {
	jobstest.FakeEnqueuer
	gateInserts   atomic.Bool
	entered       chan struct{}
	release       chan struct{}
	inFlightNow   atomic.Int64
	maxInFlight   atomic.Int64
	insertManyCnt atomic.Int64
	maxBatchSeen  atomic.Int64
	mu            sync.Mutex
	seenDupInCall bool
	nextID        int64
}

func (q *gatedBatchQueue) Insert(ctx context.Context, args kerneljobs.JobArgs, opts *kerneljobs.InsertOpts) (kerneljobs.InsertResult, error) {
	cur := q.inFlightNow.Add(1)
	defer q.inFlightNow.Add(-1)
	for {
		prev := q.maxInFlight.Load()
		if cur <= prev || q.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	if q.gateInserts.Load() {
		select {
		case q.entered <- struct{}{}:
		default:
		}
		<-q.release
	}
	return q.FakeEnqueuer.Insert(ctx, args, opts)
}

func (q *gatedBatchQueue) InsertMany(_ context.Context, items []kerneljobs.BatchItem) (kerneljobs.BatchResult, error) {
	q.insertManyCnt.Add(1)
	if n := int64(len(items)); n > q.maxBatchSeen.Load() {
		q.maxBatchSeen.Store(n)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	seen := make(map[string]struct{}, len(items))
	results := make([]kerneljobs.InsertResult, len(items))
	for i, it := range items {
		wa, _ := it.Args.(agentjobs.WakeupJobArgs)
		k := wa.TenantID + ":" + wa.SessionID
		if _, dup := seen[k]; dup {
			q.seenDupInCall = true
		}
		seen[k] = struct{}{}
		q.nextID++
		results[i] = kerneljobs.InsertResult{JobID: q.nextID, State: kerneljobs.JobStateAvailable}
	}
	return kerneljobs.BatchResult{Inserted: len(items), Results: results}, nil
}

func TestWakeupEnqueuerConcurrentBatchingAndDedup(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		q := &gatedBatchQueue{
			entered: make(chan struct{}, 64),
			release: make(chan struct{}),
		}
		q.gateInserts.Store(true)
		enq := agentjobs.NewWakeupEnqueuer(q, public.DefaultWakeupMaxAttempts)
		tenant := uuid.NewV7()

		// Spawn 64 concurrent callers across 32 unique sessions (each duplicated twice) so every
		// shard receives both in-flight contention and duplicate (tenant_id, session_id) coalescing.
		const uniqueSessions = 32
		const totalCallers = uniqueSessions * 2
		sessions := make([]public.SessionID, uniqueSessions)
		for i := range sessions {
			sessions[i] = public.NewSessionID()
		}
		results := make([]kerneljobs.InsertResult, totalCallers)
		errs := make([]error, totalCallers)
		var wg sync.WaitGroup
		for i := range totalCallers {
			wg.Go(func() {
				results[i], errs[i] = enq.Enqueue(t.Context(), domain.WakeupRequest{
					TenantID: tenant, SessionID: sessions[i%uniqueSessions], Reason: domain.WakeupReasonSteer,
				})
			})
		}
		synctest.Wait()
		q.gateInserts.Store(false)
		close(q.release)
		wg.Wait()
		for i := range totalCallers {
			if errs[i] != nil {
				t.Fatalf("caller %d err = %v", i, errs[i])
			}
			if results[i].JobID <= 0 {
				t.Fatalf("caller %d JobID = %d, want > 0", i, results[i].JobID)
			}
		}
		if q.seenDupInCall {
			t.Fatal("InsertMany received duplicate (tenant_id, session_id) in one batch")
		}
		if q.maxInFlight.Load() < 2 {
			t.Fatalf("maxInFlight = %d, want >= 2 across shards", q.maxInFlight.Load())
		}
		if q.insertManyCnt.Load() == 0 || q.maxBatchSeen.Load() < 2 {
			t.Fatalf("insertManyCnt=%d maxBatchSeen=%d, want batched InsertMany calls", q.insertManyCnt.Load(), q.maxBatchSeen.Load())
		}
	})
}

func TestWakeupJobArgsPolicyAndUniqueTags(t *testing.T) {
	args := agentjobs.WakeupJobArgs{
		TenantID:  "01960000-0000-7000-8000-000000000001",
		SessionID: public.NewSessionID().String(),
		Reason:    domain.WakeupReasonSteer,
	}

	if args.Kind() != public.WakeupJobKind {
		t.Fatalf("Kind() = %q, want %q", args.Kind(), public.WakeupJobKind)
	}
	tenantScope, userScope := args.LogScope()
	if tenantScope != args.TenantID || userScope != "" {
		t.Fatalf("LogScope() = (%q, %q), want (%q, '')", tenantScope, userScope, args.TenantID)
	}

	pol := args.InsertPolicy()
	if pol.Queue != public.WakeupQueueName {
		t.Fatalf("Queue = %q, want %q", pol.Queue, public.WakeupQueueName)
	}
	if pol.Unique == nil || !pol.Unique.ByArgs || !pol.Unique.ByQueue {
		t.Fatalf("expected ByArgs + ByQueue uniqueness, got %+v", pol.Unique)
	}
	// River requires available, scheduled, pending, and running in UniqueOpts.ByState
	// (retryable is included so retrying wakeups coalesce cleanly).
	wantStates := []kerneljobs.JobState{
		kerneljobs.JobStateAvailable,
		kerneljobs.JobStateScheduled,
		kerneljobs.JobStatePending,
		kerneljobs.JobStateRetryable,
		kerneljobs.JobStateRunning,
	}
	if !slices.Equal(pol.Unique.ByState, wantStates) {
		t.Fatalf("UniqueOpts.ByState = %v, want %v", pol.Unique.ByState, wantStates)
	}

	// Verify river:"unique" tags cover TenantID and SessionID only (Reason excluded for cross-reason coalescing).
	typ := reflect.TypeFor[agentjobs.WakeupJobArgs]()
	for _, tc := range []struct {
		field      string
		wantUnique string
	}{
		{field: "TenantID", wantUnique: "unique"},
		{field: "SessionID", wantUnique: "unique"},
		{field: "Reason", wantUnique: ""},
	} {
		sf, ok := typ.FieldByName(tc.field)
		if !ok {
			t.Fatalf("missing field %s on WakeupJobArgs", tc.field)
		}
		if got := sf.Tag.Get("river"); got != tc.wantUnique {
			t.Fatalf("field %s river tag = %q, want %q", tc.field, got, tc.wantUnique)
		}
	}
}
