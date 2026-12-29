//go:build linux || darwin

package connect_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
)

func TestExecutionTimeoutContinuesOfflineAndReportsOnceOnReconnectIfOnline(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	stop := runDaemonUntil(t, srv.testWorkspace, t.TempDir())
	defer stop()
	srv.AwaitRoute(t, srv.WorkspaceID)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	path := filepath.Join(t.TempDir(), "pid")
	timeout := 2 * time.Second
	start := time.Now()
	id := srv.Spawn(t, spawnCommand("", `printf ready; sleep 30 & echo $! > '`+path+`'; wait`, &linkv1.SpawnSpec{
		TimeoutNanos: int64(timeout),
	}))

	var child int
	eventually(t, "the child PID", func() bool {
		data, _ := os.ReadFile(path)
		child, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		return child > 0
	})

	srv.SetOffline(true)
	eventually(t, "disconnection", func() bool {
		_, _, ok := srv.CurrentBoot(srv.WorkspaceID)
		return !ok
	})
	if err := syscall.Kill(child, 0); err != nil {
		t.Fatalf("child stopped before timeout: %v", err)
	}
	eventually(t, "termination of the child while offline", func() bool {
		return errors.Is(syscall.Kill(child, 0), syscall.ESRCH) || ctx.Err() != nil
	})
	if ctx.Err() != nil || time.Since(start) < timeout {
		t.Fatalf("unexpected offline timeout after %s", time.Since(start))
	}

	// Reconnect: FinalEvent was attempted once while disconnected and must not be replayed.
	srv.SetOffline(false)
	srv.AwaitRoute(t, srv.WorkspaceID)
	time.Sleep(200 * time.Millisecond)
	if srv.EventCount(id) != 0 {
		t.Fatalf("offline timeout replayed FinalEvent after reconnect: %d", srv.EventCount(id))
	}
	readReply, err := srv.CallCommand(ctx, srv.WorkspaceID, readOutputCommand(id, 64))
	if err != nil || !hasRange(readReply) || string(readReply.GetRange().GetData()) != "ready" || !readReply.GetRange().GetEof() {
		t.Fatalf("tail = (%v, %v), want ready EOF", readReply, err)
	}
}
