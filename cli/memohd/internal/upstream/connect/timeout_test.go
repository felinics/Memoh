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
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

func TestExecutionTimeoutContinuesOfflineAndReportsOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		size public.TerminalSize
	}{{"pipe", public.TerminalSize{}}, {"pty", public.TerminalSize{Rows: 24, Columns: 80}}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := linktest.New(t)
			runDaemon(t, srv, t.TempDir())
			awaitRoute(t, srv)
			ctx, cancel := context.WithTimeout(authctx.WithContext(t.Context(), authctxtest.Customer(uuid.NewV7(), srv.TenantID, public.PermRead, public.PermExecute, public.PermTeam)), 15*time.Second)
			defer cancel()
			ws, err := srv.API.Open(ctx, srv.WorkspaceID)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "pid")
			cmd := ws.Command("sh", "-c", `printf ready; sleep 30 & echo $! > "$1"; wait`, "child", path)
			cmd.Terminal, cmd.Timeout = tc.size, 2*time.Second
			start := time.Now()
			process, err := cmd.Spawn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			ref := process.Ref()
			var child int
			eventually(t, "the child PID", func() bool {
				data, _ := os.ReadFile(path)
				child, _ = strconv.Atoi(strings.TrimSpace(string(data)))
				return child > 0
			})
			wait, cancelWait := context.WithCancel(ctx)
			cancelWait()
			if _, err = process.Wait(wait); !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled wait: %v", err)
			}
			process.Detach()
			srv.SetOffline(true)
			eventually(t, "disconnection", func() bool {
				_, bootErr := srv.Daemon.CurrentBoot(ctx, srv.TenantID, srv.WorkspaceID)
				return bootErr != nil
			})
			if err = syscall.Kill(child, 0); err != nil {
				t.Fatalf("child stopped before timeout: %v", err)
			}
			eventually(t, "termination of the child while offline", func() bool { return errors.Is(syscall.Kill(child, 0), syscall.ESRCH) || ctx.Err() != nil })
			if ctx.Err() != nil || time.Since(start) < cmd.Timeout || srv.Events.Len() != 0 {
				t.Fatalf("unexpected offline result after %s, events=%d", time.Since(start), srv.Events.Len())
			}
			srv.SetOffline(false)
			awaitRoute(t, srv)
			resumed, err := ws.Attach(ctx, ref, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer resumed.Detach()
			state, err := resumed.Wait(ctx)
			if err != nil || state.TerminationReason != "timeout" || state.Success() || state.ExitCode != -1 {
				t.Fatalf("resumed result: %+v, %v", state, err)
			}
			var output strings.Builder
			for chunk, readErr := range resumed.Output(ctx) {
				if readErr != nil {
					t.Fatal(readErr)
				}
				output.Write(chunk.Data)
			}
			if output.String() != "ready" {
				t.Fatalf("tail=%q", output.String())
			}
			if err = resumed.Kill(ctx); err != nil {
				t.Fatal(err)
			}
			again, err := resumed.Wait(ctx)
			if err != nil || *again != *state || srv.Events.Len() != 1 {
				t.Fatalf("result changed after Kill: %+v %v, events=%d", again, err, srv.Events.Len())
			}
		})
	}
}
