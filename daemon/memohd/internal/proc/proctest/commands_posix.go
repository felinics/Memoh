//go:build linux || darwin

package proctest

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
)

// Main runs the tests in m, or acts as a held process when the test binary
// is re-executed with the hidden launch subcommand.
func Main(m *testing.M) { MainWith(m.Run) }

// MainWith is Main for packages whose tests need setup around m.Run.
func MainWith(run func() int) {
	if len(os.Args) > 1 && os.Args[1] == proc.LaunchCommand {
		os.Exit(proc.RunLaunch(os.Args[2:]))
	}
	os.Exit(run())
}

// Shell returns a spec that runs script with /bin/sh; args become $1, $2, ...
func Shell(script string, args ...string) proc.Spec {
	return proc.Spec{
		Args: append([]string{"/bin/sh", "-c", script, "sh"}, args...),
		Env:  Env(),
	}
}

// InteractiveShell returns a spec that runs /bin/sh on a pseudo-terminal of
// the given size.
func InteractiveShell(size proc.Size) proc.Spec {
	return proc.Spec{Args: []string{"/bin/sh"}, Env: Env(), TTY: &size}
}

// Env returns a small fixed environment for test commands.
func Env() []string {
	return []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LC_ALL=C", "TERM=dumb", "PS1=$ "}
}

// Running reports whether pid names a live process. Zombies count as exited.
// The check runs ps so that it does not depend on the package under test.
func Running(tb testing.TB, pid int) bool {
	tb.Helper()
	out, err := exec.CommandContext(tb.Context(), "ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output() //nolint:gosec // G204: fixed ps invocation with a numeric PID argument.
	if err != nil {
		if _, ok := errors.AsType[*exec.ExitError](err); ok {
			return false
		}
		tb.Fatalf("ps -p %d: %v", pid, err)
	}
	state := strings.TrimSpace(string(out))
	return state != "" && !strings.HasPrefix(state, "Z")
}

// Stopped reports whether pid names a process stopped by a signal.
func Stopped(tb testing.TB, pid int) bool {
	tb.Helper()
	out, err := exec.CommandContext(tb.Context(), "ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output() //nolint:gosec // G204: fixed ps invocation with a numeric PID argument.
	if err != nil {
		return false
	}
	return strings.HasPrefix(strings.TrimSpace(string(out)), "T")
}

// Sleeper prints its PID to pidFile if requested, then waits to be killed.
func Sleeper(pidFile string) proc.Spec {
	if pidFile == "" {
		return Shell("exec sleep 60")
	}
	return Shell(`echo $$ > "$1.tmp" && mv "$1.tmp" "$1" && exec sleep 60`, pidFile)
}

// Parent starts a background child and reports its PID.
func Parent(childFile string) proc.Spec {
	return Shell(`sleep 60 & echo $! > "$1.tmp" && mv "$1.tmp" "$1"; wait`, childFile)
}

// Success exits with status zero.
func Success() proc.Spec { return Shell("exit 0") }
