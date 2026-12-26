//go:build linux || darwin

package terminal_test

import (
	"os"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/terminal"
)

func TestRepeatedWriteIsAppliedOnceInOrder(t *testing.T) {
	t.Parallel()

	m, dir := startWritableShell(t, "trm_write")
	out := filepath.Join(dir, "out")
	first, second := uuid.NewV7(), uuid.NewV7()
	lines := []struct {
		id   uuid.UUID
		text string
	}{{first, "a"}, {first, "a"}, {second, "b"}, {first, "a"}}
	for _, line := range lines {
		requireWrite(t, m, "trm_write", line.id, "printf "+line.text+" >> '"+out+"'\n", terminal.WriteApplied)
	}
	done := filepath.Join(dir, "done")
	requireWrite(t, m, "trm_write", uuid.NewV7(), "touch '"+done+"'\n", terminal.WriteApplied)
	if !proctest.Eventually(settleTimeout, func() bool { return proctest.Exists(done) }) {
		t.Fatal("the shell did not run the last line")
	}
	got, err := os.ReadFile(out)
	if err != nil || string(got) != "ab" {
		t.Fatalf("the shell received %q (%v), want %q", got, err, "ab")
	}
}

// The first attempt was applied although its reply was lost, so a repeated
// one must not report that the input was not applied.
func TestRepeatedWriteAfterTheProcessEndedIsStillReportedAsApplied(t *testing.T) {
	t.Parallel()

	m, _ := startWritableShell(t, "trm_ended")
	applied := uuid.NewV7()
	requireWrite(t, m, "trm_ended", applied, "true\n", terminal.WriteApplied)
	if err := m.Kill(t.Context(), "trm_ended", true); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	requireWrite(t, m, "trm_ended", applied, "true\n", terminal.WriteApplied)
	requireWrite(t, m, "trm_ended", uuid.NewV7(), "true\n", terminal.WriteNotApplied)
}

func TestRefusedWriteStaysRefusedWhenTheProcessStarts(t *testing.T) {
	t.Parallel()
	const id = "trm_later"
	m := newManager(t, openStore(t, statePath(t)), terminal.StartProcess)
	rejected := uuid.NewV7()
	requireWrite(t, m, id, rejected, "false\n", terminal.WriteNotApplied)
	p := startTerminal(t, m, terminal.Request{TerminalID: id, StartSeq: 1, Spec: proctest.InteractiveShell(proc.Size{Rows: 24, Cols: 80})})
	proctest.Collect(p.PTY())
	requireWrite(t, m, id, rejected, "false\n", terminal.WriteNotApplied)
	requireWrite(t, m, id, uuid.NewV7(), "true\n", terminal.WriteApplied)
}

func TestRefusedWriteStaysRefusedAfterTheInputDrains(t *testing.T) {
	t.Parallel()
	const id = "trm_busy"
	m, dir := startWritableShell(t, id)
	ready, drain := filepath.Join(dir, "ready"), filepath.Join(dir, "drain")
	requireWrite(t, m, id, uuid.NewV7(), "stty raw -echo; touch '"+ready+"'; until [ -f '"+drain+"' ]; do sleep 0.05; done; exec cat >/dev/null\n", terminal.WriteApplied)
	if !proctest.Eventually(settleTimeout, func() bool { return proctest.Exists(ready) }) {
		t.Fatal("process did not stop reading")
	}
	blocked, rejected := uuid.NewV7(), uuid.NewV7()
	data := make([]byte, 64<<10)
	requireWrite(t, m, id, blocked, string(data), terminal.WriteUnknown)
	requireWrite(t, m, id, rejected, "rejected", terminal.WriteNotApplied)
	if err := os.WriteFile(drain, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !proctest.Eventually(settleTimeout, func() bool {
		status, err := m.Write(t.Context(), id, blocked, data)
		return err == nil && status == terminal.WriteApplied
	}) {
		t.Fatal("blocked write did not finish")
	}
	requireWrite(t, m, id, rejected, "rejected", terminal.WriteNotApplied)
	requireWrite(t, m, id, uuid.NewV7(), "fresh", terminal.WriteApplied)
}

func TestWriteWithoutAnInputIsNotApplied(t *testing.T) {
	t.Parallel()

	m := newManager(t, openStore(t, statePath(t)), terminal.StartProcess)
	startTerminal(t, m, terminal.Request{TerminalID: "trm_command", StartSeq: 1, Spec: proctest.Shell("exec sleep 60")})
	requireWrite(t, m, "trm_command", uuid.NewV7(), "x", terminal.WriteNotApplied)
	requireWrite(t, m, "trm_unknown", uuid.NewV7(), "x", terminal.WriteNotApplied)
}

// A process that does not read its input must not block a kill.
func TestWriteToAProcessThatDoesNotReadEndsAsUnknown(t *testing.T) {
	t.Parallel()

	m, dir := startWritableShell(t, "trm_stuck")
	ready := filepath.Join(dir, "ready")
	requireWrite(t, m, "trm_stuck", uuid.NewV7(), "stty raw -echo; touch '"+ready+"'; exec sleep 60\n", terminal.WriteApplied)
	if !proctest.Eventually(settleTimeout, func() bool { return proctest.Exists(ready) }) {
		t.Fatal("the shell did not start the command")
	}
	stuck := uuid.NewV7()
	big := string(make([]byte, 1<<20))
	requireWrite(t, m, "trm_stuck", stuck, big, terminal.WriteUnknown)
	requireWrite(t, m, "trm_stuck", stuck, big, terminal.WriteUnknown)
	requireWrite(t, m, "trm_stuck", uuid.NewV7(), "x", terminal.WriteNotApplied)
	if err := m.Kill(t.Context(), "trm_stuck", true); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	requireWrite(t, m, "trm_stuck", stuck, big, terminal.WriteUnknown)
}

func startWritableShell(t *testing.T, terminalID string) (*terminal.Manager, string) {
	t.Helper()
	m := newManager(t, openStore(t, statePath(t)), terminal.StartProcess)
	p := startTerminal(t, m, terminal.Request{
		TerminalID: terminalID, StartSeq: 1, Spec: proctest.InteractiveShell(proc.Size{Rows: 24, Cols: 80}),
	})
	proctest.Collect(p.PTY())
	return m, t.TempDir()
}

func requireWrite(t *testing.T, m *terminal.Manager, terminalID string, writeID uuid.UUID, data string, want terminal.WriteStatus) {
	t.Helper()
	got, err := m.Write(t.Context(), terminalID, writeID, []byte(data))
	if err != nil || got != want {
		t.Fatalf("Write = (%v, %v), want %v", got, err, want)
	}
}
