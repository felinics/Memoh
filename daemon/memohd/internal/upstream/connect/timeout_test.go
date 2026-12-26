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

func TestExecutionTimeoutContinuesOfflineAndReportsOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		kind linkv1.CommandKind
		size *linkv1.PtySize
	}{
		{"pipe", linkv1.CommandKind_COMMAND_KIND_SPAWN, nil},
		{"pty", linkv1.CommandKind_COMMAND_KIND_SPAWN_PTY, &linkv1.PtySize{Rows: 24, Cols: 80}},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			id := srv.Spawn(t, &linkv1.Command{
				Kind:         tc.kind,
				PtySize:      tc.size,
				TimeoutNanos: int64(timeout),
				Argv:         []string{"sh", "-c", `printf ready; sleep 30 & echo $! > "$1"; wait`, "child", path},
			})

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
			if _, ok := srv.FinalEvent(id); ok {
				t.Fatal("final event delivered while offline")
			}

			srv.SetOffline(false)
			srv.AwaitRoute(t, srv.WorkspaceID)
			ev := srv.WaitResult(t, id)
			if ev.GetResult() != linkv1.ResultKind_RESULT_KIND_TIMEOUT || ev.ExitCode != nil {
				t.Fatalf("resumed result = %+v, want timeout", ev)
			}
			if tc.kind == linkv1.CommandKind_COMMAND_KIND_SPAWN {
				readReply, err := srv.CallCommand(ctx, srv.WorkspaceID, &linkv1.Command{
					Kind:       linkv1.CommandKind_COMMAND_KIND_READ_OUTPUT,
					TerminalId: id,
					Channel:    linkv1.Channel_CHANNEL_STDOUT,
					Offset:     0,
					Limit:      64,
				})
				if err != nil || readReply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK || string(readReply.GetOutput()) != "ready" {
					t.Fatalf("tail = (%v, %v), want ready", readReply, err)
				}
			}

			killReply, err := srv.CallCommand(ctx, srv.WorkspaceID, &linkv1.Command{
				Kind:       linkv1.CommandKind_COMMAND_KIND_KILL,
				TerminalId: id,
			})
			if err != nil || killReply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
				t.Fatalf("kill after timeout = (%v, %v), want OK", killReply, err)
			}
			again, ok := srv.FinalEvent(id)
			if !ok || again.GetResult() != linkv1.ResultKind_RESULT_KIND_TIMEOUT || again.ExitCode != nil || srv.EventCount(id) != 1 {
				t.Fatalf("result changed after Kill: %+v, events=%d", again, srv.EventCount(id))
			}
		})
	}
}
