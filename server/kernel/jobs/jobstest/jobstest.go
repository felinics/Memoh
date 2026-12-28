// Package jobstest provides deterministic in-memory jobs.Enqueuer fakes, FIFO job draining,
// live River idle helpers, and contract test assertions for fanout scanners and cleanups.
package jobstest

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

const (
	defaultContractPageSize   = 2
	defaultContractMaxEmit    = 5
	defaultContractBatchLimit = 3
	defaultContractMaxBatches = 2
)

var _ jobs.Enqueuer = (*FakeEnqueuer)(nil)

// Enqueued records a job captured by FakeEnqueuer.
type Enqueued struct {
	// ID is the synthetic job identifier assigned when the job was accepted.
	ID int64
	// Args holds the captured job arguments.
	Args jobs.JobArgs
	// Opts holds optional insertion overrides.
	Opts *jobs.InsertOpts
}

type uniqueArgField struct {
	key string
	val any
}

// FakeEnqueuer implements jobs.Enqueuer in memory with optional UniqueOpts deduplication tracking.
type FakeEnqueuer struct {
	mu          sync.Mutex
	seenUnique  map[string]int
	drainCursor int
	nextJobID   int64
	// Registry optionally binds a jobs.Registry reference for callers migrating from registry-backed defaults.
	Registry *jobs.Registry
	// Now optionally overrides the clock used for UniqueOpts.ByPeriod bucketing.
	Now func() time.Time
	// Items holds all accepted (non-deduplicated) jobs in enqueue order.
	Items []Enqueued
	// Err optionally injects an error returned by Insert/InsertMany (and by InsertTx/InsertManyTx when TxErr is nil).
	Err error
	// TxErr optionally injects an error returned by InsertTx and InsertManyTx (overrides Err for transactional calls).
	TxErr error
	// InsertCalls counts non-transactional Insert and InsertMany invocations.
	InsertCalls int
	// InsertTxCalls counts transactional InsertTx and InsertManyTx invocations.
	InsertTxCalls int
}

// FanoutContract supplies hooks to verify all mandatory fanout scanner invariants.
type FanoutContract[Cursor, Item any, TargetArgs jobs.JobArgs] struct {
	// BuildSpec constructs the FanoutSpec under test with the provided enqueuer, pageSize, and maxEmit.
	BuildSpec func(enq jobs.Enqueuer, pageSize, maxEmit int) jobs.FanoutSpec[Cursor, Item, TargetArgs]
	// SeedItems resets the backing dataset and seeds exactly count candidate items (0 tests empty-DB safety).
	SeedItems func(t *testing.T, count int)
	// PageSize optionally overrides the contract test page size (defaults to 2).
	PageSize int
	// MaxEmit optionally overrides the contract test budget cap (defaults to 5; must exceed PageSize).
	MaxEmit int
}

// CleanupContract supplies hooks to verify all mandatory periodic cleanup invariants.
type CleanupContract struct {
	// BuildSpec constructs the CleanupSpec under test with the provided batchLimit and maxBatches.
	BuildSpec func(batchLimit, maxBatches int) jobs.CleanupSpec
	// SeedExpired resets the backing dataset and seeds exactly count expired rows eligible for deletion.
	SeedExpired func(t *testing.T, count int)
	// CountRemaining returns how many eligible expired rows remain in the backing store.
	CountRemaining func(t *testing.T) int64
	// BatchLimit optionally overrides the contract test batch size (defaults to 3).
	BatchLimit int
	// MaxBatches optionally overrides the contract test max batches cap (defaults to 2).
	MaxBatches int
}

type drainEntry struct {
	id          int64
	item        Enqueued
	attempt     int
	maxAttempts int
	queue       string
	tags        []string
	createdAt   time.Time
	scheduledAt time.Time
	errors      []jobs.AttemptError
}

// NewFakeEnqueuer constructs a FakeEnqueuer optionally bound to reg for TaskSpec defaults.
func NewFakeEnqueuer(reg *jobs.Registry) *FakeEnqueuer {
	return &FakeEnqueuer{Registry: reg}
}

// Drain deterministically executes all enqueued jobs in q in FIFO order via reg's in-memory executors,
// including cascading jobs enqueued during Handle or OnDiscard, retrying transient failures up to
// MaxAttempts (honoring TaskSpec.NextRetry timestamps), re-queuing Snooze without consuming attempts,
// honoring OnDiscard on Cancel or exhaustion, and failing fast if maxSteps is exceeded.
func Drain(ctx context.Context, reg *jobs.Registry, q *FakeEnqueuer, maxSteps int) (int, error) {
	if err := validateDrainArgs(reg, q, maxSteps); err != nil {
		return 0, err
	}

	var (
		pending      []drainEntry
		terminalErrs []error
		executed     int
	)
	pending = appendPendingDrainEntries(pending, q)
	for len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return executed, fmt.Errorf("jobstest: Drain canceled: %w", err)
		}
		if executed >= maxSteps {
			return executed, fmt.Errorf("jobstest: Drain exceeded maxSteps (%d) with %d pending job(s)", maxSteps, len(pending))
		}
		entry := pending[0]
		pending = pending[1:]
		executed++

		runErr := runDrainStep(ctx, reg, &entry)
		pending = appendPendingDrainEntries(pending, q)
		pending, terminalErrs = handleDrainOutcome(reg, pending, terminalErrs, entry, runErr)
	}
	return executed, errors.Join(terminalErrs...)
}

// AssertFanoutContract runs subtests validating empty-DB safety, multi-page keyset pagination without
// head-of-line blocking, re-scan deduplication, and strict MaxEmit budget capping.
func AssertFanoutContract[Cursor, Item any, TargetArgs jobs.JobArgs](
	t *testing.T,
	contract FanoutContract[Cursor, Item, TargetArgs],
) {
	t.Helper()
	if contract.BuildSpec == nil || contract.SeedItems == nil {
		t.Fatal("jobstest: FanoutContract requires non-nil BuildSpec and SeedItems")
	}
	pageSize := contract.PageSize
	if pageSize <= 0 {
		pageSize = defaultContractPageSize
	}
	maxEmit := contract.MaxEmit
	if maxEmit <= pageSize {
		maxEmit = max(defaultContractMaxEmit, pageSize+2)
	}

	t.Run("empty_db_safety", func(t *testing.T) {
		assertFanoutEmptyDB(t, contract, pageSize, maxEmit)
	})
	t.Run("multi_page_pagination_and_deduplication", func(t *testing.T) {
		assertFanoutMultiPageAndDedup(t, contract, pageSize, maxEmit)
	})
	t.Run("max_emit_budget_cap", func(t *testing.T) {
		assertFanoutBudgetCap(t, contract, pageSize)
	})
}

// AssertCleanupContract runs subtests validating empty-DB safety, multi-batch convergence to zero,
// and strict adherence to the MaxBatches per-run cap.
func AssertCleanupContract(t *testing.T, contract CleanupContract) {
	t.Helper()
	if contract.BuildSpec == nil || contract.SeedExpired == nil || contract.CountRemaining == nil {
		t.Fatal("jobstest: CleanupContract requires non-nil BuildSpec, SeedExpired, and CountRemaining")
	}
	batchLimit := contract.BatchLimit
	if batchLimit <= 0 {
		batchLimit = defaultContractBatchLimit
	}
	maxBatches := contract.MaxBatches
	if maxBatches <= 0 {
		maxBatches = defaultContractMaxBatches
	}

	t.Run("empty_db_safety", func(t *testing.T) {
		assertCleanupEmptyDB(t, contract, batchLimit, maxBatches)
	})
	t.Run("multi_batch_convergence", func(t *testing.T) {
		assertCleanupConvergence(t, contract, batchLimit)
	})
	t.Run("max_batches_cap", func(t *testing.T) {
		assertCleanupMaxBatchesCap(t, contract, batchLimit, maxBatches)
	})
}

// Insert records a single job in memory outside a transaction, applying UniqueOpts deduplication when configured.
func (f *FakeEnqueuer) Insert(_ context.Context, args jobs.JobArgs, opts *jobs.InsertOpts) (jobs.InsertResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.InsertCalls++
	if f.Err != nil {
		return jobs.InsertResult{}, f.Err
	}
	if wantsPostpone(args, opts) {
		return jobs.InsertResult{}, errors.New("jobstest: postponing a duplicate requires single-job InsertTx")
	}
	return f.appendLocked(args, opts), nil
}

// InsertTx records args and opts in memory without touching PostgreSQL.
func (f *FakeEnqueuer) InsertTx(_ context.Context, _ db.WriteTx, args jobs.JobArgs, opts *jobs.InsertOpts) (jobs.InsertResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.InsertTxCalls++
	if err := f.txErrLocked(); err != nil {
		return jobs.InsertResult{}, err
	}
	if wantsPostpone(args, opts) {
		effective := f.resolveEffectiveOpts(args, opts)
		if effective.ScheduledAt.IsZero() || effective.Unique == nil || !effective.Unique.ByArgs || !effective.Unique.ByQueue {
			return jobs.InsertResult{}, errors.New("jobstest: postponing requires ScheduledAt and uniqueness by arguments and queue")
		}
	}
	return f.appendLocked(args, opts), nil
}

// InsertMany records a batch of items in memory and reports per-item and aggregate insert counts.
func (f *FakeEnqueuer) InsertMany(_ context.Context, items []jobs.BatchItem) (jobs.BatchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.InsertCalls++
	if f.Err != nil {
		return jobs.BatchResult{}, f.Err
	}
	return f.appendManyLocked(items)
}

// InsertManyTx records a batch of items in memory without touching PostgreSQL.
func (f *FakeEnqueuer) InsertManyTx(_ context.Context, _ db.WriteTx, items []jobs.BatchItem) (jobs.BatchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.InsertTxCalls++
	if err := f.txErrLocked(); err != nil {
		return jobs.BatchResult{}, err
	}
	return f.appendManyLocked(items)
}

// Enqueued returns a thread-safe snapshot of all accepted jobs in enqueue order.
func (f *FakeEnqueuer) Enqueued() []Enqueued {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.Items)
}

// Reset clears all captured jobs, call counters, deduplication keys, and Drain cursor state.
func (f *FakeEnqueuer) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Items = nil
	f.seenUnique = nil
	f.drainCursor = 0
	f.InsertCalls = 0
	f.InsertTxCalls = 0
}

func (f *FakeEnqueuer) txErrLocked() error {
	if f.TxErr != nil {
		return f.TxErr
	}
	return f.Err
}

func wantsPostpone(args jobs.JobArgs, opts *jobs.InsertOpts) bool {
	return (opts != nil && opts.PostponeScheduledDuplicate) || (args != nil && args.InsertPolicy().PostponeScheduledDuplicate)
}

func (f *FakeEnqueuer) appendManyLocked(items []jobs.BatchItem) (jobs.BatchResult, error) {
	for _, item := range items {
		if wantsPostpone(item.Args, item.Opts) {
			return jobs.BatchResult{}, errors.New("jobstest: postponing a duplicate requires single-job InsertTx")
		}
	}
	res := jobs.BatchResult{
		Results: make([]jobs.InsertResult, len(items)),
	}
	for i, item := range items {
		ir := f.appendLocked(item.Args, item.Opts)
		res.Results[i] = ir
		if ir.Deduplicated {
			res.Deduplicated++
		} else {
			res.Inserted++
		}
	}
	return res, nil
}

func (f *FakeEnqueuer) appendLocked(args jobs.JobArgs, opts *jobs.InsertOpts) jobs.InsertResult {
	effectiveOpts := f.resolveEffectiveOpts(args, opts)
	if key, isUnique := f.buildUniqueKey(args, effectiveOpts); isUnique {
		if f.seenUnique == nil {
			f.seenUnique = make(map[string]int)
		}
		if i, dup := f.seenUnique[key]; dup && i < len(f.Items) {
			return f.duplicateLocked(i, effectiveOpts)
		}
		f.seenUnique[key] = len(f.Items)
	}
	f.nextJobID++
	id := f.nextJobID
	f.Items = append(f.Items, Enqueued{ID: id, Args: args, Opts: opts})
	return jobs.InsertResult{JobID: id}
}

func (f *FakeEnqueuer) duplicateLocked(i int, opts *jobs.InsertOpts) jobs.InsertResult {
	item := &f.Items[i]
	if i >= f.drainCursor && opts.PostponeScheduledDuplicate {
		prior := f.resolveEffectiveOpts(item.Args, item.Opts)
		if !prior.ScheduledAt.IsZero() && prior.ScheduledAt.Before(opts.ScheduledAt) {
			prior.ScheduledAt = opts.ScheduledAt
			item.Opts = prior
		}
	}
	return jobs.InsertResult{JobID: item.ID, Deduplicated: true}
}

func (f *FakeEnqueuer) resolveEffectiveOpts(args jobs.JobArgs, opts *jobs.InsertOpts) *jobs.InsertOpts {
	if args == nil {
		return opts
	}
	out := args.InsertPolicy()
	out.Tags = slices.Clone(out.Tags)
	if opts == nil {
		return &out
	}
	if opts.Queue != "" {
		out.Queue = opts.Queue
	}
	if opts.Priority != 0 {
		out.Priority = opts.Priority
	}
	if opts.MaxAttempts > 0 {
		out.MaxAttempts = opts.MaxAttempts
	}
	if !opts.ScheduledAt.IsZero() {
		out.ScheduledAt = opts.ScheduledAt
	}
	out.PostponeScheduledDuplicate = out.PostponeScheduledDuplicate || opts.PostponeScheduledDuplicate
	if len(opts.Tags) > 0 {
		out.Tags = slices.Clone(opts.Tags)
	}
	if opts.Unique != nil {
		out.Unique = opts.Unique
	}
	return &out
}

func (f *FakeEnqueuer) buildUniqueKey(args jobs.JobArgs, opts *jobs.InsertOpts) (string, bool) {
	if args == nil || opts == nil || opts.Unique == nil {
		return "", false
	}
	u := opts.Unique
	if !u.ByArgs && !u.ByQueue && u.ByPeriod <= 0 && len(u.ByState) == 0 {
		return "", false
	}
	var sb strings.Builder
	sb.WriteString(args.Kind())
	if u.ByQueue {
		sb.WriteByte('|')
		sb.WriteString(opts.Queue)
	}
	if u.ByArgs {
		encoded := encodeUniqueArgs(args)
		sb.WriteByte('|')
		sb.Write(encoded)
	}
	if u.ByPeriod > 0 {
		ts := opts.ScheduledAt
		if ts.IsZero() {
			if f.Now != nil {
				ts = f.Now().UTC()
			} else {
				ts = time.Now().UTC()
			}
		}
		sb.WriteByte('|')
		sb.WriteString(strconv.FormatInt(ts.UTC().Truncate(u.ByPeriod).UnixNano(), 10))
	}
	return sb.String(), true
}

// encodeUniqueArgs mirrors River's UniqueOpts{ByArgs: true} subset hashing for flat and embedded
// struct fields tagged `river:"unique"`: when any such exported field is present, only those tagged
// fields (sorted by JSON key) are serialized into the dedup key; otherwise the full encoded job args
// are used.
func encodeUniqueArgs(args jobs.JobArgs) []byte {
	if fields := riverUniqueArgFields(args); len(fields) > 0 {
		return marshalUniqueArgFields(fields)
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		return []byte(fmt.Sprint(args))
	}
	return encoded
}

func riverUniqueArgFields(args jobs.JobArgs) []uniqueArgField {
	rv := reflect.ValueOf(args)
	for rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Struct {
		return nil
	}
	var fields []uniqueArgField
	collectRiverUniqueFields(rv, &fields)
	return fields
}

func marshalUniqueArgFields(fields []uniqueArgField) []byte {
	slices.SortFunc(fields, func(a, b uniqueArgField) int {
		return strings.Compare(a.key, b.key)
	})
	var sb strings.Builder
	sb.WriteByte('{')
	for i, f := range fields {
		if i > 0 {
			sb.WriteByte(',')
		}
		kBytes, err := json.Marshal(f.key)
		if err != nil {
			kBytes = []byte(strconv.Quote(f.key))
		}
		vBytes, err := json.Marshal(f.val)
		if err != nil {
			vBytes = []byte(fmt.Sprint(f.val))
		}
		sb.Write(kBytes)
		sb.WriteByte(':')
		sb.Write(vBytes)
	}
	sb.WriteByte('}')
	return []byte(sb.String())
}

func collectRiverUniqueFields(rv reflect.Value, out *[]uniqueArgField) {
	rt := rv.Type()
	for i := range rt.NumField() {
		sf := rt.Field(i)
		fv := rv.Field(i)
		if !sf.IsExported() {
			continue
		}
		if hasRiverUniqueTag(sf) {
			key, ok := jsonFieldName(sf)
			if ok {
				*out = append(*out, uniqueArgField{key: key, val: fv.Interface()})
			}
			continue
		}
		if sf.Anonymous && fv.Kind() == reflect.Struct {
			collectRiverUniqueFields(fv, out)
		}
	}
}

func hasRiverUniqueTag(sf reflect.StructField) bool {
	tag := sf.Tag.Get("river")
	if tag == "" {
		return false
	}
	for part := range strings.SplitSeq(tag, ",") {
		if strings.TrimSpace(part) == "unique" {
			return true
		}
	}
	return false
}

func jsonFieldName(sf reflect.StructField) (string, bool) {
	tag := sf.Tag.Get("json")
	if tag == "" {
		return sf.Name, true
	}
	if tag == "-" {
		return "", false
	}
	name, _, _ := strings.Cut(tag, ",")
	if name == "" {
		return sf.Name, true
	}
	return name, true
}

func (f *FakeEnqueuer) takePending() []Enqueued {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.drainCursor > len(f.Items) {
		f.drainCursor = len(f.Items)
	}
	if f.drainCursor >= len(f.Items) {
		return nil
	}
	batch := slices.Clone(f.Items[f.drainCursor:])
	f.drainCursor = len(f.Items)
	return batch
}

func (f *FakeEnqueuer) allocID() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextJobID++
	return f.nextJobID
}

func validateDrainArgs(reg *jobs.Registry, q *FakeEnqueuer, maxSteps int) error {
	if reg == nil {
		return errors.New("jobstest: Drain requires a non-nil registry")
	}
	if q == nil {
		return errors.New("jobstest: Drain requires a non-nil FakeEnqueuer")
	}
	if maxSteps <= 0 {
		return errors.New("jobstest: Drain maxSteps must be positive")
	}
	return nil
}

func appendPendingDrainEntries(pending []drainEntry, q *FakeEnqueuer) []drainEntry {
	for _, item := range q.takePending() {
		id := item.ID
		if id <= 0 {
			id = q.allocID()
		}
		pending = append(pending, buildDrainEntry(id, item))
	}
	return pending
}

func handleDrainOutcome(
	reg *jobs.Registry,
	pending []drainEntry,
	terminalErrs []error,
	entry drainEntry,
	runErr error,
) ([]drainEntry, []error) {
	if runErr == nil {
		return pending, terminalErrs
	}
	if jobs.IsSnooze(runErr) {
		return append(pending, entry), terminalErrs
	}
	entry.errors = append(entry.errors, jobs.AttemptError{
		At:      time.Now().UTC(),
		Attempt: entry.attempt,
		Error:   runErr.Error(),
	})
	if jobs.IsCancel(runErr) || entry.attempt >= entry.maxAttempts {
		return pending, append(terminalErrs, runErr)
	}
	if nextAt, ok := reg.NextRetry(entry.item.Args, jobs.ExecMeta{
		ID:          entry.id,
		Attempt:     entry.attempt,
		MaxAttempts: entry.maxAttempts,
		Queue:       entry.queue,
		CreatedAt:   entry.createdAt,
		ScheduledAt: entry.scheduledAt,
		Tags:        slices.Clone(entry.tags),
		Errors:      slices.Clone(entry.errors),
	}); ok && !nextAt.IsZero() {
		entry.scheduledAt = nextAt.UTC()
	}
	return append(pending, entry), terminalErrs
}

func buildDrainEntry(id int64, item Enqueued) drainEntry {
	var defaults jobs.InsertOpts
	if item.Args != nil {
		defaults = item.Args.InsertPolicy()
	}
	maxAttempts := defaults.MaxAttempts
	queue := defaults.Queue
	tags := slices.Clone(defaults.Tags)
	now := time.Now().UTC()
	schedAt := now
	if item.Opts != nil {
		if item.Opts.MaxAttempts > 0 {
			maxAttempts = item.Opts.MaxAttempts
		}
		if item.Opts.Queue != "" {
			queue = item.Opts.Queue
		}
		if len(item.Opts.Tags) > 0 {
			tags = slices.Clone(item.Opts.Tags)
		}
		if !item.Opts.ScheduledAt.IsZero() {
			schedAt = item.Opts.ScheduledAt.UTC()
		}
	}
	if maxAttempts <= 0 {
		maxAttempts = 1
	}
	return drainEntry{
		id:          id,
		item:        item,
		maxAttempts: maxAttempts,
		queue:       queue,
		tags:        tags,
		createdAt:   now,
		scheduledAt: schedAt,
	}
}

func runDrainStep(ctx context.Context, reg *jobs.Registry, entry *drainEntry) error {
	attemptedAt := time.Now().UTC()
	nextAttempt := entry.attempt + 1
	err := reg.Execute(ctx, entry.item.Args, jobs.ExecMeta{
		ID:          entry.id,
		Attempt:     nextAttempt,
		MaxAttempts: entry.maxAttempts,
		Queue:       entry.queue,
		CreatedAt:   entry.createdAt,
		ScheduledAt: entry.scheduledAt,
		AttemptedAt: &attemptedAt,
		Tags:        slices.Clone(entry.tags),
		Errors:      slices.Clone(entry.errors),
	})
	if !jobs.IsSnooze(err) {
		entry.attempt = nextAttempt
	}
	return err
}

func ensureContractQueue(reg *jobs.Registry, name string) {
	qName := strings.TrimSpace(name)
	if qName == "" {
		qName = jobs.QueueDefault
	}
	if _, exists := reg.Queues()[qName]; !exists {
		reg.DefineQueue(qName, 4)
	}
}

func registerContractFanout[Cursor, Item any, TargetArgs jobs.JobArgs](
	t *testing.T,
	contract FanoutContract[Cursor, Item, TargetArgs],
	pageSize, maxEmit int,
) (*jobs.Registry, *FakeEnqueuer, string, *int) {
	t.Helper()
	reg := jobs.NewRegistry()
	var zeroTarget TargetArgs
	ensureContractQueue(reg, zeroTarget.InsertPolicy().Queue)
	enq := NewFakeEnqueuer(reg)
	spec := contract.BuildSpec(enq, pageSize, maxEmit)
	ensureContractQueue(reg, spec.Queue)
	pageCalls := 0
	origScan := spec.ScanPage
	spec.ScanPage = func(ctx context.Context, now time.Time, cursor Cursor, limit int) ([]Item, Cursor, bool, error) {
		pageCalls++
		return origScan(ctx, now, cursor, limit)
	}
	jobs.RegisterTask(reg, jobs.TaskSpec[TargetArgs]{
		Timeout:  30 * time.Second,
		Recovery: jobs.Recovery{Kind: jobs.RecoverySweeper, ScannerID: spec.ID},
		Handle:   func(context.Context, jobs.Job[TargetArgs]) error { return nil },
	})
	jobs.RegisterFanoutScanner(reg, spec)
	if err := reg.Validate(0); err != nil {
		t.Fatalf("fanout contract Registry.Validate failed: %v", err)
	}
	return reg, enq, spec.ID, &pageCalls
}

func assertFanoutEmptyDB[Cursor, Item any, TargetArgs jobs.JobArgs](
	t *testing.T,
	contract FanoutContract[Cursor, Item, TargetArgs],
	pageSize, maxEmit int,
) {
	t.Helper()
	contract.SeedItems(t, 0)
	reg, enq, id, _ := registerContractFanout(t, contract, pageSize, maxEmit)
	if err := reg.RunPeriodic(t.Context(), id); err != nil {
		t.Fatalf("fanout empty-DB run failed: %v", err)
	}
	if got := len(enq.Enqueued()); got != 0 {
		t.Fatalf("fanout empty-DB emitted %d jobs, want 0", got)
	}
}

func assertFanoutMultiPageAndDedup[Cursor, Item any, TargetArgs jobs.JobArgs](
	t *testing.T,
	contract FanoutContract[Cursor, Item, TargetArgs],
	pageSize, maxEmit int,
) {
	t.Helper()
	total := pageSize*2 + 1
	budget := max(maxEmit, total+pageSize)
	contract.SeedItems(t, total)
	reg, enq, id, pageCalls := registerContractFanout(t, contract, pageSize, budget)

	if err := reg.RunPeriodic(t.Context(), id); err != nil {
		t.Fatalf("fanout multi-page run #1 failed: %v", err)
	}
	if *pageCalls < 3 {
		t.Fatalf("expected >= 3 ScanPage calls across %d items with pageSize=%d, got %d", total, pageSize, *pageCalls)
	}
	if got := len(enq.Enqueued()); got != total {
		t.Fatalf("fanout multi-page emitted %d jobs, want %d", got, total)
	}

	// Re-scanning the same dataset must deduplicate all already-emitted target jobs.
	if err := reg.RunPeriodic(t.Context(), id); err != nil {
		t.Fatalf("fanout dedup run #2 failed: %v", err)
	}
	if got := len(enq.Enqueued()); got != total {
		t.Fatalf("fanout dedup run #2 accepted duplicates: total=%d, want %d (ensure BuildJob or InsertPolicy configures UniqueOpts{ByArgs: true})", got, total)
	}
}

func assertFanoutBudgetCap[Cursor, Item any, TargetArgs jobs.JobArgs](
	t *testing.T,
	contract FanoutContract[Cursor, Item, TargetArgs],
	pageSize int,
) {
	t.Helper()
	capLimit := pageSize + 1
	seeded := capLimit + pageSize + 1
	contract.SeedItems(t, seeded)
	reg, enq, id, _ := registerContractFanout(t, contract, pageSize, capLimit)

	if err := reg.RunPeriodic(t.Context(), id); err != nil {
		t.Fatalf("fanout budget-cap run failed: %v", err)
	}
	if got := len(enq.Enqueued()); got != capLimit {
		t.Fatalf("fanout budget-cap emitted %d jobs from %d seeded items, want exact cap %d", got, seeded, capLimit)
	}
}

func registerContractCleanup(
	t *testing.T,
	contract CleanupContract,
	batchLimit, maxBatches int,
) (*jobs.Registry, string, *int) {
	t.Helper()
	reg := jobs.NewRegistry()
	spec := contract.BuildSpec(batchLimit, maxBatches)
	ensureContractQueue(reg, spec.Queue)
	calls := 0
	origDelete := spec.DeleteBatch
	spec.DeleteBatch = func(ctx context.Context, now time.Time, limit int) (int64, error) {
		calls++
		return origDelete(ctx, now, limit)
	}
	jobs.RegisterPeriodicCleanup(reg, spec)
	if err := reg.Validate(0); err != nil {
		t.Fatalf("cleanup contract Registry.Validate failed: %v", err)
	}
	return reg, spec.ID, &calls
}

func assertCleanupEmptyDB(t *testing.T, contract CleanupContract, batchLimit, maxBatches int) {
	t.Helper()
	contract.SeedExpired(t, 0)
	reg, id, calls := registerContractCleanup(t, contract, batchLimit, maxBatches)
	if err := reg.RunPeriodic(t.Context(), id); err != nil {
		t.Fatalf("cleanup empty-DB run failed: %v", err)
	}
	if *calls != 1 {
		t.Fatalf("cleanup empty-DB DeleteBatch calls = %d, want 1", *calls)
	}
	if rem := contract.CountRemaining(t); rem != 0 {
		t.Fatalf("cleanup empty-DB remaining = %d, want 0", rem)
	}
}

func assertCleanupConvergence(t *testing.T, contract CleanupContract, batchLimit int) {
	t.Helper()
	total := batchLimit*2 + 1
	contract.SeedExpired(t, total)
	reg, id, calls := registerContractCleanup(t, contract, batchLimit, 10)
	if err := reg.RunPeriodic(t.Context(), id); err != nil {
		t.Fatalf("cleanup convergence run failed: %v", err)
	}
	if *calls != 3 {
		t.Fatalf("cleanup convergence DeleteBatch calls = %d, want 3 for %d rows with batchLimit=%d", *calls, total, batchLimit)
	}
	if rem := contract.CountRemaining(t); rem != 0 {
		t.Fatalf("cleanup convergence remaining = %d, want 0", rem)
	}
}

func assertCleanupMaxBatchesCap(t *testing.T, contract CleanupContract, batchLimit, maxBatches int) {
	t.Helper()
	extra := batchLimit
	total := batchLimit*maxBatches + extra
	contract.SeedExpired(t, total)
	reg, id, calls := registerContractCleanup(t, contract, batchLimit, maxBatches)
	if err := reg.RunPeriodic(t.Context(), id); err != nil {
		t.Fatalf("cleanup max-batches run failed: %v", err)
	}
	if *calls != maxBatches {
		t.Fatalf("cleanup max-batches DeleteBatch calls = %d, want %d", *calls, maxBatches)
	}
	if rem := contract.CountRemaining(t); rem != int64(extra) {
		t.Fatalf("cleanup max-batches remaining = %d, want %d", rem, extra)
	}
}
