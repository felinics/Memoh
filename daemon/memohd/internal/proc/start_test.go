//go:build linux || darwin

package proc_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
)

const (
	// missingProgram is a program name that is not on the test PATH.
	missingProgram = "memohd-test-missing-program"
	// markerScript creates the file named by its first argument.
	markerScript = "#!/bin/sh\ntouch \"$1\"\n"
)

func TestReleaseReportsMissingProgram(t *testing.T) {
	t.Parallel()

	t.Run("name not on PATH", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		marker := filepath.Join(dir, "ran")
		// An executable with the same name sits in the working directory,
		// which is not on PATH; it must not be run in place of a PATH lookup.
		writeScript(t, filepath.Join(dir, missingProgram), 0o755)
		p := startHeld(t, proc.Spec{Args: []string{missingProgram, marker}, Env: proctest.Env(), Dir: dir})

		proctest.RequireStartError(t, p.Release(), proc.ReasonProgramNotFound)
		assertCommandNeverRuns(t, p, marker)
	})

	t.Run("absolute path", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		marker := filepath.Join(dir, "ran")
		p := startHeld(t, proc.Spec{Args: []string{filepath.Join(dir, "missing"), marker}, Env: proctest.Env()})

		proctest.RequireStartError(t, p.Release(), proc.ReasonProgramNotFound)
		assertCommandNeverRuns(t, p, marker)
	})
}

func TestReleaseReportsProgramWithoutExecutePermission(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	script := filepath.Join(dir, "script")
	writeScript(t, script, 0o644)
	p := startHeld(t, proc.Spec{Args: []string{script, marker}, Env: proctest.Env()})

	proctest.RequireStartError(t, p.Release(), proc.ReasonPermissionDenied)
	assertCommandNeverRuns(t, p, marker)
}

func TestStartReportsMissingWorkingDirectory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	spec := proctest.Shell(`touch "$1"`, marker)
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

// A held process that cannot replace itself with the command, here because
// it is stopped, must not make Release report success: Release succeeds only
// once the command has started.
func TestReleaseDoesNotSucceedBeforeCommandStarts(t *testing.T) {
	t.Parallel()

	marker := filepath.Join(t.TempDir(), "ran")
	p := startHeld(t, proctest.Shell(`touch "$1"`, marker))
	proc.SetStartTimeout(p, 300*time.Millisecond)
	pid := p.Identity().PID
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatalf("stop held process: %v", err)
	}
	if !proctest.Eventually(settleTimeout, func() bool { return proctest.Stopped(t, pid) }) {
		t.Fatalf("held process %d did not stop", pid)
	}

	err := p.Release()
	if err == nil {
		t.Fatal("Release reported success although the held process was stopped before starting the command")
	}
	if _, certain := errors.AsType[*proc.StartError](err); certain {
		t.Fatal("missing acknowledgement was treated as proof that execution never started")
	}
	if !errors.Is(err, proc.ErrStartTimeout) {
		t.Fatalf("Release error = %v, want ErrStartTimeout", err)
	}
	if !proctest.ExitsWithin(p, settleTimeout) {
		t.Fatalf("held process %d still running %s after Release gave up on it", pid, settleTimeout)
	}
	if proctest.Exists(marker) {
		t.Fatal("command ran although Release reported that it did not start")
	}
}

// A shell that starts and then cannot find the program it runs exits with
// 127; that is an exit status of a started command, not a start failure.
func TestShellMissingProgramIsExitStatusNotStartFailure(t *testing.T) {
	t.Parallel()

	p := startHeld(t, proctest.Shell(missingProgram))
	if err := p.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	err := p.Wait()
	if exitErr, ok := errors.AsType[*exec.ExitError](err); !ok || exitErr.ExitCode() != 127 {
		t.Fatalf("Wait = %v, want exit status 127", err)
	}
}

// assertCommandNeverRuns waits for the held process to exit and checks that
// the command left no marker.
func assertCommandNeverRuns(t *testing.T, p *proc.Process, marker string) {
	t.Helper()
	if !proctest.ExitsWithin(p, settleTimeout) {
		t.Fatalf("held process %d still running %s after a failed start", p.Identity().PID, settleTimeout)
	}
	if proctest.Exists(marker) {
		t.Fatal("command ran although its start failed")
	}
}

func writeScript(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(markerScript), mode); err != nil {
		t.Fatalf("write script: %v", err)
	}
	// WriteFile applies the umask; set the exact mode.
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod script: %v", err)
	}
}

func TestStoppedLauncherWithLargeEnvironmentTimesOutBeforeExec(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "ran")
	spec := markerSpec(marker)
	spec.Overrides = []string{"LARGE=" + strings.Repeat("x", 1<<20)}
	p := startHeld(t, spec)
	proc.SetStartTimeout(p, 300*time.Millisecond)
	pid := p.Identity().PID
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	if !proctest.Eventually(settleTimeout, func() bool { return proctest.Stopped(t, pid) }) {
		t.Fatal("launcher is not stopped")
	}
	done := make(chan error, 1)
	go func() { done <- p.Release() }()
	select {
	case err := <-done:
		proctest.RequireStartError(t, err, proc.ReasonOther)
		if !errors.Is(err, proc.ErrStartTimeout) {
			t.Fatalf("expected release timeout, got %v", err)
		}
	case <-time.After(settleTimeout):
		t.Fatal("environment blocked release indefinitely")
	}
	assertCommandNeverRuns(t, p, marker)
}

func TestPipeStdinCannotReleaseAHeldCommand(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "ran")
	spec := proctest.Shell(`cat > "$1"`, marker)
	spec.Stdin = true
	p := startHeld(t, spec)
	if _, err := p.Stdin().Write([]byte("R")); err != nil {
		t.Fatal(err)
	}
	if err := p.Stdin().Close(); err != nil {
		t.Fatal(err)
	}
	if proctest.Eventually(holdWindow, func() bool { return proctest.Exists(marker) }) {
		t.Fatal("stdin released a held process")
	}
	if err := p.Release(); err != nil {
		t.Fatal(err)
	}
	if !proctest.ExitsWithin(p, settleTimeout) {
		t.Fatal("process did not receive EOF")
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != "R" {
		t.Fatalf("stdin: %q, %v", got, err)
	}
}
