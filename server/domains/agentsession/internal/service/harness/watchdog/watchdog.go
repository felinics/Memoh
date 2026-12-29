// Package watchdog reconciles sessions due in the Redis recovery index.
// Only the worker writes conversation history or dispatches model requests.
package watchdog

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"strconv"
	"sync"
	"time"

	"go.opentelemetry.io/otel/metric"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	DefaultInterval       = 15 * time.Second
	DefaultBaseBackoff    = store.DefaultRecoveryBaseBackoff
	DefaultMaxBackoff     = store.DefaultRecoveryMaxBackoff
	DefaultPerBucketLimit = store.DefaultRecoveryScanLimit
	DefaultProbeTimeout   = 10 * time.Second
	DefaultClaimTTL       = store.DefaultRecoveryClaimTTL
	MaxRecoveryWindow     = store.SessionSafetyTTL / 2

	backoffFallbackTimeout    = 2 * time.Second
	highAttemptsWarnThreshold = 3
)

var (
	ErrStopped        = errors.New("watchdog: stopped")
	errNotConfigured  = errors.New("watchdog: store, session inspector, and wakeup enqueuer are required")
	errAlreadyStarted = errors.New("watchdog: already started")
	errCursorStalled  = errors.New("watchdog: recovery cursor did not advance")
	errSweepPanic     = errors.New("watchdog: recovery sweep panicked")
	closedDone        = func() chan struct{} { ch := make(chan struct{}); close(ch); return ch }()
)

// RecoveryStore coordinates competing replicas one session at a time.
type RecoveryStore interface {
	ScanDueRecovery(ctx context.Context, now time.Time, perBucketLimit int) ([]store.RecoveryDueEntry, error)
	ScanBucketDueRecoveryAfter(ctx context.Context, bucket uint8, now time.Time, cursor *store.RecoveryCursor, limit int) ([]store.RecoveryDueEntry, error)
	ClaimDueRecovery(ctx context.Context, key store.TurnKey, opts store.RecoveryClaimOptions) (store.RecoveryClaimResult, error)
	ApplyRecoveryClaim(ctx context.Context, claim store.RecoveryClaim, decision store.RecoveryDecision) (store.RecoveryApplyResult, error)
	RemoveRecoveryMember(ctx context.Context, bucket uint8, member string) error
}

type WakeupEnqueuer func(context.Context, domain.WakeupRequest) error

type Config struct {
	Interval       time.Duration
	BaseBackoff    time.Duration
	MaxBackoff     time.Duration
	PerBucketLimit int
	ProbeTimeout   time.Duration
	ClaimTTL       time.Duration
	Logger         *slog.Logger
	MeterProvider  metric.MeterProvider
	// Production leaves Now nil so Redis TIME remains authoritative for claims.
	Now func() time.Time
}

type SweepReport struct {
	Scanned             int
	Woken               int
	Deferred            int
	Removed             int
	Skipped             int // Includes stale claims. Each entry emits only one outcome metric.
	Stale               int
	MalformedRemoved    int
	ProbeErrors         int
	InspectErrors       int
	TransientErrors     int
	PermanentRejections int
}

type discoveryHealth struct {
	ready      bool
	progressAt time.Time
}

// Watchdog polls the recovery index. Stop can join the loop again after a timeout.
type Watchdog struct {
	store   RecoveryStore
	inspect SessionInspector
	enqueue WakeupEnqueuer
	cfg     Config
	metrics *metrics

	mu      sync.Mutex
	cancel  context.CancelFunc
	done    chan struct{}
	stopped bool
	health  discoveryHealth
}

func New(st RecoveryStore, inspect SessionInspector, enqueue WakeupEnqueuer, cfg Config) *Watchdog {
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultInterval
	}
	if cfg.PerBucketLimit <= 0 {
		cfg.PerBucketLimit = DefaultPerBucketLimit
	}
	if cfg.ProbeTimeout <= 0 {
		cfg.ProbeTimeout = DefaultProbeTimeout
	}
	if cfg.ClaimTTL <= 0 {
		cfg.ClaimTTL = max(DefaultClaimTTL, cfg.ProbeTimeout+5*time.Second)
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &Watchdog{store: st, inspect: inspect, enqueue: enqueue, cfg: cfg, metrics: newMetrics(cfg.MeterProvider)}
}

func (w *Watchdog) Start(ctx context.Context) error {
	if !w.configured() {
		return errNotConfigured
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return ErrStopped
	}
	if w.done != nil {
		return errAlreadyStarted
	}
	loopCtx, cancel := context.WithCancel(ctx)
	w.cancel = cancel
	w.done = make(chan struct{})
	go w.loop(loopCtx)
	return nil
}

// Ready requires a successful index read and recent progress in the background loop.
func (w *Watchdog) Ready() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	cutoff := time.Now().Add(-max(2*w.cfg.Interval, 3*w.cfg.ProbeTimeout))
	return !w.stopped && w.health.ready && !w.health.progressAt.Before(cutoff)
}

func (w *Watchdog) Done() <-chan struct{} {
	if w == nil {
		return closedDone
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done == nil {
		return closedDone
	}
	return w.done
}

func (w *Watchdog) Stop(ctx context.Context) error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	w.stopped = true
	cancel := w.cancel
	w.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	done := w.Done()
	select {
	case <-done:
		return nil
	default:
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Sweep freezes the cutoff and visits the first page of every bucket before
// continuing full buckets. A failed claim cannot pin the cursor, and removing
// a previously visited member cannot shift an unvisited member past it.
func (w *Watchdog) Sweep(ctx context.Context) (SweepReport, error) {
	return w.sweep(ctx, nil)
}

func (w *Watchdog) configured() bool {
	return w != nil && w.store != nil && w.inspect != nil && w.enqueue != nil
}

// Manual sweeps have no health record and cannot keep a stalled loop ready.
func (w *Watchdog) recordDiscovery(h *discoveryHealth, err error) {
	if h == nil {
		return
	}
	w.mu.Lock()
	h.ready = err == nil
	h.progressAt = time.Now()
	w.mu.Unlock()
}

func (w *Watchdog) loop(ctx context.Context) {
	defer func() {
		w.mu.Lock()
		w.stopped = true
		close(w.done)
		w.mu.Unlock()
	}()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if ctx.Err() != nil {
				return
			}
			w.backgroundSweep(ctx)
			timer.Reset(w.cfg.Interval)
		}
	}
}

// Recover only this iteration. The loop owns the delay, and manual sweeps still propagate panics.
func (w *Watchdog) backgroundSweep(ctx context.Context) {
	defer func() {
		if recover() == nil {
			return
		}
		w.recordDiscovery(&w.health, errSweepPanic)
		w.metrics.recordSweep(ctx, "error")
		// Neither the panic value nor stack arguments or local paths are safe to log.
		var pcs [32]uintptr
		n := runtime.Callers(2, pcs[:])
		frames := runtime.CallersFrames(pcs[:n])
		var stack []string
		for {
			frame, more := frames.Next()
			stack = append(stack, frame.Function+":"+strconv.Itoa(frame.Line))
			if !more {
				break
			}
		}
		w.cfg.Logger.ErrorContext(ctx, "watchdog recovery sweep failed", slog.Any("error", errSweepPanic), slog.Any("stack", stack))
	}()
	// Release outstanding read deadlines even if the store panics.
	sweepCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	_, err := w.sweep(sweepCtx, &w.health)
	w.recordDiscovery(&w.health, err)
	if err != nil && ctx.Err() == nil {
		w.cfg.Logger.WarnContext(ctx, "watchdog recovery index read failed", slog.Any("error", err))
	}
}

func (w *Watchdog) overrideNow() time.Time {
	if w.cfg.Now != nil {
		return w.cfg.Now()
	}
	return time.Time{}
}

func (w *Watchdog) sweep(ctx context.Context, health *discoveryHealth) (SweepReport, error) {
	var report SweepReport
	if !w.configured() {
		return report, errNotConfigured
	}
	cutoff := w.overrideNow()
	if cutoff.IsZero() {
		cutoff = time.Now()
	}
	limit := w.cfg.PerBucketLimit
	readCtx, cancel := context.WithTimeout(ctx, w.cfg.ProbeTimeout)
	entries, scanErr := w.store.ScanDueRecovery(readCtx, cutoff, limit)
	cancel()
	w.recordDiscovery(health, scanErr)
	var pages [store.RecoveryBucketCount][]store.RecoveryDueEntry
	for _, entry := range entries {
		pages[entry.Bucket] = append(pages[entry.Bucket], entry)
	}
	for more := true; more; {
		more = false
		for bucket := range pages {
			if len(pages[bucket]) == 0 {
				continue
			}
			next, err := w.sweepPage(ctx, cutoff, pages[bucket], &report, health)
			if err != nil {
				if ctx.Err() != nil {
					return report, ctx.Err()
				}
				scanErr = errors.Join(scanErr, err)
				w.recordDiscovery(health, scanErr)
			}
			pages[bucket] = next
			more = more || len(next) > 0
		}
	}
	w.recordSweepOutcome(ctx, scanErr, report)
	return report, scanErr
}

func (w *Watchdog) sweepPage(ctx context.Context, cutoff time.Time, page []store.RecoveryDueEntry, report *SweepReport, health *discoveryHealth) ([]store.RecoveryDueEntry, error) {
	for _, entry := range page {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		report.Scanned++
		if !entry.Valid {
			w.removeMalformed(ctx, entry, report)
		} else {
			w.reconcile(ctx, entry.Key, report)
		}
		w.progress(health)
	}
	if len(page) < w.cfg.PerBucketLimit {
		return nil, nil
	}
	last := page[len(page)-1]
	cursor := last.Cursor()
	readCtx, cancel := context.WithTimeout(ctx, w.cfg.ProbeTimeout)
	next, err := w.store.ScanBucketDueRecoveryAfter(readCtx, last.Bucket, cutoff, &cursor, w.cfg.PerBucketLimit)
	cancel()
	w.progress(health)
	if err != nil {
		return nil, err
	}
	if len(next) > 0 && !next[0].Cursor().After(cursor) {
		return nil, errCursorStalled
	}
	return next, nil
}

// Processing more entries cannot erase an earlier bucket read failure.
func (w *Watchdog) progress(health *discoveryHealth) {
	if health != nil {
		w.mu.Lock()
		health.progressAt = time.Now()
		w.mu.Unlock()
	}
}

// IsPermanentRejection distinguishes deterministic rejection from outages.
func IsPermanentRejection(err error) bool {
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok || ae.Retryable {
		return false
	}
	switch ae.Kind {
	case apperr.KindInvalidInput, apperr.KindUnauthenticated, apperr.KindPermissionDenied,
		apperr.KindNotFound, apperr.KindConflict, apperr.KindPrecondition:
		return true
	default:
		return false
	}
}
