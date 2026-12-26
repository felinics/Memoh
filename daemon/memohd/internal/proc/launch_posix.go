//go:build linux || darwin

package proc

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// launchPipes are the pipes between the daemon and a held process. The child
// ends are passed as descriptors releaseFD and statusFD.
type launchPipes struct {
	gate    *os.File // read end of the release pipe, child side
	release *os.File // write end of the release pipe, daemon side
	statusR *os.File // read end of the status pipe, daemon side
	statusW *os.File // write end of the status pipe, child side
}

// launchError is a start failure reported by a held process: the error
// text and, when known, the system error number.
type launchError struct {
	msg   string
	errno syscall.Errno
}

func newLaunchPipes() (launchPipes, error) {
	gate, release, err := os.Pipe()
	if err != nil {
		return launchPipes{}, fmt.Errorf("proc: create release pipe: %w", err)
	}
	statusR, statusW, err := os.Pipe()
	if err != nil {
		_ = gate.Close()
		_ = release.Close()
		return launchPipes{}, fmt.Errorf("proc: create status pipe: %w", err)
	}
	return launchPipes{gate: gate, release: release, statusR: statusR, statusW: statusW}, nil
}

func (e *launchError) Error() string {
	return e.msg
}

// Unwrap returns the system error number, if any.
func (e *launchError) Unwrap() error {
	if e.errno == 0 {
		return nil
	}
	return e.errno
}

func (lp launchPipes) closeChildEnds() {
	_ = lp.gate.Close()
	_ = lp.statusW.Close()
}

func (lp launchPipes) closeDaemonEnds() {
	_ = lp.release.Close()
	_ = lp.statusR.Close()
}

// awaitStart waits on the status pipe after release. End of file without a
// report means the held process no longer holds the pipe: normally because
// exec replaced it with the command, and otherwise because it was killed
// between release and exec, in which case Release still succeeds and Wait
// and Kill report how the process ended. A report means the command did not
// start. If neither arrives within the start timeout, for example because the
// held process is stopped, awaitStart terminates the process so that the
// command can no longer run and reports ErrStartTimeout.
func (p *Process) awaitStart(status *os.File, deadline time.Time) error {
	if err := status.SetReadDeadline(deadline); err != nil {
		return fmt.Errorf("proc: wait for command start: %w", err)
	}
	report, err := io.ReadAll(io.LimitReader(status, maxStartReport))
	if errors.Is(err, os.ErrDeadlineExceeded) {
		// The launcher may already have executed the command while the
		// daemon was descheduled. Only an explicit report proves failure.
		return errors.Join(ErrStartTimeout, terminateSession(p.id))
	}
	if err != nil {
		return fmt.Errorf("proc: wait for command start: %w", err)
	}
	if len(report) == 0 {
		return nil
	}
	return decodeStartReport(report)
}

func (p *Process) startTimedOut() error {
	timeout := &StartError{Reason: ReasonOther, Err: ErrStartTimeout}
	if killErr := terminateSession(p.id); killErr != nil {
		return errors.Join(timeout, killErr)
	}
	return timeout
}

// Send user overrides only after the process identity and release marker are
// durable. Loader and runtime settings must never affect the held launcher.
func sendRelease(gate *os.File, overrides []string, deadline time.Time) error {
	var payload []byte
	if len(overrides) != 0 {
		var err error
		if payload, err = json.Marshal(overrides); err != nil {
			return err
		}
		if err = gate.SetWriteDeadline(deadline); err != nil {
			return err
		}
	}
	_, err := gate.Write(append(payload, releaseByte))
	return err
}

// Only a complete message ending in the release byte authorizes exec. EOF
// before that byte means the daemon exited or abandoned the process.
func awaitRelease() ([]string, bool) {
	gate := os.NewFile(releaseFD, "memohd-release")
	defer func() { _ = gate.Close() }()
	message, err := io.ReadAll(gate)
	if err != nil || len(message) == 0 || message[len(message)-1] != releaseByte {
		return nil, false
	}
	var overrides []string
	if len(message) > 1 && json.Unmarshal(message[:len(message)-1], &overrides) != nil {
		return nil, false
	}
	return overrides, true
}

// execCommand replaces this process with the user command. Only PATH needs
// to be set in the short-lived launcher for LookPath to resolve the program.
func execCommand(args, overrides []string) error {
	if len(args) == 0 {
		return errEmptyCommand
	}
	for _, entry := range overrides {
		if value, ok := strings.CutPrefix(entry, "PATH="); ok {
			if err := os.Setenv("PATH", value); err != nil {
				return err
			}
		}
	}
	path, err := exec.LookPath(args[0])
	if err != nil {
		return err
	}
	cmd := exec.Cmd{Env: append(os.Environ(), overrides...)}
	return syscall.Exec(path, args, cmd.Environ()) //nolint:gosec // G204: running the released user command is the purpose of the held process.
}

// writeStartReport writes "<reason> <errno> <message>" to w; errno is 0 when
// err carries no system error number.
func writeStartReport(w io.Writer, err error) {
	var errno syscall.Errno
	if e, ok := errors.AsType[syscall.Errno](err); ok {
		errno = e
	}
	_, _ = fmt.Fprintf(w, "%d %d %s", startReasonOf(err), uint64(errno), err.Error())
}

func decodeStartReport(report []byte) error {
	fields := strings.SplitN(string(report), " ", 3)
	if len(fields) == 3 {
		reason, reasonErr := strconv.Atoi(fields[0])
		errno, errnoErr := strconv.ParseUint(fields[1], 10, 32)
		if reasonErr == nil && errnoErr == nil && reason >= int(ReasonOther) && reason <= int(ReasonWorkDirNotFound) {
			return &StartError{
				Reason: StartReason(reason),
				Err:    &launchError{msg: fields[2], errno: syscall.Errno(errno)},
			}
		}
	}
	return &StartError{Reason: ReasonOther, Err: fmt.Errorf("proc: malformed start report %q", report)}
}
