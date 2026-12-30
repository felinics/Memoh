package execution

import (
	"bytes"
	"context"
	"io"
	"os"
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

// Write delivers raw bytes to a live execution's input at most once per writeID
// within this daemon boot. closeInput then closes the input pipe so that the
// program reads end of file; a PTY has no closable input and refuses the whole
// write.
func (m *Manager) Write(_ context.Context, executionID string, writeID uuid.UUID, data []byte, closeInput bool) (WriteStatus, error) {
	if err := ValidateID(executionID); err != nil {
		return 0, err
	}
	if writeID == uuid.Nil() || (len(data) == 0 && !closeInput) {
		return WriteNotApplied, nil
	}
	unlock := m.lock(executionID)
	m.mu.Lock()
	t := m.running[executionID]
	input := t.input(closeInput)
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
		m.finishWrite(t, writeID, deliver(input, data, closeInput), closeInput)
	}()
	<-started
	unlock()
	if status != 0 {
		return status, nil
	}
	return m.awaitWrite(executionID, writeID, done), nil
}

// deliver writes all of data and then optionally closes the input. A pipe that
// accepted no byte before failing has no reader left, so nothing was applied.
func deliver(input io.WriteCloser, data []byte, closeInput bool) WriteStatus {
	if len(data) != 0 {
		n, err := input.Write(data)
		if _, pipe := input.(*os.File); err != nil && n == 0 && pipe {
			return WriteNotApplied
		}
		if err != nil || n != len(data) {
			return WriteUnknown
		}
	}
	if closeInput {
		// The descriptor is released even when Close reports an error. An exited
		// process may already have closed it.
		_ = input.Close()
	}
	return WriteApplied
}

func (m *Manager) finishWrite(t *trackedExecution, writeID uuid.UUID, status WriteStatus, closeInput bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t.writing = false
	if closeInput && status == WriteApplied {
		t.inputClosed = true
	}
	m.writes[t.id][writeID] = status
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

func (t *trackedExecution) input(closeInput bool) io.WriteCloser {
	if t == nil || t.writing || t.inputClosed {
		return nil
	}
	if pty := t.p.PTY(); pty != nil {
		if closeInput {
			return nil
		}
		return pty
	}
	if stdin := t.p.Stdin(); stdin != nil {
		return stdin
	}
	return nil
}
