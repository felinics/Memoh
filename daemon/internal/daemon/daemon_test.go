//go:build linux || darwin

package daemon_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/cli/toolclient"
	"github.com/felinics/memoh/v2/daemon/internal/daemon"
	"github.com/felinics/memoh/v2/daemon/internal/execution"
	"github.com/felinics/memoh/v2/daemon/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
	"github.com/felinics/memoh/v2/daemon/internal/upstream/upstreamtest"
)

const (
	settleTimeout = 10 * time.Second
	quietWindow   = 300 * time.Millisecond
	firstSeq      = 7
	waitForGate   = `while [ ! -e "$1" ]; do sleep 0.02; done`
)

type runningDaemon struct {
	t        *testing.T
	dir      string
	st       *store.Store
	cancel   context.CancelFunc
	err      error
	done     chan struct{}
	stopOnce sync.Once
}

type spyDialer struct {
	identify func(context.Context) (upstream.Identity, error)
	dial     func(context.Context, string) (upstream.Conn, error)
	idCalls  atomic.Int32
	dCalls   atomic.Int32
}

type daemonOptions struct {
	workDir       string
	fileRoot      string
	serverURL     string
	start         execution.StartFunc
	dialer        upstream.Dialer
	workspaceID   string
	answerTimeout time.Duration
	onLocalReady  func()
}

type dialFunc func(ctx context.Context, instanceID string) (upstream.Conn, error)

func (f dialFunc) Identify(_ context.Context) (upstream.Identity, error) {
	return upstreamtest.DefaultIdentity, nil
}

func (f dialFunc) Dial(ctx context.Context, instanceID string) (upstream.Conn, error) {
	return f(ctx, instanceID)
}

func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "memoh" {
		os.Exit(toolclient.RunRoot(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	proctest.Main(m)
}

func startDaemon(t *testing.T, srv *upstreamtest.Server, dir string, opts daemonOptions) *runningDaemon {
	t.Helper()
	st, err := store.Open(dir, "")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	dialer := opts.dialer
	if dialer == nil {
		dialer = srv
	}
	wsID := opts.workspaceID
	if wsID == "" {
		wsID = upstreamtest.DefaultIdentity.WorkspaceID
	}
	fileRoot := opts.fileRoot
	if fileRoot == "" {
		fileRoot = t.TempDir()
	}
	ctx, cancel := context.WithCancel(t.Context())
	d := daemon.New(daemon.Config{
		WorkDir:       opts.workDir,
		FileRoot:      fileRoot,
		StateDir:      dir,
		ServerURL:     opts.serverURL,
		Store:         st,
		Dialer:        dialer,
		WorkspaceID:   wsID,
		Start:         opts.start,
		RedialDelay:   20 * time.Millisecond,
		AnswerTimeout: opts.answerTimeout,
		OnLocalReady:  opts.onLocalReady,
	})
	done := make(chan struct{})
	r := &runningDaemon{t: t, dir: dir, st: st, cancel: cancel, done: done}
	go func() {
		defer close(done)
		r.err = d.Run(ctx)
	}()
	t.Cleanup(r.stop)
	return r
}

func (r *runningDaemon) stop() {
	r.stopOnce.Do(func() {
		r.cancel()
		<-r.done
		if err := r.st.Close(); err != nil {
			r.t.Errorf("store.Close: %v", err)
		}
	})
}

func runOnce(t *testing.T, srv *upstreamtest.Server, dir, wsID string) error {
	t.Helper()
	st, err := store.Open(dir, "")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	return daemon.New(daemon.Config{
		FileRoot:    t.TempDir(),
		StateDir:    dir,
		Store:       st,
		Dialer:      srv,
		WorkspaceID: wsID,
		RedialDelay: 20 * time.Millisecond,
	}).Run(ctx)
}

func spawnCmd(id, script string) upstream.Command {
	return upstream.Command{
		Kind:        upstream.CommandSpawn,
		ExecutionID: id,
		StartSeq:    firstSeq,
		Spawn:       upstream.SpawnSpec{TTY: true, Script: script},
	}
}

func killCmd(id string) upstream.Command {
	return upstream.Command{
		Kind:        upstream.CommandKill,
		ExecutionID: id,
		StartSeq:    firstSeq,
	}
}

func requireStatus(t *testing.T, r upstream.Reply, want upstream.ReplyStatus) {
	t.Helper()
	if r.Status != want {
		t.Fatalf("reply status = %s (msg=%q), want %s", r.Status, r.Message, want)
	}
}

func requireResult(t *testing.T, got, want upstream.Result) {
	t.Helper()
	if got.Kind != want.Kind || got.ExitCode != want.ExitCode || got.Signal != want.Signal {
		t.Fatalf("result = %+v, want %+v", got, want)
	}
	if want.StartFailure != nil {
		if got.StartFailure == nil || got.StartFailure.Reason != want.StartFailure.Reason {
			t.Fatalf("start failure = %+v, want %+v", got.StartFailure, want.StartFailure)
		}
	}
	if want.Output != nil {
		if got.Output == nil || got.Output.Stdout != want.Output.Stdout || got.Output.Incomplete != want.Output.Incomplete {
			t.Fatalf("output end = %+v, want %+v", got.Output, want.Output)
		}
	}
}

func waitClosed(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(settleTimeout):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func requireRanOnce(t *testing.T, marker string) {
	t.Helper()
	data, err := os.ReadFile(marker)
	if err != nil || string(data) != "run\n" {
		t.Fatalf("marker = %q (%v), want run\\n", data, err)
	}
}

func readAll(t *testing.T, conn *upstreamtest.Conn, id string) string {
	t.Helper()
	var out strings.Builder
	var offset int64
	for {
		reply := conn.Call(t, upstream.Command{
			Kind:        upstream.CommandReadOutput,
			ExecutionID: id,
			StartSeq:    conn.StartSeq(),
			Read:        upstream.ReadRequest{Offset: offset, Limit: 4096},
		}, settleTimeout)
		requireStatus(t, reply, upstream.ReplyOK)
		if reply.OutputRange == nil {
			t.Fatal("missing OutputRange on read reply")
		}
		if reply.OutputRange.Offset > offset {
			offset = reply.OutputRange.Offset
		}
		out.Write(reply.OutputRange.Data)
		offset += int64(len(reply.OutputRange.Data))
		if reply.OutputRange.EOF {
			return out.String()
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSpawnWriteReadKillAndSingleFinalEvent(t *testing.T) {
	t.Parallel()
	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)

	cmd := spawnCmd("exec_exit", `stty -echo; printf 'ready\n'; read -r name; printf 'hello:%s' "$name"; exit 3`)
	requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyOK)

	// Duplicate spawn in the same boot must not re-run.
	requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyOK)

	if !proctest.Eventually(settleTimeout, func() bool {
		return strings.Contains(readAllOnce(t, conn, cmd.ExecutionID), "ready")
	}) {
		t.Fatal("script did not disable echo before input")
	}

	writeID := uuid.NewV7()
	write := upstream.Command{
		Kind:        upstream.CommandWriteStdin,
		ExecutionID: cmd.ExecutionID,
		StartSeq:    firstSeq,
		Write:       upstream.WriteRequest{ID: writeID, Data: []byte("Ada\n")},
	}
	requireStatus(t, conn.Call(t, write, settleTimeout), upstream.ReplyOK)
	// Duplicate write UUID must remain idempotent.
	requireStatus(t, conn.Call(t, write, settleTimeout), upstream.ReplyOK)

	ev := srv.WaitEvent(t, "exec_exit", settleTimeout)
	requireResult(t, ev.Result, upstream.Result{
		Kind:     upstream.ResultExit,
		ExitCode: 3,
		Output:   &upstream.OutputEnd{Stdout: 16},
	})
	if got := readAll(t, conn, cmd.ExecutionID); !strings.Contains(got, "ready") || !strings.Contains(got, "hello:Ada") {
		t.Fatalf("unexpected PTY output: %q", got)
	}
	// Kill after exit must not emit a second FinalEvent.
	requireStatus(t, conn.Call(t, killCmd(cmd.ExecutionID), settleTimeout), upstream.ReplyOK)
	if srv.EventCount(cmd.ExecutionID) != 1 {
		t.Fatalf("expected 1 FinalEvent, got %d", srv.EventCount(cmd.ExecutionID))
	}
}

func TestDaemonRestartDoesNotRecoverOrReplayOldExecution(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	srv := upstreamtest.NewServer(firstSeq)
	first := startDaemon(t, srv, dir, daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)

	cmd := spawnCmd("exec_ephemeral", `printf 'ephemeral'; sleep 60`)
	requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyOK)
	if !proctest.Eventually(settleTimeout, func() bool {
		return strings.Contains(readAllOnce(t, conn, cmd.ExecutionID), "ephemeral")
	}) {
		t.Fatal("missing live output before restart")
	}
	first.stop()

	// Restart on the same state directory: no execution recovery, no event replay,
	// no retained output from previous boot, identity binding preserved.
	startDaemon(t, srv, dir, daemonOptions{})
	next := srv.WaitConn(t, 1, settleTimeout)
	if next.StartSeq() != firstSeq+1 || len(next.Hello().Live) != 0 {
		t.Fatalf("restarted hello unexpected: seq=%d live=%v", next.StartSeq(), next.Hello().Live)
	}
	read := upstream.Command{
		Kind:        upstream.CommandReadOutput,
		ExecutionID: cmd.ExecutionID,
		StartSeq:    next.StartSeq(),
		Read:        upstream.ReadRequest{Offset: 0, Limit: 64},
	}
	requireStatus(t, next.Call(t, read, settleTimeout), upstream.ReplyNotFound)
	stale := spawnCmd(cmd.ExecutionID, `exit 0`)
	requireStatus(t, next.Call(t, stale, settleTimeout), upstream.ReplyStaleBoot)
}

func readAllOnce(t *testing.T, conn *upstreamtest.Conn, id string) string {
	t.Helper()
	reply := conn.Call(t, upstream.Command{
		Kind:        upstream.CommandReadOutput,
		ExecutionID: id,
		StartSeq:    conn.StartSeq(),
		Read:        upstream.ReadRequest{Offset: 0, Limit: 4096},
	}, settleTimeout)
	if reply.Status != upstream.ReplyOK || reply.OutputRange == nil {
		return ""
	}
	return string(reply.OutputRange.Data)
}

func TestFinalEventDroppedWhileDisconnectedWithoutQueue(t *testing.T) {
	t.Parallel()
	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)

	dir := t.TempDir()
	gate := filepath.Join(dir, "go")
	cmd := spawnCmd("exec_dropped_evt", `while [ ! -e '`+gate+`' ]; do sleep 0.02; done; printf 'done'`)
	requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyOK)

	srv.RefuseDials(upstream.ErrClosed)
	conn.Drop()
	writeFile(t, gate, "", 0o600)
	time.Sleep(300 * time.Millisecond)

	srv.RefuseDials(nil)
	next := srv.WaitConn(t, 1, settleTimeout)
	time.Sleep(quietWindow)
	if srv.EventCount(cmd.ExecutionID) != 0 {
		t.Fatalf("daemon queued and replayed FinalEvent across disconnect: %d", srv.EventCount(cmd.ExecutionID))
	}
	if slices.Contains(next.Hello().Live, cmd.ExecutionID) {
		t.Fatalf("exited execution remained in Hello.Live: %v", next.Hello().Live)
	}
	// Output remains readable from memory after reconnect until evicted.
	if got := readAll(t, next, cmd.ExecutionID); got != "done" {
		t.Fatalf("output after reconnect = %q, want done", got)
	}
}

func TestCommandUsesOnlyExplicitCustomerDestination(t *testing.T) {
	t.Setenv("MEMOH_SERVER", "https://owner.invalid")
	t.Setenv("MEMOH_TENANT", "owner")
	t.Setenv("MEMOH_TEAM", "owner")
	t.Setenv("MEMOH_TOKEN", "private")
	t.Setenv("MEMOH_CONFIG", "private")
	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)
	for _, tc := range []struct {
		id, server, tenant, team string
		env                      []string
	}{
		{id: "exec_no_destination"},
		{id: "exec_server", server: "http://127.0.0.1:18080", env: []string{"MEMOH_SERVER=http://127.0.0.1:18080"}},
		{id: "exec_tenant", tenant: "selected", env: []string{"MEMOH_TENANT=selected"}},
		{id: "exec_team", team: "chosen", env: []string{"MEMOH_TEAM=chosen"}},
	} {
		cmd := spawnCmd(tc.id, `
			test "$MEMOH_SERVER" = "$WANT_SERVER" && test "$MEMOH_TENANT" = "$WANT_TENANT" &&
			test "$MEMOH_TEAM" = "$WANT_TEAM" && test -z "${MEMOH_TOKEN+x}${MEMOH_CONFIG+x}" &&
			test "$MEMOH_NO_PROFILE" = 1`)
		cmd.Spawn.Env = slices.Concat(tc.env, []string{"WANT_SERVER=" + tc.server, "WANT_TENANT=" + tc.tenant, "WANT_TEAM=" + tc.team})
		requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyOK)
		requireResult(t, srv.WaitEvent(t, cmd.ExecutionID, settleTimeout).Result, upstream.Result{Kind: upstream.ResultExit, Output: &upstream.OutputEnd{}})
	}
}

func TestCommandOptionsRejectReservedOrMalformedWireEnvironment(t *testing.T) {
	t.Parallel()
	srv := upstreamtest.NewServer(firstSeq)
	dir := t.TempDir()
	startDaemon(t, srv, dir, daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)
	marker := filepath.Join(dir, "ran")
	cmd := spawnCmd("exec_env", `printf 'run\n' >> "$MARKER"`)
	for _, entries := range [][]string{
		{"MEMOHD_TOKEN=hidden"},
		{"memohd_LAUNCH=hidden"},
		{"memohd_TOOL_SOCKET=hidden"},
		{"MEMOHD_EXECUTION_ID=hidden"},
		{"hidden"},
		{"=hidden"},
		{"FOO=hidden\x00"},
		{"A=a", "a=hidden"},
		{"MEMOH_TOKEN=hidden"},
		{"memoh_config=hidden"},
		{"MEMOH_PROFILE=hidden"},
		{"MEMOH_SERVER=http://127.0.0.1:18080", "MEMOH_TOKEN=hidden"},
		{"MEMOH_TENANT=selected", "MEMOH_CONFIG=hidden"},
		{"MEMOH_TEAM=chosen", "MEMOH_NO_PROFILE=0"},
		{"MEMOH_NO_PROFILE=0"},
		{"memoh_no_profile="},
	} {
		cmd.Spawn.Env = slices.Concat(entries, []string{"MARKER=" + marker})
		reply := conn.Call(t, cmd, settleTimeout)
		requireStatus(t, reply, upstream.ReplyError)
		if strings.Contains(reply.Message, "hidden") {
			t.Fatal("rejection disclosed an environment value")
		}
	}
	if proctest.Exists(marker) {
		t.Fatal("an invalid command ran")
	}
	cmd.Spawn.Env = []string{"MARKER=" + marker}
	requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyOK)
	requireResult(t, srv.WaitEvent(t, cmd.ExecutionID, settleTimeout).Result, upstream.Result{Kind: upstream.ResultExit, Output: &upstream.OutputEnd{}})
	requireRanOnce(t, marker)
}

func TestIdentityMismatchAndRevocationAndEnvironmentFiltering(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	srv := upstreamtest.NewServer(firstSeq)
	first := startDaemon(t, srv, dir, daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)

	invalid := spawnCmd("exec_bad_env", `exit 0`)
	invalid.Spawn.Env = []string{"MEMOHD_TOKEN=forbidden"}
	requireStatus(t, conn.Call(t, invalid, settleTimeout), upstream.ReplyError)

	badDir := spawnCmd("exec_bad_dir", `exit 0`)
	badDir.Spawn.Dir = filepath.Join(dir, "missing")
	requireStatus(t, conn.Call(t, badDir, settleTimeout), upstream.ReplyStartFailed)
	ev := srv.WaitEvent(t, badDir.ExecutionID, settleTimeout)
	requireResult(t, ev.Result, upstream.Result{
		Kind:         upstream.ResultStartFailed,
		StartFailure: &upstream.StartFailure{Reason: upstream.FailureWorkDirNotFound},
	})
	first.stop()

	other := upstreamtest.NewServer(firstSeq)
	other.SetIdentity(upstream.Identity{InstallationID: "other_inst", TenantID: "tnt", WorkspaceID: upstreamtest.DefaultIdentity.WorkspaceID})
	if err := runOnce(t, other, dir, upstreamtest.DefaultIdentity.WorkspaceID); !errors.Is(err, store.ErrIdentityMismatch) {
		t.Fatalf("mismatched installation = %v, want ErrIdentityMismatch", err)
	}

	srv.RefuseDials(upstream.ErrRevoked)
	if err := runOnce(t, srv, dir, upstreamtest.DefaultIdentity.WorkspaceID); !errors.Is(err, upstream.ErrRevoked) {
		t.Fatalf("revoked startup = %v, want ErrRevoked", err)
	}
}

func TestRevokedOrSupersededMidRunKillsLiveTerminals(t *testing.T) {
	t.Parallel()
	for _, want := range []error{upstream.ErrRevoked, upstream.ErrSuperseded} {
		t.Run(want.Error(), func(t *testing.T) {
			srv := upstreamtest.NewServer(firstSeq)
			r := startDaemon(t, srv, t.TempDir(), daemonOptions{})
			conn := srv.WaitConn(t, 0, settleTimeout)
			pidFile := filepath.Join(t.TempDir(), "pid")
			cmd := spawnCmd("exec_live", `echo $$ > '`+pidFile+`'; exec sleep 60`)
			requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyOK)
			pid := proctest.WaitForPID(t, pidFile, settleTimeout)
			srv.RefuseDials(want)
			conn.Drop()
			select {
			case <-r.done:
				if !errors.Is(r.err, want) {
					t.Fatalf("Run error = %v, want %v", r.err, want)
				}
			case <-time.After(settleTimeout):
				t.Fatal("daemon did not exit on terminal error")
			}
			if !proctest.Eventually(settleTimeout, func() bool { return !proctest.Running(t, pid) }) {
				t.Fatalf("live terminal PID %d survived %v", pid, want)
			}
		})
	}
}

func (s *spyDialer) Identify(ctx context.Context) (upstream.Identity, error) {
	s.idCalls.Add(1)
	if s.identify != nil {
		return s.identify(ctx)
	}
	return upstreamtest.DefaultIdentity, nil
}

func (s *spyDialer) Dial(ctx context.Context, instanceID string) (upstream.Conn, error) {
	s.dCalls.Add(1)
	if s.dial != nil {
		return s.dial(ctx, instanceID)
	}
	return nil, upstream.ErrClosed
}

func TestRunRequiresValidFileRootBeforeLocalReadyOrUpstream(t *testing.T) {
	t.Parallel()
	regularFile := filepath.Join(t.TempDir(), "not-a-dir")
	writeFile(t, regularFile, "x", 0o600)
	projectA := t.TempDir()
	projectB := t.TempDir()

	for _, tc := range []struct {
		name     string
		fileRoot func(stateDir string) string
		workDir  string
	}{
		{name: "empty file root", fileRoot: func(string) string { return "" }},
		{name: "missing file root", fileRoot: func(string) string { return filepath.Join(t.TempDir(), "missing") }},
		{name: "regular file", fileRoot: func(string) string { return regularFile }},
		{name: "overlapping state dir", fileRoot: func(stateDir string) string { return stateDir }},
		{name: "workdir outside file root", fileRoot: func(string) string { return projectA }, workDir: projectB},
		{name: "system root", fileRoot: func(string) string { return "/" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			st, err := store.Open(stateDir, "")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()

			dialer := &spyDialer{}
			var localReadyCalls atomic.Int32
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			err = daemon.New(daemon.Config{
				WorkDir:      tc.workDir,
				FileRoot:     tc.fileRoot(stateDir),
				StateDir:     stateDir,
				Store:        st,
				Dialer:       dialer,
				WorkspaceID:  upstreamtest.DefaultIdentity.WorkspaceID,
				RedialDelay:  20 * time.Millisecond,
				OnLocalReady: func() { localReadyCalls.Add(1) },
			}).Run(ctx)
			if err == nil {
				t.Fatal("Run succeeded without a valid file root")
			}
			if localReadyCalls.Load() != 0 {
				t.Fatalf("OnLocalReady called %d times, want 0", localReadyCalls.Load())
			}
			if dialer.idCalls.Load() != 0 || dialer.dCalls.Load() != 0 {
				t.Fatalf("upstream called before valid file root: identify=%d dial=%d", dialer.idCalls.Load(), dialer.dCalls.Load())
			}
			if _, bound := st.Identity(); bound {
				t.Fatal("state directory bound despite invalid file root")
			}
		})
	}
}

func TestRunTriggersOnLocalReadyAfterOpenProjectAndBeforeIdentity(t *testing.T) {
	t.Parallel()

	t.Run("ordering", func(t *testing.T) {
		srv := upstreamtest.NewServer(firstSeq)
		var (
			mu     sync.Mutex
			events []string
		)
		record := func(event string) {
			mu.Lock()
			events = append(events, event)
			mu.Unlock()
		}
		dialer := &spyDialer{
			identify: func(ctx context.Context) (upstream.Identity, error) {
				record("identify")
				return srv.Identify(ctx)
			},
			dial: func(ctx context.Context, instanceID string) (upstream.Conn, error) {
				record("dial")
				return srv.Dial(ctx, instanceID)
			},
		}
		r := startDaemon(t, srv, t.TempDir(), daemonOptions{
			dialer: dialer,
			onLocalReady: func() {
				record("local_ready")
			},
		})
		_ = srv.WaitConn(t, 0, settleTimeout)
		r.stop()

		mu.Lock()
		got := slices.Clone(events)
		mu.Unlock()
		wantPrefix := []string{"local_ready", "identify", "dial"}
		if len(got) < len(wantPrefix) || !slices.Equal(got[:len(wantPrefix)], wantPrefix) {
			t.Fatalf("startup order = %v, want prefix %v", got, wantPrefix)
		}
	})

	t.Run("offline without network prerequisite", func(t *testing.T) {
		stateDir := t.TempDir()
		projectDir := t.TempDir()
		st, err := store.Open(stateDir, "")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ready := make(chan struct{})
		dialer := &spyDialer{
			identify: func(ctx context.Context) (upstream.Identity, error) {
				<-ctx.Done()
				return upstream.Identity{}, ctx.Err()
			},
		}
		done := make(chan error, 1)
		go func() {
			done <- daemon.New(daemon.Config{
				FileRoot:    projectDir,
				StateDir:    stateDir,
				Store:       st,
				Dialer:      dialer,
				WorkspaceID: upstreamtest.DefaultIdentity.WorkspaceID,
				RedialDelay: 20 * time.Millisecond,
				OnLocalReady: func() {
					close(ready)
				},
			}).Run(ctx)
		}()
		waitClosed(t, ready, "OnLocalReady while offline")
		cancel()
		select {
		case runErr := <-done:
			if !errors.Is(runErr, context.Canceled) {
				t.Fatalf("Run = %v, want context.Canceled", runErr)
			}
		case <-time.After(settleTimeout):
			t.Fatal("daemon did not exit after cancellation")
		}
		if err = os.RemoveAll(projectDir); err != nil {
			t.Fatalf("project root handle remained held after Run exit: %v", err)
		}
	})

	t.Run("identity failure releases project root", func(t *testing.T) {
		stateDir := t.TempDir()
		projectDir := t.TempDir()
		st, err := store.Open(stateDir, "")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()

		var localReadyCalls atomic.Int32
		dialer := &spyDialer{
			identify: func(context.Context) (upstream.Identity, error) {
				return upstream.Identity{}, upstream.ErrRevoked
			},
		}
		err = daemon.New(daemon.Config{
			FileRoot:     projectDir,
			StateDir:     stateDir,
			Store:        st,
			Dialer:       dialer,
			WorkspaceID:  upstreamtest.DefaultIdentity.WorkspaceID,
			RedialDelay:  20 * time.Millisecond,
			OnLocalReady: func() { localReadyCalls.Add(1) },
		}).Run(t.Context())
		if !errors.Is(err, upstream.ErrRevoked) {
			t.Fatalf("Run = %v, want ErrRevoked", err)
		}
		if localReadyCalls.Load() != 1 || dialer.idCalls.Load() != 1 || dialer.dCalls.Load() != 0 {
			t.Fatalf("unexpected startup counts: localReady=%d identify=%d dial=%d", localReadyCalls.Load(), dialer.idCalls.Load(), dialer.dCalls.Load())
		}
		if err = os.RemoveAll(projectDir); err != nil {
			t.Fatalf("project root handle remained held after identity failure: %v", err)
		}
	})
}

func TestRunOnLocalReadyErrAbortsBeforeUpstream(t *testing.T) {
	t.Parallel()

	t.Run("error skips identify and dial", func(t *testing.T) {
		stateDir := t.TempDir()
		projectDir := t.TempDir()
		st, err := store.Open(stateDir, "")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()

		var (
			mu     sync.Mutex
			events []string
		)
		record := func(ev string) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}
		wantErr := errors.New("local host gate rejected startup")
		dialer := &spyDialer{}

		err = daemon.New(daemon.Config{
			FileRoot:     projectDir,
			StateDir:     stateDir,
			Store:        st,
			Dialer:       dialer,
			WorkspaceID:  upstreamtest.DefaultIdentity.WorkspaceID,
			RedialDelay:  20 * time.Millisecond,
			OnLocalReady: func() { record("ready") },
			OnLocalReadyErr: func(context.Context) error {
				record("ready_err")
				return wantErr
			},
		}).Run(t.Context())
		if !errors.Is(err, wantErr) {
			t.Fatalf("Run = %v, want %v", err, wantErr)
		}
		if !slices.Equal(events, []string{"ready", "ready_err"}) {
			t.Fatalf("events = %v, want [ready ready_err]", events)
		}
		if dialer.idCalls.Load() != 0 || dialer.dCalls.Load() != 0 {
			t.Fatalf("upstream called despite OnLocalReadyErr failure: identify=%d dial=%d", dialer.idCalls.Load(), dialer.dCalls.Load())
		}
		if _, bound := st.Identity(); bound {
			t.Fatal("state directory bound despite OnLocalReadyErr failure")
		}
		if err = os.RemoveAll(projectDir); err != nil {
			t.Fatalf("project root handle remained held after OnLocalReadyErr failure: %v", err)
		}
	})

	t.Run("not called when openProject fails", func(t *testing.T) {
		stateDir := t.TempDir()
		st, err := store.Open(stateDir, "")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()

		var readyErrCalls atomic.Int32
		dialer := &spyDialer{}
		err = daemon.New(daemon.Config{
			FileRoot:    filepath.Join(stateDir, "missing"),
			StateDir:    stateDir,
			Store:       st,
			Dialer:      dialer,
			WorkspaceID: upstreamtest.DefaultIdentity.WorkspaceID,
			RedialDelay: 20 * time.Millisecond,
			OnLocalReadyErr: func(context.Context) error {
				readyErrCalls.Add(1)
				return nil
			},
		}).Run(t.Context())
		if err == nil {
			t.Fatal("Run succeeded with missing project root")
		}
		if readyErrCalls.Load() != 0 || dialer.idCalls.Load() != 0 || dialer.dCalls.Load() != 0 {
			t.Fatalf("unexpected calls after openProject failure: readyErr=%d identify=%d dial=%d", readyErrCalls.Load(), dialer.idCalls.Load(), dialer.dCalls.Load())
		}
	})

	t.Run("nil error continues to identify", func(t *testing.T) {
		stateDir := t.TempDir()
		projectDir := t.TempDir()
		st, err := store.Open(stateDir, "")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()

		var (
			mu     sync.Mutex
			events []string
		)
		record := func(ev string) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}
		dialer := &spyDialer{
			identify: func(context.Context) (upstream.Identity, error) {
				record("identify")
				return upstream.Identity{}, upstream.ErrRevoked
			},
		}
		err = daemon.New(daemon.Config{
			FileRoot:     projectDir,
			StateDir:     stateDir,
			Store:        st,
			Dialer:       dialer,
			WorkspaceID:  upstreamtest.DefaultIdentity.WorkspaceID,
			RedialDelay:  20 * time.Millisecond,
			OnLocalReady: func() { record("ready") },
			OnLocalReadyErr: func(context.Context) error {
				record("ready_err")
				return nil
			},
		}).Run(t.Context())
		if !errors.Is(err, upstream.ErrRevoked) {
			t.Fatalf("Run = %v, want ErrRevoked", err)
		}
		if !slices.Equal(events, []string{"ready", "ready_err", "identify"}) {
			t.Fatalf("events = %v, want [ready ready_err identify]", events)
		}
	})
}
