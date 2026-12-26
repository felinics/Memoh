//go:build linux || darwin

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
	"syscall"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
)

// outputHelperEnv makes the test binary act as a daemon that starts a
// released command writing to the output files in the given directory,
// prints the command PID, and then waits to be killed.
const outputHelperEnv = "MEMOHD_PROC_TEST_OUTPUT_DIR"

// runOutputHelper starts a command that writes "before" to its stdout, waits
// for the file "gate" in dir, and then writes "after" to its stdout and
// "err" to its stderr.
func runOutputHelper(dir string) int {
	stdout, stderr, err := createOutputFiles(dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "create output files: %v\n", err)
		return 1
	}
	spec := proctest.Shell(`printf before; while [ ! -e "$1" ]; do sleep 0.02; done; printf after; printf err >&2`,
		filepath.Join(dir, "gate"))
	spec.Stdout, spec.Stderr = stdout, stderr
	p, err := proc.Start(context.Background(), spec)
	if err != nil {
		fmt.Fprintf(os.Stderr, "start command: %v\n", err)
		return 1
	}
	_ = stdout.Close()
	_ = stderr.Close()
	if err := p.Release(); err != nil {
		fmt.Fprintf(os.Stderr, "release command: %v\n", err)
		return 1
	}
	if _, err := fmt.Fprintln(os.Stdout, p.Identity().PID); err != nil {
		return 1
	}
	time.Sleep(time.Minute)
	return 0
}

func TestCommandWritesOutputDirectlyToFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stdout, stderr, err := createOutputFiles(dir)
	if err != nil {
		t.Fatalf("create output files: %v", err)
	}
	spec := proctest.Shell(`printf out; printf err >&2`)
	spec.Stdout, spec.Stderr = stdout, stderr
	p := startHeld(t, spec)
	// The command holds its own descriptors; the daemon's copies may close.
	_ = stdout.Close()
	_ = stderr.Close()
	if err := p.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := p.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}

	requireFile(t, filepath.Join(dir, "stdout"), "out")
	requireFile(t, filepath.Join(dir, "stderr"), "err")
}

// The command writes its output files itself, so output written after the
// daemon has died is still in the files.
func TestCommandKeepsWritingOutputAfterDaemonDies(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	daemon := exec.CommandContext(t.Context(), os.Args[0]) //nolint:gosec // G204: re-executes this test binary as a helper daemon.
	daemon.Env = append(os.Environ(), outputHelperEnv+"="+dir)
	daemon.Stderr = os.Stderr
	out, err := daemon.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if startErr := daemon.Start(); startErr != nil {
		t.Fatalf("start helper daemon: %v", startErr)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		_ = daemon.Wait()
		t.Fatalf("helper daemon exited before reporting its command: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("helper daemon printed %q, want a PID", line)
	}
	// The command leads its own session and process group.
	t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })

	if killErr := daemon.Process.Kill(); killErr != nil {
		t.Fatalf("kill helper daemon: %v", killErr)
	}
	_ = daemon.Wait()
	if err := os.WriteFile(filepath.Join(dir, "gate"), nil, 0o600); err != nil {
		t.Fatalf("open gate: %v", err)
	}
	if !proctest.Eventually(settleTimeout, func() bool { return !proctest.Running(t, pid) }) {
		t.Fatalf("command %d did not finish after its daemon died", pid)
	}

	requireFile(t, filepath.Join(dir, "stdout"), "beforeafter")
	requireFile(t, filepath.Join(dir, "stderr"), "err")
}

func TestExitStatusReportsExitCodeAndSignal(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		script string
		want   proc.ExitStatus
	}{
		{name: "success", script: "exit 0", want: proc.ExitStatus{Code: 0}},
		{name: "exit code", script: "exit 3", want: proc.ExitStatus{Code: 3}},
		{name: "signal", script: "kill -TERM $$", want: proc.ExitStatus{Code: 143, Signal: "SIGTERM"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			p := startHeld(t, proctest.Shell(tc.script))
			if err := p.Release(); err != nil {
				t.Fatalf("Release: %v", err)
			}
			_ = p.Wait()
			if got := p.ExitStatus(); got != tc.want {
				t.Fatalf("ExitStatus = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// A command that exits can leave background processes in its session that
// still write its output. Terminate ends them even though no live process
// has the recorded identity any more.
func TestTerminateEndsProcessesLeftInSessionOfExitedCommand(t *testing.T) {
	t.Parallel()

	bgFile := filepath.Join(t.TempDir(), "bg")
	p := startHeld(t, proctest.Shell(`sleep 60 & echo $! > "$1.tmp" && mv "$1.tmp" "$1"`, bgFile))
	id := p.Identity()
	if err := p.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	_ = p.Wait()
	bgPID := proctest.WaitForPID(t, bgFile, settleTimeout)
	t.Cleanup(func() { _ = syscall.Kill(bgPID, syscall.SIGKILL) })
	if !proctest.Running(t, bgPID) {
		t.Fatalf("background process %d exited with the command", bgPID)
	}

	matched, err := proc.Terminate(id)
	if err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if matched {
		t.Fatal("Terminate reported a live process with the identity of an exited command")
	}
	if !proctest.Eventually(settleTimeout, func() bool { return !proctest.Running(t, bgPID) }) {
		t.Fatalf("background process %d still running after Terminate", bgPID)
	}
}

func createOutputFiles(dir string) (*os.File, *os.File, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = root.Close() }()
	stdout, err := root.Create("stdout")
	if err != nil {
		return nil, nil, err
	}
	stderr, err := root.Create("stderr")
	if err != nil {
		_ = stdout.Close()
		return nil, nil, err
	}
	return stdout, stderr, nil
}

func requireFile(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(data) != want {
		t.Fatalf("%s = %q, want %q", filepath.Base(path), data, want)
	}
}
