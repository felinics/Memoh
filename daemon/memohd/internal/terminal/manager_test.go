//go:build linux || darwin || windows

package terminal_test

import (
	"context"
	"database/sql"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/terminal"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

const (
	// settleTimeout bounds waits for something that is expected to happen.
	settleTimeout = 10 * time.Second
	// quietWindow is how long a process is watched to confirm it keeps running.
	quietWindow = 500 * time.Millisecond
)

// observedProcess runs beforeRelease ahead of releasing the wrapped process.
type observedProcess struct {
	afterRelease func() error
	terminal.Process

	beforeRelease func()
}

// cancelOnKill ends the request after a real process termination, before
// the manager can commit its result.
type cancelOnKill struct {
	terminal.Process
	cancel context.CancelFunc
}

// stopBarrier pauses the winning supervisor before it stops the writers.
type stopBarrier struct {
	terminal.Process
	beforeStop func()
}

func (p *stopBarrier) Kill() error {
	p.beforeStop()
	return p.Process.Kill()
}

func (p *cancelOnKill) Kill() error {
	defer p.cancel()
	return p.Process.Kill()
}

func TestMain(m *testing.M) {
	proctest.Main(m)
}

func TestReleasedCommandRunsAsRecordedProcessIdentity(t *testing.T) {
	t.Parallel()

	st := openStore(t, statePath(t))
	m := newManager(t, st, terminal.StartProcess)
	pidFile := filepath.Join(t.TempDir(), "pid")
	startTerminal(t, m, terminal.Request{
		TerminalID: "trm_identity",
		StartSeq:   1,
		Spec:       proctest.Sleeper(pidFile),
	})

	commandPID := proctest.WaitForPID(t, pidFile, settleTimeout)
	rec, err := st.Get(t.Context(), "trm_identity")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if rec.Identity == nil {
		t.Fatal("record has no process identity after release")
	}
	if commandPID != rec.Identity.PID {
		t.Fatalf("command runs as PID %d, record holds PID %d", commandPID, rec.Identity.PID)
	}
	live, err := proc.Lookup(commandPID)
	if err != nil {
		t.Fatalf("Lookup(%d): %v", commandPID, err)
	}
	if live != *rec.Identity {
		t.Fatalf("command process identity %+v, record holds %+v", live, *rec.Identity)
	}
}

func TestStartCommitsEachStepBeforeTheNext(t *testing.T) {
	t.Parallel()

	path := statePath(t)
	st := openStore(t, path)
	// A separate connection sees only what the manager has committed.
	observer := openStore(t, path)

	const terminalID = "trm_order"
	var steps []string
	observe := func(ctx context.Context, step string, check func(store.Record) error) {
		rec, err := observer.Get(ctx, terminalID)
		if err == nil {
			err = check(rec)
		}
		if err != nil {
			steps = append(steps, step+": "+err.Error())
			return
		}
		steps = append(steps, step+": ok")
	}
	start := func(ctx context.Context, spec proc.Spec) (terminal.Process, error) {
		observe(ctx, "create", func(rec store.Record) error {
			if rec.StartSeq != 7 || rec.Identity != nil {
				return fmt.Errorf("committed record %+v, want start seq 7 without identity", rec)
			}
			return nil
		})
		p, err := terminal.StartProcess(ctx, spec)
		if err != nil {
			return nil, err
		}
		return &observedProcess{Process: p, beforeRelease: func() {
			observe(ctx, "release", func(rec store.Record) error {
				if rec.Identity == nil || *rec.Identity != p.Identity() {
					return fmt.Errorf("committed identity %v, want %+v", rec.Identity, p.Identity())
				}
				if !rec.Released {
					return errors.New("release mark not committed before release")
				}
				return nil
			})
		}}, nil
	}

	m := newManager(t, st, start)
	startTerminal(t, m, terminal.Request{TerminalID: terminalID, StartSeq: 7, Spec: proctest.Success()})

	if want := []string{"create: ok", "release: ok"}; !slices.Equal(steps, want) {
		t.Fatalf("observed steps %q, want %q", steps, want)
	}
}

func TestKillTerminatesCommandAndItsBackgroundChildren(t *testing.T) {
	t.Parallel()

	bgFile := filepath.Join(t.TempDir(), "bg")
	m := newManager(t, openStore(t, statePath(t)), terminal.StartProcess)
	p := startTerminal(t, m, terminal.Request{
		TerminalID: "trm_command",
		StartSeq:   1,
		Spec:       proctest.Parent(bgFile),
	})
	assertKillTerminates(t, m, "trm_command", p.Identity().PID, proctest.WaitForPID(t, bgFile, settleTimeout))
}

func TestKillKeepsTheResultAfterRequestCancellation(t *testing.T) {
	t.Parallel()
	const id = "trm_cancel_kill"
	st := openStore(t, statePath(t))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := newManager(t, st, func(startCtx context.Context, spec proc.Spec) (terminal.Process, error) {
		p, err := terminal.StartProcess(startCtx, spec)
		if err != nil {
			return nil, err
		}
		return &cancelOnKill{Process: p, cancel: cancel}, nil
	})
	startTerminal(t, m, terminal.Request{TerminalID: id, StartSeq: 1, Spec: proctest.Sleeper("")})
	if err := m.Kill(ctx, id, true); err != nil || !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("kill after cancellation: %v, request: %v", err, ctx.Err())
	}
	events, err := st.PendingEvents(t.Context())
	if err != nil || len(events) != 1 || events[0].TerminalID != id {
		t.Fatalf("pending kill: %+v, %v", events, err)
	}
	var event upstream.Event
	if err = json.Unmarshal(events[0].Payload, &event); err != nil || event.Result.Kind != upstream.ResultKill {
		t.Fatalf("kill result: %+v, %v", event, err)
	}
}

// A command that does not start still gets a result: its record ends with
// start_failed and the final event is queued, so a retried spawn does not
// start it again.
func TestStartFailureEndsRecordAndQueuesStartFailedEvent(t *testing.T) {
	t.Parallel()

	st := openStore(t, statePath(t))
	m := newManager(t, st, terminal.StartProcess)
	missing := filepath.Join(t.TempDir(), "missing-program")

	p, err := m.Start(t.Context(), terminal.Request{
		TerminalID: "trm_missing",
		StartSeq:   1,
		Spec:       proc.Spec{Args: []string{missing}, Env: proctest.Env()},
	})
	if err == nil {
		_ = p.Kill()
		_ = p.Wait()
		t.Fatal("Manager.Start succeeded for a missing program")
	}
	proctest.RequireStartError(t, err, proc.ReasonProgramNotFound)

	rec, err := st.Get(t.Context(), "trm_missing")
	if err != nil {
		t.Fatalf("Get after a failed start: %v", err)
	}
	if !rec.Ended {
		t.Fatalf("record after a failed start = %+v, want ended", rec)
	}
	events, err := st.PendingEvents(t.Context())
	if err != nil {
		t.Fatalf("PendingEvents: %v", err)
	}
	if len(events) != 1 || events[0].TerminalID != "trm_missing" {
		t.Fatalf("pending events after a failed start = %+v, want one event of trm_missing", events)
	}
	var ev upstream.Event
	if err := json.Unmarshal(events[0].Payload, &ev); err != nil {
		t.Fatalf("decode event: %v", err)
	}
	if ev.Result.Kind != upstream.ResultStartFailed || ev.Result.StartFailure == nil ||
		ev.Result.StartFailure.Reason != upstream.FailureProgramNotFound {
		t.Fatalf("queued result = %+v, want start_failed with reason %s", ev.Result, upstream.FailureProgramNotFound)
	}
}

func TestRecoverDiscardsRecordsWithoutProcessIdentity(t *testing.T) {
	t.Parallel()

	path := statePath(t)
	previous := openStore(t, path)
	if err := previous.Insert(t.Context(), "trm_unstarted", 1); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	closeStore(t, previous)

	st := openStore(t, path)
	if err := newManager(t, st, terminal.StartProcess).Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if _, err := st.Get(t.Context(), "trm_unstarted"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("record without identity after recovery: Get error = %v, want ErrNotFound", err)
	}
}

func TestRecoverKillsLeftoverProcessWhenPIDAndStartTimeMatch(t *testing.T) {
	t.Parallel()

	leftover := startReleased(t, proctest.Sleeper(""))
	st := restartWithRecord(t, "trm_leftover", leftover.Identity())

	if err := newManager(t, st, terminal.StartProcess).Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if !proctest.ExitsWithin(leftover, settleTimeout) {
		t.Fatalf("leftover process %d still running %s after recovery", leftover.Identity().PID, settleTimeout)
	}
}

func TestRecoverLeavesProcessRunningWhenStartTimeDiffers(t *testing.T) {
	t.Parallel()

	other := startReleased(t, proctest.Sleeper(""))
	stale := other.Identity()
	stale.StartTime++
	st := restartWithRecord(t, "trm_stale", stale)

	if err := newManager(t, st, terminal.StartProcess).Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if proctest.ExitsWithin(other, quietWindow) || !proctest.Running(t, other.Identity().PID) {
		t.Fatalf("recovery terminated process %d whose start time differs from the record", other.Identity().PID)
	}
}

func (p *observedProcess) Release() error {
	if p.beforeRelease != nil {
		p.beforeRelease()
	}
	if err := p.Process.Release(); err != nil {
		return err
	}
	if p.afterRelease != nil {
		return p.afterRelease()
	}
	return nil
}

// newManager returns a Manager that writes output under a temporary
// directory and is closed when the test ends.
func newManager(t *testing.T, st *store.Store, start terminal.StartFunc) *terminal.Manager {
	t.Helper()
	m := terminal.NewManager(st, start, t.TempDir())
	t.Cleanup(func() { m.Close(t.Context()) })
	return m
}

func statePath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "memohd.db")
}

func openStore(t *testing.T, path string) *store.Store {
	t.Helper()
	st, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func closeStore(t *testing.T, st *store.Store) {
	t.Helper()
	if err := st.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}
}

// startTerminal starts a terminal and kills it when the test ends.
func startTerminal(t *testing.T, m *terminal.Manager, req terminal.Request) terminal.Process {
	t.Helper()
	p, err := m.Start(t.Context(), req)
	if err != nil {
		t.Fatalf("Manager.Start(%s): %v", req.TerminalID, err)
	}
	t.Cleanup(func() {
		_ = p.Kill()
		_ = p.Wait()
	})
	return p
}

// startReleased starts a process outside any manager, as a previous daemon
// run would have, and kills it when the test ends.
func startReleased(t *testing.T, spec proc.Spec) *proc.Process {
	t.Helper()
	p, err := proc.Start(t.Context(), spec)
	if err != nil {
		t.Fatalf("proc.Start: %v", err)
	}
	t.Cleanup(func() {
		_ = p.Kill()
		_ = p.Wait()
	})
	if err := p.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	return p
}

// restartWithRecord commits a record holding id, closes the store as a
// stopping daemon would, and reopens it as the next daemon run.
func restartWithRecord(t *testing.T, terminalID string, id proc.Identity) *store.Store {
	t.Helper()
	path := statePath(t)
	previous := openStore(t, path)
	if err := previous.Insert(t.Context(), terminalID, 1); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if err := previous.SetIdentity(t.Context(), terminalID, id); err != nil {
		t.Fatalf("SetIdentity: %v", err)
	}
	if err := previous.MarkReleased(t.Context(), terminalID); err != nil {
		t.Fatalf("MarkReleased: %v", err)
	}
	closeStore(t, previous)
	return openStore(t, path)
}

func assertKillTerminates(t *testing.T, m *terminal.Manager, terminalID string, pids ...int) {
	t.Helper()
	for _, pid := range pids {
		if !proctest.Running(t, pid) {
			t.Fatalf("process %d exited before the terminal was killed", pid)
		}
	}
	if err := m.Kill(t.Context(), terminalID, true); err != nil {
		t.Fatalf("Manager.Kill: %v", err)
	}
	for _, pid := range pids {
		if !proctest.Eventually(settleTimeout, func() bool { return !proctest.Running(t, pid) }) {
			t.Fatalf("process %d still running %s after the terminal was killed", pid, settleTimeout)
		}
	}
}

func TestShutdownDoesNotLeaveACommandWithoutItsTimeLimit(t *testing.T) {
	t.Parallel()
	st := openStore(t, statePath(t))
	m := newManager(t, st, terminal.StartProcess)
	file := filepath.Join(t.TempDir(), "child")
	parent := startTerminal(t, m, terminal.Request{TerminalID: "trm_deadline", StartSeq: 1, Spec: proctest.Parent(file), Timeout: time.Hour})
	child := proctest.WaitForPID(t, file, settleTimeout)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	m.Close(ctx)
	for _, pid := range []int{parent.Identity().PID, child} {
		if !proctest.Eventually(settleTimeout, func() bool { return !proctest.Running(t, pid) }) {
			t.Fatalf("process %d outlived its timer", pid)
		}
	}
	events, err := st.PendingEvents(t.Context())
	if err != nil || len(events) != 1 {
		t.Fatalf("shutdown events: %v %v", events, err)
	}
	var ev upstream.Event
	if err = json.Unmarshal(events[0].Payload, &ev); err != nil || ev.Result.Kind != upstream.ResultKill {
		t.Fatalf("shutdown is not a timeout: %+v %v", ev, err)
	}
}

func TestTimeoutAndKillShareOneFinalResult(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openStore(t, statePath(t))
	for i := range 6 {
		id := fmt.Sprintf("trm_race_%d", i)
		stopping := make(chan struct{})
		// Once the supervisor has claimed the cause, hold settlement until
		// the concurrent kill has committed its tombstone. Cleanup also kills.
		waitForKill := sync.OnceFunc(func() {
			close(stopping)
			if !proctest.Eventually(settleTimeout, func() bool {
				ok, err := st.HasTombstone(ctx, id)
				return err == nil && ok
			}) {
				t.Errorf("%s: kill did not overlap settlement", id)
			}
		})
		m := newManager(t, st, func(c context.Context, spec proc.Spec) (terminal.Process, error) {
			p, err := terminal.StartProcess(c, spec)
			if err != nil {
				return nil, err
			}
			return &stopBarrier{Process: p, beforeStop: waitForKill}, nil
		})
		spec, limit, want := proctest.Sleeper(""), time.Second, upstream.ResultTimeout
		if i%2 == 0 {
			spec, limit, want = proctest.Success(), settleTimeout, upstream.ResultExit
		}
		startTerminal(t, m, terminal.Request{TerminalID: id, StartSeq: 1, Spec: spec, Timeout: limit})
		select {
		case <-stopping:
		case <-time.After(settleTimeout):
			t.Fatalf("%s: supervisor did not begin settlement", id)
		}
		if err := m.Kill(ctx, id, true); err != nil {
			t.Fatal(err)
		}
		events, err := st.PendingEvents(ctx)
		if err != nil || len(events) != i+1 || events[i].TerminalID != id {
			t.Fatalf("final events: %v %v", events, err)
		}
		var ev upstream.Event
		if err = json.Unmarshal(events[i].Payload, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Result.Kind != want || ev.TerminalID != id || ev.ID != events[i].EventID {
			t.Fatalf("final event for %s: %+v, want %s", id, ev, want)
		}
	}
}

func TestTemporaryFinishFailureKeepsOriginalResult(t *testing.T) {
	t.Parallel()
	path := statePath(t)
	st := openStore(t, path)
	m := newManager(t, st, terminal.StartProcess)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err = db.ExecContext(t.Context(), `CREATE TRIGGER fail_finish BEFORE UPDATE OF result ON terminals BEGIN SELECT RAISE(ABORT, 'temporary failure'); END`); err != nil {
		t.Fatal(err)
	}
	failed := make(chan struct{}, 1)
	m.SetObserver(terminal.Observer{Error: func(_ string, _ error) {
		select {
		case failed <- struct{}{}:
		default:
		}
	}})
	const id = "trm_finish"
	startTerminal(t, m, terminal.Request{TerminalID: id, StartSeq: 1, Spec: proctest.Success()})
	select {
	case <-failed:
	case <-time.After(settleTimeout):
		t.Fatal("finish failure not observed")
	}
	if !slices.Contains(m.Live(), id) {
		t.Fatal("uncommitted exit disappeared from reconnect evidence")
	}
	if _, err = db.ExecContext(t.Context(), `DROP TRIGGER fail_finish`); err != nil {
		t.Fatal(err)
	}
	if !proctest.Eventually(settleTimeout, func() bool { return len(m.Live()) == 0 }) {
		t.Fatal("result not committed after storage recovered")
	}
	events, err := st.PendingEvents(t.Context())
	if err != nil || len(events) != 1 {
		t.Fatal(len(events), err)
	}
	var evt upstream.Event
	if err = json.Unmarshal(events[0].Payload, &evt); err != nil || evt.TerminalID != id || evt.ID != events[0].EventID || evt.Result.Kind != upstream.ResultExit || evt.Result.ExitCode != 0 {
		t.Fatal("expected the original exit event", err)
	}
}

func TestTombstoneFailureDoesNotLeaveKnownProcessRunning(t *testing.T) {
	t.Parallel()
	path := statePath(t)
	st := openStore(t, path)
	m := newManager(t, st, terminal.StartProcess)
	const id = "trm_revoked"
	file := filepath.Join(t.TempDir(), "pid")
	startTerminal(t, m, terminal.Request{TerminalID: id, StartSeq: 1, Spec: proctest.Sleeper(file)})
	pid := proctest.WaitForPID(t, file, settleTimeout)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err = db.ExecContext(t.Context(), `CREATE TRIGGER block_tombstone BEFORE INSERT ON tombstones BEGIN SELECT RAISE(ABORT, 'temporary failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err = m.Kill(t.Context(), id, true); err == nil {
		t.Fatal("missing tombstone failure")
	}
	if !proctest.Eventually(settleTimeout, func() bool { return !proctest.Running(t, pid) }) {
		t.Fatal("storage failure prevented termination")
	}
	if err = m.Kill(t.Context(), "trm_unknown", true); err == nil {
		t.Fatal("unknown terminal acknowledged without a durable tombstone")
	}
	events, err := st.PendingEvents(t.Context())
	if err != nil || len(events) != 1 || events[0].TerminalID != id {
		t.Fatal("unexpected final event", err)
	}
}

func TestReleaseAcknowledgementDoesNotDefineWhetherCommandRan(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		want    upstream.ResultKind
	}{{"lost", 0, upstream.ResultDied}, {"delayed", time.Second, upstream.ResultTimeout}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			st := openStore(t, statePath(t))
			marker := filepath.Join(t.TempDir(), "pid")
			starts := 0
			m := newManager(t, st, func(c context.Context, spec proc.Spec) (terminal.Process, error) {
				starts++
				child, err := terminal.StartProcess(c, spec)
				if err != nil {
					return nil, err
				}
				return &observedProcess{Process: child, afterRelease: func() error {
					proctest.WaitForPID(t, marker, settleTimeout)
					if tc.timeout > 0 {
						done := make(chan struct{})
						go func() { _ = child.Wait(); close(done) }()
						select {
						case <-done:
							return nil
						case <-time.After(settleTimeout):
							t.Error("release wait reset execution deadline")
						}
					}
					return proc.ErrStartTimeout
				}}, nil
			})
			req := terminal.Request{TerminalID: "trm_ack", StartSeq: 1, Spec: proctest.Sleeper(marker), Timeout: tc.timeout}
			got, err := m.Spawn(ctx, req)
			if err == nil || got.Status == terminal.SpawnStartFailed || !proctest.Exists(marker) {
				t.Fatal("lost acknowledgement denied an actual command", got, err)
			}
			if _, err = m.Spawn(ctx, req); err != nil || starts != 1 {
				t.Fatal("repeated execution", err)
			}
			pending, err := st.PendingEvents(ctx)
			if err != nil || len(pending) != 1 {
				t.Fatal("missing durable outcome", err)
			}
			var ev upstream.Event
			if err = json.Unmarshal(pending[0].Payload, &ev); err != nil || ev.Result.Kind != tc.want || ev.Result.StartFailure != nil {
				t.Fatal("incorrect post-release outcome", ev.Result, err)
			}
		})
	}
}

func TestExecutionDeadlineCoversRegistrationAfterRelease(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openStore(t, statePath(t))
	marker := filepath.Join(t.TempDir(), "pid")
	var m *terminal.Manager
	barrier := make(chan func(), 1)
	m = newManager(t, st, func(c context.Context, spec proc.Spec) (terminal.Process, error) {
		child, err := terminal.StartProcess(c, spec)
		if err != nil {
			return nil, err
		}
		return &observedProcess{Process: child, afterRelease: func() error {
			barrier <- terminal.HoldManager(m)
			return nil
		}}, nil
	})
	req := terminal.Request{TerminalID: "trm_publish", StartSeq: 1, Spec: proctest.Sleeper(marker), Timeout: time.Second}
	done := make(chan error, 1)
	go func() {
		_, err := m.Spawn(ctx, req)
		done <- err
	}()
	select {
	case resume := <-barrier:
		func() {
			defer resume()
			pid := proctest.WaitForPID(t, marker, settleTimeout)
			if !proctest.Eventually(3*req.Timeout, func() bool { return !proctest.Running(t, pid) }) {
				t.Error("command outlived its deadline while waiting for the manager lock")
			}
		}()
	case err := <-done:
		t.Fatalf("command never released: %v", err)
	}
	if err := <-done; err == nil {
		t.Fatal("timed-out publication reported success")
	}
	pending, err := st.PendingEvents(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatal("missing durable outcome", err)
	}
	var ev upstream.Event
	if err = json.Unmarshal(pending[0].Payload, &ev); err != nil || ev.Result.Kind != upstream.ResultTimeout || ev.Result.StartFailure != nil {
		t.Fatal("incorrect timeout after release", ev.Result, err)
	}
}

func TestNaturalExitBeforeDelayedReleaseConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
	}{{"timeout", time.Second}, {"shutdown", 0}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			completedBeforeConfirmation(t, tc.timeout)
		})
	}
}

func completedBeforeConfirmation(t *testing.T, timeout time.Duration) {
	t.Helper()
	st := openStore(t, statePath(t))
	var m *terminal.Manager
	m = newManager(t, st, func(ctx context.Context, spec proc.Spec) (terminal.Process, error) {
		child, err := terminal.StartProcess(ctx, spec)
		if err != nil {
			return nil, err
		}
		return &observedProcess{Process: child, afterRelease: func() error {
			if e := child.Wait(); e != nil {
				t.Errorf("child did not exit successfully: %v", e)
			}
			if timeout == 0 {
				go m.Close(ctx)
				<-terminal.Closing(m)
			} else {
				time.Sleep(timeout)
			}
			return nil
		}}, nil
	})
	req := terminal.Request{TerminalID: "trm_fast", StartSeq: 1, Spec: proctest.Success(), Timeout: timeout}
	for range 2 {
		if res, err := m.Spawn(t.Context(), req); err != nil || res.Status != terminal.SpawnStarted {
			t.Fatal("delayed confirmation changed a completed command", res, err)
		}
	}
	if !proctest.Eventually(settleTimeout, func() bool { return len(m.Live()) == 0 }) {
		t.Fatal("missing exit")
	}
	pending, err := st.PendingEvents(t.Context())
	if err != nil || len(pending) != 1 {
		t.Fatal("expected one durable event", err)
	}
	var ev upstream.Event
	if err = json.Unmarshal(pending[0].Payload, &ev); err != nil || ev.Result.Kind != upstream.ResultExit || ev.Result.ExitCode != 0 {
		t.Fatal("lost exit before acknowledgement", ev.Result, err)
	}
}

func TestShutdownDuringReleaseKeepsUntimedPTYForRecovery(t *testing.T) {
	t.Parallel()
	st := openStore(t, statePath(t))
	var m *terminal.Manager
	closed := make(chan struct{})
	m = newManager(t, st, func(ctx context.Context, spec proc.Spec) (terminal.Process, error) {
		child, err := terminal.StartProcess(ctx, spec)
		if err != nil {
			return nil, err
		}
		return &observedProcess{Process: child, afterRelease: func() error {
			go func() {
				m.Close(ctx)
				close(closed)
			}()
			<-terminal.Closing(m)
			return nil
		}}, nil
	})
	marker := filepath.Join(t.TempDir(), "pid")
	spec := proctest.Sleeper(marker)
	spec.TTY = &proc.Size{Rows: 24, Cols: 80}
	const id = "trm_recover"
	p := startTerminal(t, m, terminal.Request{TerminalID: id, StartSeq: 1, Spec: spec})
	proctest.Collect(p.PTY())
	select {
	case <-closed:
	case <-time.After(settleTimeout):
		t.Fatal("shutdown waited for an untimed PTY to exit")
	}
	pid := proctest.WaitForPID(t, marker, settleTimeout)
	rec, err := st.Get(t.Context(), id)
	if err != nil || !rec.Released || rec.Ended || rec.Identity == nil || rec.Identity.PID != pid || !proctest.Running(t, pid) {
		t.Fatal("shutdown lost the running process", rec, err)
	}
	if pending, e := st.PendingEvents(t.Context()); e != nil || len(pending) != 0 {
		t.Fatal("fabricated an exit during shutdown", pending, e)
	}
}
