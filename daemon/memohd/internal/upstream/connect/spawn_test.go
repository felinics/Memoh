//go:build linux || darwin

package connect_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"
	"uuid"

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
			id := "trm_" + uuid.NewV7().String()
			defer func() { _ = os.WriteFile(marker+".end", nil, 0o600) }()

			cmd := &linkv1.Command{
				Kind:       linkv1.CommandKind_COMMAND_KIND_SPAWN,
				TerminalId: id,
				Argv:       []string{"/bin/sh", "-c", `echo ran >> "$0"; n=0; while [ ! -e "$0.end" ] && [ "$n" -lt 1200 ]; do /bin/sleep 0.05; n=$((n+1)); done; exit 17`, marker},
			}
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

			// Re-sending the same terminal ID on the same run must be idempotent and never start a second process.
			dupReply, err := srv.CallCommand(t.Context(), srv.WorkspaceID, cmd)
			if err != nil || dupReply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
				t.Fatalf("duplicate spawn = (%v, %v), want OK", dupReply, err)
			}

			// A fresh command runs normally on the same route.
			freshMarker := filepath.Join(t.TempDir(), "fresh")
			freshID := srv.Spawn(t, &linkv1.Command{Argv: []string{"/bin/sh", "-c", `echo fresh >> "$0"`, freshMarker}})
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
	reply, err := srv.CallCommand(t.Context(), srv.WorkspaceID, &linkv1.Command{
		Kind:          linkv1.CommandKind_COMMAND_KIND_SPAWN,
		TerminalId:    "trm_" + uuid.NewV7().String(),
		StartSequence: boot + 1,
		Argv:          []string{"touch", marker},
	})
	if err != nil || reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_STALE_BOOT {
		t.Fatalf("stale spawn = (%v, %v), want STALE_BOOT", reply, err)
	}
	if _, err = os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("stale spawn ran command: %v", err)
	}
}
