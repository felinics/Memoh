//go:build linux || darwin

package execution_test

import (
	"os"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/daemon/internal/execution"
	"github.com/felinics/memoh/v2/daemon/internal/proc"
	"github.com/felinics/memoh/v2/daemon/internal/proc/proctest"
)

func startWritableTerminal(t *testing.T, id string) (*execution.Manager, string) {
	t.Helper()
	dir := t.TempDir()
	m, _ := newTestManager(t, nil)
	startShellTerminal(t, m, id, dir)
	return m, dir
}

func startShellTerminal(t *testing.T, m *execution.Manager, id, dir string) {
	t.Helper()
	res, err := m.Spawn(t.Context(), execution.Request{
		ExecutionID: id,
		StartSeq:    1,
		Dir:         dir,
		Env:         proc.Environment(dir),
		TTY:         true,
		Script:      "exec /bin/sh",
	})
	if err != nil || res.Status != execution.SpawnStarted {
		t.Fatalf("Spawn(%s) = (%+v, %v)", id, res, err)
	}
}

func requireWrite(t *testing.T, m *execution.Manager, id string, writeID uuid.UUID, data string, want execution.WriteStatus) {
	t.Helper()
	got, err := m.Write(t.Context(), id, writeID, []byte(data), false)
	if err != nil || got != want {
		t.Fatalf("Write(%s, %s) = (%v, %v), want (%v, nil)", id, writeID, got, err, want)
	}
}

func TestRepeatedWriteIsAppliedOnceInOrder(t *testing.T) {
	t.Parallel()
	m, dir := startWritableTerminal(t, "exec_write")
	out := filepath.Join(dir, "out")
	first, second := uuid.NewV7(), uuid.NewV7()
	for _, line := range []struct {
		id   uuid.UUID
		text string
	}{{first, "a"}, {first, "a"}, {second, "b"}, {first, "a"}} {
		requireWrite(t, m, "exec_write", line.id, "printf "+line.text+" >> '"+out+"'\n", execution.WriteApplied)
	}
	done := filepath.Join(dir, "done")
	requireWrite(t, m, "exec_write", uuid.NewV7(), "touch '"+done+"'\n", execution.WriteApplied)
	if !proctest.Eventually(settleTimeout, func() bool { return proctest.Exists(done) }) {
		t.Fatal("shell did not run the last line")
	}
	got, err := os.ReadFile(out)
	if err != nil || string(got) != "ab" {
		t.Fatalf("shell received %q (%v), want %q", got, err, "ab")
	}
}

func TestRepeatedWriteAfterEndRemainsApplied(t *testing.T) {
	t.Parallel()
	m, _ := startWritableTerminal(t, "exec_ended")
	applied := uuid.NewV7()
	requireWrite(t, m, "exec_ended", applied, "true\n", execution.WriteApplied)
	if err := m.Kill(t.Context(), "exec_ended", true); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	requireWrite(t, m, "exec_ended", applied, "true\n", execution.WriteApplied)
	requireWrite(t, m, "exec_ended", uuid.NewV7(), "true\n", execution.WriteNotApplied)
}

func TestRefusedWriteStaysRefusedWhenProcessStarts(t *testing.T) {
	t.Parallel()
	const id = "exec_later"
	m, _ := newTestManager(t, nil)
	rejected := uuid.NewV7()
	requireWrite(t, m, id, rejected, "false\n", execution.WriteNotApplied)
	startShellTerminal(t, m, id, t.TempDir())
	requireWrite(t, m, id, rejected, "false\n", execution.WriteNotApplied)
	requireWrite(t, m, id, uuid.NewV7(), "true\n", execution.WriteApplied)
}

func TestRefusedWriteStaysRefusedAfterInputDrains(t *testing.T) {
	for _, tc := range []struct {
		name, id, refused string
		extraWrites       int
		wantFresh         execution.WriteStatus
	}{
		{"room left", "exec_busy", "rejected", 0, execution.WriteApplied},
		{"at capacity", "exec_busy_limit", "x", execution.ExecutionWriteLimit, execution.WriteNotApplied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, dir := startWritableTerminal(t, tc.id)
			ready, drain := filepath.Join(dir, "ready"), filepath.Join(dir, "drain")
			first := uuid.NewV7()
			requireWrite(t, m, tc.id, first, "stty raw -echo; touch '"+ready+"'; until [ -f '"+drain+"' ]; do sleep 0.05; done; exec cat >/dev/null\n", execution.WriteApplied)
			if !proctest.Eventually(settleTimeout, func() bool { return proctest.Exists(ready) }) {
				t.Fatal("process did not stop reading")
			}
			blocked, refused := uuid.NewV7(), uuid.NewV7()
			data := string(make([]byte, 64<<10))
			requireWrite(t, m, tc.id, blocked, data, execution.WriteUnknown)
			requireWrite(t, m, tc.id, refused, tc.refused, execution.WriteNotApplied)
			for range tc.extraWrites {
				requireWrite(t, m, tc.id, uuid.NewV7(), "x", execution.WriteNotApplied)
			}
			requireWrite(t, m, tc.id, first, "x", execution.WriteApplied)
			requireWrite(t, m, tc.id, blocked, data, execution.WriteUnknown)
			if err := os.WriteFile(drain, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if !proctest.Eventually(settleTimeout, func() bool {
				status, err := m.Write(t.Context(), tc.id, blocked, []byte(data), false)
				return err == nil && status == execution.WriteApplied
			}) {
				t.Fatal("original input never finished")
			}
			requireWrite(t, m, tc.id, refused, tc.refused, execution.WriteNotApplied)
			requireWrite(t, m, tc.id, uuid.NewV7(), "fresh", tc.wantFresh)
			if err := m.Kill(t.Context(), tc.id, true); err != nil {
				t.Fatal(err)
			}
			requireWrite(t, m, tc.id, first, "duplicate", execution.WriteApplied)
			requireWrite(t, m, tc.id, blocked, "duplicate", execution.WriteApplied)
			requireWrite(t, m, tc.id, refused, "duplicate", execution.WriteNotApplied)
		})
	}
}
