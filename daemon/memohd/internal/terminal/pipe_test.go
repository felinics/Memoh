//go:build linux || darwin

package terminal_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/terminal"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

func TestPipeStdinDeliversBytesOnceThenEOF(t *testing.T) {
	t.Parallel()
	const id = "trm_cat"
	ctx := t.Context()
	st := openStore(t, statePath(t))
	m := newManager(t, st, terminal.StartProcess)
	marker := filepath.Join(t.TempDir(), "launches")
	spec := proctest.Shell(`printf x >> "$1"; cat; printf eof >&2`, marker)
	spec.Stdin = true
	req := terminal.Request{TerminalID: id, StartSeq: 1, Spec: spec}
	spawn := func() {
		t.Helper()
		if res, err := m.Spawn(ctx, req); err != nil || res.Status != terminal.SpawnStarted {
			t.Fatalf("spawn: %+v %v", res, err)
		}
	}
	spawn()
	t.Cleanup(func() { _ = m.Kill(context.WithoutCancel(ctx), id, true) })
	first := uuid.NewV7()
	const input = "hello\x00\xff\r\n"
	requireWrite(t, m, id, first, input, terminal.WriteApplied)
	spawn()
	requireWrite(t, m, id, first, input, terminal.WriteApplied)
	if err := m.CloseStdin(ctx, "trm_unknown"); !errors.Is(err, terminal.ErrUnknownTerminal) {
		t.Fatalf("unknown terminal: %v", err)
	}
	requireWrite(t, m, id, uuid.NewV7(), "end", terminal.WriteApplied)
	for range 2 {
		if err := m.CloseStdin(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if !proctest.Eventually(settleTimeout, func() bool { return len(m.Live()) == 0 }) {
		t.Fatal("cat did not receive EOF")
	}
	if err := m.CloseStdin(ctx, id); err != nil {
		t.Fatalf("retry after exit: %v", err)
	}
	events, err := st.PendingEvents(ctx)
	if err != nil || len(events) != 1 || bytes.Contains(events[0].Payload, []byte(`"stdin"`)) {
		t.Fatalf("unexpected final event: %v, %v", events, err)
	}
	requireWrite(t, m, id, first, input, terminal.WriteApplied)
	requireWrite(t, m, id, uuid.NewV7(), "late", terminal.WriteNotApplied)
	for channel, want := range map[upstream.Channel]string{upstream.ChannelStdout: input + "end", upstream.ChannelStderr: "eof"} {
		got, sealed, err := m.ReadOutput(ctx, id, channel, 0, 1024)
		if err != nil || !sealed || !bytes.Equal(got, []byte(want)) {
			t.Fatalf("channel %v: %q sealed=%t %v", channel, got, sealed, err)
		}
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != "x" {
		t.Fatalf("launches: %q, %v", got, err)
	}
}

func TestPipeStdinIsOptionalAndSeparateFromPTY(t *testing.T) {
	t.Parallel()
	m := newManager(t, openStore(t, statePath(t)), terminal.StartProcess)
	p := startTerminal(t, m, terminal.Request{TerminalID: "trm_default", StartSeq: 1, Spec: proctest.Shell(`exec cat`)})
	if !proctest.Eventually(settleTimeout, func() bool { return len(m.Live()) == 0 }) || p.Wait() != nil {
		t.Fatal("default input did not start at EOF")
	}
	if err := m.CloseStdin(t.Context(), "trm_default"); !errors.Is(err, terminal.ErrNoStdin) {
		t.Fatalf("the null device became a writable pipe after exit: %v", err)
	}
	spec := proctest.InteractiveShell(proc.Size{Rows: 24, Cols: 80})
	spec.Stdin = true
	p = startTerminal(t, m, terminal.Request{TerminalID: "trm_pty", StartSeq: 1, Spec: spec})
	out := proctest.Collect(p.PTY())
	if err := m.CloseStdin(t.Context(), "trm_pty"); !errors.Is(err, terminal.ErrNoStdin) {
		t.Fatalf("PTY close: %v", err)
	}
	requireWrite(t, m, "trm_pty", uuid.NewV7(), "echo ok-$((1+2))\n", terminal.WriteApplied)
	if !out.WaitFor("ok-3", settleTimeout) {
		t.Fatal("PTY input was closed")
	}
}

func TestPipeStdinCanBeClosedOrKilledWhileFull(t *testing.T) {
	for _, action := range []string{"close", "kill"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			const id = "trm_blocked"
			m := newManager(t, openStore(t, statePath(t)), terminal.StartProcess)
			spec := proctest.Shell("exec sleep 60")
			spec.Stdin = true
			startTerminal(t, m, terminal.Request{TerminalID: id, StartSeq: 1, Spec: spec})
			write := uuid.NewV7()
			big := string(make([]byte, 1<<20))
			requireWrite(t, m, id, write, big, terminal.WriteUnknown)
			requireWrite(t, m, id, uuid.NewV7(), "later", terminal.WriteNotApplied)
			done := make(chan error, 1)
			go func() {
				if action == "close" {
					done <- m.CloseStdin(t.Context(), id)
				} else {
					done <- m.Kill(t.Context(), id, true)
				}
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("blocked input prevented " + action)
			}
			requireWrite(t, m, id, write, big, terminal.WriteUnknown)
			requireWrite(t, m, id, uuid.NewV7(), "late", terminal.WriteNotApplied)
		})
	}
}

// Once the command has consumed a single byte, a much larger write is
// blocked in the pipe. Neither the process nor the caller needs to wait
// until the ordinary three-second write timeout to close or terminate it.
func TestPipeStdinInterruptsAnActiveWrite(t *testing.T) {
	for _, action := range []string{"close", "kill", "exit", "shutdown"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			const id = "trm_waiting"
			ctx := t.Context()
			m := newManager(t, openStore(t, statePath(t)), terminal.StartProcess)
			dir := t.TempDir()
			marker, gate := filepath.Join(dir, "read"), filepath.Join(dir, "exit")
			spec := proctest.Shell(`dd bs=1 count=1 of=/dev/null 2>/dev/null; touch "$1"; while [ ! -f "$2" ]; do sleep 0.02; done`, marker, gate)
			spec.Stdin = true
			startTerminal(t, m, terminal.Request{TerminalID: id, StartSeq: 1, Spec: spec})
			writeID := uuid.NewV7()
			written := make(chan terminal.WriteStatus, 1)
			go func() {
				status, err := m.Write(ctx, id, writeID, make([]byte, 1<<20))
				if err != nil {
					t.Error(err)
				}
				written <- status
			}()
			if !proctest.Eventually(settleTimeout, func() bool { return proctest.Exists(marker) }) {
				t.Fatal("no input reached the command")
			}
			done := make(chan error, 1)
			go func() {
				switch action {
				case "close":
					done <- m.CloseStdin(ctx, id)
				case "kill":
					done <- m.Kill(ctx, id, true)
				case "exit":
					done <- os.WriteFile(gate, nil, 0o600)
				case "shutdown":
					m.Close(ctx)
					done <- nil
				}
			}()
			timer := time.NewTimer(2 * time.Second)
			defer timer.Stop()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-timer.C:
				t.Fatal("operation blocked on the writer")
			}
			select {
			case status := <-written:
				if status != terminal.WriteUnknown {
					t.Fatalf("partially delivered input: %v", status)
				}
			case <-timer.C:
				t.Fatal("writer still blocked")
			}
			requireWrite(t, m, id, writeID, "do not repeat", terminal.WriteUnknown)
		})
	}
}
