//go:build linux || darwin

package daemon_test

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/daemon"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/terminal"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream/upstreamtest"
)

const (
	// settleTimeout bounds waits for something that is expected to happen.
	settleTimeout = 10 * time.Second
	// quietWindow is how long the tests watch for something that must not
	// happen.
	quietWindow = 500 * time.Millisecond
	// firstSeq is the start sequence the test server assigns to the first
	// daemon run; the next run gets firstSeq+1.
	firstSeq = 7
	// waitForGate is shell code that waits until the file named by $1
	// exists.
	waitForGate = `while [ ! -e "$1" ]; do sleep 0.02; done`
)

// runningDaemon is one daemon run on a state directory.
type runningDaemon struct {
	t      *testing.T
	dir    string
	st     *store.Store
	cancel context.CancelFunc
	done   chan error

	stopOnce sync.Once
}

type daemonOptions struct {
	workDir              string
	maxOutput, maxStored int64
	retention            time.Duration
	start                terminal.StartFunc
	dialer               upstream.Dialer
	workspaceID          string
	// answerTimeout shortens the wait for the answer to an event.
	answerTimeout time.Duration
}

type dialFunc func(ctx context.Context, instanceID string) (upstream.Conn, error)

func TestMain(m *testing.M) {
	proctest.Main(m)
}

func TestSpawnRepliesOKAndReportsExitCodeWithFinalOffsets(t *testing.T) {
	t.Parallel()

	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)

	requireStatus(t, conn.Call(t, spawnCmd("trm_exit", firstSeq, `echo hi; exit 3`), settleTimeout), upstream.ReplyOK)

	ev := srv.WaitEvent(t, "trm_exit", settleTimeout)
	want := upstream.Result{
		Kind:     upstream.ResultExit,
		ExitCode: 3,
		Output:   &upstream.OutputEnd{Stdout: 3, Stderr: 0},
	}
	requireResult(t, ev.Result, want)
}

func TestSpawnReportsStartFailureWithoutRunningCommand(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		spec   func(dir, marker string) upstream.SpawnSpec
		reason upstream.FailureReason
	}{
		{
			name: "missing program",
			spec: func(dir, marker string) upstream.SpawnSpec {
				return upstream.SpawnSpec{Args: []string{filepath.Join(dir, "missing"), marker}, Env: proctest.Env()}
			},
			reason: upstream.FailureProgramNotFound,
		},
		{
			name: "program without execute permission",
			spec: func(dir, marker string) upstream.SpawnSpec {
				script := filepath.Join(dir, "script")
				writeFile(t, script, "#!/bin/sh\ntouch \"$1\"\n", 0o644)
				return upstream.SpawnSpec{Args: []string{script, marker}, Env: proctest.Env()}
			},
			reason: upstream.FailurePermissionDenied,
		},
		{
			name: "combined directory exceeds target limit",
			spec: func(_, marker string) upstream.SpawnSpec {
				spec := shellSpec(`touch "$1"`, marker)
				spec.Directories = []string{strings.Repeat("x", 3000), strings.Repeat("y", 2000)}
				return spec
			},
			reason: upstream.FailureWorkDirNotFound,
		},
		{
			name: "missing working directory",
			spec: func(dir, marker string) upstream.SpawnSpec {
				spec := shellSpec(`touch "$1"`, marker)
				spec.Dir = filepath.Join(dir, "missing")
				return spec
			},
			reason: upstream.FailureWorkDirNotFound,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := upstreamtest.NewServer(firstSeq)
			startDaemon(t, srv, t.TempDir(), daemonOptions{workDir: t.TempDir()})
			conn := srv.WaitConn(t, 0, settleTimeout)
			dir := t.TempDir()
			marker := filepath.Join(dir, "ran")
			cmd := upstream.Command{
				Kind: upstream.CommandSpawn, TerminalID: "trm_fail", StartSeq: firstSeq, Spawn: tc.spec(dir, marker),
			}

			reply := conn.Call(t, cmd, settleTimeout)
			requireStartFailure(t, reply, tc.reason)
			ev := srv.WaitEvent(t, "trm_fail", settleTimeout)
			if ev.Result.Kind != upstream.ResultStartFailed || ev.Result.StartFailure == nil ||
				ev.Result.StartFailure.Reason != tc.reason || ev.Result.Output != nil {
				t.Fatalf("final event result = %s, want start_failed (%s) without output offsets", describe(ev.Result), tc.reason)
			}

			// A retried spawn gets the same answer and starts nothing.
			requireStartFailure(t, conn.Call(t, cmd, settleTimeout), tc.reason)
			if proctest.Eventually(quietWindow, func() bool { return proctest.Exists(marker) }) {
				t.Fatal("command ran although its start failed")
			}
			if n := len(eventsOf(srv, "trm_fail")); n != 1 {
				t.Fatalf("server holds %d final events for the terminal, want 1", n)
			}
		})
	}
}

// A shell that starts and cannot find the program it runs has run the
// command: its exit status 127 is an exit result.
func TestShellMissingProgramIsReportedAsExit127(t *testing.T) {
	t.Parallel()

	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)

	requireStatus(t, conn.Call(t, spawnCmd("trm_127", firstSeq, "memohd-test-missing-program"), settleTimeout), upstream.ReplyOK)

	ev := srv.WaitEvent(t, "trm_127", settleTimeout)
	if ev.Result.Kind != upstream.ResultExit || ev.Result.ExitCode != 127 {
		t.Fatalf("final event result = %s, want exit 127", describe(ev.Result))
	}
}

func TestExternalSignalIsReportedAsExitWithSignal(t *testing.T) {
	t.Parallel()

	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)

	requireStatus(t, conn.Call(t, spawnCmd("trm_signal", firstSeq, `kill -TERM $$`), settleTimeout), upstream.ReplyOK)

	ev := srv.WaitEvent(t, "trm_signal", settleTimeout)
	if ev.Result.Kind != upstream.ResultExit || ev.Result.ExitCode != 143 || ev.Result.Signal != "SIGTERM" {
		t.Fatalf("final event result = %s, want exit 143 with signal SIGTERM", describe(ev.Result))
	}
}

// A command for a terminal is not processed while that terminal's spawn is
// still starting the process: a kill that arrives during the start ends the
// started process instead of canceling a terminal that then starts anyway.
func TestCommandsForTerminalWaitUntilItsSpawnCompletes(t *testing.T) {
	t.Parallel()

	entered := make(chan struct{})
	gate := make(chan struct{})
	var once sync.Once
	start := func(ctx context.Context, spec proc.Spec) (terminal.Process, error) {
		once.Do(func() {
			close(entered)
			<-gate
		})
		return terminal.StartProcess(ctx, spec)
	}
	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{start: start})
	conn := srv.WaitConn(t, 0, settleTimeout)

	spawnID := conn.Send(spawnCmd("trm_order", firstSeq, `exec sleep 60`))
	waitClosed(t, entered, "spawn to start creating the process")
	killID := conn.Send(killCmd("trm_order"))
	if proctest.Eventually(quietWindow, func() bool { _, ok := conn.Reply(killID); return ok }) {
		close(gate)
		t.Fatal("kill was answered while the spawn of the same terminal was still starting the process")
	}
	close(gate)

	requireStatus(t, conn.WaitReply(t, spawnID, settleTimeout), upstream.ReplyOK)
	requireStatus(t, conn.WaitReply(t, killID, settleTimeout), upstream.ReplyOK)
	if ev := srv.WaitEvent(t, "trm_order", settleTimeout); ev.Result.Kind != upstream.ResultKill {
		t.Fatalf("final event result = %s, want kill", describe(ev.Result))
	}
}

func TestSpawnWithOtherStartSeqRepliesStaleBootAndStartsNothing(t *testing.T) {
	t.Parallel()

	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)
	marker := filepath.Join(t.TempDir(), "ran")

	for _, seq := range []int64{firstSeq - 1, firstSeq + 1} {
		reply := conn.Call(t, spawnCmd("trm_stale", seq, `touch "$1"`, marker), settleTimeout)
		requireStatus(t, reply, upstream.ReplyStaleBoot)
	}
	if proctest.Eventually(quietWindow, func() bool { return proctest.Exists(marker) }) {
		t.Fatal("command ran for a spawn with another start sequence")
	}
	if n := len(eventsOf(srv, "trm_stale")); n != 0 {
		t.Fatalf("server holds %d final events for a terminal that was never spawned, want 0", n)
	}

	// Nothing was recorded for the rejected spawns: the same terminal with
	// the current start sequence still starts.
	requireStatus(t, conn.Call(t, spawnCmd("trm_stale", firstSeq, `touch "$1"`, marker), settleTimeout), upstream.ReplyOK)
	if !proctest.Eventually(settleTimeout, func() bool { return proctest.Exists(marker) }) {
		t.Fatal("command did not run for a spawn with the current start sequence")
	}
}

func TestDuplicateSpawnInSameRunRepliesOKWithoutStartingAgain(t *testing.T) {
	t.Parallel()

	t.Run("while running", func(t *testing.T) {
		t.Parallel()

		srv := upstreamtest.NewServer(firstSeq)
		startDaemon(t, srv, t.TempDir(), daemonOptions{})
		conn := srv.WaitConn(t, 0, settleTimeout)
		runs := filepath.Join(t.TempDir(), "runs")
		spawn := spawnCmd("trm_dup", firstSeq, `echo run >> "$1"; exec sleep 60`, runs)

		requireStatus(t, conn.Call(t, spawn, settleTimeout), upstream.ReplyOK)
		requireStatus(t, conn.Call(t, spawn, settleTimeout), upstream.ReplyOK)
		// The spawner retries on a new connection of the same daemon run.
		conn.Drop()
		next := srv.WaitConn(t, 1, settleTimeout)
		requireStatus(t, next.Call(t, spawn, settleTimeout), upstream.ReplyOK)

		requireRanOnce(t, runs)
	})

	t.Run("after exit", func(t *testing.T) {
		t.Parallel()

		srv := upstreamtest.NewServer(firstSeq)
		startDaemon(t, srv, t.TempDir(), daemonOptions{})
		conn := srv.WaitConn(t, 0, settleTimeout)
		runs := filepath.Join(t.TempDir(), "runs")
		spawn := spawnCmd("trm_dup", firstSeq, `echo run >> "$1"`, runs)

		requireStatus(t, conn.Call(t, spawn, settleTimeout), upstream.ReplyOK)
		srv.WaitEvent(t, "trm_dup", settleTimeout)
		requireStatus(t, conn.Call(t, spawn, settleTimeout), upstream.ReplyOK)

		requireRanOnce(t, runs)
		if n := len(eventsOf(srv, "trm_dup")); n != 1 {
			t.Fatalf("server holds %d final events for the terminal, want 1", n)
		}
	})
}

// After a restart the spawner may retry a spawn bound to the previous run;
// the new run rejects it instead of starting the command a second time.
func TestRetriedSpawnAfterRestartRepliesStaleBoot(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	srv := upstreamtest.NewServer(firstSeq)
	runs := filepath.Join(t.TempDir(), "runs")
	spawn := spawnCmd("trm_retry", firstSeq, `echo run >> "$1"; exec sleep 60`, runs)

	first := startDaemon(t, srv, dir, daemonOptions{})
	requireStatus(t, srv.WaitConn(t, 0, settleTimeout).Call(t, spawn, settleTimeout), upstream.ReplyOK)
	requireRanOnce(t, runs)
	first.stop()

	startDaemon(t, srv, dir, daemonOptions{})
	conn := srv.WaitConn(t, 1, settleTimeout)
	if conn.StartSeq() != firstSeq+1 {
		t.Fatalf("restarted daemon got start sequence %d, want %d", conn.StartSeq(), firstSeq+1)
	}
	requireStatus(t, conn.Call(t, spawn, settleTimeout), upstream.ReplyStaleBoot)
	requireRanOnce(t, runs)
}

func TestKillTerminatesCommandWithItsChildrenAndReportsKill(t *testing.T) {
	t.Parallel()

	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)
	files := t.TempDir()
	pidFile, bgFile := filepath.Join(files, "pid"), filepath.Join(files, "bg")
	script := writePIDScript("$$", "$1") + `; sleep 60 & ` + writePIDScript("$!", "$2") + `; printf started; wait`

	requireStatus(t, conn.Call(t, spawnCmd("trm_kill", firstSeq, script, pidFile, bgFile), settleTimeout), upstream.ReplyOK)
	pids := []int{
		proctest.WaitForPID(t, pidFile, settleTimeout),
		proctest.WaitForPID(t, bgFile, settleTimeout),
	}
	srv.WaitOutput(t, "trm_kill", upstream.ChannelStdout, "started", settleTimeout)

	requireStatus(t, conn.Call(t, killCmd("trm_kill"), settleTimeout), upstream.ReplyOK)
	for _, pid := range pids {
		if !proctest.Eventually(settleTimeout, func() bool { return !proctest.Running(t, pid) }) {
			t.Fatalf("process %d still running %s after the terminal was killed", pid, settleTimeout)
		}
	}
	ev := srv.WaitEvent(t, "trm_kill", settleTimeout)
	// A shell may report a child killed before itself on stderr; whatever
	// was written is covered by the final offset.
	stderr := requireRead(t, conn, "trm_kill", upstream.ChannelStderr, 0)
	requireResult(t, ev.Result, upstream.Result{
		Kind:   upstream.ResultKill,
		Output: &upstream.OutputEnd{Stdout: int64(len("started")), Stderr: int64(len(stderr.Data))},
	})

	requireStatus(t, conn.Call(t, spawnCmd("trm_kill", firstSeq, `exit 0`), settleTimeout), upstream.ReplyFinal)
}

func TestKillAfterExitKeepsExitResultAndBlocksLaterSpawn(t *testing.T) {
	t.Parallel()

	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)

	requireStatus(t, conn.Call(t, spawnCmd("trm_done", firstSeq, `exit 0`), settleTimeout), upstream.ReplyOK)
	srv.WaitEvent(t, "trm_done", settleTimeout)
	requireStatus(t, conn.Call(t, killCmd("trm_done"), settleTimeout), upstream.ReplyOK)
	requireStatus(t, conn.Call(t, spawnCmd("trm_done", firstSeq, `exit 0`), settleTimeout), upstream.ReplyFinal)

	proctest.Eventually(quietWindow, func() bool { return len(eventsOf(srv, "trm_done")) > 1 })
	events := eventsOf(srv, "trm_done")
	if len(events) != 1 || events[0].Result.Kind != upstream.ResultExit {
		t.Fatalf("final events for the terminal = %v, want a single exit result", events)
	}
}

func TestKillBeforeSpawnReportsCanceledAndBlocksSpawn(t *testing.T) {
	t.Parallel()

	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)
	marker := filepath.Join(t.TempDir(), "ran")

	requireStatus(t, conn.Call(t, killCmd("trm_early"), settleTimeout), upstream.ReplyOK)
	ev := srv.WaitEvent(t, "trm_early", settleTimeout)
	requireResult(t, ev.Result, upstream.Result{Kind: upstream.ResultCanceled})

	requireStatus(t, conn.Call(t, killCmd("trm_early"), settleTimeout), upstream.ReplyOK)
	requireStatus(t, conn.Call(t, spawnCmd("trm_early", firstSeq, `touch "$1"`, marker), settleTimeout), upstream.ReplyFinal)
	if proctest.Eventually(quietWindow, func() bool { return proctest.Exists(marker) }) {
		t.Fatal("command ran for a terminal killed before its spawn")
	}
	if n := len(eventsOf(srv, "trm_early")); n != 1 {
		t.Fatalf("server holds %d final events for the terminal, want 1", n)
	}
}

// An earlier run may have started the terminal on a state directory that this
// run does not have, so this run cannot tell that it never started.
func TestKillOfUnknownTerminalBoundToEarlierRunReportsNoResult(t *testing.T) {
	t.Parallel()

	srv := upstreamtest.NewServer(firstSeq + 1)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)

	requireStatus(t, conn.Call(t, killCmd("trm_earlier"), settleTimeout), upstream.ReplyOK)
	if proctest.Eventually(quietWindow, func() bool { return len(eventsOf(srv, "trm_earlier")) > 0 }) {
		t.Fatalf("final events for the terminal = %v, want none", eventsOf(srv, "trm_earlier"))
	}
	requireStatus(t, conn.Call(t, spawnCmd("trm_earlier", firstSeq+1, `exit 0`), settleTimeout), upstream.ReplyFinal)
}

// A kill recorded in one daemon run still blocks the terminal after a
// restart, when its spawn may be rebound to the new run and sent.
func TestTombstoneSurvivesRestart(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	srv := upstreamtest.NewServer(firstSeq)
	marker := filepath.Join(t.TempDir(), "ran")

	first := startDaemon(t, srv, dir, daemonOptions{})
	requireStatus(t, srv.WaitConn(t, 0, settleTimeout).Call(t, killCmd("trm_tomb"), settleTimeout), upstream.ReplyOK)
	srv.WaitEvent(t, "trm_tomb", settleTimeout)
	first.stop()

	startDaemon(t, srv, dir, daemonOptions{})
	conn := srv.WaitConn(t, 1, settleTimeout)
	reply := conn.Call(t, spawnCmd("trm_tomb", conn.StartSeq(), `touch "$1"`, marker), settleTimeout)
	requireStatus(t, reply, upstream.ReplyFinal)
	if proctest.Eventually(quietWindow, func() bool { return proctest.Exists(marker) }) {
		t.Fatal("command ran after a restart for a terminal killed before the restart")
	}
}

// An event lost before the server stored it stays pending: it is listed in
// the next Hello, pushed again, and deleted only once the server stores it.
func TestFinalEventIsResentUntilServerStoresIt(t *testing.T) {
	t.Parallel()

	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)
	gate := filepath.Join(t.TempDir(), "gate")

	requireStatus(t, conn.Call(t, spawnCmd("trm_resend", firstSeq, waitForGate, gate), settleTimeout), upstream.ReplyOK)
	srv.InjectPushFaults(upstreamtest.FaultDropBeforeStore)
	writeFile(t, gate, "", 0o600)

	next := srv.WaitConn(t, 1, settleTimeout)
	pending := next.Hello().Pending
	if len(pending) != 1 || pending[0].TerminalID != "trm_resend" {
		t.Fatalf("Hello after the lost push lists pending events %v, want the event of trm_resend", pending)
	}
	ev := srv.WaitEvent(t, "trm_resend", settleTimeout)
	if ev.ID != pending[0].EventID {
		t.Fatalf("stored event ID %q, want the pending event ID %q", ev.ID, pending[0].EventID)
	}
	if n := srv.PushCount(ev.ID); n != 2 {
		t.Fatalf("event pushed %d times, want 2", n)
	}

	next.Drop()
	if pending := srv.WaitConn(t, 2, settleTimeout).Hello().Pending; len(pending) != 0 {
		t.Fatalf("Hello after the server stored the event lists pending events %v, want none", pending)
	}
}

// An event stored by the server whose acknowledgement was lost is pushed
// again with the same ID; the server keeps one copy.
func TestEventStoredWithoutAcknowledgementIsResentWithSameID(t *testing.T) {
	t.Parallel()

	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)
	gate := filepath.Join(t.TempDir(), "gate")

	requireStatus(t, conn.Call(t, spawnCmd("trm_ack", firstSeq, waitForGate, gate), settleTimeout), upstream.ReplyOK)
	srv.InjectPushFaults(upstreamtest.FaultDropAfterStore)
	writeFile(t, gate, "", 0o600)
	ev := srv.WaitEvent(t, "trm_ack", settleTimeout)

	next := srv.WaitConn(t, 1, settleTimeout)
	pending := next.Hello().Pending
	if len(pending) != 1 || pending[0].EventID != ev.ID {
		t.Fatalf("Hello after the lost acknowledgement lists pending events %v, want event %q", pending, ev.ID)
	}
	if !proctest.Eventually(settleTimeout, func() bool { return srv.PushCount(ev.ID) == 2 }) {
		t.Fatalf("event pushed %d times, want 2", srv.PushCount(ev.ID))
	}
	if n := len(eventsOf(srv, "trm_ack")); n != 1 {
		t.Fatalf("server holds %d final events for the terminal, want 1", n)
	}

	next.Drop()
	if pending := srv.WaitConn(t, 2, settleTimeout).Hello().Pending; len(pending) != 0 {
		t.Fatalf("Hello after the acknowledged resend lists pending events %v, want none", pending)
	}
}

func TestPendingEventSurvivesRestart(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	srv := upstreamtest.NewServer(firstSeq)
	first := startDaemon(t, srv, dir, daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)
	srv.RefuseDials(errors.New("server unavailable"))
	srv.InjectPushFaults(upstreamtest.FaultDropBeforeStore)

	// The lost push closes the connection, possibly before the kill is
	// answered, so the reply is not awaited.
	conn.Send(killCmd("trm_pending"))
	if !proctest.Eventually(settleTimeout, conn.Closed) {
		t.Fatal("the daemon did not push the final event")
	}
	first.stop()
	if _, stored := srv.Event("trm_pending"); stored {
		t.Fatal("event stored although its only push was lost")
	}

	srv.RefuseDials(nil)
	startDaemon(t, srv, dir, daemonOptions{})
	pending := srv.WaitConn(t, 1, settleTimeout).Hello().Pending
	if len(pending) != 1 || pending[0].TerminalID != "trm_pending" {
		t.Fatalf("Hello after restart lists pending events %v, want the event of trm_pending", pending)
	}
	ev := srv.WaitEvent(t, "trm_pending", settleTimeout)
	if ev.ID != pending[0].EventID || ev.Result.Kind != upstream.ResultCanceled {
		t.Fatalf("stored event %q with result %s, want event %q with result canceled", ev.ID, describe(ev.Result), pending[0].EventID)
	}
}

func TestRestartDiscardsRecordsNeverReleased(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	gone := exitedIdentity(t)
	previous := openStore(t, filepath.Join(dir, daemon.StateFile))
	for _, step := range []func() error{
		func() error {
			return previous.Bind(t.Context(), upstreamtest.DefaultIdentity, store.CredentialFingerprint{})
		},
		func() error { return previous.Insert(t.Context(), "trm_unstarted", 1) },
		func() error { return previous.Insert(t.Context(), "trm_held", 1) },
		func() error { return previous.SetIdentity(t.Context(), "trm_held", gone) },
	} {
		if err := step(); err != nil {
			t.Fatalf("prepare previous run: %v", err)
		}
	}
	closeStore(t, previous)

	srv := upstreamtest.NewServer(firstSeq)
	d := startDaemon(t, srv, dir, daemonOptions{})
	hello := srv.WaitConn(t, 0, settleTimeout).Hello()
	if len(hello.Live) != 0 || len(hello.Pending) != 0 {
		t.Fatalf("Hello lists live %v and pending %v, want neither for terminals never released", hello.Live, hello.Pending)
	}
	if proctest.Eventually(quietWindow, func() bool { return len(srv.Events()) > 0 }) {
		t.Fatalf("server received final events %v for terminals never released", srv.Events())
	}
	d.stop()

	st := openStore(t, filepath.Join(dir, daemon.StateFile))
	t.Cleanup(func() { _ = st.Close() })
	for _, id := range []string{"trm_unstarted", "trm_held"} {
		if _, err := st.Get(t.Context(), id); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("record %s after restart: Get error = %v, want ErrNotFound", id, err)
		}
	}
}

// A command still running from the previous run is terminated before the
// daemon connects, and its result is kill with the output marked possibly
// incomplete.
func TestRestartKillsLeftoverCommandBeforeConnecting(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	srv := upstreamtest.NewServer(firstSeq)
	pidFile := filepath.Join(t.TempDir(), "pid")

	first := startDaemon(t, srv, dir, daemonOptions{})
	script := writePIDScript("$$", "$1") + `; printf partial; exec sleep 60`
	requireStatus(t, srv.WaitConn(t, 0, settleTimeout).Call(t, spawnCmd("trm_left", firstSeq, script, pidFile), settleTimeout), upstream.ReplyOK)
	pid := proctest.WaitForPID(t, pidFile, settleTimeout)
	srv.WaitOutput(t, "trm_left", upstream.ChannelStdout, "partial", settleTimeout)
	first.stop()
	if !proctest.Running(t, pid) {
		t.Fatalf("command %d exited when the daemon stopped", pid)
	}

	var runningAtDial atomic.Bool
	dial := dialFunc(func(ctx context.Context, instanceID string) (upstream.Conn, error) {
		if _, err := proc.Lookup(pid); err == nil {
			runningAtDial.Store(true)
		}
		return srv.Dial(ctx, instanceID)
	})
	startDaemon(t, srv, dir, daemonOptions{dialer: dial})
	hello := srv.WaitConn(t, 1, settleTimeout).Hello()

	if runningAtDial.Load() {
		t.Fatal("the daemon connected while the leftover command was still running")
	}
	if hello.StartSeq != firstSeq+1 || len(hello.Live) != 0 {
		t.Fatalf("Hello after restart = start seq %d, live %v; want start seq %d and no live terminals",
			hello.StartSeq, hello.Live, firstSeq+1)
	}
	if len(hello.Pending) != 1 || hello.Pending[0].TerminalID != "trm_left" {
		t.Fatalf("Hello after restart lists pending events %v, want the event of trm_left", hello.Pending)
	}
	ev := srv.WaitEvent(t, "trm_left", settleTimeout)
	requireResult(t, ev.Result, upstream.Result{
		Kind:   upstream.ResultKill,
		Output: &upstream.OutputEnd{Stdout: int64(len("partial")), Incomplete: true},
	})

	// The terminal keeps its tombstone: a final notice from reconciliation
	// does not report it canceled, and a spawn rebound to the new run is
	// final.
	conn := srv.WaitConn(t, 1, settleTimeout)
	requireStatus(t, conn.Call(t, killCmd("trm_left"), settleTimeout), upstream.ReplyOK)
	requireStatus(t, conn.Call(t, spawnCmd("trm_left", conn.StartSeq(), `exit 0`), settleTimeout), upstream.ReplyFinal)
	proctest.Eventually(quietWindow, func() bool { return len(eventsOf(srv, "trm_left")) > 1 })
	if events := eventsOf(srv, "trm_left"); len(events) != 1 {
		t.Fatalf("final events for the terminal = %v, want only the kill result", events)
	}
}

// A command that ends while the daemon is down keeps writing its output to
// the local file; the restarted daemon reports died with the full offsets and
// serves the whole output.
func TestRestartReportsDiedForCommandThatEndedWhileDaemonWasDown(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	srv := upstreamtest.NewServer(firstSeq)
	files := t.TempDir()
	gate, pidFile := filepath.Join(files, "gate"), filepath.Join(files, "pid")

	first := startDaemon(t, srv, dir, daemonOptions{})
	script := writePIDScript("$$", "$2") + `; printf before; ` + waitForGate + `; printf after; exit 5`
	requireStatus(t, srv.WaitConn(t, 0, settleTimeout).Call(t, spawnCmd("trm_down", firstSeq, script, gate, pidFile), settleTimeout), upstream.ReplyOK)
	pid := proctest.WaitForPID(t, pidFile, settleTimeout)
	srv.WaitOutput(t, "trm_down", upstream.ChannelStdout, "before", settleTimeout)
	first.stop()

	writeFile(t, gate, "", 0o600)
	if !proctest.Eventually(settleTimeout, func() bool { return !proctest.Running(t, pid) }) {
		t.Fatalf("command %d did not finish while the daemon was down", pid)
	}

	startDaemon(t, srv, dir, daemonOptions{})
	conn := srv.WaitConn(t, 1, settleTimeout)
	ev := srv.WaitEvent(t, "trm_down", settleTimeout)
	full := "beforeafter"
	requireResult(t, ev.Result, upstream.Result{
		Kind:   upstream.ResultDied,
		Output: &upstream.OutputEnd{Stdout: int64(len(full)), Incomplete: true},
	})
	out := requireRead(t, conn, "trm_down", upstream.ChannelStdout, 0)
	if string(out.Data) != full || !out.Sealed {
		t.Fatalf("read after restart = %q (sealed %t), want %q sealed", out.Data, out.Sealed, full)
	}
}

func TestHelloReportsStartSeqLiveTerminalsAndPendingEvents(t *testing.T) {
	t.Parallel()

	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)
	if hello := conn.Hello(); hello.StartSeq != firstSeq {
		t.Fatalf("first Hello start seq = %d, want %d", hello.StartSeq, firstSeq)
	}

	gate := filepath.Join(t.TempDir(), "gate")
	requireStatus(t, conn.Call(t, spawnCmd("trm_live", firstSeq, `exec sleep 60`), settleTimeout), upstream.ReplyOK)
	requireStatus(t, conn.Call(t, spawnCmd("trm_ended", firstSeq, waitForGate, gate), settleTimeout), upstream.ReplyOK)
	srv.InjectPushFaults(upstreamtest.FaultDropBeforeStore)
	writeFile(t, gate, "", 0o600)

	hello := srv.WaitConn(t, 1, settleTimeout).Hello()
	if hello.StartSeq != firstSeq {
		t.Fatalf("Hello on the second connection has start seq %d, want %d", hello.StartSeq, firstSeq)
	}
	if !slices.Equal(hello.Live, []string{"trm_live"}) {
		t.Fatalf("Hello lists live terminals %v, want [trm_live]", hello.Live)
	}
	if len(hello.Pending) != 1 || hello.Pending[0].TerminalID != "trm_ended" || hello.Pending[0].EventID == "" {
		t.Fatalf("Hello lists pending events %v, want one event of trm_ended", hello.Pending)
	}
}

func TestOutputIsReadByOffsetPerChannel(t *testing.T) {
	t.Parallel()

	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)

	requireStatus(t, conn.Call(t, spawnCmd("trm_read", firstSeq, `printf hello; printf oops >&2`), settleTimeout), upstream.ReplyOK)
	ev := srv.WaitEvent(t, "trm_read", settleTimeout)
	requireResult(t, ev.Result, upstream.Result{
		Kind:   upstream.ResultExit,
		Output: &upstream.OutputEnd{Stdout: 5, Stderr: 4},
	})

	reads := []struct {
		ch     upstream.Channel
		offset int64
		want   string
	}{
		{upstream.ChannelStdout, 0, "hello"},
		{upstream.ChannelStdout, 2, "llo"},
		{upstream.ChannelStdout, 5, ""},
		{upstream.ChannelStderr, 0, "oops"},
	}
	for _, r := range reads {
		out := requireRead(t, conn, "trm_read", r.ch, r.offset)
		if string(out.Data) != r.want || !out.Sealed {
			t.Fatalf("read %s from %d = %q (sealed %t), want %q sealed", r.ch, r.offset, out.Data, out.Sealed, r.want)
		}
	}
	requireStatus(t, conn.Call(t, readCmd("trm_unknown", upstream.ChannelStdout, 0), settleTimeout), upstream.ReplyNotFound)
}

func TestOutputIsPushedWhileCommandRuns(t *testing.T) {
	t.Parallel()

	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)
	gate := filepath.Join(t.TempDir(), "gate")

	script := `printf first; ` + waitForGate + `; printf second`
	requireStatus(t, conn.Call(t, spawnCmd("trm_push", firstSeq, script, gate), settleTimeout), upstream.ReplyOK)
	srv.WaitOutput(t, "trm_push", upstream.ChannelStdout, "first", settleTimeout)
	if _, ended := srv.Event("trm_push"); ended {
		t.Fatal("command ended before its gate opened")
	}

	writeFile(t, gate, "", 0o600)
	srv.WaitOutput(t, "trm_push", upstream.ChannelStdout, "firstsecond", settleTimeout)
	srv.WaitEvent(t, "trm_push", settleTimeout)
}

// When the server holds a different length than the daemon expects, here
// because the cache was emptied while the daemon reconnected, the daemon
// pushes again from the length the server returns.
func TestOutputPushRestartsFromServerLength(t *testing.T) {
	t.Parallel()

	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)
	gate := filepath.Join(t.TempDir(), "gate")

	script := `printf one; ` + waitForGate + `; printf two`
	requireStatus(t, conn.Call(t, spawnCmd("trm_resync", firstSeq, script, gate), settleTimeout), upstream.ReplyOK)
	srv.WaitOutput(t, "trm_resync", upstream.ChannelStdout, "one", settleTimeout)

	conn.Drop()
	srv.WaitConn(t, 1, settleTimeout)
	srv.EvictOutput("trm_resync", upstream.ChannelStdout)
	writeFile(t, gate, "", 0o600)

	srv.WaitOutput(t, "trm_resync", upstream.ChannelStdout, "onetwo", settleTimeout)
}

func TestOutputPushStopsAtTheServerChannelLimit(t *testing.T) {
	t.Parallel()

	srv := upstreamtest.NewServer(firstSeq)
	srv.SetOutputLimit(2)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)
	gate := filepath.Join(t.TempDir(), "gate")

	script := `printf ab; ` + waitForGate + `; printf cdefgh`
	requireStatus(t, conn.Call(t, spawnCmd("trm_limited", firstSeq, script, gate), settleTimeout), upstream.ReplyOK)
	srv.WaitOutput(t, "trm_limited", upstream.ChannelStdout, "ab", settleTimeout)
	writeFile(t, gate, "", 0o600)
	srv.WaitEvent(t, "trm_limited", settleTimeout)

	if !proctest.Eventually(settleTimeout, func() bool {
		return srv.OutputPushCount("trm_limited", upstream.ChannelStdout) >= 2
	}) {
		t.Fatal("the chunk beyond the channel limit was not offered")
	}
	pushes := srv.OutputPushCount("trm_limited", upstream.ChannelStdout)
	time.Sleep(100 * time.Millisecond)
	if got := srv.OutputPushCount("trm_limited", upstream.ChannelStdout); got != pushes {
		t.Fatalf("output pushes after the channel limit = %d, previously %d; the daemon kept retrying a rejected chunk", got, pushes)
	}
	if got := string(srv.Output("trm_limited", upstream.ChannelStdout)); got != "ab" {
		t.Fatalf("cached output = %q, want only the prefix accepted before the limit", got)
	}
}

// The output is sealed only after every process that may write it has
// exited: background processes left by the command are terminated first, and
// nothing is written after the final offset.
func TestOutputIsSealedAfterBackgroundProcessesAreTerminated(t *testing.T) {
	t.Parallel()

	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)
	bgFile := filepath.Join(t.TempDir(), "bg")

	script := `(sleep 0.5; printf late) & ` + writePIDScript("$!", "$1") + `; printf early`
	requireStatus(t, conn.Call(t, spawnCmd("trm_seal", firstSeq, script, bgFile), settleTimeout), upstream.ReplyOK)
	bgPID := proctest.WaitForPID(t, bgFile, settleTimeout)
	ev := srv.WaitEvent(t, "trm_seal", settleTimeout)
	requireResult(t, ev.Result, upstream.Result{
		Kind:   upstream.ResultExit,
		Output: &upstream.OutputEnd{Stdout: int64(len("early"))},
	})
	if !proctest.Eventually(settleTimeout, func() bool { return !proctest.Running(t, bgPID) }) {
		t.Fatalf("background process %d still running after the output was sealed", bgPID)
	}

	time.Sleep(time.Second)
	out := requireRead(t, conn, "trm_seal", upstream.ChannelStdout, 0)
	if string(out.Data) != "early" {
		t.Fatalf("stdout after the seal = %q, want %q", out.Data, "early")
	}
}

// Terminal IDs name local files, so an ID that is not a plain lowercase name
// is rejected before anything is recorded or started; IDs that differ only in
// case would name the same file on a case-insensitive file system.
func TestSpawnRejectsTerminalIDThatIsNotAPlainName(t *testing.T) {
	t.Parallel()

	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)
	marker := filepath.Join(t.TempDir(), "ran")

	for _, id := range []string{"../escape", "a/b", "", ".", "TRM_upper"} {
		reply := conn.Call(t, spawnCmd(id, firstSeq, `touch "$1"`, marker), settleTimeout)
		requireStatus(t, reply, upstream.ReplyError)
	}
	if proctest.Eventually(quietWindow, func() bool { return proctest.Exists(marker) }) {
		t.Fatal("command ran for a terminal ID that is not a plain name")
	}
}

func (f dialFunc) Identify(context.Context) (upstream.Identity, error) {
	return upstreamtest.DefaultIdentity, nil
}

func (f dialFunc) Dial(ctx context.Context, instanceID string) (upstream.Conn, error) {
	return f(ctx, instanceID)
}

// startDaemon runs a daemon on the state directory dir until stop or the end
// of the test. At the end of the test it also terminates every command the
// daemon left running.
func startDaemon(t *testing.T, srv *upstreamtest.Server, dir string, opts daemonOptions) *runningDaemon {
	t.Helper()
	st := openStore(t, filepath.Join(dir, daemon.StateFile))
	dialer := opts.dialer
	if dialer == nil {
		dialer = srv
	}
	d := daemon.New(daemon.Config{
		WorkDir: opts.workDir, MaxOutputBytes: opts.maxOutput, MaxStoredOutputBytes: opts.maxStored, OutputRetention: opts.retention,
		Store:                 st,
		Dialer:                dialer,
		OutputDir:             filepath.Join(dir, daemon.OutputDir),
		Start:                 opts.start,
		WorkspaceID:           cmp.Or(opts.workspaceID, upstreamtest.DefaultIdentity.WorkspaceID),
		CredentialFingerprint: store.CredentialFingerprint{1},
		AnswerTimeout:         opts.answerTimeout,
		RedialDelay:           10 * time.Millisecond,
		OutputPollInterval:    10 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(t.Context())
	r := &runningDaemon{t: t, dir: dir, st: st, cancel: cancel, done: make(chan error, 1)}
	go func() { r.done <- d.Run(ctx) }()
	t.Cleanup(func() {
		r.stop()
		terminateLeftovers(t, dir)
	})
	return r
}

// stop stops the daemon without letting it record anything more, as a crash
// would, and closes its store.
func (r *runningDaemon) stop() {
	r.t.Helper()
	r.stopOnce.Do(func() {
		r.cancel()
		select {
		case err := <-r.done:
			if err != nil && !errors.Is(err, context.Canceled) {
				r.t.Errorf("daemon Run: %v", err)
			}
		case <-time.After(settleTimeout):
			r.t.Errorf("daemon Run did not return within %s of cancel", settleTimeout)
		}
		if err := r.st.Close(); err != nil {
			r.t.Errorf("close store: %v", err)
		}
	})
}

// terminateLeftovers terminates the commands recorded as running in dir.
func terminateLeftovers(t *testing.T, dir string) {
	t.Helper()
	st, err := store.Open(context.WithoutCancel(t.Context()), filepath.Join(dir, daemon.StateFile))
	if err != nil {
		t.Errorf("open store for cleanup: %v", err)
		return
	}
	defer func() { _ = st.Close() }()
	records, err := st.List(context.WithoutCancel(t.Context()))
	if err != nil {
		t.Errorf("list records for cleanup: %v", err)
		return
	}
	for _, rec := range records {
		if rec.Identity != nil {
			_, _ = proc.Terminate(*rec.Identity)
		}
	}
}

func openStore(t *testing.T, path string) *store.Store {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("create state directory: %v", err)
	}
	st, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	return st
}

func closeStore(t *testing.T, st *store.Store) {
	t.Helper()
	if err := st.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}
}

func shellSpec(script string, args ...string) upstream.SpawnSpec {
	spec := proctest.Shell(script, args...)
	return upstream.SpawnSpec{Args: spec.Args, Env: spec.Env}
}

func spawnCmd(terminalID string, seq int64, script string, args ...string) upstream.Command {
	return upstream.Command{
		Kind:       upstream.CommandSpawn,
		TerminalID: terminalID,
		StartSeq:   seq,
		Spawn:      shellSpec(script, args...),
	}
}

func killCmd(terminalID string) upstream.Command {
	return upstream.Command{Kind: upstream.CommandKill, TerminalID: terminalID, StartSeq: firstSeq}
}

func readCmd(terminalID string, ch upstream.Channel, offset int64) upstream.Command {
	return upstream.Command{
		Kind:       upstream.CommandReadOutput,
		TerminalID: terminalID,
		Read:       upstream.ReadRequest{Channel: ch, Offset: offset},
	}
}

// writePIDScript returns shell code that writes the value of pidExpr to the
// file named by pathExpr by rename, so the file appears whole.
func writePIDScript(pidExpr, pathExpr string) string {
	return `echo ` + pidExpr + ` > "` + pathExpr + `.tmp" && mv "` + pathExpr + `.tmp" "` + pathExpr + `"`
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	// WriteFile applies the umask; set the exact mode.
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

// exitedIdentity returns the identity a process had before it exited.
func exitedIdentity(t *testing.T) proc.Identity {
	t.Helper()
	p, err := proc.Start(t.Context(), proctest.Shell("exit 0"))
	if err != nil {
		t.Fatalf("proc.Start: %v", err)
	}
	id := p.Identity()
	if err := p.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	_ = p.Wait()
	return id
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(settleTimeout):
		t.Fatalf("timed out after %s waiting for %s", settleTimeout, what)
	}
}

func eventsOf(srv *upstreamtest.Server, terminalID string) []upstream.Event {
	var out []upstream.Event
	for _, e := range srv.Events() {
		if e.TerminalID == terminalID {
			out = append(out, e)
		}
	}
	return out
}

// requireRanOnce checks that the command appending "run" lines to path ran
// exactly once.
func requireRanOnce(t *testing.T, path string) {
	t.Helper()
	count := func() int {
		data, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			return 0
		}
		return strings.Count(string(data), "run\n")
	}
	if !proctest.Eventually(settleTimeout, func() bool { return count() >= 1 }) {
		t.Fatal("command did not run")
	}
	if proctest.Eventually(quietWindow, func() bool { return count() > 1 }) {
		t.Fatalf("command ran %d times, want once", count())
	}
}

func requireStatus(t *testing.T, r upstream.Reply, want upstream.ReplyStatus) {
	t.Helper()
	if r.Status != want {
		t.Fatalf("reply status = %s (%q), want %s", r.Status, r.Message, want)
	}
}

func requireStartFailure(t *testing.T, r upstream.Reply, want upstream.FailureReason) {
	t.Helper()
	requireStatus(t, r, upstream.ReplyStartFailed)
	if r.StartFailure == nil || r.StartFailure.Reason != want {
		t.Fatalf("reply start failure = %+v, want reason %s", r.StartFailure, want)
	}
}

func requireRead(t *testing.T, conn *upstreamtest.Conn, terminalID string, ch upstream.Channel, offset int64) upstream.OutputData {
	t.Helper()
	r := conn.Call(t, readCmd(terminalID, ch, offset), settleTimeout)
	requireStatus(t, r, upstream.ReplyOK)
	if r.Output == nil {
		t.Fatalf("read %s of %s from %d returned no output", ch, terminalID, offset)
	}
	return *r.Output
}

// requireResult compares the fields of a result that do not depend on
// timing; Signal and StartFailure must match exactly.
func requireResult(t *testing.T, got, want upstream.Result) {
	t.Helper()
	if describe(got) != describe(want) {
		t.Fatalf("final event result = %s, want %s", describe(got), describe(want))
	}
}

func describe(r upstream.Result) string {
	var b strings.Builder
	b.WriteString(string(r.Kind))
	if r.Kind == upstream.ResultExit {
		b.WriteString(" code=" + strconv.Itoa(r.ExitCode))
	}
	if r.Signal != "" {
		b.WriteString(" signal=" + r.Signal)
	}
	if r.StartFailure != nil {
		b.WriteString(" reason=" + string(r.StartFailure.Reason))
	}
	if r.Output != nil {
		b.WriteString(" stdout=" + strconv.FormatInt(r.Output.Stdout, 10))
		b.WriteString(" stderr=" + strconv.FormatInt(r.Output.Stderr, 10))
		b.WriteString(" incomplete=" + strconv.FormatBool(r.Output.Incomplete))
	} else {
		b.WriteString(" no-output")
	}
	return b.String()
}

func TestConnectionsRefusedAfterTheHelloAreRetriedWithBackoff(t *testing.T) {
	t.Parallel()

	srv := upstreamtest.NewServer(firstSeq)
	startDaemon(t, srv, t.TempDir(), daemonOptions{})
	for deadline := time.Now().Add(quietWindow); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if n := srv.ConnCount(); n > 0 {
			srv.WaitConn(t, n-1, settleTimeout).Drop()
		}
	}
	if n := srv.ConnCount(); n < 2 || n > 10 {
		t.Fatalf("connections = %d, want a few with growing delays", n)
	}
}

func TestCommandOptionsRejectReservedOrMalformedWireEnvironment(t *testing.T) {
	t.Parallel()
	srv := upstreamtest.NewServer(firstSeq)
	dir := t.TempDir()
	startDaemon(t, srv, dir, daemonOptions{})
	conn := srv.WaitConn(t, 0, settleTimeout)
	marker := filepath.Join(dir, "ran")
	cmd := spawnCmd("trm_env", firstSeq, `printf 'run\n' >> "$1"`, marker)
	for _, entries := range [][]string{{"MEMOHD_TOKEN=hidden"}, {"memohd_LAUNCH=hidden"}, {"hidden"}, {"=hidden"}, {"FOO=hidden\x00"}, {"A=a", "a=hidden"}} {
		cmd.Spawn.Env = entries
		reply := conn.Call(t, cmd, settleTimeout)
		requireStatus(t, reply, upstream.ReplyError)
		if strings.Contains(reply.Message, "hidden") {
			t.Fatal("rejection disclosed an environment value")
		}
	}
	if proctest.Exists(marker) {
		t.Fatal("an invalid command ran")
	}
	cmd.Spawn.Env = nil
	requireStatus(t, conn.Call(t, cmd, settleTimeout), upstream.ReplyOK)
	requireResult(t, srv.WaitEvent(t, cmd.TerminalID, settleTimeout).Result, upstream.Result{Kind: upstream.ResultExit, Output: &upstream.OutputEnd{}})
	requireRanOnce(t, marker)
}

func TestOutputBudgetDrainsBothPipesAndSurvivesRestart(t *testing.T) {
	t.Parallel()
	srv := upstreamtest.NewServer(firstSeq)
	dir := t.TempDir()
	opts := daemonOptions{maxOutput: 1024, maxStored: 1500}
	first := startDaemon(t, srv, dir, opts)
	run := func(index int, id string, want int64) {
		conn := srv.WaitConn(t, index, settleTimeout)
		requireStatus(t, conn.Call(t, spawnCmd(id, conn.Hello().StartSeq, `head -c 500000 /dev/zero; head -c 400000 /dev/zero >&2; exit 11`), settleTimeout), upstream.ReplyOK)
		ev := srv.WaitEvent(t, id, settleTimeout)
		out := ev.Result.Output
		if ev.Result.Kind != upstream.ResultExit || ev.Result.ExitCode != 11 || out == nil || !out.Incomplete || out.Stdout+out.Stderr != want {
			t.Fatalf("%s: %+v, output %+v", id, ev.Result, out)
		}
		for name, size := range map[string]int64{"stdout": out.Stdout, "stderr": out.Stderr} {
			info, err := os.Stat(filepath.Join(dir, daemon.OutputDir, id, name))
			if err != nil || info.Size() != size {
				t.Fatalf("%s: %v %v", name, info, err)
			}
		}
	}
	run(0, "trm_one", 1024)
	first.stop()
	startDaemon(t, srv, dir, opts)
	run(1, "trm_two", 476)
	run(1, "trm_three", 0)
}

func TestRetentionStartsAtAckAndNeverDeletesUnrelatedFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const id = "trm_retained"
	srv := upstreamtest.NewServer(firstSeq)
	opts := daemonOptions{maxStored: 4, retention: 200 * time.Millisecond}
	first := startDaemon(t, srv, dir, opts)
	conn := srv.WaitConn(t, 0, settleTimeout)
	requireStatus(t, conn.Call(t, spawnCmd(id, firstSeq, `printf four`), settleTimeout), upstream.ReplyOK)
	srv.WaitEvent(t, id, settleTimeout)
	retained := filepath.Join(dir, daemon.OutputDir, id)
	marker := filepath.Join(retained, "note")
	if err := os.WriteFile(marker, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !proctest.Eventually(settleTimeout, func() bool { events, err := first.st.PendingEvents(t.Context()); return err == nil && len(events) == 0 }) {
		t.Fatal("result not acknowledged")
	}
	first.stop()
	time.Sleep(opts.retention)
	next := startDaemon(t, srv, dir, opts)
	conn = srv.WaitConn(t, 1, settleTimeout)
	for _, name := range []string{"stdout", "stderr"} {
		if _, err := os.Stat(filepath.Join(retained, name)); !os.IsNotExist(err) {
			t.Fatalf("%s retained: %v", name, err)
		}
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "keep" {
		t.Fatalf("unrelated data changed: %v", err)
	}
	if ok, err := next.st.HasTombstone(t.Context(), id); err != nil || !ok {
		t.Fatalf("missing tombstone: %v", err)
	}
	requireStatus(t, conn.Call(t, spawnCmd("trm_after", conn.Hello().StartSeq, `printf data`), settleTimeout), upstream.ReplyOK)
	if ev := srv.WaitEvent(t, "trm_after", settleTimeout); ev.Result.Output == nil || ev.Result.Output.Incomplete || ev.Result.Output.Stdout != 4 {
		t.Fatalf("quota not reclaimed: %+v", ev)
	}
}

func TestConcurrentCommandsShareOneOutputBudget(t *testing.T) {
	t.Parallel()
	srv := upstreamtest.NewServer(firstSeq)
	const budget = 50000
	startDaemon(t, srv, t.TempDir(), daemonOptions{maxStored: budget})
	conn := srv.WaitConn(t, 0, settleTimeout)
	gate := filepath.Join(t.TempDir(), "go")
	ids := []string{"trm_c1", "trm_c2", "trm_c3"}
	for _, id := range ids {
		requireStatus(t, conn.Call(t, spawnCmd(id, firstSeq, `while [ ! -f "$1" ]; do sleep 0.01; done; head -c 200000 /dev/zero; printf done >&2; exit 3`, gate), settleTimeout), upstream.ReplyOK)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var used int64
	for _, id := range ids {
		result := srv.WaitEvent(t, id, settleTimeout).Result
		if result.Kind != upstream.ResultExit || result.ExitCode != 3 || result.Output == nil || !result.Output.Incomplete {
			t.Fatalf("wrong result for %s: %+v", id, result)
		}
		used += result.Output.Stdout + result.Output.Stderr
	}
	if used != budget {
		t.Fatalf("stored %d bytes, want %d", used, budget)
	}
}
