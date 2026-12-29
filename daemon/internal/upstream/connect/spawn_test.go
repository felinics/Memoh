//go:build linux || darwin

package connect_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
)

func TestUnconfirmedSpawnIsNeverRepeated(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		cutReply   bool
		disconnect bool
	}{
		{name: "duplicate spawn on open connection"},
		{name: "socket cut before daemon reply", cutReply: true, disconnect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := newTestLinkServer(t)
			dialer := srv.NewDialer()
			dialer.SetHeartbeat(100*time.Millisecond, time.Second)
			wire := &dropReply{Dialer: dialer, server: srv}
			stop := runWithDialer(t, srv.testWorkspace, t.TempDir(), wire)
			defer stop()
			srv.AwaitRoute(t, srv.WorkspaceID)

			marker := filepath.Join(t.TempDir(), "runs")
			id := newExecutionID()
			defer func() { _ = os.WriteFile(marker+".end", nil, 0o600) }()

			cmd := spawnCommand(id, `echo ran >> '`+marker+`'; n=0; while [ ! -e '`+marker+`.end' ] && [ "$n" -lt 1200 ]; do /bin/sleep 0.05; n=$((n+1)); done; exit 17`, nil)
			if tc.cutReply {
				wire.armed.Store(true)
				if _, err := srv.CallCommand(t.Context(), srv.WorkspaceID, cmd); err == nil || wire.armed.Load() {
					t.Fatalf("expected dropped reply, got %v", err)
				}
			} else {
				reply, err := srv.CallCommand(t.Context(), srv.WorkspaceID, cmd)
				if err != nil || reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
					t.Fatalf("first spawn = (%v, %v)", reply, err)
				}
			}

			eventually(t, "the running command", func() bool {
				b, readErr := os.ReadFile(marker)
				return readErr == nil && string(b) == "ran\n"
			})

			if tc.disconnect {
				srv.SetOffline(false)
				srv.AwaitRoute(t, srv.WorkspaceID)
			}

			dupReply, err := srv.CallCommand(t.Context(), srv.WorkspaceID, cmd)
			if err != nil || dupReply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
				t.Fatalf("duplicate spawn = (%v, %v), want OK", dupReply, err)
			}

			freshMarker := filepath.Join(t.TempDir(), "fresh")
			freshID := srv.Spawn(t, spawnCommand("", `echo fresh >> '`+freshMarker+`'`, nil))
			srv.WaitResult(t, freshID)
			if got, readErr := os.ReadFile(freshMarker); readErr != nil || string(got) != "fresh\n" {
				t.Fatalf("fresh marker = %q, %v", got, readErr)
			}

			if err = os.WriteFile(marker+".end", nil, 0o600); err != nil {
				t.Fatal(err)
			}
			ev := srv.WaitResult(t, id)
			if ev.GetResult() != linkv1.ResultKind_RESULT_KIND_EXIT || ev.GetExitCode() != 17 {
				t.Fatalf("original exit = %+v, want exit 17", ev)
			}
			if ran, readErr := os.ReadFile(marker); readErr != nil || string(ran) != "ran\n" {
				t.Fatalf("marker = (%q, %v), want exactly one run", ran, readErr)
			}
		})
	}
}

func TestStaleBootSpawnIsRefusedWithoutRunning(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	stop := runDaemonUntil(t, srv.testWorkspace, t.TempDir())
	defer stop()
	srv.AwaitRoute(t, srv.WorkspaceID)

	boot, _, ok := srv.CurrentBoot(srv.WorkspaceID)
	if !ok {
		t.Fatal("missing boot")
	}
	marker := filepath.Join(t.TempDir(), "stale")
	cmd := spawnCommand(newExecutionID(), "touch '"+marker+"'", nil)
	cmd.StartSequence = boot + 1
	reply, err := srv.CallCommand(t.Context(), srv.WorkspaceID, cmd)
	if err != nil || reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_STALE_BOOT {
		t.Fatalf("stale spawn = (%v, %v), want STALE_BOOT", reply, err)
	}
	if _, err = os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("stale spawn ran command: %v", err)
	}
}
