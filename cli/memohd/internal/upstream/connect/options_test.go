//go:build linux || darwin

package connect_test

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
)

func TestCommandOptionsReachTheProcess(t *testing.T) {
	t.Setenv("MEMOHD_TOKEN", "private")
	t.Setenv("MEMOHD_LAUNCH", "private")
	t.Setenv("INHERITED_VAR", "inherited")
	t.Setenv("OVERRIDDEN_VAR", "old")
	for _, tc := range []struct {
		name      string
		loseReply bool
		pty       *linkv1.PtySize
	}{
		{name: "pipe"},
		{name: "PTY with lost reply", loseReply: true, pty: &linkv1.PtySize{Rows: 24, Cols: 80}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestLinkServer(t)
			wire := &dropReply{Dialer: srv.NewDialer(), server: srv}
			stop := runWithDialer(t, srv.testWorkspace, t.TempDir(), wire)
			defer stop()
			srv.AwaitRoute(t, srv.WorkspaceID)

			dir := t.TempDir()
			id := "trm_" + uuid.NewV7().String()
			script := `test -z "${MEMOHD_TOKEN+x}${MEMOHD_LAUNCH+x}" || exit 12
[ "$PWD" -ef . ] || exit 13
printf '%s|%s|%s|%s|%s\n' "$INHERITED_VAR" "$OVERRIDDEN_VAR" "${EMPTY_VAR-unset}" "$EXTRA_VAR" "$GOMEMLIMIT" >> ./observed`
			kind := linkv1.CommandKind_COMMAND_KIND_SPAWN
			if tc.pty != nil {
				kind = linkv1.CommandKind_COMMAND_KIND_SPAWN_PTY
				script = "test \"$(stty size)\" = \"24 80\" || exit 14\n" + script
			}
			cmd := &linkv1.Command{
				Kind:       kind,
				TerminalId: id,
				Dir:        dir,
				PtySize:    tc.pty,
				Env:        []string{"OVERRIDDEN_VAR=foo=bar", "EMPTY_VAR=", "EXTRA_VAR=text with spaces", "GOMEMLIMIT=for the shell only"},
				Argv:       []string{"sh", "-c", script},
			}

			if tc.loseReply {
				wire.armed.Store(true)
				if _, err := srv.CallCommand(t.Context(), srv.WorkspaceID, cmd); err == nil || wire.armed.Load() {
					t.Fatalf("expected dropped reply, got %v", err)
				}
				srv.SetOffline(false)
				srv.AwaitRoute(t, srv.WorkspaceID)
			} else {
				reply, err := srv.CallCommand(t.Context(), srv.WorkspaceID, cmd)
				if err != nil || reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
					t.Fatalf("spawn = (%v, %v)", reply, err)
				}
			}

			ev := srv.WaitResult(t, id)
			if ev.GetResult() != linkv1.ResultKind_RESULT_KIND_EXIT || ev.ExitCode == nil || ev.GetExitCode() != 0 {
				t.Fatalf("command failed: %+v", ev)
			}
			if wire.spawns.Load() != 1 {
				t.Fatalf("wire deliveries = %d, want 1", wire.spawns.Load())
			}
			got, err := os.ReadFile(filepath.Join(dir, "observed"))
			if err != nil || string(got) != "inherited|foo=bar||text with spaces|for the shell only\n" {
				t.Fatalf("unexpected command environment: %q, %v", got, err)
			}
		})
	}
}

func TestCommandOptionsMissingDirectoryNeverFallsBack(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	stop := runDaemonUntil(t, srv.testWorkspace, t.TempDir())
	defer stop()
	srv.AwaitRoute(t, srv.WorkspaceID)

	marker := filepath.Join(t.TempDir(), "ran")
	dir := filepath.Join(t.TempDir(), "missing")
	id := "trm_" + uuid.NewV7().String()
	reply, err := srv.CallCommand(t.Context(), srv.WorkspaceID, &linkv1.Command{
		Kind:       linkv1.CommandKind_COMMAND_KIND_SPAWN,
		TerminalId: id,
		Dir:        dir,
		Argv:       []string{"touch", marker},
	})
	if err != nil || reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_START_FAILED {
		t.Fatalf("expected START_FAILED, got (%v, %v)", reply, err)
	}
	ev := srv.WaitResult(t, id)
	if ev.GetResult() != linkv1.ResultKind_RESULT_KIND_START_FAILED || ev.GetFailureReason() != "work_dir_not_found: "+syscall.ENOENT.Error() {
		t.Fatalf("unexpected result: %+v", ev)
	}
	// Repairing the directory and reconnecting must not revive the failed command.
	if err = os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	srv.DropConnections()
	srv.AwaitRoute(t, srv.WorkspaceID)
	freshID := srv.Spawn(t, &linkv1.Command{Argv: []string{"/bin/sh", "-c", "exit 0"}})
	srv.WaitResult(t, freshID)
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
	srv := newTestLinkServer(t)
	stop := runDaemonUntil(t, srv.testWorkspace, t.TempDir())
	defer stop()
	srv.AwaitRoute(t, srv.WorkspaceID)

	for _, tc := range []struct {
		name, dir, program, want string
		env                      []string
	}{
		{name: "override", dir: "bin", program: "selected-shell", want: "changed", env: []string{"PATH=" + bin, "INHERITED_VAR=changed"}},
		{name: "inherit", program: "/bin/sh", want: "original"},
	} {
		id := srv.Spawn(t, &linkv1.Command{
			Dir: tc.dir,
			Env: tc.env,
			Argv: []string{tc.program, "-c", `test -z "${MEMOHD_TOKEN+x}${MEMOHD_LAUNCH+x}" || exit 12
printf '%s' "$INHERITED_VAR" > "$0"`, tc.name},
		})
		ev := srv.WaitResult(t, id)
		if ev.GetResult() != linkv1.ResultKind_RESULT_KIND_EXIT || ev.GetExitCode() != 0 {
			t.Fatalf("%s: exit = %+v", tc.name, ev)
		}
		got, err := os.ReadFile(filepath.Join(dir, tc.dir, tc.name))
		if err != nil || string(got) != tc.want {
			t.Fatalf("%s: unexpected command output %q, %v", tc.name, got, err)
		}
	}
}
