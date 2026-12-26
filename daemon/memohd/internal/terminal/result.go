package terminal

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
)

// Freeze the first result and its event before the transaction. A retry
// writes exactly those bytes, never rerunning the program or sampling it again.
type finalRecord struct {
	result []byte
	event  store.Event
}

func encodeResult(id string, res recordedResult) (finalRecord, error) {
	result, err := json.Marshal(res)
	if err != nil {
		return finalRecord{}, fmt.Errorf("terminal: encode result of %s: %w", id, err)
	}
	event, err := newEvent(id, res.Result)
	if err != nil {
		return finalRecord{}, err
	}
	return finalRecord{result: result, event: event}, nil
}

func (m *Manager) recordResult(ctx context.Context, id string, res recordedResult) error {
	r, err := encodeResult(id, res)
	if err != nil {
		return err
	}
	return m.store.Finish(ctx, id, r.result, r.event)
}

func (m *Manager) persistExit(ctx context.Context, t *term, res recordedResult) error {
	r, err := encodeResult(t.id, res)
	if err != nil {
		return err
	}
	if err = m.commitExit(ctx, t, r); err == nil || errors.Is(err, store.ErrEnded) || errors.Is(err, store.ErrNotFound) {
		return err
	}
	if !m.beginWork() {
		// Close already owns the last attempt. Do not register more background work.
		return m.commitExit(ctx, t, r)
	}
	go m.retryExit(ctx, t, r)
	return err
}

func (m *Manager) commitExit(ctx context.Context, t *term, r finalRecord) error {
	err := m.store.Finish(ctx, t.id, r.result, r.event)
	if errors.Is(err, store.ErrEnded) {
		// A commit may have succeeded despite a lost acknowledgement.
		original, readErr := m.store.Get(ctx, t.id)
		if readErr != nil {
			return readErr
		}
		if !bytes.Equal(original.Result, r.result) {
			return err
		}
	} else if err != nil {
		return err
	}
	m.untrack(t)
	return nil
}

// Keep the terminal in reconnect snapshots until the result and event are
// committed together. Shutdown makes one final attempt, without blocking
// other command queues on an unavailable disk.
func (m *Manager) retryExit(ctx context.Context, t *term, r finalRecord) {
	defer m.work.Done()
	for delay := 100 * time.Millisecond; ; delay = min(2*delay, 5*time.Second) {
		closing := false
		select {
		case <-m.closing:
			closing = true
		case <-time.After(delay):
		}
		err := m.commitExit(ctx, t, r)
		if err == nil {
			return
		}
		if closing || errors.Is(err, store.ErrEnded) || errors.Is(err, store.ErrNotFound) {
			m.reportError(t.id, err)
			return
		}
	}
}
