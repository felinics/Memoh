//go:build linux || darwin

package connect_test

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

// Another machine with a copy of the credential cannot terminate the
// commands of this one, so this daemon must do it before it stops.
func TestSupersededDaemonTerminatesItsTerminalsAndStops(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	older := runDaemon(t, srv, t.TempDir())
	pidFile := filepath.Join(t.TempDir(), "pid")
	startLoopCommand(t, srv, pidFile)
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
	nextID := startLoopCommand(t, srv, nextPIDFile)
	nextPID := proctest.WaitForPID(t, nextPIDFile, 10*time.Second)
	select {
	case err := <-newer:
		t.Fatalf("the newer daemon stopped: %v", err)
	default:
	}
	stopLoopCommand(t, srv, nextID, nextPID)
}
