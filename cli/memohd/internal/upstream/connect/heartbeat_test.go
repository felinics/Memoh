//go:build linux || darwin

package connect_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/cli/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
)

func TestDaemonReconnectsWhenTheNetworkVanishes(t *testing.T) {
	srv := linktest.New(t)
	srv.SetSilenceLimit(t, 500*time.Millisecond)
	_ = runDaemon(t, srv, t.TempDir())
	first := filepath.Join(t.TempDir(), "pid")
	firstID := startCommand(t, srv, first)
	pid := proctest.WaitForPID(t, first, 10*time.Second)

	// An idle connection outlives the limit.
	time.Sleep(time.Second)
	if _, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err != nil {
		t.Fatalf("the idle connection was ended: %v", err)
	}

	srv.StallConnections()
	eventually(t, "the silent connection to end", func() bool {
		_, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID)
		return err != nil
	})
	second := filepath.Join(t.TempDir(), "pid")
	secondID := startCommand(t, srv, second)
	secondPID := proctest.WaitForPID(t, second, 10*time.Second)
	if !proctest.Running(t, pid) {
		t.Fatal("reconnecting ended the running command")
	}
	stopTestCommand(t, srv, firstID, pid)
	stopTestCommand(t, srv, secondID, secondPID)
}
