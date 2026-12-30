//go:build linux || darwin

package execution_test

import (
	"fmt"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/daemon/internal/execution"
	"github.com/felinics/memoh/v2/daemon/internal/proc"
	"github.com/felinics/memoh/v2/daemon/internal/proc/proctest"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
)

func TestKillTerminatesInteractiveShellAndItsBackgroundChildren(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bgFile := filepath.Join(dir, "bg")
	m, events := newTestManager(t, nil)
	script := fmt.Sprintf("sleep 60 & echo $! > '%s.tmp' && mv '%s.tmp' '%s'\nwait\n", bgFile, bgFile, bgFile)
	res, err := m.Spawn(t.Context(), execution.Request{
		ExecutionID: "exec_shell",
		StartSeq:    1,
		Dir:         dir,
		Env:         proc.Environment(dir),
		TTY:         true,
		Script:      script,
	})
	if err != nil || res.Status != execution.SpawnStarted {
		t.Fatalf("Spawn = (%+v, %v)", res, err)
	}
	bgPID := proctest.WaitForPID(t, bgFile, settleTimeout)
	if status, err := m.Write(t.Context(), "exec_shell", uuid.NewV7(), []byte("ignored\n"), false); err != nil || status != execution.WriteApplied {
		t.Fatalf("Write = (%v, %v)", status, err)
	}
	if err := m.Kill(t.Context(), "exec_shell", true); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	ev := events.waitFor(t, "exec_shell")
	if ev.Result.Kind != upstream.ResultKill {
		t.Fatalf("event = %+v, want kill", ev)
	}
	if !proctest.Eventually(settleTimeout, func() bool { return !proctest.Running(t, bgPID) }) {
		t.Fatalf("background child %d survived Kill", bgPID)
	}
}
