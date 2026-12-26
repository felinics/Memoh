//go:build linux || darwin

package terminal_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/terminal"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

const idlePeriod = 400 * time.Millisecond

func TestViewerDisconnectLeavesThePTYRunningThroughLeaseAndIdlePeriod(t *testing.T) {
	t.Parallel()
	st := openStore(t, statePath(t))
	m := newManager(t, st, terminal.StartProcess)
	const lease = 300 * time.Millisecond
	terminal.SetViewerLease(m, lease)
	ctx, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	p, err := m.Start(ctx, idleRequest("printf 'ready!'; exec sleep 60", idlePeriod))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Kill() })
	out := proctest.Collect(p.PTY())
	if !out.WaitFor("ready!", settleTimeout) {
		t.Fatal("external PTY reader did not see output")
	}
	attached := time.Now()
	updateIdleViewer(t, m, attach("a", 1, 1, 24, 80))
	disconnect()
	// No detach arrives. The lease and then the idle period must both elapse.
	if !proctest.Eventually(settleTimeout, func() bool { return !proctest.Running(t, p.Identity().PID) }) {
		t.Fatal("the abandoned process is still running")
	}
	if elapsed := time.Since(attached); elapsed < lease+idlePeriod {
		t.Fatalf("process stopped after %v, want at least %v", elapsed, lease+idlePeriod)
	}
	if result := onlyIdleResult(t, m, st); result.Kind != upstream.ResultKill {
		t.Fatalf("result = %+v", result)
	}
}

func TestViewerReattachCancelsTheOldIdleDeadline(t *testing.T) {
	t.Parallel()
	st := openStore(t, statePath(t))
	m := newManager(t, st, terminal.StartProcess)
	p := startTerminal(t, m, idleRequest("exec sleep 60", idlePeriod))
	proctest.Collect(p.PTY())
	updateIdleViewer(t, m, attach("a", 1, 1, 24, 80))
	updateIdleViewer(t, m, attach("b", 1, 1, 24, 80))
	updateIdleViewer(t, m, detach("a", 1, 2))
	requireStillRunning(t, p, idlePeriod+100*time.Millisecond)
	updateIdleViewer(t, m, detach("b", 1, 2))
	requireStillRunning(t, p, idlePeriod/2)
	updateIdleViewer(t, m, attach("b", 2, 1, 24, 80))
	updateIdleViewer(t, m, detach("b", 1, 3))
	requireStillRunning(t, p, idlePeriod+100*time.Millisecond)
	left := time.Now()
	updateIdleViewer(t, m, detach("b", 2, 2))
	if result := onlyIdleResult(t, m, st); result.Kind != upstream.ResultKill || time.Since(left) < idlePeriod {
		t.Fatalf("result = %+v after %v, want kill after a full idle period", result, time.Since(left))
	}
	if err := m.UpdateViewer(t.Context(), viewedTerminal, attach("b", 3, 1, 24, 80)); !errors.Is(err, terminal.ErrNotInteractive) {
		t.Fatalf("attach after idle termination: %v", err)
	}
}

func TestViewerRenewalsKeepThePTYAliveButRepeatedDetachDoesNot(t *testing.T) {
	t.Parallel()
	st := openStore(t, statePath(t))
	m := newManager(t, st, terminal.StartProcess)
	terminal.SetViewerLease(m, 250*time.Millisecond)
	p := startTerminal(t, m, idleRequest("exec sleep 60", idlePeriod))
	proctest.Collect(p.PTY())
	active := attach("a", 1, 1, 24, 80)
	for until := time.Now().Add(2 * idlePeriod); time.Now().Before(until); {
		updateIdleViewer(t, m, active)
		time.Sleep(renewEvery)
	}
	if !proctest.Running(t, p.Identity().PID) {
		t.Fatal("renewed viewer lost its process")
	}
	left := detach("a", 1, 2)
	updateIdleViewer(t, m, left)
	if !proctest.Eventually(settleTimeout, func() bool {
		err := m.UpdateViewer(t.Context(), viewedTerminal, left)
		if err != nil && !errors.Is(err, terminal.ErrNotInteractive) {
			t.Fatal(err)
		}
		return errors.Is(err, terminal.ErrNotInteractive)
	}) {
		t.Fatal("duplicate detach kept the terminal alive")
	}
	if result := onlyIdleResult(t, m, st); result.Kind != upstream.ResultKill {
		t.Fatalf("result = %+v", result)
	}
}

func TestViewerIdleTimeoutOnlyAffectsOptedInPTYs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name              string
		tty, closeManager bool
		timeout           time.Duration
	}{
		{"disabled", true, false, 0},
		{"ordinary command", false, false, idlePeriod},
		{"manager closed", true, true, idlePeriod},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st := openStore(t, statePath(t))
			m := newManager(t, st, terminal.StartProcess)
			req := idleRequest("exec sleep 60", tc.timeout)
			if !tc.tty {
				req.Spec.TTY = nil
			}
			p := startTerminal(t, m, req)
			if tc.tty {
				proctest.Collect(p.PTY())
				updateIdleViewer(t, m, attach("viewer", 1, 1, 24, 80))
				updateIdleViewer(t, m, detach("viewer", 1, 2))
			}
			if tc.closeManager {
				m.Close(t.Context())
			}
			requireStillRunning(t, p, idlePeriod+100*time.Millisecond)
			if events, err := st.PendingEvents(t.Context()); err != nil || len(events) != 0 {
				t.Fatalf("unexpected events %+v: %v", events, err)
			}
		})
	}
}

func TestIdleTimeoutAndProcessExitProduceOneResult(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, script string
		want         upstream.ResultKind
	}{
		{"never attached", "exec sleep 60", upstream.ResultKill},
		{"natural exit", "exit 7", upstream.ResultExit},
		{"exit at deadline", "sleep 0.2; exit 7", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st := openStore(t, statePath(t))
			m := newManager(t, st, terminal.StartProcess)
			started := time.Now()
			p := startTerminal(t, m, idleRequest(tc.script, 200*time.Millisecond))
			proctest.Collect(p.PTY())
			result := onlyIdleResult(t, m, st)
			if tc.want != "" && result.Kind != tc.want {
				t.Fatalf("result = %+v, want %s", result, tc.want)
			}
			if result.Kind == upstream.ResultExit && result.ExitCode != 7 {
				t.Fatalf("exit = %+v", result)
			}
			if result.Kind == upstream.ResultKill && time.Since(started) < 200*time.Millisecond {
				t.Fatal("killed before the idle deadline")
			}
			if result.Kind != upstream.ResultKill && result.Kind != upstream.ResultExit {
				t.Fatalf("unexpected result: %+v", result)
			}
			if proctest.Running(t, p.Identity().PID) {
				t.Fatal("recorded a result for a running process")
			}
		})
	}
}

func idleRequest(script string, timeout time.Duration) terminal.Request {
	spec := proctest.Shell(script)
	spec.TTY = &proc.Size{Rows: 24, Cols: 80}
	return terminal.Request{TerminalID: viewedTerminal, StartSeq: 1, Spec: spec, NoViewerTimeout: timeout}
}

func updateIdleViewer(t *testing.T, m *terminal.Manager, u terminal.ViewerUpdate) {
	t.Helper()
	if err := m.UpdateViewer(t.Context(), viewedTerminal, u); err != nil {
		t.Fatal(err)
	}
}

func requireStillRunning(t *testing.T, p terminal.Process, d time.Duration) {
	t.Helper()
	time.Sleep(d)
	if !proctest.Running(t, p.Identity().PID) {
		t.Fatal("terminal was killed despite an active viewer or disabled idle cleanup")
	}
}

func onlyIdleResult(t *testing.T, m *terminal.Manager, st *store.Store) upstream.Result {
	t.Helper()
	if !proctest.Eventually(settleTimeout, func() bool { return len(m.Live()) == 0 }) {
		t.Fatal("terminal did not finish")
	}
	m.Close(t.Context())
	events, err := st.PendingEvents(t.Context())
	if err != nil || len(events) != 1 || events[0].TerminalID != viewedTerminal {
		t.Fatalf("events = %+v, %v, want one result", events, err)
	}
	var event upstream.Event
	if err = json.Unmarshal(events[0].Payload, &event); err != nil {
		t.Fatal(err)
	}
	return event.Result
}

func TestIdleDeadlineStopsPTYWhileReleaseConfirmationIsPending(t *testing.T) {
	t.Parallel()
	st := openStore(t, statePath(t))
	m := newManager(t, st, func(ctx context.Context, spec proc.Spec) (terminal.Process, error) {
		child, err := terminal.StartProcess(ctx, spec)
		if err != nil {
			return nil, err
		}
		return &observedProcess{Process: child, afterRelease: func() error {
			select {
			case <-child.Done():
			case <-time.After(4 * idlePeriod):
				t.Error("idle termination waited for the release reply")
			}
			return nil
		}}, nil
	})
	startTerminal(t, m, idleRequest("exec sleep 60", idlePeriod))
	if result := onlyIdleResult(t, m, st); result.Kind != upstream.ResultKill {
		t.Fatal("wrong idle result", result)
	}
}
