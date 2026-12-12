package jobs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

const (
	periodicTickerJobKind = "kernel.periodic_ticker"
	periodicMaxAttempts   = 3

	cronFieldCount = 5
	cronMaxYears   = 4
)

// TickerSpec configures a controlled periodic ticker on the isolated scheduler queue
// (for CAS dynamic schedule polling or fixed daily UTC summaries).
type TickerSpec struct {
	// ID uniquely identifies this periodic ticker across the Registry.
	ID string
	// Interval sets a fixed periodic cadence (and serves as UniqueOpts.ByPeriod when Schedule/Next are also set).
	Interval time.Duration
	// Schedule optionally configures a 5-field UTC cron expression (e.g. "0 8 * * *" for daily 08:00 UTC).
	Schedule string
	// Next optionally supplies a custom next-run calculator when Interval and Schedule are insufficient.
	Next func(time.Time) time.Time
	// Timeout bounds a single ticker execution (must be positive and < RescueStuckJobsAfter).
	Timeout time.Duration
	// RunOnStart controls whether an immediate run is scheduled on leader start.
	RunOnStart bool
	// Now optionally overrides the clock passed to Run (defaults to time.Now().UTC).
	Now func() time.Time
	// Run executes one periodic tick at now.
	Run func(ctx context.Context, now time.Time) error
}

type (
	periodicTickerJobArgs struct {
		TickerID string `json:"ticker_id"`
	}

	tickerDispatcherWorker struct {
		river.WorkerDefaults[periodicTickerJobArgs]
		reg *Registry
	}

	funcSchedule struct {
		next func(time.Time) time.Time
	}

	cronSchedule struct {
		minutes  [60]bool
		hours    [24]bool
		dom      [32]bool
		months   [13]bool
		dow      [7]bool
		domWild  bool
		dowWild  bool
		rawInput string
	}
)

// RegisterPeriodicTicker registers a controlled periodic ticker on the scheduler queue with
// bounded Timeout, unique ID enforcement, and deduplication (ByArgs + ByPeriod when Timeout < Interval
// or Schedule/Next is set; active-state ByArgs uniqueness without ByPeriod when an Interval ticker has Timeout >= Interval).
func RegisterPeriodicTicker(reg *Registry, spec TickerSpec) {
	if reg == nil {
		return
	}
	id := strings.TrimSpace(spec.ID)

	reg.mu.Lock()
	defer reg.mu.Unlock()

	sched, uniqueOpts, errs := resolveTickerSchedule(id, spec)
	if len(errs) > 0 {
		reg.registrationErrs = append(reg.registrationErrs, errs...)
	}
	if spec.Run == nil {
		reg.registrationErrs = append(reg.registrationErrs, fmt.Errorf("jobs: periodic ticker %q must provide a non-nil Run", id))
	}
	if !reg.claimPeriodicIDLocked(id, QueueScheduler, spec.Timeout, "") {
		return
	}
	reg.ensureTickerDispatcherLocked()

	runFn := func(ctx context.Context) error {
		return executePeriodicTicker(ctx, id, spec)
	}
	reg.tickerRunners[id] = periodicExecEntry{timeout: spec.Timeout, run: runFn}
	reg.periodicRunners[id] = runFn

	if sched == nil {
		return
	}
	pj := river.NewPeriodicJob(
		sched,
		func() (river.JobArgs, *river.InsertOpts) {
			return periodicTickerJobArgs{TickerID: id}, &river.InsertOpts{
				Queue:       QueueScheduler,
				MaxAttempts: periodicMaxAttempts,
				UniqueOpts:  cloneRiverUniqueOpts(uniqueOpts),
			}
		},
		&river.PeriodicJobOpts{ID: id, RunOnStart: spec.RunOnStart},
	)
	reg.periodicJobs = append(reg.periodicJobs, pj)
}

func (periodicTickerJobArgs) Kind() string { return periodicTickerJobKind }

func (periodicTickerJobArgs) InsertPolicy() InsertOpts {
	return InsertOpts{Queue: QueueScheduler, MaxAttempts: periodicMaxAttempts}
}

func (w *tickerDispatcherWorker) Timeout(job *river.Job[periodicTickerJobArgs]) time.Duration {
	if job == nil || w.reg == nil {
		return 0
	}
	w.reg.mu.RLock()
	entry := w.reg.tickerRunners[job.Args.TickerID]
	w.reg.mu.RUnlock()
	return entry.timeout
}

func (w *tickerDispatcherWorker) Work(ctx context.Context, job *river.Job[periodicTickerJobArgs]) error {
	w.reg.mu.RLock()
	entry, ok := w.reg.tickerRunners[job.Args.TickerID]
	w.reg.mu.RUnlock()
	if !ok {
		return Cancel(fmt.Errorf("jobs: unknown periodic ticker %q", job.Args.TickerID))
	}
	return entry.run(ctx)
}

func (r *Registry) claimPeriodicIDLocked(id, queue string, timeout time.Duration, targetKind string) bool {
	r.periodicRecords = append(r.periodicRecords, periodicRecord{
		id:         id,
		queue:      queue,
		timeout:    timeout,
		targetKind: targetKind,
	})
	if id == "" {
		r.registrationErrs = append(r.registrationErrs, errors.New("jobs: periodic job ID must not be empty"))
		return false
	}
	if r.periodicIDSet[id] {
		r.registrationErrs = append(r.registrationErrs, fmt.Errorf("jobs: duplicate periodic job ID %q", id))
		return false
	}
	r.periodicIDSet[id] = true
	return true
}

func (r *Registry) ensureTickerDispatcherLocked() {
	if r.tickerWired {
		return
	}
	r.tickerWired = true
	if !r.kindSet[periodicTickerJobKind] {
		r.kindSet[periodicTickerJobKind] = true
		r.kinds = append(r.kinds, periodicTickerJobKind)
	}
	w := &tickerDispatcherWorker{reg: r}
	if err := river.AddWorkerSafely(r.workers, w); err != nil {
		r.registrationErrs = append(r.registrationErrs, fmt.Errorf("jobs: wire ticker dispatcher: %w", err))
		return
	}
	r.executors[periodicTickerJobKind] = func(ctx context.Context, args JobArgs, _ ExecMeta) error {
		typed, err := coerceJobArgs[periodicTickerJobArgs](args)
		if err != nil {
			return err
		}
		return r.RunPeriodic(ctx, typed.TickerID)
	}
}

func resolveTickerSchedule(id string, spec TickerSpec) (river.PeriodicSchedule, river.UniqueOpts, []error) {
	trimmedCron := strings.TrimSpace(spec.Schedule)
	if trimmedCron != "" && spec.Next != nil {
		return nil, river.UniqueOpts{}, []error{fmt.Errorf("jobs: periodic ticker %q cannot set both Schedule and Next", id)}
	}
	if trimmedCron != "" {
		cronSched, err := parseCronSchedule(trimmedCron)
		if err != nil {
			return nil, river.UniqueOpts{}, []error{fmt.Errorf("jobs: periodic ticker %q invalid Schedule %q: %w", id, trimmedCron, err)}
		}
		period := spec.Interval
		if period <= 0 {
			period = deriveScheduleUniquePeriod(cronSched)
		}
		return cronSched, river.UniqueOpts{ByArgs: true, ByPeriod: period}, nil
	}
	if spec.Next != nil {
		sched := funcSchedule{next: spec.Next}
		period := spec.Interval
		if period <= 0 {
			period = deriveScheduleUniquePeriod(sched)
		}
		return sched, river.UniqueOpts{ByArgs: true, ByPeriod: period}, nil
	}
	if spec.Interval <= 0 {
		return nil, river.UniqueOpts{}, []error{fmt.Errorf("jobs: periodic ticker %q must set positive Interval, Schedule, or Next", id)}
	}
	return river.PeriodicInterval(spec.Interval), periodicUniqueOpts(spec.Timeout, spec.Interval), nil
}

func deriveScheduleUniquePeriod(sched river.PeriodicSchedule) time.Duration {
	if _, isCron := sched.(*cronSchedule); isCron {
		// 5-field cron has 1-minute resolution; using time.Minute prevents irregular schedules
		// (e.g. "0 9,15,16 * * *") from dropping distinct ticks into the same multi-hour UTC bucket.
		return time.Minute
	}
	ref := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	first := sched.Next(ref)
	if first.IsZero() {
		return time.Minute
	}
	second := sched.Next(first)
	if d := second.Sub(first); d >= time.Minute {
		return d
	}
	return time.Minute
}

func periodicUniqueOpts(timeout, period time.Duration) river.UniqueOpts {
	if timeout > 0 && period > 0 && timeout >= period {
		return river.UniqueOpts{
			ByArgs: true,
			ByState: []rivertype.JobState{
				rivertype.JobStateAvailable,
				rivertype.JobStatePending,
				rivertype.JobStateRunning,
				rivertype.JobStateRetryable,
				rivertype.JobStateScheduled,
			},
		}
	}
	return river.UniqueOpts{ByArgs: true, ByPeriod: period}
}

func cloneRiverUniqueOpts(u river.UniqueOpts) river.UniqueOpts {
	if len(u.ByState) > 0 {
		u.ByState = slices.Clone(u.ByState)
	}
	return u
}

func executePeriodicTicker(ctx context.Context, id string, spec TickerSpec) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("jobs: periodic ticker %q stopped: %w", id, err)
	}
	if err := spec.Run(ctx, resolveClock(spec.Now)); err != nil {
		return fmt.Errorf("jobs: periodic ticker %q: %w", id, err)
	}
	return nil
}

func resolveClock(nowFn func() time.Time) time.Time {
	if nowFn != nil {
		return nowFn().UTC()
	}
	return time.Now().UTC()
}

func (s funcSchedule) Next(current time.Time) time.Time {
	return s.next(current)
}

func parseCronSchedule(expr string) (*cronSchedule, error) {
	fields := strings.Fields(expr)
	if len(fields) != cronFieldCount {
		return nil, fmt.Errorf("expected %d cron fields, got %d", cronFieldCount, len(fields))
	}
	sched := &cronSchedule{
		domWild:  fields[2] == "*",
		dowWild:  fields[4] == "*",
		rawInput: expr,
	}
	if err := parseCronField(fields[0], 0, 59, sched.minutes[:], false); err != nil {
		return nil, fmt.Errorf("minute field: %w", err)
	}
	if err := parseCronField(fields[1], 0, 23, sched.hours[:], false); err != nil {
		return nil, fmt.Errorf("hour field: %w", err)
	}
	if err := parseCronField(fields[2], 1, 31, sched.dom[:], false); err != nil {
		return nil, fmt.Errorf("day-of-month field: %w", err)
	}
	if err := parseCronField(fields[3], 1, 12, sched.months[:], false); err != nil {
		return nil, fmt.Errorf("month field: %w", err)
	}
	if err := parseCronField(fields[4], 0, 6, sched.dow[:], true); err != nil {
		return nil, fmt.Errorf("day-of-week field: %w", err)
	}
	return sched, nil
}

func parseCronField(field string, minVal, maxVal int, dst []bool, allowSevenAsSunday bool) error {
	for part := range strings.SplitSeq(field, ",") {
		if err := parseCronPart(part, minVal, maxVal, dst, allowSevenAsSunday); err != nil {
			return err
		}
	}
	return nil
}

func parseCronPart(part string, minVal, maxVal int, dst []bool, allowSevenAsSunday bool) error {
	rangePart, stepPart, hasStep := strings.Cut(part, "/")
	step := 1
	if hasStep {
		parsedStep, err := strconv.Atoi(stepPart)
		if err != nil || parsedStep <= 0 {
			return fmt.Errorf("invalid step %q", stepPart)
		}
		step = parsedStep
	}
	start, end, err := parseCronRange(rangePart, minVal, maxVal, allowSevenAsSunday, hasStep)
	if err != nil {
		return err
	}
	for v := start; v <= end; v += step {
		if allowSevenAsSunday && v == 7 {
			dst[0] = true
			continue
		}
		dst[v] = true
	}
	return nil
}

func parseCronRange(rangePart string, minVal, maxVal int, allowSevenAsSunday, hasStep bool) (int, int, error) {
	if rangePart == "*" {
		return minVal, maxVal, nil
	}
	upperBound := maxVal
	if allowSevenAsSunday {
		upperBound = 7
	}
	if loStr, hiStr, isRange := strings.Cut(rangePart, "-"); isRange {
		lo, errLo := strconv.Atoi(loStr)
		hi, errHi := strconv.Atoi(hiStr)
		if errLo != nil || errHi != nil || lo < minVal || hi > upperBound || lo > hi {
			return 0, 0, fmt.Errorf("invalid range %q", rangePart)
		}
		return lo, hi, nil
	}
	val, err := strconv.Atoi(rangePart)
	if err != nil || val < minVal || val > upperBound {
		return 0, 0, fmt.Errorf("invalid value %q", rangePart)
	}
	if hasStep {
		return val, maxVal, nil
	}
	return val, val, nil
}

func (s *cronSchedule) Next(current time.Time) time.Time {
	t := current.UTC().Truncate(time.Minute).Add(time.Minute)
	limitYear := t.Year() + cronMaxYears
	for t.Year() <= limitYear {
		if !s.months[int(t.Month())] {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC)
			continue
		}
		if !s.matchesDay(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, time.UTC)
			continue
		}
		if !s.hours[t.Hour()] {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, time.UTC)
			continue
		}
		if !s.minutes[t.Minute()] {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return time.Time{}
}

func (s *cronSchedule) matchesDay(t time.Time) bool {
	domMatch := s.dom[t.Day()]
	dowMatch := s.dow[int(t.Weekday())]
	if s.domWild && s.dowWild {
		return true
	}
	if s.domWild {
		return dowMatch
	}
	if s.dowWild {
		return domMatch
	}
	return domMatch || dowMatch
}
