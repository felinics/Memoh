//go:build linux || darwin || windows

package execution

import (
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/upstream"
)

// History limits for black-box tests exercising production bounds.
const (
	ExecutionWriteLimit = maxExecutionWrites
	RunWriteLimit       = maxRunWrites
	WriteExecutionLimit = maxWriteExecutions
)

// SetNow overrides the manager clock for deterministic retention tests.
func SetNow(m *Manager, fn func() time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.now = fn
}

// SetLiveCount fills m.running with dummy entries up to n for cap tests.
func SeedRunningForCap(m *Manager, ids []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range ids {
		m.running[id] = &trackedExecution{id: id, released: make(chan struct{}), ended: make(chan struct{})}
	}
}

// ClearSeeded removes dummy entries added by SeedRunningForCap.
func ClearSeeded(m *Manager, ids []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range ids {
		delete(m.running, id)
	}
}

// AppendFinishedForTest records a finished buffer of size bytes at finishedAt.
func AppendFinishedForTest(m *Manager, id string, size int, finishedAt time.Time) {
	r := newOutputRing()
	if size > 0 {
		r.append(upstream.StreamTerminal, make([]byte, size))
	}
	r.startDrain(nil)
	r.awaitDrain(time.Minute)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.appendFinishedLocked(finishedEntry{
		id:         id,
		ring:       r,
		bytes:      r.retainedBytes(),
		finishedAt: finishedAt,
	}, finishedAt)
}

// FinishedStats returns retained finished count and total bytes.
func FinishedStats(m *Manager) (int, int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.finished), m.finishedBytes
}

// HoldCommands returns a queue probe and a function to release the writer.
func HoldCommands(m *Manager, id string) (func() bool, func()) {
	unlock := m.lock(id)
	return func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.locks[id].refs > 1
	}, unlock
}

// Closing signals that the manager has stopped admitting new starts.
func Closing(m *Manager) <-chan struct{} { return m.closing }
