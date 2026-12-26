//go:build linux || darwin

package terminal_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/terminal"
)

func TestWriteHistoryFullBeforeStartStaysClosedToNewInput(t *testing.T) {
	t.Parallel()
	const id = "trm_full"
	m := newManager(t, openStore(t, statePath(t)), terminal.StartProcess)
	first := uuid.NewV7()
	requireWrite(t, m, id, first, "false\n", terminal.WriteNotApplied)
	for range terminal.TerminalWriteLimit {
		requireWrite(t, m, id, uuid.NewV7(), "x", terminal.WriteNotApplied)
	}
	overflow := uuid.NewV7()
	requireWrite(t, m, id, overflow, "false\n", terminal.WriteNotApplied)
	p := startTerminal(t, m, terminal.Request{TerminalID: id, StartSeq: 1, Spec: proctest.InteractiveShell(proc.Size{Rows: 24, Cols: 80})})
	proctest.Collect(p.PTY())
	requireWrite(t, m, id, first, "false\n", terminal.WriteNotApplied)
	requireWrite(t, m, id, overflow, "false\n", terminal.WriteNotApplied)
	requireWrite(t, m, id, uuid.NewV7(), "false\n", terminal.WriteNotApplied)
	other := startTerminal(t, m, terminal.Request{TerminalID: "trm_other", StartSeq: 1, Spec: proctest.InteractiveShell(proc.Size{Rows: 24, Cols: 80})})
	proctest.Collect(other.PTY())
	requireWrite(t, m, "trm_other", overflow, "true\n", terminal.WriteApplied)
}

func TestViewerCapacityCountsOnlyConcurrentLeases(t *testing.T) {
	t.Parallel()
	v := startViewed(t, 0)
	for i := range 2 * terminal.ViewerIDLimit {
		v.update(t, attach("first", int64(i+1), 1, 45, 105))
	}
	v.update(t, attach("second", 1, 1, 30, 120))
	v.requireSize(t, "30 105")
	for i := range terminal.ViewerIDLimit - 2 {
		v.update(t, attach(fmt.Sprintf("v%d", i), 1, 1, 70, 150))
	}
	if err := v.m.UpdateViewer(t.Context(), viewedTerminal, attach("extra", 1, 1, 1, 1)); !errors.Is(err, terminal.ErrViewerLimit) {
		t.Fatalf("new viewer at live capacity: %v", err)
	}
	// Even at capacity, a detach preceding the first attach is evidence.
	v.update(t, detach("early", 2, 2))
	v.update(t, detach("v0", 2, 2))
	v.update(t, attach("extra", 1, 1, 60, 160))
	v.update(t, attach("v0", 2, 1, 10, 30))
	v.update(t, attach("early", 2, 1, 8, 16))
	v.update(t, detach("first", 2*terminal.ViewerIDLimit, 2))
	v.requireSize(t, "30 120")
	v.update(t, attach("first", 2*terminal.ViewerIDLimit+1, 1, 35, 95))
	v.requireSize(t, "30 95")
	v.update(t, detach("extra", 1, 2))
	v.update(t, attach("v0", 3, 1, 10, 30))
	v.requireSize(t, "10 30")
}

func TestDetachedViewersDoNotExhaustALongLivedPTY(t *testing.T) {
	t.Parallel()
	v := startViewed(t, 0)
	v.update(t, attach("observer", 1, 1, 60, 120))
	for i := range 4 * terminal.ViewerIDLimit {
		id := fmt.Sprintf("viewer%d", i)
		v.update(t, attach(id, 1, 1, 60, 120))
		v.update(t, detach(id, 1, 2))
	}
	for i := range 4 * terminal.ViewerIDLimit {
		v.update(t, attach(fmt.Sprintf("viewer%d", i), 1, 1, 1, 1))
	}
	v.requireSize(t, "60 120")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := v.m.UpdateViewer(ctx, viewedTerminal, detach("new", 1, 2)); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled detach entered viewer history", err)
	}
	v.update(t, attach("new", 1, 1, 35, 90))
	v.requireSize(t, "35 90")
}

func TestRetainedWriteResultsSurviveBlockedInputAtCapacity(t *testing.T) {
	t.Parallel()
	const id = "trm_busy_limit"
	m, dir := startWritableShell(t, id)
	ready, drain := filepath.Join(dir, "ready"), filepath.Join(dir, "drain")
	first := uuid.NewV7()
	requireWrite(t, m, id, first, "stty raw -echo; touch '"+ready+"'; until [ -f '"+drain+"' ]; do sleep 0.05; done; exec cat >/dev/null\n", terminal.WriteApplied)
	if !proctest.Eventually(settleTimeout, func() bool { return proctest.Exists(ready) }) {
		t.Fatal("process did not stop reading")
	}
	blocked, refused := uuid.NewV7(), uuid.NewV7()
	data := string(make([]byte, 64<<10))
	requireWrite(t, m, id, blocked, data, terminal.WriteUnknown)
	requireWrite(t, m, id, refused, "x", terminal.WriteNotApplied)
	for range terminal.TerminalWriteLimit {
		requireWrite(t, m, id, uuid.NewV7(), "x", terminal.WriteNotApplied)
	}
	requireWrite(t, m, id, first, "x", terminal.WriteApplied)
	requireWrite(t, m, id, blocked, data, terminal.WriteUnknown)
	if err := os.WriteFile(drain, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !proctest.Eventually(settleTimeout, func() bool {
		status, err := m.Write(t.Context(), id, blocked, []byte(data))
		return err == nil && status == terminal.WriteApplied
	}) {
		t.Fatal("the original input never finished")
	}
	requireWrite(t, m, id, refused, "x", terminal.WriteNotApplied)
	requireWrite(t, m, id, uuid.NewV7(), "fresh", terminal.WriteNotApplied)
	if err := m.Kill(t.Context(), id, true); err != nil {
		t.Fatal(err)
	}
	requireWrite(t, m, id, first, "duplicate", terminal.WriteApplied)
	requireWrite(t, m, id, blocked, "duplicate", terminal.WriteApplied)
	requireWrite(t, m, id, refused, "duplicate", terminal.WriteNotApplied)
}

func TestRunCapacityPreservesAppliedWritesAcrossProcesses(t *testing.T) {
	// Exercise the full run limit without competing with timing-sensitive PTY tests.
	const id = "trm_prior"
	m, dir := startWritableShell(t, id)
	applied := uuid.NewV7()
	out := filepath.Join(dir, "out")
	line := "printf a >> '" + out + "'\n"
	requireWrite(t, m, id, applied, line, terminal.WriteApplied)
	if !proctest.Eventually(settleTimeout, func() bool { return proctest.Exists(out) }) {
		t.Fatal("shell did not receive the first input")
	}
	for i := range terminal.RunWriteLimit / terminal.TerminalWriteLimit {
		key := fmt.Sprintf("trm_%d", i)
		for range terminal.TerminalWriteLimit {
			requireWrite(t, m, key, uuid.NewV7(), "x", terminal.WriteNotApplied)
		}
	}
	requireWrite(t, m, id, applied, line, terminal.WriteApplied)
	requireWrite(t, m, id, uuid.NewV7(), line, terminal.WriteNotApplied)
	if err := m.Kill(t.Context(), id, true); err != nil {
		t.Fatal(err)
	}
	requireWrite(t, m, id, applied, line, terminal.WriteApplied)
	if data, err := os.ReadFile(out); err != nil || string(data) != "a" {
		t.Fatalf("process saw %q, %v", data, err)
	}
}

func TestUnknownTerminalIDsCannotDisplaceExistingInputHistory(t *testing.T) {
	t.Parallel()
	const id = "trm_existing"
	m, _ := startWritableShell(t, id)
	first := uuid.NewV7()
	requireWrite(t, m, id, first, "true\n", terminal.WriteApplied)
	for i := range terminal.WriteTerminalLimit {
		requireWrite(t, m, fmt.Sprintf("trm_%d", i), uuid.NewV7(), "x", terminal.WriteNotApplied)
	}
	late := uuid.NewV7()
	requireWrite(t, m, "trm_late", late, "false\n", terminal.WriteNotApplied)
	p := startTerminal(t, m, terminal.Request{TerminalID: "trm_late", StartSeq: 1, Spec: proctest.InteractiveShell(proc.Size{Rows: 24, Cols: 80})})
	proctest.Collect(p.PTY())
	requireWrite(t, m, "trm_late", late, "false\n", terminal.WriteNotApplied)
	requireWrite(t, m, "trm_late", uuid.NewV7(), "false\n", terminal.WriteNotApplied)
	requireWrite(t, m, id, first, "false\n", terminal.WriteApplied)
	requireWrite(t, m, id, late, "true\n", terminal.WriteApplied)
}

func TestExpiredViewerReleasesCapacityAndRetainsItsSequence(t *testing.T) {
	t.Parallel()
	v := startViewed(t, shortLease)
	stays := attach("stays", 1, 1, 60, 180)
	gone := attach("gone", 2, 2, 30, 120)
	v.update(t, stays)
	v.update(t, gone)
	for i := range terminal.ViewerIDLimit - 2 {
		v.update(t, attach(fmt.Sprintf("v%d", i), 1, 1, 70, 140))
	}
	v.requireSizeWhile(t, "30 120", stays, gone)
	v.requireSizeWhile(t, "60 180", stays, attach("gone", 2, 1, 1, 1))
	// Expiry is now observable. The replacement batch spills to SQLite and
	// need not fit inside the short lease used to expire the first batch.
	terminal.RestoreViewerLease(v.m, viewedTerminal)
	v.update(t, stays)
	for i := range terminal.ViewerIDLimit - 1 {
		v.update(t, attach(fmt.Sprintf("replacement%d", i), 1, 1, 70, 190))
	}
	v.update(t, attach("gone", 2, 1, 1, 1))
	v.requireSize(t, "60 180")
	if err := v.m.UpdateViewer(t.Context(), viewedTerminal, gone); !errors.Is(err, terminal.ErrViewerLimit) {
		t.Fatalf("renewing an expired identity must not exceed live capacity: %v", err)
	}
	v.update(t, detach("replacement0", 1, 2))
	v.requireSizeWhile(t, "30 120", stays, gone)
	v.update(t, detach("gone", 2, 3))
	v.requireSizeWhile(t, "60 180", stays, gone)
	v.requireSizeWhile(t, "40 140", stays, attach("gone", 3, 1, 40, 140))
}

func TestConcurrentWritersShareTheLastSlotWithoutReplayingInput(t *testing.T) {
	t.Parallel()
	const id = "trm_last_slot"
	m := newManager(t, openStore(t, statePath(t)), terminal.StartProcess)
	for range terminal.TerminalWriteLimit - 1 {
		requireWrite(t, m, id, uuid.NewV7(), "x", terminal.WriteNotApplied)
	}
	p := startTerminal(t, m, terminal.Request{TerminalID: id, StartSeq: 1, Spec: proctest.InteractiveShell(proc.Size{Rows: 24, Cols: 80})})
	proctest.Collect(p.PTY())
	out := filepath.Join(t.TempDir(), "out")
	var wg sync.WaitGroup
	ready := make(chan struct{})
	writes := [2]uuid.UUID{uuid.NewV7(), uuid.NewV7()}
	lines := [2]string{"printf a >> '" + out + "'\n", "printf b >> '" + out + "'\n"}
	var statuses [2]terminal.WriteStatus
	for i := range writes {
		wg.Go(func() {
			<-ready
			status, err := m.Write(t.Context(), id, writes[i], []byte(lines[i]))
			if err != nil {
				t.Errorf("Write: %v", err)
			}
			statuses[i] = status
		})
	}
	close(ready)
	wg.Wait()
	winner := 0
	if statuses[1] == terminal.WriteApplied {
		winner = 1
	}
	if statuses[winner] != terminal.WriteApplied || statuses[1-winner] != terminal.WriteNotApplied {
		t.Fatalf("expected exactly one successful write: %v", statuses)
	}
	for i := range writes {
		requireWrite(t, m, id, writes[i], lines[i], statuses[i])
	}
	if !proctest.Eventually(settleTimeout, func() bool {
		data, err := os.ReadFile(out)
		return err == nil && len(data) > 0
	}) {
		t.Fatal("the accepted input did not reach the shell")
	}
	if data, err := os.ReadFile(out); err != nil || string(data) != string("ab"[winner]) {
		t.Fatalf("shell output = %q, %v", data, err)
	}
}

func TestTimeoutStopsWritersBeforeWaitingForViewerHistory(t *testing.T) {
	t.Parallel()
	st := openStore(t, statePath(t))
	m := newManager(t, st, terminal.StartProcess)
	spec := proctest.Sleeper("")
	spec.TTY = &proc.Size{Rows: 24, Cols: 80}
	p := startTerminal(t, m, terminal.Request{TerminalID: viewedTerminal, StartSeq: 1, Spec: spec, Timeout: shortLease})
	proctest.Collect(p.PTY())
	resume := terminal.HoldViewerUpdates(m, viewedTerminal)
	if resume == nil {
		t.Fatal("PTY ended before the history barrier")
	}
	defer resume()
	if !proctest.Eventually(3*shortLease, func() bool { return !proctest.Running(t, p.Identity().PID) }) {
		t.Fatal("a viewer history operation kept the command running past its deadline")
	}
	if !proctest.Eventually(settleTimeout, func() bool {
		record, err := st.Get(t.Context(), viewedTerminal)
		return err == nil && record.Ended
	}) {
		t.Fatal("a viewer history operation blocked the final result")
	}
	other := startTerminal(t, m, terminal.Request{TerminalID: "trm_other", StartSeq: 2, Spec: proctest.Sleeper(""), Timeout: time.Hour})
	closed := make(chan struct{})
	go func() {
		m.Close(t.Context())
		close(closed)
	}()
	select {
	case <-closed:
		if proctest.Running(t, other.Identity().PID) {
			t.Fatal("another command outlived shutdown")
		}
	case <-time.After(3 * shortLease):
		t.Fatal("a viewer history operation blocked shutdown")
	}
}
