//go:build linux || darwin

package connect_test

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
)

func TestCommandOptionsReachTheProcess(t *testing.T) {
	t.Setenv("MEMOHD_TOKEN", "private")
	t.Setenv("MEMOHD_LAUNCH", "private")
	t.Setenv("INHERITED_VAR", "inherited")
	t.Setenv("OVERRIDDEN_VAR", "old")

	srv := newTestLinkServer(t)
	wire := &dropReply{Dialer: srv.NewDialer(), server: srv}
	stop := runWithDialer(t, srv.testWorkspace, t.TempDir(), wire)
	defer stop()
	srv.AwaitRoute(t, srv.WorkspaceID)

	dir := t.TempDir()
	gate := filepath.Join(dir, "go")
	id := newExecutionID()
	script := `test "$(stty size)" = "24 80" || exit 14
test -z "${MEMOHD_TOKEN+x}${MEMOHD_LAUNCH+x}" || exit 12
[ "$PWD" -ef . ] || exit 13
printf '%s|%s|%s|%s|%s\n' "$INHERITED_VAR" "$OVERRIDDEN_VAR" "${EMPTY_VAR-unset}" "$EXTRA_VAR" "$GOMEMLIMIT" >> ./observed
while [ ! -e ./go ]; do sleep 0.02; done`
	cmd := spawnCommand(id, script, &linkv1.SpawnSpec{
		Dir: dir,
		Env: []string{"OVERRIDDEN_VAR=foo=bar", "EMPTY_VAR=", "EXTRA_VAR=text with spaces", "GOMEMLIMIT=for the shell only"},
	})

	wire.armed.Store(true)
	if _, err := srv.CallCommand(t.Context(), srv.WorkspaceID, cmd); err == nil || wire.armed.Load() {
		t.Fatalf("expected dropped reply, got %v", err)
	}
	srv.SetOffline(false)
	srv.AwaitRoute(t, srv.WorkspaceID)
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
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
}

func TestCommandOptionsMissingDirectoryNeverFallsBack(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	stop := runDaemonUntil(t, srv.testWorkspace, t.TempDir())
	defer stop()
	srv.AwaitRoute(t, srv.WorkspaceID)

	marker := filepath.Join(t.TempDir(), "ran")
	dir := filepath.Join(t.TempDir(), "missing")
	id := newExecutionID()
	reply, err := srv.CallCommand(t.Context(), srv.WorkspaceID, spawnCommand(id, "touch '"+marker+"'", &linkv1.SpawnSpec{Dir: dir}))
	if err != nil || reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_START_FAILED {
		t.Fatalf("expected START_FAILED, got (%v, %v)", reply, err)
	}
	ev := srv.WaitResult(t, id)
	if ev.GetResult() != linkv1.ResultKind_RESULT_KIND_START_FAILED || ev.GetFailureReason() != "work_dir_not_found: "+syscall.ENOENT.Error() {
		t.Fatalf("unexpected result: %+v", ev)
	}
	if err = os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	srv.DropConnections()
	srv.AwaitRoute(t, srv.WorkspaceID)
	freshID := srv.Spawn(t, spawnCommand("", "exit 0", nil))
	srv.WaitResult(t, freshID)
	if _, err = os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("command ran outside the requested directory: %v", err)
	}
}
