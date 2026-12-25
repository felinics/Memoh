//go:build linux || darwin

package connect_test

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/cli/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

var errInterrupted = errors.New("interrupted by the test")

func TestOfflineRequestNeverRunsWhenTheDaemonConnects(t *testing.T) {
	srv := linktest.New(t)
	var attempts atomic.Int32
	srv.InterceptSpawn(func(send func() error) error { attempts.Add(1); return send() })
	marker := filepath.Join(t.TempDir(), "offline")
	in := srv.Attempt("touch", marker)
	id := in.TerminalID.String()
	_, err := srv.API.Launch(srv.Manager(t.Context()), in)
	if ae := apperrtest.RequireCode(t, err, public.CodeWorkspaceOffline); ae.Retryable {
		t.Fatal("offline command was advertised as retryable")
	}

	_, err = srv.Lookup(t.Context(), id)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	if attempts.Load() != 0 {
		t.Fatal("an offline request reached dispatch")
	}
	runDaemon(t, srv, t.TempDir())
	requireFreshCommand(t, srv)
	_, err = srv.Lookup(t.Context(), id)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) || attempts.Load() != 1 || srv.Events.Len() != 1 {
		t.Fatalf("offline command left a trace: marker error = %v, attempts = %d, results = %d", err, attempts.Load(), srv.Events.Len())
	}
}

func TestUnconfirmedSpawnIsNeverRepeated(t *testing.T) {
	for _, test := range []struct {
		name                            string
		beforeSend, disconnect, restart bool
	}{
		{name: "lost reply on open connection"},
		{name: "socket cut before daemon reply", disconnect: true},
		{name: "server restart after lost reply", restart: true},
		{name: "failure before network write", beforeSend: true},
		{name: "disconnect before network write", beforeSend: true, disconnect: true},
		{name: "server restart before network write", beforeSend: true, restart: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			srv := linktest.New(t)

			dialer := newDialer(srv, srv.Workspace)
			dialer.SetHeartbeat(100*time.Millisecond, time.Second)
			wire := &dropReply{Dialer: dialer, server: srv}
			stop := runWithDialer(t, srv.Workspace, t.TempDir(), wire)
			defer stop()
			awaitRoute(t, srv)
			marker := filepath.Join(t.TempDir(), "runs")
			cmd := srv.Attempt("/bin/sh", "-c", `echo ran >> "$0"; n=0; while [ ! -e "$0.end" ] && [ "$n" -lt 1200 ]; do /bin/sleep 0.05; n=$((n+1)); done; exit 17`, marker)
			id := cmd.TerminalID.String()
			defer func() { _ = os.WriteFile(marker+".end", nil, 0o600) }()
			cutReply := test.disconnect && !test.beforeSend
			wire.armed.Store(cutReply)
			var attempts atomic.Int32
			intercept := func(send func() error) error {
				if attempts.Add(1) > 1 || cutReply {
					return send()
				}
				if !test.beforeSend {
					if err := send(); err != nil {
						return err
					}
				}
				return errInterrupted
			}
			srv.InterceptSpawn(intercept)
			first, err := srv.API.Launch(srv.Manager(t.Context()), cmd)
			_ = apperrtest.RequireCode(t, err, public.CodeOutcomeUnknown)
			if first.ID.String() != id || first.BootSequence == 0 || !first.SpawnMayHaveBeenSent || first.Result != nil {
				t.Fatalf("unexpected interrupted command: %+v", first)
			}
			if wire.armed.Load() || (!cutReply && !errors.Is(err, errInterrupted)) {
				t.Fatalf("interruption did not occur at the requested point: %v", err)
			}
			wantWire := int32(1)
			if !test.beforeSend {
				wantWire++
				eventually(t, "the running command", func() bool {
					b, readErr := os.ReadFile(marker)
					return readErr == nil && string(b) == "ran\n"
				})
			}
			if test.restart {
				srv.Restart(t)
				srv.InterceptSpawn(intercept)
			} else if test.disconnect {
				reconnectDaemon(t, srv)
			}

			requireFreshCommand(t, srv)
			time.Sleep(300 * time.Millisecond)
			got, err := srv.Lookup(t.Context(), id)
			if err != nil || got.ID.String() != id || got.BootSequence != first.BootSequence || !got.SpawnMayHaveBeenSent || got.Result != nil || got.UnresolvedReported {
				t.Fatalf("lookup changed the interrupted command: %+v, %v", got, err)
			}
			if srv.Events.Len() != 1 {
				t.Fatalf("expected only the fresh command's result, got %d", srv.Events.Len())
			}
			if test.beforeSend {
				if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("command ran despite the interrupted send: %v", err)
				}
			} else {
				requireOriginalExit(t, srv, id, marker)
			}
			if attempts.Load() != 2 || wire.spawns.Load() != wantWire {
				t.Fatalf("attempts = %d, wire deliveries = %d, want 2 and %d including the fresh command", attempts.Load(), wire.spawns.Load(), wantWire)
			}
		})
	}
}

// A new terminal with its own marker proves that the route can carry commands.
func requireFreshCommand(t *testing.T, srv *linktest.Server) {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "fresh")
	id := createEventually(t, srv, "/bin/sh", "-c", `echo fresh >> "$0"`, marker)
	waitResult(t, srv, id)
	if got, err := os.ReadFile(marker); err != nil || string(got) != "fresh\n" || resultOf(t, srv, id) != "exit" {
		t.Fatalf("fresh command marker = %q, %v", got, err)
	}
}

func requireOriginalExit(t *testing.T, srv *linktest.Server, id, marker string) {
	t.Helper()
	if err := os.WriteFile(marker+".end", nil, 0o600); err != nil {
		t.Fatalf("end the command: %v", err)
	}
	eventually(t, "the original exit", func() bool { return resultOf(t, srv, id) != "" })
	terminal, err := srv.Lookup(t.Context(), id)
	if err != nil || !terminal.SpawnMayHaveBeenSent || terminal.Result == nil || terminal.Result.Result != "exit" || terminal.Result.ExitCode == nil || *terminal.Result.ExitCode != 17 || terminal.FinalEventID == "" {
		t.Fatalf("unexpected completion: %+v, %v", terminal, err)
	}
	if ran, err := os.ReadFile(marker); err != nil || string(ran) != "ran\n" {
		t.Fatalf("marker = (%q, %v), want one line", ran, err)
	}
	if got := srv.Events.Len(); got != 2 {
		t.Fatalf("published results = %d, want one per command", got)
	}
}

func reconnectDaemon(t *testing.T, srv *linktest.Server) {
	t.Helper()
	srv.SetOffline(true)
	eventually(t, "the old route to close", func() bool {
		_, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID)
		return err != nil
	})
	srv.SetOffline(false)
	awaitRoute(t, srv)
}

func awaitRoute(t *testing.T, srv *linktest.Server) {
	t.Helper()
	eventually(t, "the daemon to connect", func() bool {
		_, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID)
		return err == nil
	})
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// A missing result says nothing about the effects of the command. Even a
// repeat while its original process is still running must only read the row.
func TestLostResultNeverReplaysTheCommandOnAnotherMachine(t *testing.T) {
	srv := linktest.New(t)
	stop := runDaemonUntil(t, srv, t.TempDir())
	awaitRoute(t, srv)
	dir := t.TempDir()
	marker := filepath.Join(dir, "runs")
	cmd := srv.Attempt("/bin/sh", "-c", `echo ran >> "$0"; echo $$ > "$0.pid.tmp"; mv "$0.pid.tmp" "$0.pid"; n=0; while [ ! -f "$0.end" ] && [ "$n" -lt 600 ]; do /bin/sleep 0.1; n=$((n+1)); done`, marker)
	id := cmd.TerminalID.String()
	var sent atomic.Int32
	srv.InterceptSpawn(func(send func() error) error {
		sent.Add(1)
		if err := send(); err != nil {
			return err
		}
		return errInterrupted
	})
	_, err := srv.API.Launch(srv.Manager(t.Context()), cmd)
	_ = apperrtest.RequireCode(t, err, public.CodeOutcomeUnknown)
	if !errors.Is(err, errInterrupted) || sent.Load() != 1 {
		t.Fatalf("lost reply: %v", err)
	}
	pid := proctest.WaitForPID(t, marker+".pid", 10*time.Second)
	defer func() {
		if err := os.WriteFile(marker+".end", nil, 0o600); err != nil {
			t.Error(err)
		}
		if !proctest.Eventually(5*time.Second, func() bool { return !proctest.Running(t, pid) }) {
			t.Error("the fixture command did not end")
		}
	}()
	stop()
	var replacement atomic.Int32
	srv.InterceptSpawn(func(send func() error) error { replacement.Add(1); return send() })
	runDaemon(t, srv, t.TempDir())
	eventually(t, "new directory to report the missing result", func() bool { return resultOf(t, srv, id) == "lost" })
	if !proctest.Running(t, pid) {
		t.Fatal("expected the old process to outlive its daemon")
	}
	for range 3 {
		got, err := srv.Lookup(t.Context(), id)
		if err != nil || got.ID.String() != id || got.Result == nil || got.Result.Result != "lost" || got.Result.ExitCode != nil || !got.SpawnMayHaveBeenSent {
			t.Fatalf("repeat after loss: %+v, %v", got, err)
		}
	}
	if n := replacement.Load(); n != 0 {
		t.Fatalf("replacement received %d old spawns", n)
	}
	requireFreshCommand(t, srv)
	if replacement.Load() != 1 || srv.Events.Len() != 2 {
		t.Fatalf("replacement deliveries = %d, results = %d, want only a fresh command after loss", replacement.Load(), srv.Events.Len())
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != "ran\n" {
		t.Fatalf("runs = %q, %v", got, err)
	}
}
