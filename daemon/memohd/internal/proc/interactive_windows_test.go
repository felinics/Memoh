//go:build windows

package proc_test

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc/proctest"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "__copy_stdin" {
		if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) == 3 && os.Args[1] == "__leave_child" {
		child := exec.CommandContext(context.Background(), os.Args[0], "__sleep", os.Args[2]) //nolint:gosec // G204: re-executes this test binary with a temporary PID file.
		if err := child.Start(); err != nil {
			os.Exit(1)
		}
		if _, err := io.ReadFull(os.Stdin, make([]byte, 1)); err != nil {
			os.Exit(2)
		}
		os.Exit(259)
	}
	if marker := os.Getenv(holdHelperEnv); marker != "" && len(os.Args) == 1 {
		os.Exit(runHoldHelper(marker))
	}
	proctest.Main(m)
}

func markerSpec(path string) proc.Spec { return proctest.Sleeper(path) }

func TestJobClosesWhenLeaderExitsWithStillActiveCode(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "child.pid")
	p := startHeld(t, proc.Spec{Args: []string{os.Args[0], "__leave_child", marker}, Stdin: true})
	pid := p.Identity().PID
	if pid <= 0 || pid > math.MaxUint32 {
		t.Fatalf("invalid PID %d", pid)
	}
	// Keep the exited process addressable so Lookup must use its signaled
	// state instead of relying on the PID disappearing.
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	if err = p.Release(); err != nil {
		t.Fatal(err)
	}
	child := proctest.WaitForPID(t, marker, settleTimeout)
	if !proctest.Running(t, child) {
		t.Fatal("child exited before leader")
	}
	if _, err = p.Stdin().WriteString("x"); err != nil {
		t.Fatal(err)
	}
	if !proctest.ExitsWithin(p, settleTimeout) || p.Wait() == nil || p.ExitStatus().Code != 259 {
		t.Fatalf("leader status: %+v", p.ExitStatus())
	}
	if _, err = proc.Lookup(pid); !errors.Is(err, proc.ErrNotFound) {
		t.Fatalf("exited leader still visible: %v", err)
	}
	if !proctest.Eventually(settleTimeout, func() bool { return !proctest.Running(t, child) }) {
		t.Fatal("child survived leader exit with no explicit kill")
	}
	if err = p.Kill(); err != nil {
		t.Fatalf("kill after reap: %v", err)
	}
}

func TestConPTYDeliversInputAndResizesTheChildConsole(t *testing.T) {
	t.Parallel()
	p := startHeld(t, proctest.Console(proc.Size{Rows: 24, Cols: 80}))
	if p.PTY() == nil {
		t.Fatal("no pseudo console")
	}
	// Drain concurrently through Kill, since closing a console can wait for output.
	out := proctest.Collect(p.PTY())
	if err := p.Release(); err != nil {
		t.Fatal(err)
	}
	if !out.WaitFor("ready", settleTimeout) {
		t.Fatalf("console did not start: %q", out.String())
	}
	query := func(input, want string) {
		t.Helper()
		if _, err := p.PTY().Write([]byte(input + "\r")); err != nil {
			t.Fatal(err)
		}
		if !out.WaitFor(want, settleTimeout) {
			t.Fatalf("console output = %q, want %q", out.String(), want)
		}
	}
	query("first", "reply-first-80x24")
	if err := p.PTY().Resize(proc.Size{Rows: 40, Cols: 120}); err != nil {
		t.Fatal(err)
	}
	query("second", "reply-second-120x40")
	if err := p.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := p.PTY().Resize(proc.Size{Rows: 24, Cols: 80}); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("resize of closed console: %v", err)
	}
}

func TestPipeStdinToSuspendedProcess(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "stdout")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()
	p := startHeld(t, proc.Spec{Args: []string{os.Args[0], "__copy_stdin"}, Stdin: true, Stdout: out})
	if err = out.Close(); err != nil {
		t.Fatal(err)
	}
	const data = "before release\x00\xff"
	if _, err = p.Stdin().WriteString(data); err != nil {
		t.Fatal(err)
	}
	if err = p.Stdin().Close(); err != nil {
		t.Fatal(err)
	}
	if info, statErr := os.Stat(path); statErr != nil || info.Size() != 0 {
		t.Fatal("suspended process executed before release")
	}
	if err = p.Release(); err != nil {
		t.Fatal(err)
	}
	if !proctest.ExitsWithin(p, settleTimeout) || p.Wait() != nil {
		t.Fatal("child failed to read through EOF")
	}
	if got, readErr := os.ReadFile(path); readErr != nil || string(got) != data {
		t.Fatalf("stdin: %q %v", got, readErr)
	}
}
