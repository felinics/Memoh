//go:build linux || darwin

package connect_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
)

func TestDaemonReconnectsWhenTheNetworkVanishes(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	srv.SetSilenceLimit(500 * time.Millisecond)
	stop := runDaemonUntil(t, srv.testWorkspace, t.TempDir())
	defer stop()

	first := filepath.Join(t.TempDir(), "pid")
	firstID := startLoopCommand(t, srv, first)
	pid := proctest.WaitForPID(t, first, 10*time.Second)

	// An idle connection outlives the silence limit via heartbeats.
	time.Sleep(time.Second)
	if _, _, ok := srv.CurrentBoot(srv.WorkspaceID); !ok {
		t.Fatal("the idle connection was ended")
	}

	srv.StallConnections()
	eventually(t, "the silent connection to end", func() bool {
		_, _, ok := srv.CurrentBoot(srv.WorkspaceID)
		return !ok
	})

	second := filepath.Join(t.TempDir(), "pid")
	secondID := startLoopCommand(t, srv, second)
	secondPID := proctest.WaitForPID(t, second, 10*time.Second)
	if !proctest.Running(t, pid) {
		t.Fatal("reconnecting ended the running command")
	}
	stopLoopCommand(t, srv, firstID, pid)
	stopLoopCommand(t, srv, secondID, secondPID)
}
