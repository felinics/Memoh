package terminal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
)

// defaultViewerLease is how long a viewer counts after its last update.
// Whoever sends the updates must repeat them well within this time.
const defaultViewerLease = 30 * time.Second

// maxDimension is the largest number of rows or columns that every platform
// accepts.
const maxDimension = math.MaxInt16

// Limit simultaneous leases and the work of computing the smallest window.
// An expired or detached identity never reserves a slot.
const maxViewerIDs = 256

var (
	// ErrNotInteractive reports that no interactive terminal with the
	// requested ID is running.
	ErrNotInteractive = errors.New("terminal: not a running interactive terminal")
	// ErrInvalidViewer reports a viewer update with a missing or
	// out-of-range field.
	ErrInvalidViewer = errors.New("terminal: invalid viewer update")
	// ErrViewerLimit means all leases are currently active. Existing viewers
	// can still resize, renew or detach.
	ErrViewerLimit = errors.New("terminal: simultaneous viewer limit reached")
)

// ViewerUpdate is what one viewer of an interactive terminal last reported.
// Updates may arrive late, repeatedly, and out of order; the one with the
// largest (Session, Seq) counts.
type ViewerUpdate struct {
	// ViewerID identifies the viewer across its sessions.
	ViewerID string
	// Session grows each time the viewer attaches; Seq grows with each
	// change within a session. Both start at 1.
	Session int64
	Seq     int64
	// Detach reports that the viewer left; Size is then ignored.
	Detach bool
	// Size is the viewer's window size.
	Size proc.Size
}

// viewers sets the size of one interactive terminal to the smallest rows and
// the smallest columns of its attached viewers. A viewer that is neither
// updated nor detached for the length of the lease is removed, because a
// closed window or a lost connection reports nothing.
type viewers struct {
	resize  func(proc.Size) error
	onError func(error)
	lease   time.Duration

	mu     sync.Mutex
	closed bool
	// size is the size the terminal has.
	size proc.Size
	// All live leases fit in seen. Idle entries may stay until a new viewer
	// needs their slot. Spill their ordering information before reuse.
	seen map[string]viewer
	// Only updates may write seen. Timers and close take mu alone, so
	// history lookup and spill cannot block termination or lease expiry.
	updates sync.Mutex
	history *store.ViewerHistory
	// One timer tracks the earliest live lease or, with no viewers, idleAt.
	timer       *time.Timer
	idleTimeout time.Duration
	idleAt      time.Time
	idle        chan struct{}
}

// viewer is the latest update of one viewer.
type viewer struct {
	session, seq int64
	detached     bool
	size         proc.Size
	// deadline is when the lease expires.
	deadline time.Time
}

// UpdateViewer applies a viewer's update and adjusts the terminal size.
// Repeating the viewer's latest update renews its lease, and attaches it
// again if the lease had expired. An outdated update has no effect and is not
// an error.
func (m *Manager) UpdateViewer(ctx context.Context, terminalID string, u ViewerUpdate) error {
	if err := ValidateID(terminalID); err != nil {
		return err
	}
	if err := u.validate(); err != nil {
		return err
	}
	m.mu.Lock()
	t := m.running[terminalID]
	m.mu.Unlock()
	if t == nil || t.viewers == nil {
		return fmt.Errorf("%w: %s", ErrNotInteractive, terminalID)
	}
	if err := t.viewers.update(ctx, u); err != nil {
		return fmt.Errorf("terminal: update viewer of %s: %w", terminalID, err)
	}
	return nil
}

func newViewers(size proc.Size, lease time.Duration, resize func(proc.Size) error, onError func(error)) *viewers {
	return &viewers{resize: resize, onError: onError, lease: lease, size: size, seen: make(map[string]viewer)}
}

func (v *viewers) update(ctx context.Context, u ViewerUpdate) error {
	v.updates.Lock()
	defer v.updates.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	v.mu.Lock()
	closed := v.closed
	v.mu.Unlock()
	if closed {
		return ErrNotInteractive
	}
	latest, cached := v.seen[u.ViewerID]
	// A history miss may need both a lookup and an eviction. Share the
	// caller's deadline and a single local I/O budget across those operations.
	if !cached && len(v.seen) >= maxViewerIDs {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Second)
		defer cancel()
	}
	if !cached && v.history != nil {
		mark, err := v.history.Lookup(ctx, u.ViewerID)
		if err != nil {
			return err
		}
		latest = viewer{session: mark.Session, seq: mark.Seq, detached: mark.Detached, size: mark.Size}
	}
	order := cmp.Or(cmp.Compare(u.Session, latest.session), cmp.Compare(u.Seq, latest.seq))
	if order < 0 {
		return nil
	}
	if order == 0 && latest.detached {
		return v.retryDetach()
	}
	if order > 0 {
		latest = viewer{session: u.Session, seq: u.Seq, detached: u.Detach, size: u.Size}
	}
	return v.install(ctx, u.ViewerID, latest, cached)
}

// The revision survives a failed resize. Retry the effective size without
// renewing a lease or moving the idle deadline.
func (v *viewers) retryDetach() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return ErrNotInteractive
	}
	return v.settle(time.Now())
}

// Save an inactive viewer's last accepted revision before replacing it.
// Nothing leaves the cache if writing the revision fails.
func (v *viewers) install(ctx context.Context, id string, next viewer, cached bool) error {
	var evict string
	if !cached && len(v.seen) >= maxViewerIDs {
		if next.detached {
			return v.spill(ctx, id, next)
		}
		now := time.Now()
		for key, w := range v.seen {
			if w.detached || !now.Before(w.deadline) {
				evict = key
				break
			}
		}
		if evict == "" {
			return ErrViewerLimit
		}
		if err := v.spill(ctx, evict, v.seen[evict]); err != nil {
			return err
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return ErrNotInteractive
	}
	if evict != "" {
		delete(v.seen, evict)
	}
	now := time.Now()
	next.deadline = now.Add(v.lease)
	v.seen[strings.Clone(id)] = next
	return v.settle(now)
}

func (v *viewers) spill(ctx context.Context, id string, w viewer) error {
	if v.history == nil {
		h, err := store.OpenViewerHistory(ctx)
		if err != nil {
			return err
		}
		v.history = h
	}
	mark := store.ViewerMark{Session: w.session, Seq: w.seq, Detached: w.detached, Size: w.size}
	return v.history.Save(ctx, id, mark)
}

// watchIdle is called before the first viewer can attach.
func (v *viewers) watchIdle(timeout time.Duration) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.idleTimeout, v.idle = timeout, make(chan struct{})
	v.waitForViewer(time.Now())
}

// expire rechecks the deadline under the same lock as attach. A callback
// already running when the timer was reset must not end a new session.
func (v *viewers) expire() {
	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()
		return
	}
	now := time.Now()
	if !v.idleAt.IsZero() && !now.Before(v.idleAt) {
		// Prevent any reattach before waking the process supervisor.
		v.closeLocked()
		close(v.idle)
		v.mu.Unlock()
		return
	}
	err := v.settle(now)
	v.mu.Unlock()
	if err != nil {
		v.onError(fmt.Errorf("terminal: resize after a viewer expired: %w", err))
	}
}

// settle gives the terminal the size of the viewers attached at now and sets
// the timer for the next lease to expire. Without viewers the terminal keeps
// its size. The caller holds mu.
func (v *viewers) settle(now time.Time) error {
	var next time.Time
	size := proc.Size{Rows: maxDimension, Cols: maxDimension}
	for _, w := range v.seen {
		if w.detached || !now.Before(w.deadline) {
			continue
		}
		size.Rows = min(size.Rows, w.size.Rows)
		size.Cols = min(size.Cols, w.size.Cols)
		if next.IsZero() || w.deadline.Before(next) {
			next = w.deadline
		}
	}
	if next.IsZero() {
		v.waitForViewer(now)
		return nil
	}
	v.idleAt = time.Time{}
	v.schedule(next.Sub(now))
	if size == v.size {
		return nil
	}
	if err := v.resize(size); err != nil {
		return err
	}
	v.size = size
	return nil
}

// Repeated detach messages do not extend an existing idle period.
func (v *viewers) waitForViewer(now time.Time) {
	if v.idleTimeout > 0 && v.idleAt.IsZero() {
		v.idleAt = now.Add(v.idleTimeout)
		v.schedule(v.idleTimeout)
	}
}

func (v *viewers) schedule(wait time.Duration) {
	if v.timer == nil {
		v.timer = time.AfterFunc(wait, v.expire)
	} else {
		v.timer.Reset(wait)
	}
}

// close stops all changes to the terminal size. Call it before the
// pseudo-terminal is closed: once it returns, no resize is running.
func (v *viewers) close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closeLocked()
}

func (v *viewers) closeLocked() {
	if v.closed {
		return
	}
	v.closed = true
	if v.timer != nil {
		v.timer.Stop()
	}
	// Usually there was no overflow. Never wait here for an update: it
	// can be in SQLite or waiting for mu to install a lease.
	if v.updates.TryLock() {
		empty := v.history == nil
		v.updates.Unlock()
		if empty {
			return
		}
	}
	go v.forget()
}

// Only the first close schedules cleanup. No later update can open history.
func (v *viewers) forget() {
	v.updates.Lock()
	h := v.history
	v.history = nil
	v.updates.Unlock()
	if h != nil {
		if err := h.Close(); err != nil {
			v.onError(err)
		}
	}
}

func (u ViewerUpdate) validate() error {
	switch {
	case u.ViewerID == "" || len(u.ViewerID) > maxIDLength:
		return fmt.Errorf("%w: viewer ID of %d bytes", ErrInvalidViewer, len(u.ViewerID))
	case u.Session < 1 || u.Seq < 1:
		return fmt.Errorf("%w: session %d, sequence %d", ErrInvalidViewer, u.Session, u.Seq)
	case !u.Detach && (u.Size.Rows < 1 || u.Size.Rows > maxDimension || u.Size.Cols < 1 || u.Size.Cols > maxDimension):
		return fmt.Errorf("%w: %d rows, %d columns", ErrInvalidViewer, u.Size.Rows, u.Size.Cols)
	}
	return nil
}
