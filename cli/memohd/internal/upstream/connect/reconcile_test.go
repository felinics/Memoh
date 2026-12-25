//go:build linux || darwin

package connect_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/cli/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
)

func TestKillRequestedWhileOfflineIsCarriedOutAfterReconnecting(t *testing.T) {
	srv := linktest.New(t)
	runDaemon(t, srv, t.TempDir())
	pidFile := filepath.Join(t.TempDir(), "pid")
	id := startCommand(t, srv, pidFile)
	pid := proctest.WaitForPID(t, pidFile, 10*time.Second)

	srv.SetOffline(true)
	got, err := srv.API.KillProcess(t.Context(), srv.Record(t, id))
	if err != nil || !got.KillRequested || got.Result != nil {
		t.Fatalf("KillTerminal = (%+v, %v), want a stored request without a result", got, err)
	}
	if !proctest.Running(t, pid) {
		t.Fatal("the command ended before the daemon could know about the request")
	}
	srv.SetOffline(false)
	eventually(t, "the kill result", func() bool { return resultOf(t, srv, id) == "kill" })
	if proctest.Running(t, pid) {
		t.Fatalf("process %d is still running", pid)
	}
}

// The newer daemon has another state directory and knows nothing about the
// terminal, so only its complete Hello can end it.
func TestTerminalOfAReplacedDaemonIsLost(t *testing.T) {
	srv := linktest.New(t)
	runDaemon(t, srv, t.TempDir())
	pidFile := filepath.Join(t.TempDir(), "pid")
	id := startCommand(t, srv, pidFile)
	proctest.WaitForPID(t, pidFile, 10*time.Second)
	runDaemon(t, srv, t.TempDir())
	eventually(t, "the terminal to be lost", func() bool { return resultOf(t, srv, id) == "lost" })
}

// A restarted daemon with the same state directory still delivers the result
// of the earlier run, so the terminal must not be declared lost first.
func TestResultHeldByARestartedDaemonIsNotReplacedByLost(t *testing.T) {
	srv := linktest.New(t)
	stateDir := t.TempDir()
	stop := runDaemonUntil(t, srv, stateDir)
	pidFile := filepath.Join(t.TempDir(), "pid")
	id := startCommand(t, srv, pidFile)
	proctest.WaitForPID(t, pidFile, 10*time.Second)
	stop()
	runDaemon(t, srv, stateDir)
	eventually(t, "the terminal to end", func() bool { return resultOf(t, srv, id) != "" })
	if got := resultOf(t, srv, id); got != "kill" {
		t.Fatalf("result = %q, want the kill of the leftover process", got)
	}
}

func resultOf(t *testing.T, srv *linktest.Server, id string) string {
	t.Helper()
	got, err := srv.Lookup(t.Context(), id)
	if err != nil {
		t.Fatalf("GetTerminal: %v", err)
	}
	if got.Result == nil {
		return ""
	}
	return string(got.Result.Result)
}
