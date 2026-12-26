//go:build linux || darwin

package connect_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

func TestRevokedDaemonTerminatesItsTerminalsAndStops(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	stateDir := t.TempDir()
	done := runDaemon(t, srv, stateDir)
	pidFile := filepath.Join(t.TempDir(), "pid")
	startLoopCommand(t, srv, pidFile)
	pid := proctest.WaitForPID(t, pidFile, 10*time.Second)

	srv.Revoke(srv.testWorkspace)
	requireStoppedAsRevoked(t, done)
	if proctest.Running(t, pid) {
		t.Fatalf("process %d is still running after the revocation", pid)
	}

	// A daemon started later learns the reason from the refused connection.
	requireStoppedAsRevoked(t, runDaemon(t, srv, stateDir))
}

func requireStoppedAsRevoked(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if !errors.Is(err, upstream.ErrRevoked) || strings.Contains(err.Error(), "terminate") {
			t.Fatalf("daemon Run = %v, want only ErrRevoked", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("daemon kept running after its credential was revoked")
	}
}
