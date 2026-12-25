//go:build linux || darwin

package connect_test

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/cli/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/cli/memohd/internal/upstream"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
)

// Another machine with a copy of the credential cannot terminate the
// commands of this one, so this daemon must do it before it stops.
func TestSupersededDaemonTerminatesItsTerminalsAndStops(t *testing.T) {
	srv := linktest.New(t)
	older := runDaemon(t, srv, t.TempDir())
	pidFile := filepath.Join(t.TempDir(), "pid")
	startCommand(t, srv, pidFile)
	pid := proctest.WaitForPID(t, pidFile, 10*time.Second)

	newer := runDaemon(t, srv, t.TempDir())
	select {
	case err := <-older:
		if !errors.Is(err, upstream.ErrSuperseded) {
			t.Fatalf("daemon Run = %v, want ErrSuperseded", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the older daemon kept running")
	}
	if proctest.Running(t, pid) {
		t.Fatalf("process %d is still running after its daemon stopped", pid)
	}
	nextPIDFile := filepath.Join(t.TempDir(), "pid")
	nextID := startCommand(t, srv, nextPIDFile)
	nextPID := proctest.WaitForPID(t, nextPIDFile, 10*time.Second)
	select {
	case err := <-newer:
		t.Fatalf("the newer daemon stopped: %v", err)
	default:
	}
	stopTestCommand(t, srv, nextID, nextPID)
}

// startCommand creates a terminal that writes its PID and does not end, once
// a daemon is connected.
func startCommand(t *testing.T, srv *linktest.Server, pidFile string) string {
	t.Helper()
	return createEventually(t, srv, "/bin/sh", "-c", `echo $$ > "$0.tmp"; /bin/mv "$0.tmp" "$0"; while [ -e "$0" ]; do /bin/sleep 0.1; done`, pidFile)
}

// Join the final event before the test removes the PID file. The file also
// lets an abandoned helper exit if the test fails while the link is down.
func stopTestCommand(t *testing.T, srv *linktest.Server, id string, pid int) {
	t.Helper()
	if _, err := srv.API.KillProcess(t.Context(), srv.Record(t, id)); err != nil {
		t.Fatal(err)
	}
	waitResult(t, srv, id)
	if resultOf(t, srv, id) != "kill" || proctest.Running(t, pid) {
		t.Fatalf("test command %s still running or missing kill result", id)
	}
}
