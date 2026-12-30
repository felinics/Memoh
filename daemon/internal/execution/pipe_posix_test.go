//go:build linux || darwin

package execution_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"golang.org/x/sys/unix"

	"github.com/felinics/memoh/v2/daemon/internal/execution"
	"github.com/felinics/memoh/v2/daemon/internal/proc"
	"github.com/felinics/memoh/v2/daemon/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
)

func startPiped(t *testing.T, m *execution.Manager, id, dir, script string) {
	t.Helper()
	res, err := m.Spawn(t.Context(), execution.Request{
		ExecutionID: id, StartSeq: 1, Dir: dir, Env: proc.Environment(dir), Script: script,
	})
	if err != nil || res.Status != execution.SpawnStarted {
		t.Fatalf("Spawn(%s) = (%+v, %v)", id, res, err)
	}
}

// readStreams reads everything retained from offset zero and splits it by source.
func readStreams(t *testing.T, m *execution.Manager, id string) (map[upstream.OutputStream]string, int64) {
	t.Helper()
	streams := make(map[upstream.OutputStream]string)
	var offset int64
	for {
		r, err := m.ReadOutput(id, offset, 4096)
		if err != nil || r.Offset != offset {
			t.Fatalf("ReadOutput(%d) = offset %d, %v", offset, r.Offset, err)
		}
		rest := r.Data
		for _, s := range r.Segments {
			streams[s.Stream] += string(rest[:s.Length])
			rest = rest[s.Length:]
		}
		if len(rest) != 0 {
			t.Fatalf("segments leave %d bytes without a source", len(rest))
		}
		offset += int64(len(r.Data))
		if r.EOF {
			return streams, offset
		}
	}
}

func TestDefaultModeSeparatesStreamsWithoutATerminal(t *testing.T) {
	t.Parallel()
	m, events := newTestManager(t, nil)
	const id = "exec_pipe"
	startPiped(t, m, id, t.TempDir(), `for fd in 0 1 2; do [ -t $fd ] && exit 90; done; printf 'out\n'; printf 'err\n' >&2; exit 5`)
	ev := events.waitFor(t, id)
	if ev.Result.Kind != upstream.ResultExit || ev.Result.ExitCode != 5 || ev.Result.Output == nil || ev.Result.Output.Stdout != 8 || ev.Result.Output.Incomplete {
		t.Fatalf("final event = %+v output=%+v", ev.Result, ev.Result.Output)
	}
	streams, end := readStreams(t, m, id)
	if streams[upstream.StreamStdout] != "out\n" || streams[upstream.StreamStderr] != "err\n" || len(streams) != 2 || end != 8 {
		t.Fatalf("streams = %v ending at %d", streams, end)
	}
}

func TestExplicitTerminalMergesStreams(t *testing.T) {
	t.Parallel()
	m, events := newTestManager(t, nil)
	res, err := m.Spawn(t.Context(), execution.Request{
		ExecutionID: "exec_tty", StartSeq: 1, TTY: true, Env: proc.Environment(""),
		Script: `[ -t 0 ] && [ -t 1 ] && [ -t 2 ] || exit 90; stty -opost; printf out; printf err >&2`,
	})
	if err != nil || res.Status != execution.SpawnStarted {
		t.Fatalf("Spawn = (%+v, %v)", res, err)
	}
	if ev := events.waitFor(t, "exec_tty"); ev.Result.ExitCode != 0 {
		t.Fatalf("final event = %+v", ev.Result)
	}
	if streams, _ := readStreams(t, m, "exec_tty"); streams[upstream.StreamTerminal] != "outerr" || len(streams) != 1 {
		t.Fatalf("streams = %v", streams)
	}
}

func TestClosingInputDeliversEndOfFileOnce(t *testing.T) {
	t.Parallel()
	m, events := newTestManager(t, nil)
	const id = "exec_eof"
	startPiped(t, m, id, t.TempDir(), `wc -c | tr -d ' '`)
	requireWrite(t, m, id, uuid.NewV7(), "abc", execution.WriteApplied)
	last := uuid.NewV7()
	for range 2 {
		status, err := m.Write(t.Context(), id, last, []byte("de"), true)
		if err != nil || status != execution.WriteApplied {
			t.Fatalf("closing write = (%v, %v)", status, err)
		}
	}
	requireWrite(t, m, id, uuid.NewV7(), "late", execution.WriteNotApplied)
	if ev := events.waitFor(t, id); ev.Result.Kind != upstream.ResultExit || ev.Result.ExitCode != 0 {
		t.Fatalf("final event = %+v", ev.Result)
	}
	if streams, _ := readStreams(t, m, id); streams[upstream.StreamStdout] != "5\n" {
		t.Fatalf("streams = %v", streams)
	}
}

func TestTerminalInputCannotBeClosed(t *testing.T) {
	t.Parallel()
	m, dir := startWritableTerminal(t, "exec_tty_close")
	marker := filepath.Join(dir, "ran")
	status, err := m.Write(t.Context(), "exec_tty_close", uuid.NewV7(), []byte("touch '"+marker+"'\n"), true)
	if err != nil || status != execution.WriteNotApplied {
		t.Fatalf("closing write = (%v, %v)", status, err)
	}
	done := filepath.Join(dir, "done")
	requireWrite(t, m, "exec_tty_close", uuid.NewV7(), "touch '"+done+"'\n", execution.WriteApplied)
	if !proctest.Eventually(settleTimeout, func() bool { return proctest.Exists(done) }) {
		t.Fatal("terminal stopped accepting input")
	}
	if proctest.Exists(marker) {
		t.Fatal("refused write delivered its data")
	}
}

func TestPipedInputIsInteractiveAndRefusedWithoutAReader(t *testing.T) {
	t.Parallel()
	m, events := newTestManager(t, nil)
	const id = "exec_reply"
	dir := t.TempDir()
	closed, release := filepath.Join(dir, "closed"), filepath.Join(dir, "release")
	startPiped(t, m, id, dir, `read -r a; echo "got:$a"; exec 0<&-; : > closed; until [ -f release ]; do sleep 0.05; done`)
	requireWrite(t, m, id, uuid.NewV7(), "Ada\n", execution.WriteApplied)
	if !proctest.Eventually(settleTimeout, func() bool { return proctest.Exists(closed) }) {
		t.Fatal("command never closed its input")
	}
	requireWrite(t, m, id, uuid.NewV7(), "lost", execution.WriteNotApplied)
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	events.waitFor(t, id)
	if streams, _ := readStreams(t, m, id); streams[upstream.StreamStdout] != "got:Ada\n" {
		t.Fatalf("streams = %v", streams)
	}
}

// A command that fills both pipes must finish although nothing reads its output.
func TestBothStreamsDrainWithoutAReader(t *testing.T) {
	t.Parallel()
	m, events := newTestManager(t, nil)
	const id = "exec_flood"
	startPiped(t, m, id, t.TempDir(), `dd if=/dev/zero bs=65536 count=6 2>/dev/null & dd if=/dev/zero bs=65536 count=5 >&2 2>/dev/null; wait`)
	if ev := events.waitFor(t, id); ev.Result.ExitCode != 0 || ev.Result.Output.Stdout != 11*65536 || ev.Result.Output.Incomplete {
		t.Fatalf("final event = %+v output=%+v", ev.Result, ev.Result.Output)
	}
	streams, _ := readStreams(t, m, id)
	if len(streams[upstream.StreamStdout]) != 6*65536 || len(streams[upstream.StreamStderr]) != 5*65536 {
		t.Fatalf("stdout=%d stderr=%d bytes", len(streams[upstream.StreamStdout]), len(streams[upstream.StreamStderr]))
	}
}

func TestPipedDescendantsCannotHoldOutputOpen(t *testing.T) {
	t.Parallel()
	m, events := newTestManager(t, nil)
	const id = "exec_background"
	startPiped(t, m, id, t.TempDir(), `sleep 60 & printf done`)
	ev := events.waitFor(t, id)
	if ev.Result.Kind != upstream.ResultExit || ev.Result.Output.Incomplete {
		t.Fatalf("final event = %+v output=%+v", ev.Result, ev.Result.Output)
	}
	if streams, _ := readStreams(t, m, id); !strings.HasPrefix(streams[upstream.StreamStdout], "done") {
		t.Fatalf("streams = %v", streams)
	}
}

// Go puts its own pipe ends in non-blocking mode. The command must not inherit
// that mode, because ordinary programs treat EAGAIN as a failed read or write.
func TestPipedDescriptorsAreBlocking(t *testing.T) {
	t.Parallel()
	var flags [2]int
	m, events := newTestManager(t, func(ctx context.Context, spec proc.Spec) (execution.Process, error) {
		p, err := execution.StartProcess(ctx, spec)
		if err != nil {
			return nil, err
		}
		for i, f := range []*os.File{spec.Stdout, spec.Stderr} {
			raw, rawErr := f.SyscallConn()
			if rawErr != nil {
				return nil, rawErr
			}
			_ = raw.Control(func(fd uintptr) { flags[i], _ = unix.FcntlInt(fd, unix.F_GETFL, 0) })
		}
		return p, nil
	})
	startPiped(t, m, "exec_blocking", t.TempDir(), "true")
	events.waitFor(t, "exec_blocking")
	for i, f := range flags {
		if f&unix.O_NONBLOCK != 0 {
			t.Errorf("output descriptor %d is non-blocking", i+1)
		}
	}
}
