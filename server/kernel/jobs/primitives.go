package jobs

import (
	"context"
	"encoding/json/v2"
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

// TickerSpec configures a controlled periodic ticker (for dynamic schedule polling or UTC cron summaries).
type TickerSpec struct {
	// ID uniquely identifies this periodic ticker across the Registry.
	ID string
	// Queue names the target River queue for scheduled and manual runs (defaults to QueueDefault when empty).
	Queue string
	// Interval sets a fixed periodic cadence (and serves as UniqueOpts.ByPeriod when Schedule/Next are also set).
	Interval time.Duration
	// Schedule optionally configures a 5-field UTC cron expression (e.g. "0 8 * * *" for daily 08:00 UTC).
	Schedule string
	// Next optionally supplies a custom next-run calculator when Interval and Schedule are insufficient.
	Next func(time.Time) time.Time
	// Timeout bounds a single ticker execution (must be positive and < RescueStuckJobsAfter).
	Timeout time.Duration
	// RunOnStart controls whether an immediate run is scheduled on initial registration.
	RunOnStart bool
	// MissedRunPolicy controls overdue recovery (defaults to MissedRunSkip; MissedRunCatchUp replays missed logical timestamps).
	MissedRunPolicy MissedRunPolicy
	// MaxCatchUpPerTick bounds how many overdue logical runs MissedRunCatchUp enqueues per tick (defaults to 10 when 0).
	MaxCatchUpPerTick int
	// Now optionally overrides the clock passed to Run (defaults to time.Now().UTC).
	Now func() time.Time
	// Run executes one periodic tick at now (or the missed logical timestamp under MissedRunCatchUp).
	Run func(ctx context.Context, now time.Time) error
}

type (
	periodicTickerJobArgs struct {
		TickerID     string     `json:"ticker_id"`
		LogicalRunAt *time.Time `json:"logical_run_at,omitzero"`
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

// RegisterPeriodicTicker registers a controlled periodic ticker on spec.Queue (or QueueDefault when empty)
// with bounded Timeout, unique ID enforcement, and deduplication (ByArgs + ByPeriod when Timeout < Interval
// or Schedule/Next is set; active-state ByArgs uniqueness without ByPeriod when an Interval ticker has Timeout >= Interval).
func RegisterPeriodicTicker(reg *Registry, spec TickerSpec) {
	if reg == nil {
		return
	}
	id := strings.TrimSpace(spec.ID)
	queueName := resolvePeriodicQueue(spec.Queue)

	reg.mu.Lock()
	defer reg.mu.Unlock()

	sched, scheduleSpec, interval, uniqueOpts, errs := resolveTickerSchedule(id, spec)
	if len(errs) > 0 {
		reg.registrationErrs = append(reg.registrationErrs, errs...)
	}
	policy, maxCatchUp := reg.validatePeriodicPolicyLocked("periodic ticker", id, spec.MissedRunPolicy, spec.MaxCatchUpPerTick)
	if spec.Run == nil {
		reg.registrationErrs = append(reg.registrationErrs, fmt.Errorf("jobs: periodic ticker %q must provide a non-nil Run", id))
	}
	if !reg.claimPeriodicIDLocked(id, queueName, spec.Timeout, "") {
		return
	}
	reg.ensureTickerDispatcherLocked()

	runFn := func(ctx context.Context, logicalRunAt *time.Time) error {
		return observePeriodicRun(ctx, reg.periodicMetrics, id, PeriodicKindTicker, func() error {
			return executePeriodicTicker(ctx, id, spec, logicalRunAt)
		})
	}
	reg.tickerRunners[id] = periodicExecEntry{timeout: spec.Timeout, run: runFn}
	reg.periodicRunners[id] = func(ctx context.Context) error { return runFn(ctx, nil) }

	if sched == nil {
		return
	}
	reg.periodicEntries = append(reg.periodicEntries, buildTickerScheduleEntry(
		id, queueName, scheduleSpec, interval, sched, uniqueOpts, policy, maxCatchUp, spec.RunOnStart,
	))
}

func (r *Registry) ensureTickerDispatcherLocked() {
	ensurePeriodicDispatcherLocked(
		r, &r.tickerWired, periodicTickerJobKind, "periodic ticker",
		&tickerDispatcherWorker{reg: r}, r.tickerRunners,
		func(a periodicTickerJobArgs) (string, *time.Time) { return a.TickerID, a.LogicalRunAt },
	)
}

func buildTickerScheduleEntry(
	id, queueName, scheduleSpec string,
	interval time.Duration,
	sched river.PeriodicSchedule,
	uniqueOpts river.UniqueOpts,
	policy MissedRunPolicy,
	maxCatchUp int,
	runOnStart bool,
) periodicScheduleEntry {
	return periodicScheduleEntry{
		id:              id,
		kind:            PeriodicKindTicker,
		queue:           queueName,
		scheduleSpec:    scheduleSpec,
		interval:        interval,
		schedule:        sched,
		missedRunPolicy: policy,
		maxCatchUp:      maxCatchUp,
		runOnStart:      runOnStart,
		buildScheduled: func(logicalRunAt *time.Time) (JobArgs, *river.InsertOpts) {
			return periodicTickerJobArgs{TickerID: id, LogicalRunAt: logicalRunAt}, &river.InsertOpts{
				Queue:       queueName,
				MaxAttempts: periodicMaxAttempts,
				UniqueOpts:  cloneRiverUniqueOpts(uniqueOpts),
			}
		},
		buildManual: func() (JobArgs, *river.InsertOpts) {
			return periodicTickerJobArgs{TickerID: id}, &river.InsertOpts{
				Queue:       queueName,
				MaxAttempts: periodicMaxAttempts,
				UniqueOpts:  activeStateUniqueOpts(),
			}
		},
	}
}

func resolvePeriodicQueue(rawQueue string) string {
	if trimmed := strings.TrimSpace(rawQueue); trimmed != "" {
		return trimmed
	}
	return QueueDefault
}

func ensurePeriodicDispatcherLocked[T JobArgs](
	reg *Registry,
	wired *bool,
	kind, label string,
	worker river.Worker[T],
	runners map[string]periodicExecEntry,
	extract func(T) (string, *time.Time),
) {
	if *wired {
		return
	}
	*wired = true
	if !reg.kindSet[kind] {
		reg.kindSet[kind] = true
		reg.kinds = append(reg.kinds, kind)
	}
	if err := river.AddWorkerSafely(reg.workers, worker); err != nil {
		reg.registrationErrs = append(reg.registrationErrs, fmt.Errorf("jobs: wire %s dispatcher: %w", label, err))
		return
	}
	reg.executors[kind] = func(ctx context.Context, args JobArgs, _ ExecMeta) error {
		typed, err := coerceJobArgs[T](args)
		if err != nil {
			return err
		}
		targetID, logicalRunAt := extract(typed)
		reg.mu.RLock()
		entry, ok := runners[strings.TrimSpace(targetID)]
		reg.mu.RUnlock()
		if !ok {
			return fmt.Errorf("jobs: unknown %s %q", label, targetID)
		}
		if entry.resume != nil {
			return fmt.Errorf("jobs: isolated ticker %q requires a River job", targetID)
		}
		return entry.run(ctx, logicalRunAt)
	}
}

func (r *Registry) validatePeriodicPolicyLocked(label, id string, rawPolicy MissedRunPolicy, rawMaxCatchUp int) (MissedRunPolicy, int) {
	policy, policyErr := normalizeMissedRunPolicy(rawPolicy)
	if policyErr != nil {
		r.registrationErrs = append(r.registrationErrs, fmt.Errorf("jobs: %s %q: %w", label, id, policyErr))
	}
	maxCatchUp, catchUpErr := normalizeMaxCatchUp(policy, rawMaxCatchUp)
	if catchUpErr != nil {
		r.registrationErrs = append(r.registrationErrs, fmt.Errorf("jobs: %s %q: %w", label, id, catchUpErr))
	}
	return policy, maxCatchUp
}

func (periodicTickerJobArgs) Kind() string { return periodicTickerJobKind }

func (periodicTickerJobArgs) InsertPolicy() InsertOpts {
	return InsertOpts{Queue: QueueDefault, MaxAttempts: periodicMaxAttempts}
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

// RegisterIsolatedTicker runs a bounded, replayable scan outside the platform
// catalog. Leader changes restart the interval, not the active job. Returning
// true checkpoints the cursor and yields the job to any replica.
func RegisterIsolatedTicker[C any](reg *Registry, id, queue string, interval, timeout time.Duration, run func(context.Context, *C) (bool, error)) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if interval < time.Second || run == nil || queue == QueueDefault || strings.TrimSpace(queue) == "" {
		reg.registrationErrs = append(reg.registrationErrs, fmt.Errorf("jobs: invalid isolated ticker %q", id))
		return
	}
	if !reg.claimPeriodicIDLocked(id, queue, timeout, "") {
		return
	}
	reg.ensureTickerDispatcherLocked()
	reg.isolatedJobs = append(reg.isolatedJobs, river.NewPeriodicJob(river.PeriodicInterval(interval), func() (river.JobArgs, *river.InsertOpts) {
		return periodicTickerJobArgs{TickerID: id}, &river.InsertOpts{Queue: queue, MaxAttempts: periodicMaxAttempts, UniqueOpts: activeStateUniqueOpts()}
	}, &river.PeriodicJobOpts{ID: id, RunOnStart: true}))
	reg.tickerRunners[id] = periodicExecEntry{timeout: timeout, resume: func(ctx context.Context, output []byte) error {
		var cursor C
		if len(output) != 0 {
			if err := json.Unmarshal(output, &cursor); err != nil {
				return fmt.Errorf("jobs: decode ticker cursor: %w", err)
			}
		}
		more, err := run(ctx, &cursor)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !more {
			return err
		}
		if saveErr := river.RecordOutput(ctx, cursor); saveErr != nil {
			return errors.Join(err, fmt.Errorf("jobs: save ticker cursor: %w", saveErr))
		}
		if err != nil {
			return err
		}
		return Snooze(time.Second)
	}}
}

func (w *tickerDispatcherWorker) Work(ctx context.Context, job *river.Job[periodicTickerJobArgs]) error {
	w.reg.mu.RLock()
	entry, ok := w.reg.tickerRunners[job.Args.TickerID]
	w.reg.mu.RUnlock()
	if !ok {
		return Cancel(fmt.Errorf("jobs: unknown periodic ticker %q", job.Args.TickerID))
	}
	if entry.resume != nil {
		return entry.resume(ctx, job.Output())
	}
	return entry.run(ctx, job.Args.LogicalRunAt)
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

func resolveTickerSchedule(id string, spec TickerSpec) (river.PeriodicSchedule, string, time.Duration, river.UniqueOpts, []error) {
	trimmedCron := strings.TrimSpace(spec.Schedule)
	if trimmedCron != "" && spec.Next != nil {
		return nil, "", 0, river.UniqueOpts{}, []error{fmt.Errorf("jobs: periodic ticker %q cannot set both Schedule and Next", id)}
	}
	if trimmedCron != "" {
		cronSched, err := parseCronSchedule(trimmedCron)
		if err != nil {
			return nil, "", 0, river.UniqueOpts{}, []error{fmt.Errorf("jobs: periodic ticker %q invalid Schedule %q: %w", id, trimmedCron, err)}
		}
		period := spec.Interval
		if period <= 0 {
			period = deriveScheduleUniquePeriod(cronSched)
		}
		return cronSched, formatCronScheduleSpec(trimmedCron), 0, river.UniqueOpts{ByArgs: true, ByPeriod: period}, nil
	}
	if spec.Next != nil {
		sched := funcSchedule{next: spec.Next}
		period := spec.Interval
		if period <= 0 {
			period = deriveScheduleUniquePeriod(sched)
		}
		return sched, scheduleSpecCustom, 0, river.UniqueOpts{ByArgs: true, ByPeriod: period}, nil
	}
	if spec.Interval <= 0 {
		return nil, "", 0, river.UniqueOpts{}, []error{fmt.Errorf("jobs: periodic ticker %q must set positive Interval, Schedule, or Next", id)}
	}
	return river.PeriodicInterval(spec.Interval), formatIntervalScheduleSpec(spec.Interval), spec.Interval, periodicUniqueOpts(spec.Timeout, spec.Interval), nil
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

func executePeriodicTicker(ctx context.Context, id string, spec TickerSpec, logicalRunAt *time.Time) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("jobs: periodic ticker %q stopped: %w", id, err)
	}
	if err := spec.Run(ctx, resolveExecutionClock(spec.Now, logicalRunAt)); err != nil {
		return fmt.Errorf("jobs: periodic ticker %q: %w", id, err)
	}
	return nil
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
