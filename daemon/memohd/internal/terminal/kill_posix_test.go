//go:build linux || darwin

package terminal_test

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/terminal"
)

func TestKillTerminatesInteractiveShellAndItsBackgroundChildren(t *testing.T) {
	t.Parallel()

	bgFile := filepath.Join(t.TempDir(), "bg")
	m := newManager(t, openStore(t, statePath(t)), terminal.StartProcess)
	p := startTerminal(t, m, terminal.Request{
		TerminalID: "trm_shell",
		StartSeq:   1,
		Spec:       proctest.InteractiveShell(proc.Size{Rows: 24, Cols: 80}),
	})
	if p.PTY() == nil {
		t.Fatal("interactive terminal has no pseudo-terminal")
	}
	// Drain terminal output so the shell never blocks on a full buffer.
	proctest.Collect(p.PTY())
	line := fmt.Sprintf("sleep 60 & echo $! > '%s.tmp' && mv '%s.tmp' '%s'\n", bgFile, bgFile, bgFile)
	if _, err := p.PTY().Write([]byte(line)); err != nil {
		t.Fatalf("write terminal input: %v", err)
	}
	bgPID := proctest.WaitForPID(t, bgFile, settleTimeout)
	assertKillTerminates(t, m, "trm_shell", p.Identity().PID, bgPID)
}
