//go:build linux || darwin || windows

package terminal

import (
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
)

// History limits for black-box tests that exercise the actual production bounds.
const (
	TerminalWriteLimit = maxTerminalWrites
	RunWriteLimit      = maxRunWrites
	WriteTerminalLimit = maxWriteTerminals
	ViewerIDLimit      = maxViewerIDs
)

// SetViewerLease changes the viewer lease of terminals started afterwards.
func SetViewerLease(m *Manager, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.viewerLease = d
}

// RestoreViewerLease gives subsequent renewals and new viewers the normal
// lease without extending any deadlines that have already been set.
func RestoreViewerLease(m *Manager, id string) {
	m.mu.Lock()
	v := m.running[id].viewers
	m.mu.Unlock()
	v.mu.Lock()
	defer v.mu.Unlock()
	v.lease = defaultViewerLease
}

// HoldViewerUpdates pauses the serial update lane at the same barrier as a
// blocked history operation. Termination must not have to enter this lane.
func HoldViewerUpdates(m *Manager, id string) func() {
	m.mu.Lock()
	t := m.running[id]
	m.mu.Unlock()
	if t == nil || t.viewers == nil {
		return nil
	}
	t.viewers.updates.Lock()
	return t.viewers.updates.Unlock
}

// HoldManager delays launch notification without holding a process lock.
func HoldManager(m *Manager) func() {
	m.mu.Lock()
	return m.mu.Unlock
}

// Closing signals that the manager has stopped admitting new starts.
func Closing(m *Manager) <-chan struct{} { return m.closing }

// FailNextResize injects a transient error without changing the real PTY.
func FailNextResize(m *Manager, id string, err error) {
	m.mu.Lock()
	v := m.running[id].viewers
	m.mu.Unlock()
	v.mu.Lock()
	defer v.mu.Unlock()
	resize := v.resize
	v.resize = func(proc.Size) error {
		v.resize = resize
		return err
	}
}
