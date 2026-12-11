package benchlib

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// OutcomeOK marks a successful 2xx/RPC OK response recorded in the ok latency histogram.
	OutcomeOK OutcomeClass = "ok"
	// OutcomeExpected4xx marks an intentional client 4xx, invalid credential negative-cache hit,
	// idempotent conflict, or expected 429 rate-limit response recorded separately from ok latency.
	OutcomeExpected4xx OutcomeClass = "expected_4xx"
	// OutcomeUnexpectedErr marks an unexpected 5xx, transport failure, or timeout error.
	OutcomeUnexpectedErr OutcomeClass = "unexpected_err"
	// OutcomeSkipped marks an aborted tail request ignored during phase shutdown.
	OutcomeSkipped OutcomeClass = "skipped"

	// SQLStateSerializationFailure is PostgreSQL SQLSTATE 40001.
	SQLStateSerializationFailure = "40001"
	// SQLStateDeadlockDetected is PostgreSQL SQLSTATE 40P01.
	SQLStateDeadlockDetected = "40P01"
	// SQLStateLockNotAvailable is PostgreSQL SQLSTATE 55P03.
	SQLStateLockNotAvailable = "55P03"

	maxErrorSamples     = 8
	minDispatchQueueCap = 1024
	dispatchQueueFactor = 32
)

// OutcomeClass partitions benchmark outcomes cleanly without mixing 4xx/5xx into OK latency.
type OutcomeClass string

// OpResult reports the classified outcome of a single benchmark operation.
type OpResult struct {
	// Class identifies which RED bucket receives this sample.
	Class OutcomeClass
	// SQLState optionally records an observed PostgreSQL error code (40001, 40P01, 55P03).
	SQLState string
	// RateLimited indicates an HTTP 429 / Connect ResourceExhausted backpressure response.
	RateLimited bool
	// ErrorSample optionally carries a short diagnostic description for unexpected errors.
	ErrorSample string
}

// WorkItem provides deterministic per-arrival metadata to a benchmark operation callback.
type WorkItem struct {
	// Seq is the 1-based monotonic arrival sequence number within the current phase.
	Seq uint64
	// WorkerID is the 0-based worker goroutine index executing this arrival.
	WorkerID int
	// RNG is a worker-local deterministic PRNG requiring zero synchronization.
	RNG *rand.Rand
	// Steady reports whether this arrival belongs to the measured steady-state window (false during warmup).
	Steady bool
}

// OpFunc executes one scheduled open-loop operation and returns its classified OpResult.
type OpFunc func(ctx context.Context, item WorkItem) OpResult

// OpenLoopConfig configures arrival rate, concurrency, and Warmup/Steady-State/Cooldown phases.
type OpenLoopConfig struct {
	// Rate is the target open-loop arrival rate in requests per second.
	Rate float64
	// Workers is the number of concurrent worker goroutines consuming scheduled arrivals.
	Workers int
	// Warmup is the unmeasured warmup duration executed before steady-state measurement begins.
	Warmup time.Duration
	// Duration is the measured steady-state duration.
	Duration time.Duration
	// Cooldown is the quiet settle period after steady-state traffic stops.
	Cooldown time.Duration
	// Seed seeds the per-worker deterministic PRNGs (defaults to DefaultZipfSeed when zero).
	Seed uint64
	// OnSteadyStart is an optional hook invoked immediately after warmup drains and before steady-state begins.
	OnSteadyStart func(ctx context.Context) error
	// OnSteadyEnd is an optional hook invoked immediately after steady-state arrivals drain and before cooldown sleeps.
	OnSteadyEnd func(ctx context.Context) error
}

// SQLStateCounts tracks observed PostgreSQL contention and serialization SQLSTATE counts.
type SQLStateCounts struct {
	// Serialization40001 counts SQLSTATE 40001 serialization failures.
	Serialization40001 int64 `json:"serialization_40001"`
	// Deadlock40P01 counts SQLSTATE 40P01 deadlocks.
	Deadlock40P01 int64 `json:"deadlock_40p01"`
	// LockNotAvailable55P03 counts SQLSTATE 55P03 lock-not-available errors.
	LockNotAvailable55P03 int64 `json:"lock_not_available_55p03"`
}

// OpenLoopStats summarizes RED, USE, and Little's Law metrics from one open-loop run.
type OpenLoopStats struct {
	// TargetRPS is the configured arrival rate in requests per second.
	TargetRPS float64 `json:"target_rps"`
	// AchievedRPS is the realized steady-state completion rate lambda (req/s).
	AchievedRPS float64 `json:"achieved_rps"`
	// ScheduledTotal is the number of steady-state arrivals scheduled.
	ScheduledTotal int64 `json:"scheduled_total"`
	// CompletedTotal is the number of steady-state arrivals completed across all classes.
	CompletedTotal int64 `json:"completed_total"`
	// WarmupCompleted is the number of warmup operations excluded from steady-state histograms.
	WarmupCompleted int64 `json:"warmup_completed"`
	// SteadyElapsedSec is the wall-clock duration of the steady-state window in seconds.
	SteadyElapsedSec float64 `json:"steady_elapsed_sec"`
	// MeanInFlightL is the time-averaged in-flight concurrency L across steady-state.
	MeanInFlightL float64 `json:"mean_in_flight_l"`
	// PeakInFlight is the maximum simultaneous in-flight operations observed during steady-state.
	PeakInFlight int64 `json:"peak_in_flight"`
	// MeanServiceLatencyMS is the mean worker execution time W_service in milliseconds.
	MeanServiceLatencyMS float64 `json:"mean_service_latency_ms"`
	// MeanOpenLoopLatencyMS is the mean scheduled-to-complete open-loop latency W in milliseconds.
	MeanOpenLoopLatencyMS float64 `json:"mean_open_loop_latency_ms"`
	// LittlesLawProduct is lambda * W (expected average concurrency including queue wait).
	LittlesLawProduct float64 `json:"littles_law_product"`
	// OK holds the latency distribution and count strictly for OutcomeOK responses.
	OK LatencySummary `json:"ok"`
	// Expected4xx holds the latency distribution and count strictly for OutcomeExpected4xx responses.
	Expected4xx LatencySummary `json:"expected_4xx"`
	// UnexpectedErr holds the latency distribution and count strictly for OutcomeUnexpectedErr responses.
	UnexpectedErr LatencySummary `json:"unexpected_err"`
	// RateLimited429 counts expected HTTP 429 / Connect ResourceExhausted responses.
	RateLimited429 int64 `json:"rate_limited_429"`
	// SQLStates tracks PostgreSQL contention SQLSTATE counts observed during steady-state.
	SQLStates SQLStateCounts `json:"sqlstates"`
	// ErrorSamples holds up to 8 sample messages from unexpected errors for debugging.
	ErrorSamples []string `json:"error_samples,omitzero"`
}

// OpenLoopRunner executes Coordinated-Omission-free open-loop benchmark phases.
type OpenLoopRunner struct {
	cfg OpenLoopConfig
}

type dispatchEvent struct {
	scheduledAt time.Time
	seq         uint64
}

type workerState struct {
	okHist        *HdrHistogram
	exp4xxHist    *HdrHistogram
	unexpErrHist  *HdrHistogram
	sqlStates     SQLStateCounts
	rateLimited   int64
	serviceSumNS  float64
	openLoopSumNS float64
	completed     int64
	errorSamples  []string
}

// NewOpenLoopRunner validates cfg and constructs an OpenLoopRunner.
func NewOpenLoopRunner(cfg OpenLoopConfig) (*OpenLoopRunner, error) {
	if math.IsNaN(cfg.Rate) || math.IsInf(cfg.Rate, 0) || cfg.Rate <= 0 {
		return nil, fmt.Errorf("benchlib: open-loop rate must be positive and finite, got %v", cfg.Rate)
	}
	if cfg.Workers <= 0 {
		return nil, fmt.Errorf("benchlib: open-loop workers must be positive, got %d", cfg.Workers)
	}
	if cfg.Duration <= 0 {
		return nil, fmt.Errorf("benchlib: open-loop duration must be positive, got %s", cfg.Duration)
	}
	if cfg.Warmup < 0 || cfg.Cooldown < 0 {
		return nil, errors.New("benchlib: warmup and cooldown must be non-negative")
	}
	if cfg.Seed == 0 {
		cfg.Seed = DefaultZipfSeed
	}
	return &OpenLoopRunner{cfg: cfg}, nil
}

// Run executes Warmup (excluded), Steady-State (measured), and Cooldown phases using op.
func (r *OpenLoopRunner) Run(ctx context.Context, op OpFunc) (OpenLoopStats, error) {
	if op == nil {
		return OpenLoopStats{}, errors.New("benchlib: open-loop op callback must not be nil")
	}
	var warmupDone int64
	if r.cfg.Warmup > 0 {
		_, done, err := r.runPhase(ctx, r.cfg.Warmup, false, op)
		if err != nil {
			return OpenLoopStats{}, fmt.Errorf("warmup phase: %w", err)
		}
		warmupDone = done
	}
	if r.cfg.OnSteadyStart != nil {
		if err := r.cfg.OnSteadyStart(ctx); err != nil {
			return OpenLoopStats{}, fmt.Errorf("on steady start: %w", err)
		}
	}

	steadyStart := time.Now()
	states, scheduled, peak, err := r.runSteadyPhase(ctx, op)
	steadyElapsed := time.Since(steadyStart)
	if err != nil {
		return OpenLoopStats{}, fmt.Errorf("steady phase: %w", err)
	}

	if r.cfg.OnSteadyEnd != nil {
		if err := r.cfg.OnSteadyEnd(ctx); err != nil {
			return OpenLoopStats{}, fmt.Errorf("on steady end: %w", err)
		}
	}
	if r.cfg.Cooldown > 0 {
		if err := SleepContext(ctx, r.cfg.Cooldown); err != nil {
			return OpenLoopStats{}, fmt.Errorf("cooldown phase: %w", err)
		}
	}

	return mergeWorkerStates(r.cfg.Rate, steadyElapsed, scheduled, warmupDone, peak, states), nil
}

func (r *OpenLoopRunner) runPhase(ctx context.Context, dur time.Duration, steady bool, op OpFunc) ([]*workerState, int64, error) {
	states, scheduled, _, err := r.executePhase(ctx, dur, steady, op)
	return states, scheduled, err
}

func (r *OpenLoopRunner) runSteadyPhase(ctx context.Context, op OpFunc) ([]*workerState, int64, int64, error) {
	return r.executePhase(ctx, r.cfg.Duration, true, op)
}

func (r *OpenLoopRunner) executePhase(ctx context.Context, dur time.Duration, steady bool, op OpFunc) ([]*workerState, int64, int64, error) {
	queueCap := max(r.cfg.Workers*dispatchQueueFactor, minDispatchQueueCap)
	workCh := make(chan dispatchEvent, queueCap)
	states := make([]*workerState, r.cfg.Workers)

	var (
		inFlight     atomic.Int64
		peakInFlight atomic.Int64
		wg           sync.WaitGroup
	)
	for workerID := range r.cfg.Workers {
		st := newWorkerState()
		states[workerID] = st
		seed := r.cfg.Seed + uint64(workerID+1)*0x9e3779b97f4a7c15
		if !steady {
			seed ^= 0x1234_5678_9abc_def0
		}
		workerRNG := rand.New(rand.NewPCG(seed, seed^0xbf58476d1ce4e5b9)) //nolint:gosec // G404: deterministic benchmark RNG.
		wg.Go(func() {
			runOpenLoopWorker(ctx, workerID, workerRNG, steady, workCh, st, &inFlight, &peakInFlight, op)
		})
	}

	scheduled := scheduleOpenLoopArrivals(ctx, dur, r.cfg.Rate, workCh)
	close(workCh)
	wg.Wait()

	if ctx.Err() != nil {
		return nil, scheduled, peakInFlight.Load(), ctx.Err()
	}
	return states, scheduled, peakInFlight.Load(), nil
}

func newWorkerState() *workerState {
	return &workerState{
		okHist:       NewHdrHistogram(),
		exp4xxHist:   NewHdrHistogram(),
		unexpErrHist: NewHdrHistogram(),
	}
}

func scheduleOpenLoopArrivals(ctx context.Context, dur time.Duration, rate float64, workCh chan<- dispatchEvent) int64 {
	start := time.Now()
	end := start.Add(dur)
	intervalNS := float64(time.Second) / rate
	var seq uint64
	for {
		scheduledAt := start.Add(time.Duration(float64(seq) * intervalNS))
		if !scheduledAt.Before(end) {
			return int64(seq)
		}
		if wait := time.Until(scheduledAt); wait > 0 {
			if err := SleepContext(ctx, wait); err != nil {
				return int64(seq)
			}
		}
		seq++
		select {
		case workCh <- dispatchEvent{scheduledAt: scheduledAt, seq: seq}:
		case <-ctx.Done():
			return int64(seq - 1)
		}
	}
}

func runOpenLoopWorker(
	ctx context.Context,
	workerID int,
	rng *rand.Rand,
	steady bool,
	workCh <-chan dispatchEvent,
	st *workerState,
	inFlight, peakInFlight *atomic.Int64,
	op OpFunc,
) {
	for ev := range workCh {
		if ctx.Err() != nil {
			return
		}
		cur := inFlight.Add(1)
		updatePeakAtomic(peakInFlight, cur)
		execStart := time.Now()
		res := op(ctx, WorkItem{Seq: ev.seq, WorkerID: workerID, RNG: rng, Steady: steady})
		serviceNS := time.Since(execStart).Nanoseconds()
		openLoopNS := time.Since(ev.scheduledAt).Nanoseconds()
		inFlight.Add(-1)

		if !steady || res.Class == OutcomeSkipped {
			continue
		}
		recordWorkerOutcome(st, res, serviceNS, openLoopNS)
	}
}

func recordWorkerOutcome(st *workerState, res OpResult, serviceNS, openLoopNS int64) {
	st.completed++
	st.serviceSumNS += float64(max(serviceNS, 0))
	st.openLoopSumNS += float64(max(openLoopNS, 0))
	if res.RateLimited {
		st.rateLimited++
	}
	switch res.SQLState {
	case SQLStateSerializationFailure:
		st.sqlStates.Serialization40001++
	case SQLStateDeadlockDetected:
		st.sqlStates.Deadlock40P01++
	case SQLStateLockNotAvailable:
		st.sqlStates.LockNotAvailable55P03++
	}
	switch res.Class {
	case OutcomeOK:
		st.okHist.RecordValue(openLoopNS)
	case OutcomeExpected4xx:
		st.exp4xxHist.RecordValue(openLoopNS)
	case OutcomeUnexpectedErr:
		st.unexpErrHist.RecordValue(openLoopNS)
		if res.ErrorSample != "" && len(st.errorSamples) < maxErrorSamples {
			st.errorSamples = append(st.errorSamples, res.ErrorSample)
		}
	case OutcomeSkipped:
	}
}

func mergeWorkerStates(
	targetRPS float64,
	steadyElapsed time.Duration,
	scheduled, warmupDone, peak int64,
	states []*workerState,
) OpenLoopStats {
	agg := aggregateWorkerStates(states)
	elapsedSec := steadyElapsed.Seconds()
	var achievedRPS, meanInFlightL, meanServiceMS, meanOpenLoopMS, littlesLaw float64
	if elapsedSec > 0 {
		achievedRPS = float64(agg.completed) / elapsedSec
		meanInFlightL = (agg.serviceSumNS / float64(time.Second)) / elapsedSec
	}
	if agg.completed > 0 {
		meanServiceMS = (agg.serviceSumNS / float64(agg.completed)) / float64(time.Millisecond)
		meanOpenLoopMS = (agg.openLoopSumNS / float64(agg.completed)) / float64(time.Millisecond)
		littlesLaw = achievedRPS * (meanOpenLoopMS / 1000.0)
	}
	return OpenLoopStats{
		TargetRPS:             round2(targetRPS),
		AchievedRPS:           round2(achievedRPS),
		ScheduledTotal:        scheduled,
		CompletedTotal:        agg.completed,
		WarmupCompleted:       warmupDone,
		SteadyElapsedSec:      round3(elapsedSec),
		MeanInFlightL:         round3(meanInFlightL),
		PeakInFlight:          peak,
		MeanServiceLatencyMS:  round3(meanServiceMS),
		MeanOpenLoopLatencyMS: round3(meanOpenLoopMS),
		LittlesLawProduct:     round3(littlesLaw),
		OK:                    agg.okHist.Summary(),
		Expected4xx:           agg.exp4xxHist.Summary(),
		UnexpectedErr:         agg.unexpErrHist.Summary(),
		RateLimited429:        agg.rateLimited,
		SQLStates:             agg.sqlStates,
		ErrorSamples:          agg.errorSamples,
	}
}

func aggregateWorkerStates(states []*workerState) *workerState {
	agg := newWorkerState()
	for _, st := range states {
		agg.okHist.Merge(st.okHist)
		agg.exp4xxHist.Merge(st.exp4xxHist)
		agg.unexpErrHist.Merge(st.unexpErrHist)
		agg.sqlStates.Serialization40001 += st.sqlStates.Serialization40001
		agg.sqlStates.Deadlock40P01 += st.sqlStates.Deadlock40P01
		agg.sqlStates.LockNotAvailable55P03 += st.sqlStates.LockNotAvailable55P03
		agg.rateLimited += st.rateLimited
		agg.completed += st.completed
		agg.serviceSumNS += st.serviceSumNS
		agg.openLoopSumNS += st.openLoopSumNS
		for _, s := range st.errorSamples {
			if len(agg.errorSamples) < maxErrorSamples && !slices.Contains(agg.errorSamples, s) {
				agg.errorSamples = append(agg.errorSamples, s)
			}
		}
	}
	return agg
}

func updatePeakAtomic(peak *atomic.Int64, candidate int64) {
	for {
		cur := peak.Load()
		if candidate <= cur {
			return
		}
		if peak.CompareAndSwap(cur, candidate) {
			return
		}
	}
}

// SleepContext waits for duration d or returns ctx.Err() if ctx is canceled early.
func SleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// ExtractSQLState extracts a PostgreSQL SQLSTATE code from err if it wraps *pgconn.PgError.
func ExtractSQLState(err error) string {
	if err == nil {
		return ""
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		return pgErr.Code
	}
	return ""
}
