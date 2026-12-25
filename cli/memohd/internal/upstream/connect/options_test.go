//go:build linux || darwin

package connect_test

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestCommandOptionsReachTheProcess(t *testing.T) {
	t.Setenv("MEMOHD_TOKEN", "private")
	t.Setenv("MEMOHD_LAUNCH", "private")
	t.Setenv("INHERITED_VAR", "inherited")
	t.Setenv("OVERRIDDEN_VAR", "old")
	for _, test := range []struct {
		name      string
		loseReply bool
		pty       public.TerminalSize
	}{
		{name: "pipe"}, {name: "PTY with lost reply", loseReply: true, pty: public.TerminalSize{Rows: 24, Columns: 80}},
	} {
		t.Run(test.name, func(t *testing.T) {
			srv := linktest.New(t)
			wire := &dropReply{Dialer: newDialer(srv, srv.Workspace), server: srv}
			stop := runWithDialer(t, srv.Workspace, t.TempDir(), wire)
			defer stop()
			awaitRoute(t, srv)
			dir := t.TempDir()
			in := srv.Attempt()
			id := in.TerminalID.String()
			in.Dir = dir
			if test.loseReply {
				in.PTY.Rows, in.PTY.Cols = 24, 80
			}
			in.Env = map[string]string{"OVERRIDDEN_VAR": "foo=bar", "EMPTY_VAR": "", "EXTRA_VAR": "text with spaces", "GOMEMLIMIT": "for the shell only"}
			in.Argv = []string{"sh", "-c", `test -z "${MEMOHD_TOKEN+x}${MEMOHD_LAUNCH+x}" || exit 12
[ "$PWD" -ef . ] || exit 13
printf '%s|%s|%s|%s|%s\n' "$INHERITED_VAR" "$OVERRIDDEN_VAR" "${EMPTY_VAR-unset}" "$EXTRA_VAR" "$GOMEMLIMIT" >> ./observed`}
			if test.loseReply {
				in.Argv[2] = `test "$(stty size)" = "24 80" || exit 14
` + in.Argv[2]
				srv.InterceptSpawn(func(send func() error) error {
					// The request must have captured its own copy of the environment.
					in.Env["OVERRIDDEN_VAR"] = "modified"
					if err := send(); err != nil {
						return err
					}
					return errInterrupted
				})
			}
			_, err := srv.API.Launch(srv.Manager(t.Context()), in)
			if test.loseReply {
				_ = apperrtest.RequireCode(t, err, public.CodeOutcomeUnknown)
				if !errors.Is(err, errInterrupted) {
					t.Fatalf("expected interrupted reply: %v", err)
				}
				srv.Restart(t)
				requireFreshCommand(t, srv)
			} else if err != nil {
				t.Fatal(err)
			}
			waitResult(t, srv, id)
			term, err := srv.Lookup(t.Context(), id)
			want := int32(1)
			if test.loseReply {
				want++ // The new command after restart.
			}
			if wire.spawns.Load() != want || srv.Events.Len() != int(want) {
				t.Fatalf("wire deliveries = %d, results = %d, want %d of each", wire.spawns.Load(), srv.Events.Len(), want)
			}
			if err != nil || int(term.PTY.Rows) != test.pty.Rows || int(term.PTY.Cols) != test.pty.Columns || !term.SpawnMayHaveBeenSent || term.Result == nil || term.Result.Result != "exit" || term.Result.ExitCode == nil || *term.Result.ExitCode != 0 {
				t.Fatalf("command failed: %v, %v", term.Result, err)
			}
			got, err := os.ReadFile(filepath.Join(dir, "observed"))
			if err != nil || string(got) != "inherited|foo=bar||text with spaces|for the shell only\n" {
				t.Fatalf("unexpected command environment: %q, %v", got, err)
			}
		})
	}
}

func TestCommandOptionsMissingDirectoryNeverFallsBack(t *testing.T) {
	srv := linktest.New(t)
	runDaemon(t, srv, t.TempDir())
	awaitRoute(t, srv)
	marker := filepath.Join(t.TempDir(), "ran")
	dir := filepath.Join(t.TempDir(), "missing")
	var attempts atomic.Int32
	srv.InterceptSpawn(func(send func() error) error { attempts.Add(1); return send() })
	cmd := srv.Attempt("touch", marker)
	id := cmd.TerminalID.String()
	cmd.Dir = dir
	failed, err := srv.API.Launch(srv.Manager(t.Context()), cmd)
	_ = apperrtest.RequireCode(t, err, public.CodeStartFailed)
	if !errors.Is(err, public.ErrStartFailed) || failed.ID.String() != id || !failed.SpawnMayHaveBeenSent {
		t.Fatalf("expected explicit start failure: %+v, %v", failed, err)
	}
	waitResult(t, srv, id)
	term, err := srv.Lookup(t.Context(), id)
	if err != nil || term.Result == nil || term.Result.Result != "start_failed" || term.Result.FailureReason != "work_dir_not_found: "+syscall.ENOENT.Error() {
		t.Fatalf("unexpected result: %+v, %v", term.Result, err)
	}
	// Repairing the directory cannot revive the failed command.
	if err = os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	reconnectDaemon(t, srv)
	requireFreshCommand(t, srv)
	again, err := srv.Lookup(t.Context(), id)
	if err != nil || again.Result == nil || again.Result.Result != "start_failed" || again.FinalEventID != term.FinalEventID || attempts.Load() != 2 {
		t.Fatalf("failed command changed after reconnect: %+v, %v, attempts = %d", again, err, attempts.Load())
	}
	if _, err = os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("command ran outside the requested directory: %v", err)
	}
}

func TestCommandOptionsAreScopedToOneProcess(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("INHERITED_VAR", "original")
	t.Setenv("MEMOHD_TOKEN", "private")
	t.Setenv("MEMOHD_LAUNCH", "internal")
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/bin/sh", filepath.Join(bin, "selected-shell")); err != nil {
		t.Fatal(err)
	}
	srv := linktest.New(t)
	runDaemon(t, srv, t.TempDir())
	awaitRoute(t, srv)
	for _, test := range []struct {
		name, dir, program, want string
		env                      map[string]string
	}{
		{name: "override", dir: "bin", program: "selected-shell", want: "changed", env: map[string]string{"PATH": bin, "INHERITED_VAR": "changed"}},
		{name: "inherit", program: "/bin/sh", want: "original"},
	} {
		in := srv.Attempt()
		id := in.TerminalID.String()
		in.Dir, in.Env = test.dir, test.env
		in.Argv = []string{test.program, "-c", `test -z "${MEMOHD_TOKEN+x}${MEMOHD_LAUNCH+x}" || exit 12
printf '%s' "$INHERITED_VAR" > "$0"`, test.name}
		if _, err := srv.API.Launch(srv.Manager(t.Context()), in); err != nil {
			t.Fatal(err)
		}
		waitResult(t, srv, id)
		got, err := os.ReadFile(filepath.Join(dir, test.dir, test.name))
		if err != nil || string(got) != test.want {
			t.Fatalf("%s: unexpected command output %q, %v", test.name, got, err)
		}
	}
}
