//go:build windows

package proc_test

import (
	"bufio"
	"fmt"
	"io"
	"os"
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
	if len(os.Args) == 2 && os.Args[1] == "__console" {
		os.Exit(runConsole())
	}
	if marker := os.Getenv(holdHelperEnv); marker != "" && len(os.Args) == 1 {
		os.Exit(runHoldHelper(marker))
	}
	proctest.Main(m)
}

func markerSpec(path string) proc.Spec { return proctest.Sleeper(path) }

// runConsole reports the dimensions observed by the child. Its response
// contains text that echoing the input alone cannot produce.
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
	}
	return 0
}

func TestConPTYDeliversInputAndResizesTheChildConsole(t *testing.T) {
	t.Parallel()
	p := startHeld(t, proc.Spec{Args: []string{os.Args[0], "__console"}, TTY: &proc.Size{Rows: 24, Cols: 80}})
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
