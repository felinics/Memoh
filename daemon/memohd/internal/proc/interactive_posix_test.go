//go:build linux || darwin

package proc_test

import (
	"os"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == proc.LaunchCommand {
		os.Exit(proc.RunLaunch(os.Args[2:]))
	}
	if marker := os.Getenv(holdHelperEnv); marker != "" {
		os.Exit(runHoldHelper(marker))
	}
	if dir := os.Getenv(outputHelperEnv); dir != "" {
		os.Exit(runOutputHelper(dir))
	}
	os.Exit(m.Run())
}

func markerSpec(path string) proc.Spec { return proctest.Shell(`touch "$1"`, path) }

func TestInteractiveProcessHasControllingTerminal(t *testing.T) {
	t.Parallel()

	p, out := startTerminal(t, proc.Size{Rows: 24, Cols: 80})
	typeLine(t, p, `if ( : </dev/tty ) 2>/dev/null; then echo has-ctty-$((40+2)); else echo no-ctty-$((40+2)); fi`)

	answered := out.WaitFor("ctty-42", settleTimeout)
	if !answered || !strings.Contains(out.String(), "has-ctty-42") {
		t.Fatalf("process cannot open its controlling terminal; output:\n%s", out.String())
	}
}

func TestInteractiveTerminalReturnsOutputForInput(t *testing.T) {
	t.Parallel()

	p, out := startTerminal(t, proc.Size{Rows: 24, Cols: 80})
	typeLine(t, p, `echo reply-$((6*7))`)

	if !out.WaitFor("reply-42", settleTimeout) {
		t.Fatalf("no output for the typed command; output:\n%s", out.String())
	}
}

func TestInteractiveTerminalResizeIsVisibleToProcess(t *testing.T) {
	t.Parallel()

	p, out := startTerminal(t, proc.Size{Rows: 24, Cols: 80})
	typeLine(t, p, `echo size=$(stty size)`)
	if !out.WaitFor("size=24 80", settleTimeout) {
		t.Fatalf("process does not see the initial size 24x80; output:\n%s", out.String())
	}

	if err := p.PTY().Resize(proc.Size{Rows: 40, Cols: 120}); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	typeLine(t, p, `echo size=$(stty size)`)
	if !out.WaitFor("size=40 120", settleTimeout) {
		t.Fatalf("process does not see the new size 40x120; output:\n%s", out.String())
	}
}

// startTerminal starts and releases an interactive shell and collects its output.
func startTerminal(t *testing.T, size proc.Size) (*proc.Process, *proctest.Output) {
	t.Helper()
	p := startHeld(t, proctest.InteractiveShell(size))
	if p.PTY() == nil {
		t.Fatal("interactive process has no pseudo-terminal")
	}
	out := proctest.Collect(p.PTY())
	if err := p.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	return p, out
}

func typeLine(t *testing.T, p *proc.Process, line string) {
	t.Helper()
	if _, err := p.PTY().Write([]byte(line + "\n")); err != nil {
		t.Fatalf("write terminal input: %v", err)
	}
}
