//go:build windows

package proctest

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
)

// Main runs the test binary as a native child, without depending on the
// installed shell, or runs the test suite when no child was requested.
func Main(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "__console" {
		os.Exit(runConsole())
	}
	if len(os.Args) == 2 && os.Args[1] == "__success" {
		os.Exit(0)
	}
	if len(os.Args) == 3 {
		switch os.Args[1] {
		case "__sleep":
			if path := os.Args[2]; path != "" {
				if err := WritePID(path, os.Getpid()); err != nil {
					_, _ = fmt.Fprintln(os.Stderr, err)
					os.Exit(1)
				}
			}
			time.Sleep(time.Minute)
			os.Exit(0)
		case "__parent":
			_, _ = fmt.Fprint(os.Stdout, "partial")
			_, _ = fmt.Fprint(os.Stderr, "err")
			// Let Windows put the child in its parent's job automatically.
			child := exec.CommandContext(context.Background(), os.Args[0], "__sleep", os.Args[2]) //nolint:gosec // G204: this test binary writes its own PID in the test directory.
			if err := child.Run(); err != nil {
				os.Exit(1)
			}
			os.Exit(0)
		}
	}
	os.Exit(m.Run())
}

// Console reports the dimensions seen by the actual child, not the host's
// requested size. The final response is written immediately before exit.
func Console(size proc.Size) proc.Spec {
	return proc.Spec{Args: []string{os.Args[0], "__console"}, TTY: &size}
}

func runConsole() int {
	_, _ = fmt.Fprintln(os.Stdout, "ready")
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var info windows.ConsoleScreenBufferInfo
		if err := windows.GetConsoleScreenBufferInfo(windows.Handle(os.Stdout.Fd()), &info); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 1
		}
		r := info.Window
		_, _ = fmt.Fprintf(os.Stdout, "reply-%s-%dx%d\n", in.Text(), r.Right-r.Left+1, r.Bottom-r.Top+1)
		if in.Text() == "finish" {
			return 7
		}
	}
	return 0
}

// Sleeper prints its PID to pidFile if requested, then waits to be killed.
func Sleeper(pidFile string) proc.Spec {
	return proc.Spec{Args: []string{os.Args[0], "__sleep", pidFile}}
}

// Parent starts a background child and reports its PID.
func Parent(childFile string) proc.Spec {
	return proc.Spec{Args: []string{os.Args[0], "__parent", childFile}}
}

// Success exits with status zero.
func Success() proc.Spec { return proc.Spec{Args: []string{os.Args[0], "__success"}} }

// Env inherits the system environment for native commands.
func Env() []string { return nil }

// WritePID publishes a complete marker before the observer can read it.
func WritePID(path string, pid int) error {
	dir, name := filepath.Split(path)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err = root.WriteFile(name+".tmp", []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		return err
	}
	return root.Rename(name+".tmp", name)
}

// Running checks the process handle directly, independently of proc.Lookup.
func Running(tb testing.TB, pid int) bool {
	tb.Helper()
	if pid <= 0 || pid > math.MaxUint32 {
		tb.Fatalf("invalid PID %d", pid)
		return false
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return false
	}
	if err != nil {
		tb.Fatalf("open process %d: %v", pid, err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	state, err := windows.WaitForSingleObject(h, 0)
	if err != nil || state != windows.WAIT_OBJECT_0 && state != uint32(windows.WAIT_TIMEOUT) {
		tb.Fatalf("wait for process %d: state %d, error %v", pid, state, err)
	}
	return state == uint32(windows.WAIT_TIMEOUT)
}
