//go:build linux || darwin || windows

package proc_test

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
)

const (
	// holdHelperEnv makes the test binary act as a daemon that creates a held
	// process, prints its PID, and then waits to be killed.
	holdHelperEnv = "MEMOHD_PROC_TEST_HOLD_MARKER"
	// holdWindow is how long a held process is watched for side effects.
	holdWindow = 500 * time.Millisecond
	// settleTimeout bounds waits for something that is expected to happen.
	settleTimeout = 10 * time.Second
)

// runHoldHelper creates a held process whose command would create marker,
// prints the process PID, and sleeps without releasing it.
func runHoldHelper(marker string) int {
	p, err := proc.Start(context.Background(), markerSpec(marker))
	if err != nil {
		fmt.Fprintf(os.Stderr, "start held process: %v\n", err)
		return 1
	}
	if _, err := fmt.Fprintln(os.Stdout, p.Identity().PID); err != nil {
		return 1
	}
	time.Sleep(time.Minute)
	return 0
}

func TestHeldProcessDoesNotRunCommandBeforeRelease(t *testing.T) {
	t.Parallel()

	marker := filepath.Join(t.TempDir(), "ran")
	p := startHeld(t, markerSpec(marker))

	if !proctest.Running(t, p.Identity().PID) {
		t.Fatalf("held process %d is not running", p.Identity().PID)
	}
	if proctest.Eventually(holdWindow, func() bool { return proctest.Exists(marker) }) {
		t.Fatal("command created its marker file before the process was released")
	}

	if err := p.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if !proctest.Eventually(settleTimeout, func() bool { return proctest.Exists(marker) }) {
		t.Fatalf("command did not create its marker file within %s of release", settleTimeout)
	}
}

func TestCommandNeverRunsWhenDaemonDiesBeforeRelease(t *testing.T) {
	t.Parallel()

	marker := filepath.Join(t.TempDir(), "ran")
	daemon := exec.CommandContext(t.Context(), os.Args[0]) //nolint:gosec // G204: re-executes this test binary as a helper daemon.
	daemon.Env = append(os.Environ(), holdHelperEnv+"="+marker)
	daemon.Stderr = os.Stderr
	stdout, err := daemon.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if startErr := daemon.Start(); startErr != nil {
		t.Fatalf("start helper daemon: %v", startErr)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		_ = daemon.Wait()
		t.Fatalf("helper daemon exited before reporting a held process: %v", err)
	}
	heldPID, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("helper daemon printed %q, want a PID", line)
	}

	if killErr := daemon.Process.Kill(); killErr != nil {
		t.Fatalf("kill helper daemon: %v", killErr)
	}
	_ = daemon.Wait()

	if !proctest.Eventually(settleTimeout, func() bool { return !proctest.Running(t, heldPID) }) {
		t.Fatalf("held process %d still running %s after its daemon was killed", heldPID, settleTimeout)
	}
	if proctest.Exists(marker) {
		t.Fatal("command ran although its daemon was killed before release")
	}
}

func TestCommandLookupUsesItsOwnDirectoryAndPath(t *testing.T) {
	t.Parallel()
	executable, err := filepath.Abs(proctest.Success().Args[0])
	if err != nil {
		t.Fatal(err)
	}
	dir, program := filepath.Split(executable)
	for _, tc := range []struct {
		name, arg, cwd, path string
	}{
		{"relative executable", "." + string(filepath.Separator) + program, dir, ""},
		{"overridden search path", program, t.TempDir(), dir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec := proctest.Success()
			spec.Args[0], spec.Dir, spec.Overrides = tc.arg, tc.cwd, []string{"PATH=" + tc.path}
			p := startHeld(t, spec)
			if err := p.Release(); err != nil {
				t.Fatal(err)
			}
			if !proctest.ExitsWithin(p, settleTimeout) || p.Wait() != nil || p.ExitStatus().Code != 0 {
				t.Fatalf("command did not exit successfully: %+v", p.ExitStatus())
			}
		})
	}
	t.Run("no implicit working directory", func(t *testing.T) {
		t.Parallel()
		spec := proctest.Success()
		spec.Args[0], spec.Dir, spec.Overrides = program, dir, []string{"PATH="}
		p, err := proc.Start(t.Context(), spec)
		if p != nil {
			t.Cleanup(func() { _ = p.Kill() })
			err = p.Release()
		}
		proctest.RequireStartError(t, err, proc.ReasonProgramNotFound)
	})
}

func TestStartReportsMissingWorkingDirectory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	spec := markerSpec(marker)
	spec.Dir = filepath.Join(dir, "missing")

	p, err := proc.Start(t.Context(), spec)
	if p != nil {
		_ = p.Kill()
		_ = p.Wait()
		t.Fatalf("Start created a process for a missing working directory (error %v)", err)
	}
	proctest.RequireStartError(t, err, proc.ReasonWorkDirNotFound)
	if proctest.Exists(marker) {
		t.Fatal("command ran although its working directory is missing")
	}
}

// startHeld creates a held process and kills it when the test ends.
func startHeld(t *testing.T, spec proc.Spec) *proc.Process {
	t.Helper()
	p, err := proc.Start(t.Context(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		_ = p.Kill()
		_ = p.Wait()
	})
	return p
}
