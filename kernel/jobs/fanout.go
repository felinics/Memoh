package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/riverqueue/river"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const (
	fanoutScanJobKind = "kernel.fanout_scan"

	metricFanoutScanned      = "jobs.fanout.scanned"
	metricFanoutEmitted      = "jobs.fanout.emitted"
	metricFanoutDeduplicated = "jobs.fanout.deduplicated"
	metricFanoutBudgetHit    = "jobs.fanout.budget_hit"
	metricUnitItem           = "{item}"
	metricUnitHit            = "{hit}"
	attrScannerID            = "scanner_id"

	fanoutMaxScanMultiplier = 10
	minFanoutMaxScanned     = 1000
)

// FanoutSpec configures a Type 3 state-driven periodic scanner that keyset-paginates
// candidate rows on the isolated scheduler queue and batch-emits single-item target jobs.
type FanoutSpec[Cursor, Item any, TargetArgs JobArgs] struct {
	// ID uniquely identifies this periodic scanner across the Registry.
	ID string
	// Interval sets the periodic cadence (and UniqueOpts.ByPeriod when Timeout < Interval).
	Interval time.Duration
	// Timeout bounds a single scanner execution (must be positive and < RescueStuckJobsAfter).
	Timeout time.Duration
	// PageSize bounds items fetched per ScanPage call (must be positive).
	PageSize int
	// MaxEmit caps total newly emitted target jobs in a single run (must be positive);
	// total scanned items are additionally capped at max(MaxEmit*10, 1000).
	MaxEmit int
	// RunOnStart controls whether an immediate run is scheduled on leader start (defaults to true when nil).
	RunOnStart *bool
	// Enqueuer is used to batch-emit target jobs via InsertMany.
	Enqueuer Enqueuer
	// Now optionally overrides the clock passed to ScanPage (defaults to time.Now().UTC).
	Now func() time.Time
	// ScanPage fetches one keyset-paginated slice of candidate items up to limit.
	ScanPage func(ctx context.Context, now time.Time, cursor Cursor, limit int) (items []Item, nextCursor Cursor, hasMore bool, err error)
	// BuildJob maps one scanned item into its target JobArgs and optional InsertOpts.
	BuildJob func(item Item) (TargetArgs, *InsertOpts)
}

type (
	fanoutScanJobArgs struct {
		ScannerID string `json:"scanner_id"`
	}

	fanoutDispatcherWorker struct {
		river.WorkerDefaults[fanoutScanJobArgs]
		reg *Registry
	}

	fanoutTotals struct {
		scanned      int64
		emitted      int64
		deduplicated int64
		budgetHit    bool
	}

	fanoutMetricsRecorder struct {
		mu              sync.Mutex
		mp              metric.MeterProvider
		initialized     bool
		scannedCounter  metric.Int64Counter
		emittedCounter  metric.Int64Counter
		dedupCounter    metric.Int64Counter
		budgetHitCountr metric.Int64Counter
	}
)

// RegisterFanoutScanner registers a Type 3 periodic fanout scanner on the scheduler queue with
// automatic deduplication (ByArgs + ByPeriod when Timeout < Interval, or active-state ByArgs uniqueness
// without ByPeriod when Timeout >= Interval), keyset pagination, MaxEmit budget capping,
// OTel fanout metrics, and startup validation that TargetArgs has a registered task worker.
func RegisterFanoutScanner[Cursor, Item any, TargetArgs JobArgs](
	reg *Registry,
	spec FanoutSpec[Cursor, Item, TargetArgs],
) {
	if reg == nil {
		return
	}
	id := strings.TrimSpace(spec.ID)
	var zeroTarget TargetArgs
	targetKind := strings.TrimSpace(zeroTarget.Kind())

	reg.mu.Lock()
	defer reg.mu.Unlock()

	if errs := validateFanoutRegistration(id, targetKind, spec); len(errs) > 0 {
		reg.registrationErrs = append(reg.registrationErrs, errs...)
	}
	if !reg.claimPeriodicIDLocked(id, QueueScheduler, spec.Timeout, targetKind) {
		return
	}
	reg.ensureFanoutDispatcherLocked()

	runFn := func(ctx context.Context) error {
		return executeFanoutScan(ctx, id, spec, reg.fanoutMetrics, reg.currentLogger())
	}
	reg.fanoutRunners[id] = periodicExecEntry{timeout: spec.Timeout, run: runFn}
	reg.periodicRunners[id] = runFn

	if spec.Interval <= 0 {
		return
	}
	runOnStart := true
	if spec.RunOnStart != nil {
		runOnStart = *spec.RunOnStart
	}
	period := spec.Interval
	timeout := spec.Timeout
	pj := river.NewPeriodicJob(
		river.PeriodicInterval(period),
		func() (river.JobArgs, *river.InsertOpts) {
			return fanoutScanJobArgs{ScannerID: id}, fanoutInsertOpts(timeout, period)
		},
		&river.PeriodicJobOpts{ID: id, RunOnStart: runOnStart},
	)
	reg.periodicJobs = append(reg.periodicJobs, pj)
}

func fanoutInsertOpts(timeout, period time.Duration) *river.InsertOpts {
	return &river.InsertOpts{
		Queue:       QueueScheduler,
		MaxAttempts: periodicMaxAttempts,
		UniqueOpts:  periodicUniqueOpts(timeout, period),
	}
}

func (fanoutScanJobArgs) Kind() string { return fanoutScanJobKind }

func (fanoutScanJobArgs) InsertPolicy() InsertOpts {
	return InsertOpts{Queue: QueueScheduler, MaxAttempts: periodicMaxAttempts}
}

func (w *fanoutDispatcherWorker) Timeout(job *river.Job[fanoutScanJobArgs]) time.Duration {
	if job == nil || w.reg == nil {
		return 0
	}
	w.reg.mu.RLock()
	entry := w.reg.fanoutRunners[job.Args.ScannerID]
	w.reg.mu.RUnlock()
	return entry.timeout
}

func (w *fanoutDispatcherWorker) Work(ctx context.Context, job *river.Job[fanoutScanJobArgs]) error {
	w.reg.mu.RLock()
	entry, ok := w.reg.fanoutRunners[job.Args.ScannerID]
	w.reg.mu.RUnlock()
	if !ok {
		return Cancel(fmt.Errorf("jobs: unknown fanout scanner %q", job.Args.ScannerID))
	}
	return entry.run(ctx)
}

func (r *Registry) ensureFanoutDispatcherLocked() {
	if r.fanoutWired {
		return
	}
	r.fanoutWired = true
	if !r.kindSet[fanoutScanJobKind] {
		r.kindSet[fanoutScanJobKind] = true
		r.kinds = append(r.kinds, fanoutScanJobKind)
	}
	w := &fanoutDispatcherWorker{reg: r}
	if err := river.AddWorkerSafely(r.workers, w); err != nil {
		r.registrationErrs = append(r.registrationErrs, fmt.Errorf("jobs: wire fanout dispatcher: %w", err))
		return
	}
	r.executors[fanoutScanJobKind] = func(ctx context.Context, args JobArgs, _ ExecMeta) error {
		typed, err := coerceJobArgs[fanoutScanJobArgs](args)
		if err != nil {
			return err
		}
		return r.RunPeriodic(ctx, typed.ScannerID)
	}
}

func validateFanoutRegistration[Cursor, Item any, TargetArgs JobArgs](
	id, targetKind string,
	spec FanoutSpec[Cursor, Item, TargetArgs],
) []error {
	var errs []error
	if targetKind == "" {
		errs = append(errs, fmt.Errorf("jobs: fanout scanner %q target Kind must not be empty", id))
	}
	if spec.Interval <= 0 {
		errs = append(errs, fmt.Errorf("jobs: fanout scanner %q Interval must be > 0", id))
	}
	if spec.PageSize <= 0 {
		errs = append(errs, fmt.Errorf("jobs: fanout scanner %q PageSize must be > 0", id))
	}
	if spec.MaxEmit <= 0 {
		errs = append(errs, fmt.Errorf("jobs: fanout scanner %q MaxEmit must be > 0", id))
	}
	if spec.Enqueuer == nil {
		errs = append(errs, fmt.Errorf("jobs: fanout scanner %q must provide a non-nil Enqueuer", id))
	}
	if spec.ScanPage == nil {
		errs = append(errs, fmt.Errorf("jobs: fanout scanner %q must provide a non-nil ScanPage", id))
	}
	if spec.BuildJob == nil {
		errs = append(errs, fmt.Errorf("jobs: fanout scanner %q must provide a non-nil BuildJob", id))
	}
	return errs
}

func executeFanoutScan[Cursor, Item any, TargetArgs JobArgs](
	ctx context.Context,
	id string,
	spec FanoutSpec[Cursor, Item, TargetArgs],
	metrics *fanoutMetricsRecorder,
	logger *slog.Logger,
) error {
	now := resolveClock(spec.Now)
	maxScanned := max(spec.MaxEmit*fanoutMaxScanMultiplier, minFanoutMaxScanned)
	var (
		cursor Cursor
		totals fanoutTotals
	)

	for {
		if err := ctx.Err(); err != nil {
			totals.budgetHit = true
			metrics.record(ctx, id, totals.scanned, totals.emitted, totals.deduplicated, totals.budgetHit)
			logFanoutBudgetHit(ctx, logger, id, spec.MaxEmit, maxScanned, totals)
			return fmt.Errorf("jobs: fanout scanner %q stopped: %w", id, err)
		}
		remainingEmit := spec.MaxEmit - int(totals.emitted)
		remainingScan := maxScanned - int(totals.scanned)
		if remainingEmit <= 0 || remainingScan <= 0 {
			totals.budgetHit = true
			break
		}
		nextCursor, cont, err := executeFanoutPage(ctx, id, now, cursor, min(remainingEmit, remainingScan), maxScanned, spec, &totals)
		if err != nil {
			metrics.record(ctx, id, totals.scanned, totals.emitted, totals.deduplicated, totals.budgetHit)
			return err
		}
		if !cont {
			break
		}
		cursor = nextCursor
	}
	metrics.record(ctx, id, totals.scanned, totals.emitted, totals.deduplicated, totals.budgetHit)
	if totals.budgetHit {
		logFanoutBudgetHit(ctx, logger, id, spec.MaxEmit, maxScanned, totals)
	}
	return nil
}

func logFanoutBudgetHit(ctx context.Context, logger *slog.Logger, id string, maxEmit, maxScanned int, totals fanoutTotals) {
	if logger == nil {
		return
	}
	logger.WarnContext(context.WithoutCancel(ctx), "jobs_fanout_budget_hit",
		slog.String("scanner_id", id),
		slog.Int64("scanned", totals.scanned),
		slog.Int64("emitted", totals.emitted),
		slog.Int64("deduplicated", totals.deduplicated),
		slog.Int("max_emit", maxEmit),
		slog.Int("max_scanned", maxScanned),
	)
}

func executeFanoutPage[Cursor, Item any, TargetArgs JobArgs](
	ctx context.Context,
	id string,
	now time.Time,
	cursor Cursor,
	remainingBudget, maxScanned int,
	spec FanoutSpec[Cursor, Item, TargetArgs],
	totals *fanoutTotals,
) (Cursor, bool, error) {
	items, nextCursor, hasMore, err := spec.ScanPage(ctx, now, cursor, min(spec.PageSize, remainingBudget))
	if err != nil {
		return cursor, false, fmt.Errorf("jobs: fanout scanner %q scan: %w", id, err)
	}
	if len(items) == 0 {
		return nextCursor, false, nil
	}
	if len(items) > remainingBudget {
		items = items[:remainingBudget]
		hasMore = true
	}
	res, err := emitFanoutBatch(ctx, id, items, spec.BuildJob, spec.Enqueuer)
	if err != nil {
		return cursor, false, err
	}
	totals.scanned += int64(len(items))
	totals.emitted += int64(res.Inserted)
	totals.deduplicated += int64(res.Deduplicated)
	if int(totals.emitted) >= spec.MaxEmit || int(totals.scanned) >= maxScanned {
		totals.budgetHit = hasMore
		return nextCursor, false, nil
	}
	return nextCursor, hasMore, nil
}

func emitFanoutBatch[Item any, TargetArgs JobArgs](
	ctx context.Context,
	id string,
	items []Item,
	buildJob func(Item) (TargetArgs, *InsertOpts),
	enqueuer Enqueuer,
) (BatchResult, error) {
	batch := make([]BatchItem, len(items))
	for i, item := range items {
		args, opts := buildJob(item)
		batch[i] = BatchItem{Args: args, Opts: opts}
	}
	res, err := enqueuer.InsertMany(ctx, batch)
	if err != nil {
		return BatchResult{}, fmt.Errorf("jobs: fanout scanner %q emit: %w", id, err)
	}
	return res, nil
}

func newFanoutMetricsRecorder() *fanoutMetricsRecorder {
	return &fanoutMetricsRecorder{}
}

func (f *fanoutMetricsRecorder) setMeterProvider(mp metric.MeterProvider) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mp = mp
	f.initialized = false
}

func (f *fanoutMetricsRecorder) record(
	ctx context.Context,
	scannerID string,
	scanned, emitted, deduplicated int64,
	budgetHit bool,
) {
	if f == nil || ctx == nil {
		return
	}
	scannedC, emittedC, dedupC, budgetC := f.instruments()
	opt := metric.WithAttributes(attribute.String(attrScannerID, scannerID))
	if scannedC != nil && scanned > 0 {
		scannedC.Add(ctx, scanned, opt)
	}
	if emittedC != nil && emitted > 0 {
		emittedC.Add(ctx, emitted, opt)
	}
	if dedupC != nil && deduplicated > 0 {
		dedupC.Add(ctx, deduplicated, opt)
	}
	if budgetC != nil && budgetHit {
		budgetC.Add(ctx, 1, opt)
	}
}

func (f *fanoutMetricsRecorder) instruments() (
	metric.Int64Counter,
	metric.Int64Counter,
	metric.Int64Counter,
	metric.Int64Counter,
) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.initialized {
		f.initLocked()
	}
	return f.scannedCounter, f.emittedCounter, f.dedupCounter, f.budgetHitCountr
}

func (f *fanoutMetricsRecorder) initLocked() {
	mp := f.mp
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	meter := mp.Meter(jobsInstrumentationName)
	var err error
	if f.scannedCounter, err = meter.Int64Counter(
		metricFanoutScanned,
		metric.WithUnit(metricUnitItem),
		metric.WithDescription("Count of candidate items scanned by periodic fanout scanners."),
	); err != nil {
		otel.Handle(fmt.Errorf("jobs: create fanout scanned counter: %w", err))
	}
	if f.emittedCounter, err = meter.Int64Counter(
		metricFanoutEmitted,
		metric.WithUnit(metricUnitItem),
		metric.WithDescription("Count of target jobs newly emitted by periodic fanout scanners."),
	); err != nil {
		otel.Handle(fmt.Errorf("jobs: create fanout emitted counter: %w", err))
	}
	if f.dedupCounter, err = meter.Int64Counter(
		metricFanoutDeduplicated,
		metric.WithUnit(metricUnitItem),
		metric.WithDescription("Count of duplicate target jobs skipped by periodic fanout scanners."),
	); err != nil {
		otel.Handle(fmt.Errorf("jobs: create fanout deduplicated counter: %w", err))
	}
	if f.budgetHitCountr, err = meter.Int64Counter(
		metricFanoutBudgetHit,
		metric.WithUnit(metricUnitHit),
		metric.WithDescription("Count of fanout scanner runs that hit MaxEmit or execution deadline budget."),
	); err != nil {
		otel.Handle(fmt.Errorf("jobs: create fanout budget_hit counter: %w", err))
	}
	f.initialized = true
}
