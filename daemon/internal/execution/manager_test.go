//go:build linux || darwin

package execution_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/daemon/internal/execution"
	"github.com/felinics/memoh/v2/daemon/internal/proc"
	"github.com/felinics/memoh/v2/daemon/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
)

const (
	settleTimeout = 10 * time.Second
	quietWindow   = 200 * time.Millisecond
)

type observedProcess struct {
	execution.Process
	beforeRelease func()
}

type eventCollector struct {
	mu     sync.Mutex
	events []upstream.Event
	notify chan struct{}
}

type killSpyProcess struct {
	execution.Process
	onKill func()
}

func (p *observedProcess) Release() error {
	if p.beforeRelease != nil {
		p.beforeRelease()
	}
	return p.Process.Release()
}

func newEventCollector() *eventCollector {
	return &eventCollector{notify: make(chan struct{}, 1)}
}

func (c *eventCollector) record(ev upstream.Event) {
	c.mu.Lock()
	c.events = append(c.events, ev)
	c.mu.Unlock()
	select {
	case c.notify <- struct{}{}:
	default:
	}
}

func (c *eventCollector) waitFor(t *testing.T, id string) upstream.Event {
	t.Helper()
	deadline := time.NewTimer(settleTimeout)
	defer deadline.Stop()
	for {
		c.mu.Lock()
		for _, ev := range c.events {
			if ev.ExecutionID == id {
				c.mu.Unlock()
				return ev
			}
		}
		c.mu.Unlock()
		select {
		case <-c.notify:
		case <-deadline.C:
			t.Fatalf("no final event for %s within %s", id, settleTimeout)
		}
	}
}

func (c *eventCollector) count(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, ev := range c.events {
		if ev.ExecutionID == id {
			n++
		}
	}
	return n
}

func newTestManager(t *testing.T, start execution.StartFunc) (*execution.Manager, *eventCollector) {
	t.Helper()
	m := execution.NewManager(start)
	ev := newEventCollector()
	m.SetObserver(execution.Observer{FinalEvent: ev.record})
	t.Cleanup(func() { m.Close(t.Context()) })
	return m, ev
}

func readAllOutput(t *testing.T, m *execution.Manager, id string) string {
	t.Helper()
	var out strings.Builder
	var offset int64
	for {
		r, err := m.ReadOutput(id, offset, 4096)
		if err != nil {
			t.Fatalf("ReadOutput(%s, %d): %v", id, offset, err)
		}
		if r.Offset > offset {
			offset = r.Offset
		}
		out.Write(r.Data)
		offset += int64(len(r.Data))
		if r.EOF {
			return out.String()
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestMain(m *testing.M) {
	proctest.Main(m)
}

func TestSpawnReadWriteExitAndSingleFinalEvent(t *testing.T) {
	t.Parallel()
	m, events := newTestManager(t, nil)
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	req := execution.Request{
		ExecutionID: "exec_pty_io",
		StartSeq:    1,
		Dir:         dir,
		Env:         proc.Environment(dir),
		TTY:         true,
		Script:      `echo x >> "` + marker + `"; stty -echo; printf 'ready\n'; read -r name; printf 'hi:%s' "$name"; exit 7`,
	}
	res, err := m.Spawn(t.Context(), req)
	if err != nil || res.Status != execution.SpawnStarted {
		t.Fatalf("Spawn = (%+v, %v)", res, err)
	}
	// Duplicate spawn within the same boot must not re-run the script.
	dup, err := m.Spawn(t.Context(), req)
	if err != nil || dup.Status != execution.SpawnStarted {
		t.Fatalf("duplicate Spawn = (%+v, %v)", dup, err)
	}
	if !proctest.Eventually(settleTimeout, func() bool {
		r, readErr := m.ReadOutput(req.ExecutionID, 0, 64)
		return readErr == nil && strings.Contains(string(r.Data), "ready")
	}) {
		t.Fatal("script did not disable echo before input")
	}
	status, err := m.Write(t.Context(), req.ExecutionID, uuid.NewV7(), []byte("Ada\n"), false)
	if err != nil || status != execution.WriteApplied {
		t.Fatalf("Write = (%v, %v)", status, err)
	}
	ev := events.waitFor(t, req.ExecutionID)
	if ev.Result.Kind != upstream.ResultExit || ev.Result.ExitCode != 7 || ev.Result.Output == nil || ev.Result.Output.Stdout != 13 || ev.Result.Output.Incomplete {
		t.Fatalf("unexpected FinalEvent: %+v output=%+v", ev, ev.Result.Output)
	}
	if got := readAllOutput(t, m, req.ExecutionID); !strings.Contains(got, "ready") || !strings.Contains(got, "hi:Ada") {
		t.Fatalf("output = %q, want ready and hi:Ada", got)
	}
	// Kill after exit must not emit a second FinalEvent.
	if killErr := m.Kill(t.Context(), req.ExecutionID, true); killErr != nil {
		t.Fatalf("Kill after exit: %v", killErr)
	}
	if events.count(req.ExecutionID) != 1 {
		t.Fatalf("expected 1 FinalEvent, got %d", events.count(req.ExecutionID))
	}
	ran, err := os.ReadFile(marker)
	if err != nil || string(ran) != "x\n" {
		t.Fatalf("script ran more than once: %q %v", ran, err)
	}
}

func TestKillUnstartedEmitsCanceledOnceOnlyForCurrentBoot(t *testing.T) {
	t.Parallel()
	m, events := newTestManager(t, nil)
	if err := m.Kill(t.Context(), "exec_other_boot", false); err != nil {
		t.Fatal(err)
	}
	if events.count("exec_other_boot") != 0 {
		t.Fatal("unbound kill emitted a canceled event")
	}
	if err := m.Kill(t.Context(), "exec_cancel", true); err != nil {
		t.Fatal(err)
	}
	ev := events.waitFor(t, "exec_cancel")
	if ev.Result.Kind != upstream.ResultCanceled || ev.Result.Output != nil {
		t.Fatalf("unexpected canceled event: %+v", ev)
	}
	if err := m.Kill(t.Context(), "exec_cancel", true); err != nil {
		t.Fatal(err)
	}
	if events.count("exec_cancel") != 1 {
		t.Fatal("repeated kill emitted a second canceled event")
	}
	res, err := m.Spawn(t.Context(), execution.Request{ExecutionID: "exec_cancel", StartSeq: 1, TTY: true, Script: "exit 0"})
	if err != nil || res.Status != execution.SpawnFinal {
		t.Fatalf("spawn after kill = (%+v, %v), want SpawnFinal", res, err)
	}
}

func TestStartFailureFencesExecutionAndEmitsOnce(t *testing.T) {
	t.Parallel()
	m, events := newTestManager(t, nil)
	req := execution.Request{
		ExecutionID:      "exec_bad_dir",
		StartSeq:         1,
		InvalidDirectory: true,
		TTY:              true,
		Script:           "exit 0",
	}
	res, err := m.Spawn(t.Context(), req)
	if err != nil || res.Status != execution.SpawnStartFailed || res.StartFailure == nil || res.StartFailure.Reason != upstream.FailureWorkDirNotFound {
		t.Fatalf("Spawn = (%+v, %v)", res, err)
	}
	ev := events.waitFor(t, req.ExecutionID)
	if ev.Result.Kind != upstream.ResultStartFailed || ev.Result.Output != nil {
		t.Fatalf("unexpected FinalEvent: %+v", ev)
	}
	dup, err := m.Spawn(t.Context(), req)
	if err != nil || dup.Status != execution.SpawnStartFailed || events.count(req.ExecutionID) != 1 {
		t.Fatalf("duplicate start failure = (%+v, %v) count=%d", dup, err, events.count(req.ExecutionID))
	}
}

func TestSpawnReservesLastSlotUntilStartFails(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	release := make(chan struct{})
	var starts atomic.Int32
	m, _ := newTestManager(t, func(ctx context.Context, _ proc.Spec) (execution.Process, error) {
		if starts.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return nil, errors.New("start rejected")
	})
	ids := make([]string, execution.MaxLiveExecutions-1)
	for i := range ids {
		ids[i] = fmt.Sprintf("exec_existing_%03d", i)
	}
	execution.SeedRunningForCap(m, ids)
	defer execution.ClearSeeded(m, ids)
	ctx, cancel := context.WithTimeout(t.Context(), settleTimeout)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := m.Spawn(ctx, execution.Request{ExecutionID: "exec_last", StartSeq: 1, TTY: true, Script: "exit 0"})
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("first spawn never reached start: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	req := execution.Request{ExecutionID: "exec_extra", StartSeq: 1, TTY: true, Script: "exit 0"}
	_, overflow := m.Spawn(ctx, req)
	close(release)
	if err := <-done; err != nil || overflow == nil || starts.Load() != 1 {
		t.Fatalf("first=%v overflow=%v starts=%d", err, overflow, starts.Load())
	}
	if result, err := m.Spawn(ctx, req); err != nil || result.Status != execution.SpawnStartFailed || starts.Load() != 2 {
		t.Fatalf("failed start did not release the last slot: %+v, %v", result, err)
	}
}

func TestLiveCapAndFinishedRetentionEviction(t *testing.T) {
	t.Parallel()
	m, _ := newTestManager(t, nil)
	var mu sync.Mutex
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	execution.SetNow(m, func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	})

	// Enforce 512 concurrent live cap without truncating live_execution_ids.
	dummy := make([]string, execution.MaxLiveExecutions)
	for i := range dummy {
		dummy[i] = fmt.Sprintf("exec_cap_%03d", i)
	}
	execution.SeedRunningForCap(m, dummy)
	if _, err := m.Spawn(t.Context(), execution.Request{ExecutionID: "exec_cap_overflow", StartSeq: 1, TTY: true, Script: "exit 0"}); err == nil {
		t.Fatal("accepted 513th concurrent live execution")
	}
	execution.ClearSeeded(m, dummy)

	// Exact MaxFinishedOutputBytes decimal byte cap evicts oldest finished entries first.
	const chunkSize = 1_000_000
	capEntries := int(execution.MaxFinishedOutputBytes / chunkSize)
	for i := range capEntries + 1 {
		id := fmt.Sprintf("exec_bytes_%02d", i)
		execution.AppendFinishedForTest(m, id, chunkSize, now.Add(time.Duration(i)*time.Second))
	}
	count, total := execution.FinishedStats(m)
	if count != capEntries || total != execution.MaxFinishedOutputBytes {
		t.Fatalf("after byte cap: count=%d total=%d, want %d and %d", count, total, capEntries, execution.MaxFinishedOutputBytes)
	}
	if _, err := m.ReadOutput("exec_bytes_00", 0, 1); !errors.Is(err, execution.ErrUnknownExecution) {
		t.Fatalf("oldest entry not evicted: %v", err)
	}
	if _, err := m.ReadOutput("exec_bytes_01", 0, 1); err != nil {
		t.Fatalf("second entry unexpectedly evicted: %v", err)
	}

	// 1024 finished entry count cap evicts oldest entries first.
	for i := range execution.MaxFinishedExecutions + 10 {
		execution.AppendFinishedForTest(m, fmt.Sprintf("exec_cnt_%04d", i), 0, now.Add(20*time.Second+time.Duration(i)*time.Millisecond))
	}
	count, _ = execution.FinishedStats(m)
	if count != execution.MaxFinishedExecutions {
		t.Fatalf("count = %d, want %d", count, execution.MaxFinishedExecutions)
	}
	if _, err := m.ReadOutput("exec_cnt_0000", 0, 1); !errors.Is(err, execution.ErrUnknownExecution) {
		t.Fatalf("oldest count-capped entry survived: %v", err)
	}

	// FinishedRetention TTL expires finished outputs measured from PTY drain completion.
	mu.Lock()
	now = now.Add(20*time.Second + time.Duration(execution.MaxFinishedExecutions+10)*time.Millisecond + execution.FinishedRetention)
	mu.Unlock()
	if _, err := m.ReadOutput(fmt.Sprintf("exec_cnt_%04d", execution.MaxFinishedExecutions+9), 0, 1); !errors.Is(err, execution.ErrUnknownExecution) {
		t.Fatalf("expired entry remained readable: %v", err)
	}
	count, total = execution.FinishedStats(m)
	if count != 0 || total != 0 {
		t.Fatalf("expired stats = (%d, %d), want (0, 0)", count, total)
	}
}

func TestTimeoutAndDrainLifecycle(t *testing.T) {
	t.Parallel()
	m, events := newTestManager(t, nil)
	dir := t.TempDir()
	res, err := m.Spawn(t.Context(), execution.Request{
		ExecutionID: "exec_timeout",
		StartSeq:    1,
		Dir:         dir,
		Env:         proc.Environment(dir),
		TTY:         true,
		Script:      "exec sleep 60",
		Timeout:     250 * time.Millisecond,
	})
	if err != nil || res.Status != execution.SpawnStarted {
		t.Fatalf("Spawn = (%+v, %v)", res, err)
	}
	ev := events.waitFor(t, "exec_timeout")
	if ev.Result.Kind != upstream.ResultTimeout {
		t.Fatalf("timeout event = %+v", ev)
	}

	// Drain waits for running commands without signaling them while alive.
	var killedWhileLive atomic.Bool
	d, dEvents := newTestManager(t, func(ctx context.Context, spec proc.Spec) (execution.Process, error) {
		p, startErr := execution.StartProcess(ctx, spec)
		if startErr != nil {
			return nil, startErr
		}
		return &killSpyProcess{Process: p, onKill: func() {
			select {
			case <-p.Done():
			default:
				killedWhileLive.Store(true)
			}
		}}, nil
	})
	if _, err := d.Spawn(t.Context(), execution.Request{
		ExecutionID: "exec_drain",
		StartSeq:    1,
		Dir:         dir,
		Env:         proc.Environment(dir),
		TTY:         true,
		Script:      "sleep 0.2; printf ok",
	}); err != nil {
		t.Fatal(err)
	}
	drainCtx, cancel := context.WithTimeout(t.Context(), settleTimeout)
	defer cancel()
	if err := d.Drain(drainCtx); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if killedWhileLive.Load() {
		t.Fatal("Drain killed a running process")
	}
	if got := dEvents.waitFor(t, "exec_drain"); got.Result.Kind != upstream.ResultExit {
		t.Fatalf("drain event = %+v", got)
	}
}

func (k *killSpyProcess) KillGroup() error {
	k.onKill()
	if group, ok := k.Process.(interface{ KillGroup() error }); ok {
		return group.KillGroup()
	}
	return k.Process.Kill()
}

func (k *killSpyProcess) Kill() error {
	k.onKill()
	return k.Process.Kill()
}
