package sessionoperator

import (
	"context"
	"sync"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const maxStreamHubFrames = 4096

type streamHubKey struct {
	tenantID  uuid.UUID
	sessionID public.SessionID
	messageID string
}

type streamHub struct {
	mu        sync.Mutex
	maxFrames int
	entries   map[streamHubKey]*streamEntry
}

type watchStep struct {
	batch    []store.TurnFrame
	overflow bool
	done     bool
	res      *store.TurnResult
	runErr   error
	pull     bool
	waitCh   chan struct{}
}

type streamEntry struct {
	mu        sync.Mutex
	maxFrames int
	frames    []store.TurnFrame
	result    *store.TurnResult
	err       error
	done      bool
	overflow  bool
	reading   bool
	changed   chan struct{}
	refs      int

	// Owned exclusively by the single goroutine holding reading == true,
	// and closed by release() only after refs drops to zero.
	sub         *redis.SignalSubscription
	streamID    string
	after       string
	readPending bool
}

func (h *streamHub) acquire(
	key store.TurnKey,
	messageID string,
) (*streamEntry, bool) {
	hk := streamHubKey{tenantID: key.TenantID, sessionID: key.SessionID, messageID: messageID}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.entries == nil {
		h.entries = make(map[streamHubKey]*streamEntry)
	}
	if existing, ok := h.entries[hk]; ok {
		existing.mu.Lock()
		overflow := existing.overflow
		reusable := !overflow && (!existing.done || existing.err == nil)
		existing.mu.Unlock()
		if reusable {
			existing.refs++
			return existing, true
		}
		if overflow {
			return nil, false
		}
	}
	maxFrames := h.maxFrames
	if maxFrames <= 0 {
		maxFrames = maxStreamHubFrames
	}
	entry := &streamEntry{
		maxFrames: maxFrames,
		changed:   make(chan struct{}),
		refs:      1,
	}
	h.entries[hk] = entry
	return entry, true
}

func detachedHubContext(ctx, observers context.Context) (context.Context, context.CancelFunc) {
	pumpCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	if observers == nil {
		return pumpCtx, cancel
	}
	if observers.Err() != nil {
		cancel()
		return pumpCtx, cancel
	}
	stop := context.AfterFunc(observers, cancel)
	return pumpCtx, func() {
		stop()
		cancel()
	}
}

func (h *streamHub) release(ctx context.Context, s *Operator, key store.TurnKey, messageID string, entry *streamEntry) {
	hk := streamHubKey{tenantID: key.TenantID, sessionID: key.SessionID, messageID: messageID}
	h.mu.Lock()
	entry.refs--
	var sub *redis.SignalSubscription
	if entry.refs <= 0 {
		if h.entries[hk] == entry {
			delete(h.entries, hk)
		}
		entry.mu.Lock()
		sub = entry.sub
		entry.sub = nil
		entry.mu.Unlock()
	}
	h.mu.Unlock()
	if sub != nil {
		turncontrol.CloseSubscription(context.WithoutCancel(ctx), s.logger, sub)
	}
}

func (e *streamEntry) pullOnce(
	ctx context.Context,
	key store.TurnKey,
	messageID string,
	turns *store.TurnStore,
) error {
	defer e.releaseReader()
	ready, err := e.preparePull(ctx, key, messageID, turns)
	if err != nil || !ready {
		return err
	}
	page, readErr := turns.Read(ctx, key, e.streamID, e.after)
	if readErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		e.finish(nil, readErr)
		return nil
	}
	e.applyPulledPage(page)
	return nil
}

func (e *streamEntry) preparePull(
	ctx context.Context,
	key store.TurnKey,
	messageID string,
	turns *store.TurnStore,
) (bool, error) {
	if e.sub == nil {
		sub, err := turns.Subscribe(ctx, key)
		if err != nil {
			return e.handlePullErr(ctx, err)
		}
		e.mu.Lock()
		e.sub = sub
		e.mu.Unlock()
		e.streamID = messageID
		e.readPending = true
		return true, nil
	}
	if e.readPending {
		return true, nil
	}
	signal, nextErr := e.sub.Next(ctx)
	if nextErr != nil {
		return e.handlePullErr(ctx, subscriptionError(nextErr))
	}
	if signal.Reconnected {
		e.streamID = messageID
	}
	e.readPending = true
	return true, nil
}

func (e *streamEntry) handlePullErr(ctx context.Context, err error) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	e.finish(nil, err)
	return false, nil
}

func (e *streamEntry) applyPulledPage(page store.TurnPage) {
	e.streamID = page.StreamID
	if len(page.Frames) > 0 {
		e.after = page.Frames[len(page.Frames)-1].Offset
	}
	e.readPending = len(page.Frames) >= store.FramePageSize
	if page.Result != nil {
		e.appendAndFinish(page.Frames, page.Result)
		return
	}
	if len(page.Frames) > 0 {
		e.appendFrames(page.Frames)
	}
}

func (e *streamEntry) releaseReader() {
	e.mu.Lock()
	e.reading = false
	close(e.changed)
	e.changed = make(chan struct{})
	e.mu.Unlock()
}

func (e *streamEntry) appendFrames(frames []store.TurnFrame) {
	e.mu.Lock()
	if len(e.frames)+len(frames) > e.maxFrames {
		e.overflow = true
	} else {
		e.frames = append(e.frames, frames...)
	}
	close(e.changed)
	e.changed = make(chan struct{})
	e.mu.Unlock()
}

func (e *streamEntry) appendAndFinish(frames []store.TurnFrame, res *store.TurnResult) {
	e.mu.Lock()
	if len(e.frames)+len(frames) > e.maxFrames {
		e.overflow = true
		close(e.changed)
		e.changed = make(chan struct{})
		e.mu.Unlock()
		return
	}
	if len(frames) > 0 {
		e.frames = append(e.frames, frames...)
	}
	resCopy := *res
	e.result = &resCopy
	e.done = true
	close(e.changed)
	e.changed = make(chan struct{})
	e.mu.Unlock()
}

func (e *streamEntry) finish(res *store.TurnResult, err error) {
	e.mu.Lock()
	if res != nil {
		resCopy := *res
		e.result = &resCopy
	}
	e.err = err
	e.done = true
	close(e.changed)
	e.changed = make(chan struct{})
	e.mu.Unlock()
}

func (s *Operator) watchShared(
	ctx context.Context,
	key store.TurnKey,
	messageID string,
	emit func(op.Event) error,
) (op.Settlement, error) {
	entry, joined := s.streams.acquire(key, messageID)
	if !joined {
		return s.watchDirect(ctx, key, messageID, "", emit)
	}
	released := false
	releaseOnce := func() {
		if !released {
			released = true
			s.streams.release(ctx, s, key, messageID, entry)
		}
	}
	defer releaseOnce()

	idx := 0
	lastOffset := ""
	for {
		step := entry.nextStep(&idx)
		switch {
		case len(step.batch) > 0:
			var err error
			if lastOffset, err = emitFrameBatch(ctx, step.batch, lastOffset, emit); err != nil {
				return op.Settlement{}, err
			}
		case step.overflow:
			releaseOnce()
			return s.watchDirect(ctx, key, messageID, lastOffset, emit)
		case step.done:
			return finishWatchEntry(messageID, step.res, step.runErr, emit)
		case step.pull:
			if err := entry.pullOnce(ctx, key, messageID, s.turns); err != nil {
				return op.Settlement{}, err
			}
		default:
			select {
			case <-step.waitCh:
			case <-ctx.Done():
				return op.Settlement{}, ctx.Err()
			}
		}
	}
}

func (e *streamEntry) nextStep(idx *int) watchStep {
	e.mu.Lock()
	defer e.mu.Unlock()
	if *idx < len(e.frames) {
		batch := e.frames[*idx:]
		*idx = len(e.frames)
		return watchStep{batch: batch}
	}
	if e.overflow {
		return watchStep{overflow: true}
	}
	if e.done {
		return watchStep{done: true, res: e.result, runErr: e.err}
	}
	if !e.reading {
		e.reading = true
		return watchStep{pull: true}
	}
	return watchStep{waitCh: e.changed}
}

func emitFrameBatch(ctx context.Context, batch []store.TurnFrame, lastOffset string, emit func(op.Event) error) (string, error) {
	for _, frame := range batch {
		if err := turnview.EmitFrame(frame, emit); err != nil {
			return lastOffset, err
		}
		lastOffset = frame.Offset
		if err := ctx.Err(); err != nil {
			return lastOffset, err
		}
	}
	return lastOffset, nil
}

func finishWatchEntry(messageID string, res *store.TurnResult, runErr error, emit func(op.Event) error) (op.Settlement, error) {
	if runErr != nil {
		return op.Settlement{}, runErr
	}
	if res != nil {
		return emitResult(messageID, *res, emit)
	}
	return op.Settlement{}, nil
}
