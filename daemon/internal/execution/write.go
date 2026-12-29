package execution

import (
	"bytes"
	"context"
	"io"
	"strings"
	"time"
	"uuid"
)

// Write outcomes.
const (
	WriteApplied WriteStatus = iota + 1
	WriteNotApplied
	WriteUnknown
)

const (
	writeTimeout       = 3 * time.Second
	maxExecutionWrites = 1 << 18
	maxRunWrites       = 1 << 20
	maxWriteExecutions = 1 << 14
)

// WriteStatus is the outcome of Write.
type WriteStatus int

// Write delivers raw bytes to a live terminal PTY at most once per writeID
// within this daemon boot.
func (m *Manager) Write(_ context.Context, executionID string, writeID uuid.UUID, data []byte) (WriteStatus, error) {
	if err := ValidateID(executionID); err != nil {
		return 0, err
	}
	if writeID == uuid.Nil() || len(data) == 0 {
		return WriteNotApplied, nil
	}
	unlock := m.lock(executionID)
	m.mu.Lock()
	t := m.running[executionID]
	input := t.input()
	m.mu.Unlock()
	if input == nil {
		defer unlock()
		return m.admit(executionID, writeID, false), nil
	}

	data = bytes.Clone(data)
	started := make(chan struct{})
	done := make(chan struct{})
	var status WriteStatus
	go func() {
		defer close(done)
		status = m.admit(executionID, writeID, true)
		close(started)
		if status != 0 {
			return
		}
		n, writeErr := input.Write(data)
		m.finishWrite(t, writeID, writeErr == nil && n == len(data))
	}()
	<-started
	unlock()
	if status != 0 {
		return status, nil
	}
	return m.awaitWrite(executionID, writeID, done), nil
}

func (m *Manager) finishWrite(t *trackedExecution, writeID uuid.UUID, complete bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t.writing = false
	if complete {
		m.writes[t.id][writeID] = WriteApplied
	}
}

func (m *Manager) awaitWrite(executionID string, writeID uuid.UUID, done <-chan struct{}) WriteStatus {
	timer := time.NewTimer(writeTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.writes[executionID][writeID]
}

func (m *Manager) admit(executionID string, writeID uuid.UUID, available bool) WriteStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.running[executionID]
	history := m.writes[executionID]
	if seen, repeated := history[writeID]; repeated {
		return seen
	}
	full := len(history) >= maxExecutionWrites || m.writeCount >= maxRunWrites || (history == nil && len(m.writes) >= maxWriteExecutions)
	if full {
		return WriteNotApplied
	}
	if history == nil {
		history = make(map[uuid.UUID]WriteStatus)
		m.writes[strings.Clone(executionID)] = history
	}
	m.writeCount++
	if m.closed || t == nil || !available {
		history[writeID] = WriteNotApplied
		return WriteNotApplied
	}
	history[writeID] = WriteUnknown
	t.writing = true
	return 0
}

func (t *trackedExecution) input() io.Writer {
	if t == nil || t.writing || t.p.PTY() == nil {
		return nil
	}
	return t.p.PTY()
}
