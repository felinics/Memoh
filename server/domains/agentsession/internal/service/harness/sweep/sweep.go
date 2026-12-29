// Package sweep runs independent, bounded keyset scans of durable work.
package sweep

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"math/big"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// Group manages the lifetime of a worker's independent scan loops.
type Group struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// Cursor keeps a fixed upper bound across attempts, including replica handoff.
type Cursor[K any] struct {
	After  *K
	Cutoff time.Time
}

// Pass serializes local runs; periodic runs use a job-scoped cursor.
type Pass[K, T any] struct {
	gate     chan struct{}
	mu       sync.Mutex
	draining bool
	cancel   context.CancelFunc
	local    Cursor[K]
	pool     db.SystemReadRunner
	scan     func(context.Context, db.GlobalReader, time.Time, *K) ([]T, *K, error)
}

// Report describes a single tick, which may cover only part of a pass.
type Report struct {
	Pages, Scanned int
	PausedAtCursor bool
}

// New binds the metadata query to the pool providing its read-only system role.
func New[K, T any](pool db.SystemReadRunner, scan func(context.Context, db.GlobalReader, time.Time, *K) ([]T, *K, error)) *Pass[K, T] {
	return &Pass[K, T]{gate: make(chan struct{}, 1), pool: pool, scan: scan}
}

// Start launches each loop exactly once.
func (g *Group) Start(ctx context.Context, loops ...func(context.Context)) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cancel != nil {
		return errors.New("sweep: worker already started")
	}
	ctx, g.cancel = context.WithCancel(ctx)
	g.done = make(chan struct{})
	go func() {
		defer close(g.done)
		var wg sync.WaitGroup
		for _, loop := range loops {
			wg.Go(func() { loop(ctx) })
		}
		wg.Wait()
	}()
	return nil
}

// Stop cancels all loops and waits within the caller's deadline.
func (g *Group) Stop(ctx context.Context) error {
	g.mu.Lock()
	cancel, done := g.cancel, g.done
	g.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Every spaces ticks from completion and adds jitter to avoid synchronized replicas.
func Every[R any](interval time.Duration, logger *slog.Logger, run func(context.Context) (R, error)) func(context.Context) {
	return func(ctx context.Context) {
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(interval + jitter(interval)):
				if _, err := run(ctx); err != nil && ctx.Err() == nil {
					logger.WarnContext(ctx, "background scan failed", slog.Any("error", err))
				}
			}
		}
	}
}

func jitter(interval time.Duration) time.Duration {
	n, err := rand.Int(rand.Reader, big.NewInt(int64(interval/5)+1))
	if err != nil {
		return 0
	}
	return time.Duration(n.Int64())
}

// BeginDrain interrupts only the scan. Its River job must remain live to
// checkpoint the completed prefix, including when intake races with Stop.
func (p *Pass[K, T]) BeginDrain() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.draining = true
	if p.cancel != nil {
		p.cancel()
	}
}

func (p *Pass[K, T]) enter(ctx context.Context, cancel context.CancelFunc) error {
	select {
	case p.gate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.draining {
		cancel()
	}
	p.cancel = cancel
	return nil
}

func (p *Pass[K, T]) leave() {
	p.mu.Lock()
	p.cancel = nil
	p.mu.Unlock()
	<-p.gate
}

// Run uses the local cursor with the same checkpoint rules as Resume.
func (p *Pass[K, T]) Run(parent context.Context, clock func() time.Time, maxPages int, budget, readTimeout time.Duration,
	process func(context.Context, time.Time, []T, bool) *K,
) (Report, error) {
	return p.Resume(parent, &p.local, clock, maxPages, budget, readTimeout, process)
}

// CanAdvance checks the sweep budget after an attempt. Only the first item
// had the full budget; retry an interrupted later item first on the next tick.
func CanAdvance(ctx context.Context, first bool) bool {
	err := ctx.Err()
	return err == nil || first && errors.Is(err, context.DeadlineExceeded)
}

// Resume only checkpoints a successful read. A partial page must leave a
// contiguous prefix; the first page alone may advance past a slow first item.
func (p *Pass[K, T]) Resume(parent context.Context, cursor *Cursor[K], clock func() time.Time, maxPages int, budget, readTimeout time.Duration,
	process func(ctx context.Context, cutoff time.Time, page []T, firstPage bool) *K,
) (Report, error) {
	ctx, cancel := context.WithTimeout(parent, budget)
	defer cancel()
	var report Report
	if err := p.enter(ctx, cancel); err != nil {
		return report, err
	}
	defer p.leave()
	pos := *cursor
	if pos.Cutoff.IsZero() && clock != nil {
		pos.Cutoff = clock().UTC()
	}
	for range maxPages {
		page, next, err := p.read(ctx, &pos, readTimeout)
		if err != nil {
			return report.readFailure(parent, ctx, err)
		}
		report.Pages++
		report.Scanned += len(page)
		last := process(ctx, pos.Cutoff, page, report.Pages == 1)
		if parent.Err() != nil {
			return report, parent.Err()
		}
		if ctx.Err() != nil {
			return cursor.interrupted(report, pos.Cutoff, last, ctx.Err())
		}
		pos.After = next
		report.PausedAtCursor = next != nil
		if next == nil {
			*cursor = Cursor[K]{}
			break
		}
		*cursor = pos
	}
	return report, parent.Err()
}

func (r Report) readFailure(parent, scan context.Context, err error) (Report, error) {
	if parent.Err() != nil {
		return r, parent.Err()
	}
	if errors.Is(err, scan.Err()) && (r.Pages > 0 || errors.Is(scan.Err(), context.Canceled)) {
		r.PausedAtCursor = true
		return r, nil
	}
	return r, err
}

// A drain after discovery keeps the pass boundary even if the first item
// did not finish. Only a completed prefix moves the seek position.
func (c *Cursor[K]) interrupted(report Report, cutoff time.Time, last *K, cause error) (Report, error) {
	switch {
	case last != nil:
		*c = Cursor[K]{Cutoff: cutoff, After: last}
	case errors.Is(cause, context.Canceled):
		c.Cutoff = cutoff
	case report.Pages == 1:
		return report, cause
	}
	report.PausedAtCursor = true
	return report, nil
}

func (p *Pass[K, T]) read(ctx context.Context, cursor *Cursor[K], timeout time.Duration) ([]T, *K, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	var page []T
	var next *K
	readCtx, stop := context.WithTimeout(ctx, timeout)
	defer stop()
	err := p.pool.WithinSystemRead(readCtx, func(c context.Context, r db.GlobalReader) error {
		var scanErr error
		if cursor.Cutoff.IsZero() {
			cursor.Cutoff, scanErr = store.ScanClock(c, r)
			if scanErr != nil {
				return scanErr
			}
		}
		page, next, scanErr = p.scan(c, r, cursor.Cutoff, cursor.After)
		return scanErr
	})
	if err == nil {
		err = readCtx.Err()
	}
	return page, next, err
}
