//go:build linux || darwin

package connect_test

import (
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

func TestKillRequestedWhileOfflineIsCarriedOutAfterReconnecting(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	stop := runDaemonUntil(t, srv.testWorkspace, t.TempDir())
	defer stop()
	pidFile := filepath.Join(t.TempDir(), "pid")
	id := startLoopCommand(t, srv, pidFile)
	pid := proctest.WaitForPID(t, pidFile, 10*time.Second)

	srv.SetOffline(true)
	eventually(t, "disconnection", func() bool {
		_, _, ok := srv.CurrentBoot(srv.WorkspaceID)
		return !ok
	})
	if !proctest.Running(t, pid) {
		t.Fatal("the command ended before the daemon could know about the kill request")
	}

	var killOnce sync.Once
	srv.mu.Lock()
	srv.onHello = func(_ string, conn *peerConn, hello *linkv1.Hello) {
		if slices.Contains(hello.GetLiveTerminalIds(), id) {
			killOnce.Do(func() {
				_, _ = conn.callCommand(t.Context(), &linkv1.Command{
					Kind:       linkv1.CommandKind_COMMAND_KIND_KILL,
					TerminalId: id,
				})
			})
		}
	}
	srv.mu.Unlock()

	srv.SetOffline(false)
	ev := srv.WaitResult(t, id)
	if ev.GetResult() != linkv1.ResultKind_RESULT_KIND_KILL {
		t.Fatalf("result = %v, want kill", ev)
	}
	if proctest.Running(t, pid) {
		t.Fatalf("process %d is still running", pid)
	}
}

// A newer daemon with another state directory sends a complete Hello with empty
// live and pending lists, letting the server reconcile earlier terminals as lost.
func TestTerminalOfAReplacedDaemonIsAbsentFromCompleteHello(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	older := runDaemon(t, srv, t.TempDir())
	pidFile := filepath.Join(t.TempDir(), "pid")
	id := startLoopCommand(t, srv, pidFile)
	pid := proctest.WaitForPID(t, pidFile, 10*time.Second)

	stopNew := runDaemonUntil(t, srv.testWorkspace, t.TempDir())
	defer stopNew()
	select {
	case err := <-older:
		if !errors.Is(err, upstream.ErrSuperseded) {
			t.Fatalf("older daemon error = %v, want ErrSuperseded", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("older daemon did not stop when superseded")
	}
	eventually(t, "replacement complete Hello", func() bool {
		boot, _, ok := srv.CurrentBoot(srv.WorkspaceID)
		if !ok || boot < 2 {
			return false
		}
		h, hasHello := srv.LastHello(srv.WorkspaceID)
		return hasHello && h.GetStartSequence() == boot && h.GetComplete() &&
			!slices.Contains(h.GetLiveTerminalIds(), id) && len(h.GetPendingEvents()) == 0
	})
	if proctest.Running(t, pid) {
		t.Fatalf("superseded process %d is still running", pid)
	}
}

// A restarted daemon with the same state directory terminates its leftover
// process and reports the kill result instead of dropping the record.
func TestResultHeldByARestartedDaemonIsNotReplacedByLost(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	stateDir := t.TempDir()
	stop := runDaemonUntil(t, srv.testWorkspace, stateDir)
	pidFile := filepath.Join(t.TempDir(), "pid")
	id := startLoopCommand(t, srv, pidFile)
	pid := proctest.WaitForPID(t, pidFile, 10*time.Second)
	stop()

	stopRestarted := runDaemonUntil(t, srv.testWorkspace, stateDir)
	defer stopRestarted()
	ev := srv.WaitResult(t, id)
	if ev.GetResult() != linkv1.ResultKind_RESULT_KIND_KILL {
		t.Fatalf("result = %v, want kill of leftover process", ev)
	}
	if proctest.Running(t, pid) {
		t.Fatalf("leftover process %d is still running", pid)
	}
}
