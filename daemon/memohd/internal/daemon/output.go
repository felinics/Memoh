package daemon

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/terminal"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

// Allow one full cache prefix of retransmissions per channel. The daemon
// still serves the complete file by offset if the cache cannot keep up.
const maxReplayBytes = 1 << 20

var pushedChannels = [...]upstream.Channel{upstream.ChannelStdout, upstream.ChannelStderr}

// outputPusher pushes the output of running commands to the server cache by
// offset. The server appends a chunk only at the length it holds, so the
// cache stays a prefix of the output file; when the server holds another
// length, for example after it evicted the cache, the pusher continues from
// the length the server returns.
type outputPusher struct {
	mgr      *terminal.Manager
	log      *slog.Logger
	interval time.Duration
	// answerTimeout bounds the wait for the answer to one chunk.
	answerTimeout time.Duration
	newBackoff    func() *backoff
	wake          chan struct{}

	mu    sync.Mutex
	terms map[string]*pushState
}

// pushState tracks one terminal: the length the server is known to hold
// per channel, and whether the output is final.
type pushState struct {
	offsets map[upstream.Channel]int64
	// rewound counts bytes dropped by the server since this terminal started.
	rewound map[upstream.Channel]int64
	// limited marks the channels whose output is no longer pushed.
	limited map[upstream.Channel]bool
	ended   bool
	// backoff and notBefore put off the terminal after a chunk the server
	// could not take.
	backoff   *backoff
	notBefore time.Time
}

func newOutputPusher(mgr *terminal.Manager, log *slog.Logger, interval, answerTimeout time.Duration, newBackoff func() *backoff) *outputPusher {
	return &outputPusher{
		mgr:           mgr,
		log:           log,
		interval:      interval,
		answerTimeout: answerTimeout,
		newBackoff:    newBackoff,
		wake:          make(chan struct{}, 1),
		terms:         make(map[string]*pushState),
	}
}

// add starts pushing a terminal's output.
func (o *outputPusher) add(terminalID string) {
	o.mu.Lock()
	o.terms[terminalID] = &pushState{
		offsets: make(map[upstream.Channel]int64), rewound: make(map[upstream.Channel]int64),
		limited: make(map[upstream.Channel]bool), backoff: o.newBackoff(),
	}
	o.mu.Unlock()
	o.poke()
}

// end marks a terminal's output final; the pusher pushes what is left and
// then stops pushing it.
func (o *outputPusher) end(terminalID string) {
	o.mu.Lock()
	if st, ok := o.terms[terminalID]; ok {
		st.ended = true
	}
	o.mu.Unlock()
	o.poke()
}

// resync wakes the pusher after a connection is adopted.
func (o *outputPusher) resync() {
	o.poke()
}

// run pushes new output on the connection returned by conn until ctx ends.
func (o *outputPusher) run(ctx context.Context, conn func() upstream.Conn) {
	tick := time.NewTicker(o.interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-o.wake:
		}
		if c := conn(); c != nil {
			o.pushAll(ctx, c)
		}
	}
}

func (o *outputPusher) pushAll(ctx context.Context, c upstream.Conn) {
	o.mu.Lock()
	ids := make([]string, 0, len(o.terms))
	for id := range o.terms {
		ids = append(ids, id)
	}
	o.mu.Unlock()
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		done, err := o.pushTerminal(ctx, c, id)
		if err != nil {
			// The connection failed; the next connection continues from
			// the lengths already known.
			return
		}
		if done {
			o.mu.Lock()
			delete(o.terms, id)
			o.mu.Unlock()
		}
	}
}

// pushTerminal pushes the new output of one terminal and reports whether the
// terminal's output is final and fully pushed.
func (o *outputPusher) pushTerminal(ctx context.Context, c upstream.Conn, id string) (bool, error) {
	o.mu.Lock()
	st, ok := o.terms[id]
	if !ok {
		o.mu.Unlock()
		return false, nil
	}
	ended, waiting := st.ended, time.Now().Before(st.notBefore)
	o.mu.Unlock()
	if waiting {
		return false, nil
	}

	caughtUp := true
	for _, ch := range pushedChannels {
		pending, err := o.pushChannel(ctx, c, id, ch)
		if err != nil {
			return false, err
		}
		caughtUp = caughtUp && !pending
	}
	return ended && caughtUp, nil
}

// pushChannel pushes one chunk of a channel and reports whether output may
// remain to push.
func (o *outputPusher) pushChannel(ctx context.Context, c upstream.Conn, id string, ch upstream.Channel) (bool, error) {
	if o.isLimited(id, ch) {
		return false, nil
	}
	offset := o.offset(id, ch)
	data, readErr := o.mgr.ReadOutputAt(id, ch, offset, defaultPushChunkLen)
	if readErr != nil {
		// The file stays the source of truth; reads by offset report the
		// error to their callers, and the next poll tries again.
		o.log.WarnContext(ctx, "output not read for push",
			slog.String("terminal_id", id), slog.String("channel", ch.String()), slog.Any("error", readErr))
		return false, nil
	}
	if len(data) == 0 {
		return false, nil
	}
	pushCtx, cancel := context.WithTimeout(ctx, o.answerTimeout)
	defer cancel()
	ack, err := c.PushOutput(pushCtx, upstream.Chunk{TerminalID: id, Channel: ch, Offset: offset, Data: data})
	if err != nil {
		return o.handlePushError(ctx, id, ch, err, pushCtx.Err() != nil && ctx.Err() == nil)
	}
	o.resetDelay(id)
	// A rejection at the offset we offered means the channel reached its cache
	// limit. A different length is a resync after eviction and must be retried.
	if !ack.Accepted && ack.Length == offset {
		o.markLimited(id, ch)
		return false, nil
	}
	o.setOffset(id, ch, ack.Length)
	return true, nil
}

// handlePushError reports whether output may remain to push. It returns err
// if the connection failed; a refused chunk affects only its own terminal.
// The output file is not changed, and reads by offset still return it.
func (o *outputPusher) handlePushError(ctx context.Context, id string, ch upstream.Channel, err error, timedOut bool) (bool, error) {
	if _, ok := errors.AsType[*upstream.RejectedError](err); ok {
		o.log.ErrorContext(ctx, "output rejected; it is kept locally and no longer pushed",
			slog.String("terminal_id", id), slog.String("channel", ch.String()), slog.Any("error", err))
		o.markLimited(id, ch)
		return false, nil
	}
	if !errors.Is(err, upstream.ErrRetry) && !timedOut {
		return true, err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if st, ok := o.terms[id]; ok {
		st.notBefore = time.Now().Add(st.backoff.next())
	}
	return true, nil
}

func (o *outputPusher) resetDelay(id string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if st, ok := o.terms[id]; ok {
		st.backoff.reset()
	}
}

func (o *outputPusher) offset(id string, ch upstream.Channel) int64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	if st, ok := o.terms[id]; ok {
		return st.offsets[ch]
	}
	return 0
}

func (o *outputPusher) setOffset(id string, ch upstream.Channel, n int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if st, ok := o.terms[id]; ok {
		// Fitting an arbitrary number of live prefixes in a bounded cache
		// is impossible. Don't keep retransmitting if they evict each other.
		if n < 0 || st.offsets[ch]-n > maxReplayBytes-st.rewound[ch] {
			st.limited[ch] = true
			return
		}
		if n < st.offsets[ch] {
			st.rewound[ch] += st.offsets[ch] - n
		}
		st.offsets[ch] = n
	}
}

func (o *outputPusher) markLimited(id string, ch upstream.Channel) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if st, ok := o.terms[id]; ok {
		st.limited[ch] = true
	}
}

func (o *outputPusher) isLimited(id string, ch upstream.Channel) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	st, ok := o.terms[id]
	return ok && st.limited[ch]
}

func (o *outputPusher) poke() {
	select {
	case o.wake <- struct{}{}:
	default:
	}
}
