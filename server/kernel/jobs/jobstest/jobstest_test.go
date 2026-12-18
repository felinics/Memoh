package jobstest_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
)

type (
	parentJobArgs struct {
		ID string `json:"id"`
	}

	childJobArgs struct {
		ParentID string `json:"parent_id"`
	}

	flakyJobArgs struct {
		ID string `json:"id"`
	}

	snoozeJobArgs struct {
		ID string `json:"id"`
	}

	cancelJobArgs struct {
		ID string `json:"id"`
	}

	scanTargetArgs struct {
		ItemID int `json:"item_id"`
	}

	uniqueSubsetArgs struct {
		ScopeKey   string `json:"scope_key" river:"unique"`
		SequenceID int64  `json:"sequence_id" river:"unique"`
		Nonce      string `json:"nonce"`
	}

	customBackoffArgs struct {
		ID string `json:"id"`
	}
)

func (parentJobArgs) Kind() string     { return "test.parent" }
func (childJobArgs) Kind() string      { return "test.child" }
func (flakyJobArgs) Kind() string      { return "test.flaky" }
func (snoozeJobArgs) Kind() string     { return "test.snooze" }
func (cancelJobArgs) Kind() string     { return "test.cancel" }
func (scanTargetArgs) Kind() string    { return "test.scan_target" }
func (customBackoffArgs) Kind() string { return "test.custom_backoff" }

func (parentJobArgs) InsertPolicy() jobs.InsertOpts {
	return jobs.InsertOpts{Queue: "drain_q", MaxAttempts: 3}
}

func (childJobArgs) InsertPolicy() jobs.InsertOpts {
	return jobs.InsertOpts{Queue: "drain_q", MaxAttempts: 3}
}

func (flakyJobArgs) InsertPolicy() jobs.InsertOpts {
	return jobs.InsertOpts{Queue: "drain_q", MaxAttempts: 3}
}

func (snoozeJobArgs) InsertPolicy() jobs.InsertOpts {
	return jobs.InsertOpts{Queue: "drain_q", MaxAttempts: 2}
}

func (cancelJobArgs) InsertPolicy() jobs.InsertOpts {
	return jobs.InsertOpts{Queue: "drain_q", MaxAttempts: 5}
}

func (scanTargetArgs) InsertPolicy() jobs.InsertOpts {
	return jobs.InsertOpts{
		Queue:       "contract_exec",
		MaxAttempts: 3,
		Unique: &jobs.UniqueOpts{
			ByArgs:   true,
			ByPeriod: time.Hour,
			ByState:  jobs.SweeperCooldownUniqueStates(),
		},
	}
}

func (customBackoffArgs) InsertPolicy() jobs.InsertOpts {
	return jobs.InsertOpts{Queue: "drain_q", MaxAttempts: 3}
}

func TestFakeEnqueuerDedupAndReset(t *testing.T) {
	t.Parallel()

	enq := &jobstest.FakeEnqueuer{}
	res, err := enq.InsertMany(t.Context(), []jobs.BatchItem{
		{Args: parentJobArgs{ID: "a"}, Opts: &jobs.InsertOpts{Unique: &jobs.UniqueOpts{ByArgs: true}}},
		{Args: parentJobArgs{ID: "a"}, Opts: &jobs.InsertOpts{Unique: &jobs.UniqueOpts{ByArgs: true}}},
		{Args: parentJobArgs{ID: "b"}, Opts: &jobs.InsertOpts{Unique: &jobs.UniqueOpts{ByArgs: true}}},
	})
	if err != nil {
		t.Fatalf("InsertMany failed: %v", err)
	}
	if res.Inserted != 2 || res.Deduplicated != 1 || len(res.Results) != 3 || len(enq.Enqueued()) != 2 {
		t.Fatalf("unexpected dedup batch result: res=%+v enqueued=%d", res, len(enq.Enqueued()))
	}
	if res.Results[0].JobID <= 0 || res.Results[0].Deduplicated ||
		!res.Results[1].Deduplicated || res.Results[1].JobID != res.Results[0].JobID ||
		res.Results[2].Deduplicated || res.Results[2].JobID == res.Results[0].JobID {
		t.Fatalf("unexpected per-item InsertResults: %+v", res.Results)
	}

	enq.Reset()
	if len(enq.Enqueued()) != 0 {
		t.Fatalf("expected 0 items after Reset, got %d", len(enq.Enqueued()))
	}
	ir, err := enq.Insert(t.Context(), parentJobArgs{ID: "a"}, &jobs.InsertOpts{Unique: &jobs.UniqueOpts{ByArgs: true}})
	if err != nil || ir.Deduplicated || ir.JobID <= 0 {
		t.Fatalf("Insert after Reset = (%+v, %v)", ir, err)
	}
	dupRes, err := enq.Insert(t.Context(), parentJobArgs{ID: "a"}, &jobs.InsertOpts{Unique: &jobs.UniqueOpts{ByArgs: true}})
	if err != nil || !dupRes.Deduplicated || dupRes.JobID != ir.JobID {
		t.Fatalf("duplicate Insert = (%+v, %v), want Deduplicated=true JobID=%d", dupRes, err, ir.JobID)
	}
	if len(enq.Enqueued()) != 1 {
		t.Fatalf("expected 1 accepted item after dedup, got %d", len(enq.Enqueued()))
	}
}

func (uniqueSubsetArgs) Kind() string { return "test.unique_subset" }

func (uniqueSubsetArgs) InsertPolicy() jobs.InsertOpts {
	return jobs.InsertOpts{
		Queue:       "drain_q",
		MaxAttempts: 3,
		Unique:      &jobs.UniqueOpts{ByArgs: true, ByPeriod: time.Hour},
	}
}

func TestFakeEnqueuerRespectsRiverUniqueStructTags(t *testing.T) {
	t.Parallel()

	enq := &jobstest.FakeEnqueuer{}
	res, err := enq.InsertMany(t.Context(), []jobs.BatchItem{
		{Args: uniqueSubsetArgs{ScopeKey: "scope-a", SequenceID: 42, Nonce: "nonce-a"}},
		{Args: uniqueSubsetArgs{ScopeKey: "scope-a", SequenceID: 42, Nonce: "nonce-b"}},
		{Args: uniqueSubsetArgs{ScopeKey: "scope-a", SequenceID: 43, Nonce: "nonce-a"}},
	})
	if err != nil {
		t.Fatalf("InsertMany failed: %v", err)
	}
	if res.Inserted != 2 || res.Deduplicated != 1 || len(enq.Enqueued()) != 2 {
		t.Fatalf("expected river:unique subset dedup (inserted=2 dedup=1), got res=%+v len=%d", res, len(enq.Enqueued()))
	}
}

func TestFakeEnqueuerErrorsCallCountsAndConcurrency(t *testing.T) {
	t.Parallel()

	enq := &jobstest.FakeEnqueuer{}
	tx := dbtest.FakeTx()

	if res, err := enq.Insert(t.Context(), parentJobArgs{ID: "i1"}, nil); err != nil || res.JobID <= 0 {
		t.Fatalf("Insert: res=%+v err=%v", res, err)
	}
	if res, err := enq.InsertMany(t.Context(), []jobs.BatchItem{{Args: parentJobArgs{ID: "i2"}}}); err != nil || res.Inserted != 1 || len(res.Results) != 1 {
		t.Fatalf("InsertMany: res=%+v err=%v", res, err)
	}
	if res, err := enq.InsertTx(t.Context(), tx, parentJobArgs{ID: "t1"}, nil); err != nil || res.JobID <= 0 {
		t.Fatalf("InsertTx: res=%+v err=%v", res, err)
	}
	if res, err := enq.InsertManyTx(t.Context(), tx, []jobs.BatchItem{{Args: parentJobArgs{ID: "t2"}}}); err != nil || res.Inserted != 1 || len(res.Results) != 1 {
		t.Fatalf("InsertManyTx: res=%+v err=%v", res, err)
	}
	if enq.InsertCalls != 2 || enq.InsertTxCalls != 2 || len(enq.Enqueued()) != 4 {
		t.Fatalf("unexpected counts: insert=%d tx=%d len=%d", enq.InsertCalls, enq.InsertTxCalls, len(enq.Enqueued()))
	}

	txErr := errors.New("tx enqueue failed")
	enq.TxErr = txErr
	if _, err := enq.Insert(t.Context(), parentJobArgs{ID: "i3"}, nil); err != nil {
		t.Fatalf("Insert should succeed when only TxErr is set: %v", err)
	}
	if _, err := enq.InsertTx(t.Context(), tx, parentJobArgs{ID: "t3"}, nil); !errors.Is(err, txErr) {
		t.Fatalf("InsertTx err = %v, want %v", err, txErr)
	}
	if _, err := enq.InsertManyTx(t.Context(), tx, []jobs.BatchItem{{Args: parentJobArgs{ID: "t4"}}}); !errors.Is(err, txErr) {
		t.Fatalf("InsertManyTx err = %v, want %v", err, txErr)
	}
	if len(enq.Enqueued()) != 5 {
		t.Fatalf("failed tx calls must not append items: len=%d, want 5", len(enq.Enqueued()))
	}

	genErr := errors.New("queue unavailable")
	enq.Err = genErr
	if _, err := enq.Insert(t.Context(), parentJobArgs{ID: "i4"}, nil); !errors.Is(err, genErr) {
		t.Fatalf("Insert err = %v, want %v", err, genErr)
	}
	if _, err := enq.InsertMany(t.Context(), []jobs.BatchItem{{Args: parentJobArgs{ID: "i5"}}}); !errors.Is(err, genErr) {
		t.Fatalf("InsertMany err = %v, want %v", err, genErr)
	}
	if _, err := enq.InsertTx(t.Context(), tx, parentJobArgs{ID: "t5"}, nil); !errors.Is(err, txErr) {
		t.Fatalf("TxErr should override Err on InsertTx: err=%v, want %v", err, txErr)
	}
	enq.TxErr = nil
	if _, err := enq.InsertTx(t.Context(), tx, parentJobArgs{ID: "t6"}, nil); !errors.Is(err, genErr) {
		t.Fatalf("Err should fall back on InsertTx when TxErr is nil: err=%v, want %v", err, genErr)
	}

	enq.Err = nil
	enq.Reset()
	if enq.InsertCalls != 0 || enq.InsertTxCalls != 0 || len(enq.Enqueued()) != 0 {
		t.Fatalf("Reset did not clear state: insert=%d tx=%d len=%d", enq.InsertCalls, enq.InsertTxCalls, len(enq.Enqueued()))
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, _ = enq.Insert(t.Context(), parentJobArgs{ID: "c"}, nil)
			_, _ = enq.InsertTx(t.Context(), tx, parentJobArgs{ID: "ct"}, nil)
			_ = enq.Enqueued()
		})
	}
	wg.Wait()
	if enq.InsertCalls != 8 || enq.InsertTxCalls != 8 || len(enq.Enqueued()) != 16 {
		t.Fatalf("unexpected concurrent counts: insert=%d tx=%d len=%d", enq.InsertCalls, enq.InsertTxCalls, len(enq.Enqueued()))
	}
}

func TestDrainCascadingRetrySnoozeCancelNextRetryAndMaxSteps(t *testing.T) {
	t.Parallel()

	reg := jobs.NewRegistry()
	reg.DefineQueue("drain_q", 4)
	enq := jobstest.NewFakeEnqueuer(reg)

	var traceOrder []string
	jobs.RegisterTask(reg, jobs.TaskSpec[parentJobArgs]{
		Timeout:  30 * time.Second,
		Recovery: jobs.Recovery{Kind: jobs.RecoveryDisposable, Reason: "unit test parent job"},
		Handle: func(ctx context.Context, job jobs.Job[parentJobArgs]) error {
			traceOrder = append(traceOrder, "parent:"+job.Args.ID)
			_, err := enq.Insert(ctx, childJobArgs{ParentID: job.Args.ID}, nil)
			return err
		},
	})
	jobs.RegisterTask(reg, jobs.TaskSpec[childJobArgs]{
		Timeout:  30 * time.Second,
		Recovery: jobs.Recovery{Kind: jobs.RecoveryDisposable, Reason: "unit test child job"},
		Handle: func(_ context.Context, job jobs.Job[childJobArgs]) error {
			traceOrder = append(traceOrder, "child:"+job.Args.ParentID)
			return nil
		},
	})

	flakyAttempts := 0
	jobs.RegisterTask(reg, jobs.TaskSpec[flakyJobArgs]{
		Timeout:  30 * time.Second,
		Recovery: jobs.Recovery{Kind: jobs.RecoveryDisposable, Reason: "unit test flaky job"},
		Handle: func(_ context.Context, job jobs.Job[flakyJobArgs]) error {
			flakyAttempts++
			if job.Attempt < 2 {
				return errors.New("transient 503")
			}
			traceOrder = append(traceOrder, "flaky_ok:"+job.Args.ID)
			return nil
		},
	})

	snoozeCalls := 0
	var snoozeObservedAttempt int
	jobs.RegisterTask(reg, jobs.TaskSpec[snoozeJobArgs]{
		Timeout:  30 * time.Second,
		Recovery: jobs.Recovery{Kind: jobs.RecoveryDisposable, Reason: "unit test snooze job"},
		Handle: func(_ context.Context, job jobs.Job[snoozeJobArgs]) error {
			snoozeCalls++
			snoozeObservedAttempt = job.Attempt
			if snoozeCalls < 3 {
				return jobs.Snooze(5 * time.Second)
			}
			traceOrder = append(traceOrder, "snooze_done:"+job.Args.ID)
			return nil
		},
	})

	discardedID := ""
	jobs.RegisterTask(reg, jobs.TaskSpec[cancelJobArgs]{
		Timeout:  30 * time.Second,
		Recovery: jobs.Recovery{Kind: jobs.RecoveryOnDiscard},
		Handle: func(_ context.Context, _ jobs.Job[cancelJobArgs]) error {
			return jobs.Cancel(errors.New("deterministic 4xx"))
		},
		OnDiscard: func(_ context.Context, job jobs.Job[cancelJobArgs], _ error) error {
			discardedID = job.Args.ID
			return nil
		},
	})

	customRetryAt := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	var observedRetryScheduledAt time.Time
	var observedRetryErrCount int
	jobs.RegisterTask(reg, jobs.TaskSpec[customBackoffArgs]{
		Timeout:  30 * time.Second,
		Recovery: jobs.Recovery{Kind: jobs.RecoveryDisposable, Reason: "unit test custom backoff"},
		Handle: func(_ context.Context, job jobs.Job[customBackoffArgs]) error {
			if job.Attempt == 1 {
				return errors.New("retry me with custom backoff")
			}
			observedRetryScheduledAt = job.ScheduledAt
			observedRetryErrCount = len(job.Errors)
			return nil
		},
		NextRetry: func(job jobs.Job[customBackoffArgs]) time.Time {
			return customRetryAt.Add(time.Duration(job.Attempt) * time.Minute)
		},
	})

	_, _ = enq.Insert(t.Context(), parentJobArgs{ID: "p1"}, nil)
	_, _ = enq.Insert(t.Context(), flakyJobArgs{ID: "f1"}, nil)
	_, _ = enq.Insert(t.Context(), snoozeJobArgs{ID: "s1"}, nil)

	executed, err := jobstest.Drain(t.Context(), reg, enq, 50)
	if err != nil {
		t.Fatalf("Drain happy path failed: %v", err)
	}
	if executed != 7 {
		t.Fatalf("executed = %d, want 7", executed)
	}
	if flakyAttempts != 2 || snoozeObservedAttempt != 1 {
		t.Fatalf("flakyAttempts=%d snoozeObservedAttempt=%d, want 2 and 1", flakyAttempts, snoozeObservedAttempt)
	}
	wantOrder := []string{"parent:p1", "child:p1", "flaky_ok:f1", "snooze_done:s1"}
	if !slices.Equal(traceOrder, wantOrder) {
		t.Fatalf("traceOrder = %v, want %v", traceOrder, wantOrder)
	}

	// Custom NextRetry timestamp and attempt error history propagate to retry attempt 2.
	_, _ = enq.Insert(t.Context(), customBackoffArgs{ID: "cb1"}, nil)
	execBackoff, backoffErr := jobstest.Drain(t.Context(), reg, enq, 10)
	if backoffErr != nil || execBackoff != 2 {
		t.Fatalf("customBackoff drain: exec=%d err=%v", execBackoff, backoffErr)
	}
	wantBackoffAt := customRetryAt.Add(time.Minute)
	if !observedRetryScheduledAt.Equal(wantBackoffAt) || observedRetryErrCount != 1 {
		t.Fatalf("customBackoff retry state: scheduledAt=%v (want %v) errs=%d (want 1)",
			observedRetryScheduledAt, wantBackoffAt, observedRetryErrCount)
	}

	_, _ = enq.Insert(t.Context(), cancelJobArgs{ID: "c1"}, nil)
	execCancel, cancelErr := jobstest.Drain(t.Context(), reg, enq, 10)
	if execCancel != 1 || !jobs.IsCancel(cancelErr) || discardedID != "c1" {
		t.Fatalf("Cancel drain: exec=%d err=%v discardedID=%q", execCancel, cancelErr, discardedID)
	}

	snoozeCalls = -100
	_, _ = enq.Insert(t.Context(), snoozeJobArgs{ID: "inf"}, nil)
	execCap, capErr := jobstest.Drain(t.Context(), reg, enq, 3)
	if execCap != 3 || capErr == nil || !strings.Contains(capErr.Error(), "maxSteps") {
		t.Fatalf("maxSteps drain: exec=%d err=%v, want maxSteps error", execCap, capErr)
	}
}

func TestAssertFanoutContractAndAssertCleanupContract(t *testing.T) {
	t.Parallel()

	var fanoutItems []int
	jobstest.AssertFanoutContract(t, jobstest.FanoutContract[int, int, scanTargetArgs]{
		SeedItems: func(_ *testing.T, count int) {
			fanoutItems = make([]int, count)
			for i := range count {
				fanoutItems[i] = i + 1
			}
		},
		BuildSpec: func(enq jobs.Enqueuer, pageSize, maxEmit int) jobs.FanoutSpec[int, int, scanTargetArgs] {
			return jobs.FanoutSpec[int, int, scanTargetArgs]{
				ID:       "contract.fanout",
				Interval: time.Minute,
				Timeout:  30 * time.Second,
				PageSize: pageSize,
				MaxEmit:  maxEmit,
				Enqueuer: enq,
				ScanPage: func(_ context.Context, _ time.Time, cursor, limit int) ([]int, int, bool, error) {
					if cursor >= len(fanoutItems) {
						return nil, cursor, false, nil
					}
					end := min(cursor+limit, len(fanoutItems))
					return fanoutItems[cursor:end], end, end < len(fanoutItems), nil
				},
				BuildJob: func(item int) (scanTargetArgs, *jobs.InsertOpts) {
					return scanTargetArgs{ItemID: item}, &jobs.InsertOpts{
						Unique: &jobs.UniqueOpts{ByArgs: true},
					}
				},
			}
		},
	})

	var expiredCount int64
	jobstest.AssertCleanupContract(t, jobstest.CleanupContract{
		SeedExpired: func(_ *testing.T, count int) {
			expiredCount = int64(count)
		},
		CountRemaining: func(*testing.T) int64 {
			return expiredCount
		},
		BuildSpec: func(batchLimit, maxBatches int) jobs.CleanupSpec {
			return jobs.CleanupSpec{
				ID:         "contract.cleanup",
				Interval:   5 * time.Minute,
				Timeout:    45 * time.Second,
				BatchLimit: batchLimit,
				MaxBatches: maxBatches,
				DeleteBatch: func(_ context.Context, _ time.Time, limit int) (int64, error) {
					del := min(expiredCount, int64(limit))
					expiredCount -= del
					return del, nil
				},
			}
		},
	})
}
