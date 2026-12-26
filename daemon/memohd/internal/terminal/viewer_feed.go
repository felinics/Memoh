package terminal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
)

// Bound both the number of records and their combined output (at most 1 MiB).
const (
	feedCapacity = 256
	feedReadSize = 4096
)

var (
	// ErrSnapshotRequired means at least one record after the cursor has been evicted.
	ErrSnapshotRequired = errors.New("terminal: screen snapshot required")
	// ErrInvalidCursor means the viewer reported a sequence beyond the end of the feed.
	ErrInvalidCursor = errors.New("terminal: cursor ahead of output")
)

// ViewerDelta is one change to an interactive terminal. The first record gives
// the initial size. Later records carry either a new size or raw output bytes
// in an immutable string, which may split an escape sequence or a UTF-8 rune.
type ViewerDelta struct {
	Seq    uint64
	Size   proc.Size
	Output string
}

// ViewerFeed keeps recent output and effective resizes of one terminal.
// Each viewer supplies its own last applied sequence. A stalled viewer cannot
// hold up PTY reads or consume space in a per-viewer queue.
type ViewerFeed struct {
	mu      sync.Mutex
	records [feedCapacity]ViewerDelta
	seq     uint64
	changed chan struct{}
	drained chan struct{}
	end     error
}

type finishedFeed struct {
	id   string
	feed *ViewerFeed
}

// ReadViewer returns immediately so the caller can process a write or kill
// on the same command queue. A zero sequence with no error means caught up.
func (m *Manager) ReadViewer(id string, after uint64) (ViewerDelta, error) {
	if err := ValidateID(id); err != nil {
		return ViewerDelta{}, err
	}
	m.mu.Lock()
	var feed *ViewerFeed
	if t := m.running[id]; t != nil {
		feed = t.feed
	} else {
		for _, item := range m.recentFeeds {
			if item.id == id {
				feed = item.feed
				break
			}
		}
	}
	m.mu.Unlock()
	if feed == nil {
		return ViewerDelta{}, ErrNotInteractive
	}
	feed.mu.Lock()
	defer feed.mu.Unlock()
	return feed.nextLocked(after)
}

// StartWithFeed starts an interactive terminal and gives its feed exclusive
// ownership of PTY reads. Use Write, UpdateViewer and Kill to control it.
// Start and Spawn leave PTY reads to their existing callers.
func (m *Manager) StartWithFeed(ctx context.Context, req Request) (*ViewerFeed, error) {
	if req.Spec.TTY == nil {
		return nil, ErrNotInteractive
	}
	feed := &ViewerFeed{}
	if _, err := m.startRequest(ctx, req, feed); err != nil {
		return nil, err
	}
	return feed, nil
}

// Next returns the record immediately after the viewer's last applied sequence
// (zero for a fresh terminal). It waits if the viewer is caught up. It never
// skips a missing record. Once the PTY ends, buffered records precede io.EOF.
func (f *ViewerFeed) Next(ctx context.Context, after uint64) (ViewerDelta, error) {
	for {
		if err := ctx.Err(); err != nil {
			return ViewerDelta{}, err
		}
		f.mu.Lock()
		if after != f.seq || f.end != nil {
			d, err := f.nextLocked(after)
			f.mu.Unlock()
			return d, err
		}
		// Install the shared wakeup before releasing the lock. Even the last
		// output of a now quiet terminal must wake everyone waiting here.
		if f.changed == nil {
			f.changed = make(chan struct{})
		}
		changed := f.changed
		f.mu.Unlock()
		select {
		case <-ctx.Done():
			return ViewerDelta{}, ctx.Err()
		case <-changed:
		}
	}
}

func (f *ViewerFeed) nextLocked(after uint64) (ViewerDelta, error) {
	switch {
	case after > f.seq:
		return ViewerDelta{}, ErrInvalidCursor
	case f.seq-after > feedCapacity:
		return ViewerDelta{}, ErrSnapshotRequired
	case after == f.seq:
		return ViewerDelta{}, f.end
	default:
		return f.records[after%feedCapacity], nil
	}
}

func (f *ViewerFeed) append(d ViewerDelta) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.end != nil {
		return
	}
	d.Seq = f.seq + 1
	f.records[f.seq%feedCapacity] = d
	f.seq = d.Seq
	f.notifyLocked()
}

func (f *ViewerFeed) notifyLocked() {
	if f.changed != nil {
		close(f.changed)
		f.changed = nil
	}
}

// Start reading while the command is still held, even if no viewer has attached.
func (f *ViewerFeed) start(pty *proc.PTY, size proc.Size) {
	f.drained = make(chan struct{})
	f.append(ViewerDelta{Size: size})
	go f.drain(pty)
}

func (f *ViewerFeed) drain(pty *proc.PTY) {
	defer close(f.drained)
	buf := make([]byte, feedReadSize)
	for {
		n, err := pty.Read(buf)
		if n > 0 {
			f.append(ViewerDelta{Output: string(buf[:n])})
		}
		if err != nil {
			// Linux reports EIO once the slave closes. Kill closes the master.
			if errors.Is(err, syscall.EIO) || errors.Is(err, os.ErrClosed) || errors.Is(err, io.EOF) {
				err = io.EOF
			} else {
				err = fmt.Errorf("terminal: read PTY: %w", err)
			}
			f.mu.Lock()
			if f.end == nil {
				f.end = err
			}
			f.notifyLocked()
			f.mu.Unlock()
			return
		}
	}
}

// Stop writers immediately on exit, kill or timeout. Allow the feed to
// drain bytes that already reached the master before closing the reader.
func (t *term) stopWriters() error {
	group, ok := t.p.(interface{ KillGroup() error })
	if t.feed == nil || !ok {
		return t.p.Kill()
	}
	err := group.KillGroup()
	t.feed.awaitDrain(time.Second)
	_ = t.p.PTY().Close()
	return err
}

func (f *ViewerFeed) awaitDrain(limit time.Duration) {
	select {
	case <-f.drained:
		return
	case <-time.After(limit):
	}
	// A forced close must not turn truncated output into a clean EOF.
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.end == nil {
		f.end = ErrSnapshotRequired
		f.notifyLocked()
	}
}
