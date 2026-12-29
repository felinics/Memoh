//go:build linux || darwin

package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// releaseFD is the descriptor on which a held process reads the release
	// pipe: the first entry of exec.Cmd.ExtraFiles.
	releaseFD   = 3
	releaseByte = 'R'
	// statusFD is the close-on-exec descriptor on which a held process
	// reports why the command did not start: the second entry of
	// exec.Cmd.ExtraFiles.
	statusFD = 4

	defaultStartTimeout = 10 * time.Second
	maxStartReport      = 4096

	sessionKillTimeout = 10 * time.Second
	sessionKillPoll    = 10 * time.Millisecond
)

// Process is a user-command process created by Start.
type Process struct {
	cmd   *exec.Cmd
	id    Identity
	pty   *PTY
	stdin *os.File

	mu sync.Mutex
	// release is the daemon's end of the release pipe and status the read
	// end of the start status pipe; both are nil once the process has been
	// released or abandoned.
	release   *os.File
	overrides []string
	status    *os.File

	done    chan struct{}
	waitErr error
	exit    ExitStatus

	// startTimeout bounds how long Release waits for the command to start.
	startTimeout time.Duration
}

// Start creates a held process for spec in a new session, so that the user
// command and everything it starts can be found and terminated together.
// The user command does not run until Release.
//
// A missing working directory is reported as a StartError before any process
// is created.
func Start(ctx context.Context, spec Spec) (*Process, error) {
	if len(spec.Args) == 0 {
		return nil, errEmptyCommand
	}
	if err := checkWorkDir(spec.Dir); err != nil {
		return nil, err
	}
	pipes, err := newLaunchPipes()
	if err != nil {
		return nil, err
	}
	cmd, err := launchCmd(ctx, spec, pipes)
	if err != nil {
		pipes.closeChildEnds()
		pipes.closeDaemonEnds()
		return nil, err
	}

	pty, child, stdin, err := attachInput(cmd, spec)
	if err == nil {
		err = cmd.Start()
	}
	// Only the child keeps the read end of the release pipe, the write end of
	// the status pipe, and the terminal side of the pty: the child sees end
	// of file when the daemon exits, and the daemon sees end of file when the
	// child execs the command.
	pipes.closeChildEnds()
	if child != nil {
		_ = child.Close()
	}
	if err != nil {
		pipes.closeDaemonEnds()
		if stdin != nil {
			_ = stdin.Close()
		}
		if pty != nil {
			_ = pty.Close()
		}
		// The directory may have gone away after the check above.
		if dirErr := checkWorkDir(spec.Dir); dirErr != nil {
			return nil, dirErr
		}
		return nil, fmt.Errorf("proc: start held process: %w", err)
	}
	return track(cmd, pipes, pty, stdin, spec.Overrides)
}

// Identity returns the PID and start time of the process. They do not change
// on Release because the user command replaces the held process in place.
func (p *Process) Identity() Identity {
	return p.id
}

// Release lets the held process run the user command and returns once the
// command has started. If the program is missing or cannot be executed, it
// returns a *StartError carrying the reason reported by the held process.
func (p *Process) Release() error {
	p.mu.Lock()
	release, status, overrides := p.release, p.status, p.overrides
	p.release, p.status, p.overrides = nil, nil, nil
	p.mu.Unlock()
	if release == nil {
		return errReleased
	}
	defer func() { _ = status.Close() }()
	deadline := time.Now().Add(p.startTimeout)
	writeErr := sendRelease(release, overrides, deadline)
	closeErr := release.Close()
	if errors.Is(writeErr, os.ErrDeadlineExceeded) {
		return p.startTimedOut()
	}
	if err := errors.Join(writeErr, closeErr); err != nil {
		return fmt.Errorf("proc: release process %d: %w", p.id.PID, err)
	}
	return p.awaitStart(status, deadline)
}

// PTY returns the pseudo-terminal of an interactive process, or nil.
func (p *Process) PTY() *PTY {
	return p.pty
}

// Kill terminates every process in the session of the user command, which
// includes its descendants unless they started a session of their own, and
// waits for the user command to exit. It closes the pseudo-terminal.
func (p *Process) Kill() error {
	err := p.KillGroup()
	if p.pty != nil {
		_ = p.pty.Close()
	}
	return err
}

// KillGroup stops writers but leaves the master open for the feed reader.
// The caller must close the PTY after draining it.
func (p *Process) KillGroup() error {
	p.mu.Lock()
	if p.release != nil {
		_ = p.release.Close()
		_ = p.status.Close()
		p.release, p.status, p.overrides = nil, nil, nil
	}
	p.mu.Unlock()

	err := p.stopSession()
	<-p.done
	return err
}

// Wait waits for the process to exit and returns the exit error reported by
// os/exec. It may be called more than once and from several goroutines.
func (p *Process) Wait() error {
	<-p.done
	return p.waitErr
}

// ExitStatus returns how the process ended. It is meaningful only after
// Wait returns.
func (p *Process) ExitStatus() ExitStatus {
	select {
	case <-p.done:
		return p.exit
	default:
		return ExitStatus{Code: -1}
	}
}

// A failed session scan must not leave a stopped launcher waiting forever
// for a release it will never receive. The owned child can still be signaled
// directly, but its exit does not prove that all descendants were stopped.
func (p *Process) stopSession() error {
	err := terminateSession(p.id)
	if err != nil {
		if killErr := p.cmd.Process.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
			return errors.Join(err, killErr)
		}
	}
	return err
}

// Terminate terminates the process named by id and its session when a live
// process still has both the PID and the start time of id. It reports whether
// a process matched. A process that matches but is not a session leader is
// terminated alone.
//
// When no live process has the PID, the command has exited, but processes it
// left in its session may still run and write its output; Terminate ends
// them, as described for terminateSession.
func Terminate(id Identity) (bool, error) {
	if id.PID <= 1 {
		return false, fmt.Errorf("proc: refusing to terminate PID %d", id.PID)
	}
	live, err := Lookup(id.PID)
	if errors.Is(err, ErrNotFound) {
		return false, terminateSession(id)
	}
	if err != nil {
		return false, err
	}
	if live != id {
		return false, nil
	}
	if err := syscall.Kill(id.PID, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return true, fmt.Errorf("proc: kill %d: %w", id.PID, err)
	}
	return true, terminateSession(id)
}

// RunLaunch implements LaunchCommand: it waits for the release byte on the
// release pipe and then replaces this process with the user command in args.
// It returns only when the command does not start, after reporting why on
// the status pipe.
func RunLaunch(args []string) int {
	// Neither pipe may reach the user command. Closing the status pipe on
	// exec is how the daemon learns that the command started.
	syscall.CloseOnExec(releaseFD)
	syscall.CloseOnExec(statusFD)
	overrides, released := awaitRelease()
	if !released {
		return ExitNotReleased
	}
	err := execCommand(args, overrides)
	writeStartReport(os.NewFile(statusFD, "memohd-start-status"), err)
	if startReasonOf(err) == ReasonProgramNotFound {
		return ExitCommandNotFound
	}
	return ExitLaunchFailed
}

// launchCmd builds the command that re-executes memohd with LaunchCommand in
// a new session, with the child ends of pipes as descriptors 3 and 4.
func launchCmd(ctx context.Context, spec Spec, pipes launchPipes) (*exec.Cmd, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("proc: locate memohd executable: %w", err)
	}
	// The process must outlive the request that created it.
	cmd := exec.CommandContext(context.WithoutCancel(ctx), self, append([]string{LaunchCommand}, spec.Args...)...) //nolint:gosec // G204: re-executes memohd itself; the user command is the purpose of the daemon.
	cmd.Env = spec.Env
	cmd.Dir = spec.Dir
	// The command writes its output files itself, so the output keeps being
	// written while the daemon is down. A nil *os.File must not become a
	// non-nil io.Writer.
	if spec.Stdout != nil {
		cmd.Stdout = spec.Stdout
	}
	if spec.Stderr != nil {
		cmd.Stderr = spec.Stderr
	}
	cmd.ExtraFiles = []*os.File{pipes.gate, pipes.statusW}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd, nil
}

// The launcher waits on releaseFD, never on standard input. Only the
// command that replaces it reads the bytes on descriptor 0.
func attachInput(cmd *exec.Cmd, spec Spec) (*PTY, *os.File, *os.File, error) {
	if spec.TTY != nil {
		pty, tty, err := attachPTY(cmd, *spec.TTY)
		return pty, tty, nil, err
	}
	if !spec.Stdin {
		return nil, nil, nil, nil
	}
	child, stdin, err := os.Pipe()
	if err != nil {
		return nil, nil, nil, err
	}
	cmd.Stdin = child
	return nil, child, stdin, nil
}

// attachPTY opens a pseudo-terminal and makes its terminal side the standard
// streams and the controlling terminal of cmd.
func attachPTY(cmd *exec.Cmd, size Size) (*PTY, *os.File, error) {
	pty, tty, err := openPTY(size)
	if err != nil {
		return nil, nil, err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
	// Descriptor 0 in the child is the terminal; it becomes the controlling
	// terminal of the new session.
	cmd.SysProcAttr.Setctty = true
	return pty, tty, nil
}

// track records the identity of a just-started held process and reaps it in
// the background.
func track(cmd *exec.Cmd, pipes launchPipes, pty *PTY, stdin *os.File, overrides []string) (*Process, error) {
	p := &Process{
		cmd:          cmd,
		pty:          pty,
		stdin:        stdin,
		release:      pipes.release,
		overrides:    overrides,
		status:       pipes.statusR,
		done:         make(chan struct{}),
		startTimeout: defaultStartTimeout,
	}
	go func() {
		p.waitErr = cmd.Wait()
		p.closeStdin()
		p.exit = exitStatusOf(cmd.ProcessState)
		close(p.done)
	}()
	id, err := Lookup(cmd.Process.Pid)
	if err != nil {
		// The held process has not run anything and has no children; it is
		// still this daemon's unreaped child, so its PID is not reused.
		pipes.closeDaemonEnds()
		_ = cmd.Process.Kill()
		<-p.done
		if pty != nil {
			_ = pty.Close()
		}
		return nil, fmt.Errorf("proc: identify held process: %w", err)
	}
	p.id = id
	return p, nil
}

// exitStatusOf reports a terminating signal n as exit code 128+n, as a shell
// does.
func exitStatusOf(ps *os.ProcessState) ExitStatus {
	if ps == nil {
		return ExitStatus{Code: -1}
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return ExitStatus{Code: 128 + int(ws.Signal()), Signal: unix.SignalName(ws.Signal())}
	}
	return ExitStatus{Code: ps.ExitCode()}
}

// terminateSession sends SIGKILL to every live process in the session led
// by leader until none is left. The leader may already have exited: a PID is
// not reused while a session with that ID still has members, so every
// process found belongs to the original session. Once the session is empty its ID
// may be reused, which shows as a live process with the leader's PID but
// another start time; the sweep stops there and leaves that session alone.
func terminateSession(leader Identity) error {
	sid := leader.PID
	if sid <= 1 {
		return fmt.Errorf("proc: refusing to terminate session %d", sid)
	}
	deadline := time.Now().Add(sessionKillTimeout)
	for {
		members, err := sessionMembers(sid)
		if err != nil {
			return err
		}
		if len(members) == 0 {
			return nil
		}
		if live, lookupErr := Lookup(sid); lookupErr == nil && live != leader {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("proc: session %d still has %d processes after %s", sid, len(members), sessionKillTimeout)
		}
		// The leader goes first, so that a shell does not report the death
		// of its children in the command output.
		_ = syscall.Kill(sid, syscall.SIGKILL)
		for _, pid := range members {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		time.Sleep(sessionKillPoll)
	}
}
