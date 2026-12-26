package terminal

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
)

// Write outcomes.
const (
	// WriteApplied means the process's input took all of the data, now or
	// when the write was first received.
	WriteApplied WriteStatus = iota + 1
	// WriteNotApplied means none of the data was or will be applied.
	WriteNotApplied
	// WriteUnknown means some of the data may have been applied, or may still
	// be applied.
	WriteUnknown
)

// writeTimeout bounds the wait for a process that does not read its input,
// because later commands for the terminal, such as a kill, wait meanwhile.
const writeTimeout = 3 * time.Second

// Write IDs have no order or expiry. Forgetting any outcome, including a
// refusal, would allow a late retry to apply input. These limits count all
// outcomes for the entire run, including writes received before a spawn.
const (
	maxTerminalWrites = 1 << 18
	maxRunWrites      = 1 << 20
	maxWriteTerminals = 1 << 14
)

// ErrNoStdin reports a terminal without a separately closable input pipe.
var ErrNoStdin = errors.New("terminal: no standard input pipe")

// WriteStatus is the outcome of Write.
type WriteStatus int

// Write writes data to the input of a running terminal once per writeID in
// this daemon run. A repeated write returns the outcome of the first, even
// after the process ended or its input became writable again. Once a history
// is full, new IDs in its scope stay refused until the next daemon run.
func (m *Manager) Write(_ context.Context, terminalID string, writeID uuid.UUID, data []byte) (WriteStatus, error) {
	if err := ValidateID(terminalID); err != nil {
		return 0, err
	}
	unlock := m.lock(terminalID)
	done, status, pipe := m.beginWrite(terminalID, writeID, data)
	if done == nil {
		unlock()
		return status, nil
	}
	if pipe {
		// Registration is complete. A kill must be able to interrupt a
		// blocked pipe writer without first waiting for the write timeout.
		unlock()
	} else {
		defer unlock()
	}
	timer := time.NewTimer(writeTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.writes[terminalID][writeID], nil
}

// CloseStdin ends the input of a pipe-based command without closing its
// output. A pipe writer releases the terminal lock before waiting for I/O.
// The write history remains valid after EOF.
func (m *Manager) CloseStdin(ctx context.Context, terminalID string) error {
	if err := ValidateID(terminalID); err != nil {
		return err
	}
	defer m.lock(terminalID)()
	m.mu.Lock()
	t := m.running[terminalID]
	if t == nil {
		m.mu.Unlock()
		return m.checkEndedInput(ctx, terminalID)
	}
	stdin := t.p.Stdin()
	if stdin == nil {
		m.mu.Unlock()
		return ErrNoStdin
	}
	t.stdinClosed = true
	m.mu.Unlock()
	if err := stdin.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		return err
	}
	return nil
}

// A close reply can be lost just as the command finishes on EOF.
func (m *Manager) checkEndedInput(ctx context.Context, terminalID string) error {
	rec, err := m.store.Get(ctx, terminalID)
	if errors.Is(err, store.ErrNotFound) {
		return ErrUnknownTerminal
	}
	if err != nil {
		return err
	}
	if !rec.Ended {
		return ErrNoStdin
	}
	var result recordedResult
	if err = json.Unmarshal(rec.Result, &result); err != nil {
		return err
	}
	if !result.Stdin {
		return ErrNoStdin
	}
	return nil
}

// beginWrite starts a write and returns a channel that is closed once it
// ends, or nil and the outcome if nothing is written. The outcome of a write
// is unknown until it ends.
func (m *Manager) beginWrite(terminalID string, writeID uuid.UUID, data []byte) (<-chan struct{}, WriteStatus, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	history := m.writes[terminalID]
	if seen, repeated := history[writeID]; repeated {
		return nil, seen, false
	}
	// All three counts are monotonic. A refusal at capacity needs no entry:
	// the same limit will also reject every retry of this previously unseen ID.
	if len(history) >= maxTerminalWrites || m.writeCount >= maxRunWrites || (history == nil && len(m.writes) >= maxWriteTerminals) {
		return nil, WriteNotApplied, false
	}
	if history == nil {
		history = make(map[uuid.UUID]WriteStatus)
		m.writes[strings.Clone(terminalID)] = history
	}
	m.writeCount++
	t := m.running[terminalID]
	input, pipe := t.input()
	if m.closed || input == nil {
		// A delayed retry must not apply input we already refused.
		history[writeID] = WriteNotApplied
		return nil, WriteNotApplied, false
	}
	history[writeID] = WriteUnknown
	t.writing = true
	done := make(chan struct{})
	// A timed-out write may still be using the bytes when its caller returns.
	data = bytes.Clone(data)
	go func() {
		defer close(done)
		n, err := input.Write(data)
		m.mu.Lock()
		defer m.mu.Unlock()
		t.writing = false
		if err == nil && n == len(data) {
			history[writeID] = WriteApplied
		}
	}()
	return done, 0, pipe
}

// input returns the available writer and whether it is a pipe. Manager.mu
// guards both the in-flight write and the input close.
func (t *term) input() (io.Writer, bool) {
	if t == nil || t.writing || t.stdinClosed {
		return nil, false
	}
	if pty := t.p.PTY(); pty != nil {
		return pty, false
	}
	if stdin := t.p.Stdin(); stdin != nil {
		return stdin, true
	}
	return nil, false
}
