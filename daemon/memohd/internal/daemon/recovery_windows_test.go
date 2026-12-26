//go:build windows

package daemon_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/daemon"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream/upstreamtest"
)

const (
	ownerDirEnv = "MEMOHD_TEST_JOB_OWNER_DIR"
	jobTimeout  = 15 * time.Second
)

func TestMain(m *testing.M) { proctest.Main(m) }

// The owner must be a separate process. Stopping a goroutine would leave
// its Job Object handles open, unlike a real daemon crash.
func TestDaemonRecoversAfterJobOwnerExit(t *testing.T) {
	if dir := os.Getenv(ownerDirEnv); dir != "" {
		runJobOwner(t, dir)
		return
	}
	dir := t.TempDir()
	owner := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDaemonRecoversAfterJobOwnerExit$") //nolint:gosec // G204: re-executes this test binary in the child role.
	owner.Env = append(os.Environ(), ownerDirEnv+"="+dir)
	owner.Stdout, owner.Stderr = os.Stdout, os.Stderr
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if owner.ProcessState == nil {
			_ = owner.Process.Kill()
			_ = owner.Wait()
		}
	}()
	pids := make([]int, 0, 3)
	for _, file := range []string{"parent.pid", "child.pid", "held.pid"} {
		pid := proctest.WaitForPID(t, filepath.Join(dir, file), jobTimeout)
		if !proctest.Running(t, pid) {
			t.Fatalf("%s process %d exited before the daemon", file, pid)
		}
		pids = append(pids, pid)
	}
	if err := owner.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := owner.Wait(); err == nil {
		t.Fatal("the job owner ended normally")
	}
	for _, pid := range pids {
		if !proctest.Eventually(jobTimeout, func() bool { return !proctest.Running(t, pid) }) {
			t.Fatalf("process %d survived the last job handle closing", pid)
		}
	}
	if proctest.Exists(filepath.Join(dir, "ran")) {
		t.Fatal("the suspended command ran")
	}

	st, srv, conn := runWindowsDaemon(t, dir, 2)
	hello := conn.Hello()
	if len(hello.Live) != 0 || len(hello.Pending) != 1 || hello.Pending[0].TerminalID != "trm_active" {
		t.Fatalf("unexpected restart snapshot: %+v", hello)
	}
	ev := srv.WaitEvent(t, "trm_active", jobTimeout)
	want := upstream.OutputEnd{Stdout: 7, Stderr: 3, Incomplete: true}
	if ev.ID != hello.Pending[0].EventID || ev.Result.Kind != upstream.ResultDied || ev.Result.Output == nil || *ev.Result.Output != want {
		t.Fatalf("unexpected recovered result: %+v", ev)
	}
	for channel, suffix := range map[upstream.Channel]string{upstream.ChannelStdout: "artial", upstream.ChannelStderr: "rr"} {
		read := upstream.Command{Kind: upstream.CommandReadOutput, TerminalID: "trm_active", Read: upstream.ReadRequest{Channel: channel, Offset: 1}}
		if r := conn.Call(t, read, jobTimeout); r.Status != upstream.ReplyOK || r.Output == nil || !r.Output.Sealed || string(r.Output.Data) != suffix {
			t.Fatalf("read %s after recovery: %+v, want sealed %q", channel, r, suffix)
		}
	}
	if _, err := st.Get(t.Context(), "trm_held"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the unreleased record was not discarded: %v", err)
	}
	if r := conn.Call(t, spawnParent(dir, conn.StartSeq()), jobTimeout); r.Status != upstream.ReplyFinal {
		t.Fatalf("retry of recovered command: %v, want final", r)
	}
}

// runJobOwner starts one terminal tree, then leaves a second record at the
// boundary between storing the suspended process identity and releasing it.
func runJobOwner(t *testing.T, dir string) {
	t.Helper()
	st, srv, conn := runWindowsDaemon(t, dir, 1)
	if r := conn.Call(t, spawnParent(dir, conn.StartSeq()), jobTimeout); r.Status != upstream.ReplyOK {
		t.Fatalf("spawn: %+v", r)
	}
	srv.WaitOutput(t, "trm_active", upstream.ChannelStdout, "partial", jobTimeout)
	srv.WaitOutput(t, "trm_active", upstream.ChannelStderr, "err", jobTimeout)
	rec, err := st.Get(t.Context(), "trm_active")
	if err != nil || rec.Identity == nil || !rec.Released {
		t.Fatalf("running command record = %+v, error = %v", rec, err)
	}
	if err = st.Insert(t.Context(), "trm_held", conn.StartSeq()); err != nil {
		t.Fatal(err)
	}
	held, err := proc.Start(t.Context(), proctest.Sleeper(filepath.Join(dir, "ran")))
	if err != nil {
		t.Fatal(err)
	}
	if err = st.SetIdentity(t.Context(), "trm_held", held.Identity()); err != nil {
		t.Fatal(err)
	}
	for file, pid := range map[string]int{"parent.pid": rec.Identity.PID, "held.pid": held.Identity().PID} {
		if err = proctest.WritePID(filepath.Join(dir, file), pid); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(time.Minute)
	t.Fatal("the test never stopped the job owner")
}

func spawnParent(dir string, seq int64) upstream.Command {
	spec := proctest.Parent(filepath.Join(dir, "child.pid"))
	return upstream.Command{Kind: upstream.CommandSpawn, TerminalID: "trm_active", StartSeq: seq, Spawn: upstream.SpawnSpec{Args: spec.Args}}
}

func runWindowsDaemon(t *testing.T, dir string, seq int64) (*store.Store, *upstreamtest.Server, *upstreamtest.Conn) {
	t.Helper()
	st, err := store.Open(t.Context(), filepath.Join(dir, daemon.StateFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := upstreamtest.NewServer(seq)
	d := daemon.New(daemon.Config{
		Store: st, Dialer: srv, WorkspaceID: upstreamtest.DefaultIdentity.WorkspaceID,
		OutputDir: filepath.Join(dir, daemon.OutputDir),
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case runErr := <-done:
			if !errors.Is(runErr, context.Canceled) {
				t.Errorf("Run: %v", runErr)
			}
		case <-time.After(jobTimeout):
			t.Error("daemon did not stop")
		}
	})
	return st, srv, srv.WaitConn(t, 0, jobTimeout)
}
