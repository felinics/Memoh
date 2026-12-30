// Package proc creates user-command processes that stay held until the daemon
// releases them, identifies them by PID and start time, and terminates them
// together with their descendants.
//
// A held process exists, and has the PID it will keep, but has not started
// the user command. On Linux and macOS it is memohd re-executed with the
// hidden LaunchCommand: it blocks on a pipe from the daemon and replaces
// itself with the user command (same PID) only after reading the release
// byte. If the daemon exits first, the pipe reaches end of file and the
// process exits without running the command. A second, close-on-exec pipe
// tells the daemon whether the exec succeeded: it reaches end of file when the
// command replaces the held process, and otherwise carries the reason the
// command did not start.
//
// On Windows a held process is the user command created suspended inside a
// Job Object; Release resumes its main thread.
package proc

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"syscall"
)

// LaunchCommand is the hidden memohd subcommand that a held process runs
// until the daemon releases it. Programs that start held processes must
// dispatch it to RunLaunch before doing anything else.
const LaunchCommand = "__launch"

// Exit codes of a held process that did not start the user command.
const (
	// ExitNotReleased means the daemon closed the release pipe without
	// releasing the process.
	ExitNotReleased = 125
	// ExitLaunchFailed means the user command could not be started.
	ExitLaunchFailed = 126
	// ExitCommandNotFound means the user command was not found.
	ExitCommandNotFound = 127
)

// Reasons a user command did not start.
const (
	// ReasonOther covers failures without a more specific reason.
	ReasonOther StartReason = iota
	// ReasonProgramNotFound means the program does not exist.
	ReasonProgramNotFound
	// ReasonPermissionDenied means the program exists but may not be
	// executed.
	ReasonPermissionDenied
	// ReasonWorkDirNotFound means the working directory does not exist.
	ReasonWorkDirNotFound
)

// ErrNotFound reports that no live process has the requested PID. Zombies
// count as not live.
var ErrNotFound = errors.New("proc: process not found")

// ErrStartTimeout means startup was not confirmed before the deadline.
// After release, a timeout does not prove that the command never ran.
var ErrStartTimeout = errors.New("proc: command start not confirmed in time")

// DefaultPTYSize is the fixed initial terminal size for executions that request one.
var DefaultPTYSize = Size{Rows: 24, Cols: 80}

var (
	errEmptyCommand = errors.New("proc: empty command")
	errReleased     = errors.New("proc: process already released")
)

// StartReason classifies why a user command did not start.
type StartReason int

// StartError reports that the user command did not start: the program was
// not found or could not be executed, or the working directory is missing.
// A command that starts and then exits, including a shell that exits with
// 127 because a program it runs is missing, is not a StartError.
type StartError struct {
	Reason StartReason
	// Err is the underlying error. It wraps the system error number when one
	// is known.
	Err error
}

// Identity names one process instance. The start time distinguishes a
// process from a later one that reuses the same PID. Its unit depends on the
// platform; only equality is meaningful.
type Identity struct {
	PID       int
	StartTime int64
}

// ExitStatus is how a process ended.
type ExitStatus struct {
	// Code is the exit code. A process terminated by signal n has code
	// 128+n, as a shell reports it.
	Code int
	// Signal names the signal that terminated the process, such as
	// "SIGTERM"; empty when the process exited by itself. Always empty on
	// Windows.
	Signal string
}

// Size is a terminal size in character cells.
type Size struct {
	Rows uint16
	Cols uint16
}

// Spec describes the user command to run.
type Spec struct {
	// Args is the command line. A bare program name uses the command's PATH,
	// including any override. Explicit relative paths start in Dir.
	Args []string
	// RawCmdLine overrides Windows CreateProcess command-line formatting for
	// native cmd.exe script invocation without C-runtime argument quoting.
	RawCmdLine string
	// Env is the command environment; nil inherits the daemon environment.
	Env []string
	// Overrides apply to the user command only, never to the held launcher.
	Overrides []string
	// Dir is the working directory; empty uses the daemon working directory.
	Dir string
	// TTY, when set, runs the command on a new pseudo-terminal of this size.
	TTY *Size
	// Stdin opens a writable input pipe for a non-interactive command.
	// The default is the null device. A PTY always supplies its own input.
	Stdin bool
	// Stdout and Stderr, when set and TTY is nil, become the standard output
	// and standard error of the command, which writes them directly. The
	// caller may close its copies once Start returns.
	Stdout *os.File
	Stderr *os.File
}

// Error describes the failure and its reason.
func (e *StartError) Error() string {
	return fmt.Sprintf("proc: command did not start (%s): %v", e.Reason, e.Err)
}

// Unwrap returns the underlying error.
func (e *StartError) Unwrap() error {
	return e.Err
}

// String names the reason.
func (r StartReason) String() string {
	switch r {
	case ReasonProgramNotFound:
		return "program not found"
	case ReasonPermissionDenied:
		return "permission denied"
	case ReasonWorkDirNotFound:
		return "working directory not found"
	default:
		return "other"
	}
}

// A PTY supplies its own input; pipes need an explicit writable one.
func withStreams(spec Spec, tty bool) Spec {
	if tty {
		size := DefaultPTYSize
		spec.TTY = &size
	} else {
		spec.Stdin = true
	}
	return spec
}

// Environment returns the daemon's inherited environment adjusted for dir,
// matching what a child process started in dir observes.
func Environment(dir string) []string {
	cmd := exec.Cmd{Dir: dir}
	return cmd.Environ()
}

// checkWorkDir reports a StartError unless dir is empty or an existing
// directory.
func checkWorkDir(dir string) error {
	if dir == "" {
		return nil
	}
	info, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return &StartError{Reason: ReasonWorkDirNotFound, Err: err}
	}
	if err != nil {
		return &StartError{Reason: ReasonOther, Err: err}
	}
	if !info.IsDir() {
		return &StartError{Reason: ReasonWorkDirNotFound, Err: fmt.Errorf("%s: %w", dir, syscall.ENOTDIR)}
	}
	return nil
}

// startReasonOf classifies an error from looking up or executing a program.
func startReasonOf(err error) StartReason {
	switch {
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		return ReasonProgramNotFound
	case errors.Is(err, fs.ErrPermission):
		return ReasonPermissionDenied
	default:
		return ReasonOther
	}
}

// Stdin returns the daemon's end of the input pipe, or nil if the process
// uses a PTY or has no input. Closing the pipe delivers EOF.
func (p *Process) Stdin() *os.File { return p.stdin }

// The parent keeps only the writer, so neither input nor an inherited
// descriptor can interfere with a child's exit or hold up another command.
func (p *Process) closeStdin() {
	if p.stdin != nil {
		_ = p.stdin.Close()
	}
}

// Done closes after the OS has reported the exit status. It is independent
// of the launch acknowledgement and does not consume the result of Wait.
func (p *Process) Done() <-chan struct{} { return p.done }
