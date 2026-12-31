//go:build linux || darwin

package cliapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const (
	ttyDevicePath          = "/dev/tty"
	ttyPollInterval        = 100 * time.Millisecond
	ttyTrailingCRLFTimeout = 100 * time.Millisecond
)

func confirmReplacement(ctx context.Context, s replacementSummary) error {
	return confirmOnTTYFile(ctx, ttyDevicePath, s)
}

func confirmOnTTYFile(ctx context.Context, ttyPath string, s replacementSummary) error {
	accepted, err := promptControllingTerminalYesNoAt(ctx, ttyPath, buildReplacementPrompt(s))
	if err != nil {
		return mapReplacementPromptError(err)
	}
	if !accepted {
		return ErrReplacementDeclined
	}
	return nil
}

func hasControllingTerminal() bool {
	return hasControllingTerminalAt(ttyDevicePath)
}

func hasControllingTerminalAt(ttyPath string) bool {
	fd, err := unix.Open(ttyPath, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer func() { _ = unix.Close(fd) }()
	return verifyForegroundTTY(fd) == nil
}

func promptControllingTerminalYesNo(ctx context.Context, prompt confirmationPrompt) (bool, error) {
	return promptControllingTerminalYesNoAt(ctx, ttyDevicePath, prompt)
}

func promptControllingTerminalYesNoAt(ctx context.Context, ttyPath string, prompt confirmationPrompt) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	fd, err := unix.Open(ttyPath, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
	if err != nil {
		return false, errNoControllingTerminal
	}
	defer func() { _ = unix.Close(fd) }()
	if err := verifyForegroundTTY(fd); err != nil {
		return false, errNoControllingTerminal
	}
	return readPromptAnswerFromFD(ctx, fd, prompt)
}

func verifyForegroundTTY(fd int) error {
	if !term.IsTerminal(fd) {
		return errNoControllingTerminal
	}
	fgPgrp, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	if err != nil || fgPgrp <= 0 || fgPgrp != unix.Getpgrp() {
		return errNoControllingTerminal
	}
	return nil
}

func readPromptAnswerFromFD(ctx context.Context, fd int, prompt confirmationPrompt) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	hupCh, stopHUP := installSIGHUPTrap()
	defer stopHUP()

	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return false, errNoControllingTerminal
	}
	restored := false
	needTrailingCRLF := false
	defer func() {
		if !restored {
			_ = term.Restore(fd, oldState)
		}
	}()
	defer func() {
		if needTrailingCRLF {
			writeBoundedTrailingCRLF(fd)
		}
	}()

	accepted, runErr := runPOSIXConfirmationSession(ctx, fd, hupCh, prompt, &needTrailingCRLF)
	if needTrailingCRLF {
		writeBoundedTrailingCRLF(fd)
		needTrailingCRLF = false
	}
	restoreErr := term.Restore(fd, oldState)
	restored = true
	if runErr != nil {
		return false, runErr
	}
	if restoreErr != nil {
		return false, fmt.Errorf("terminal restore failed: %w", errTTYIO)
	}
	return accepted, nil
}

func installSIGHUPTrap() (<-chan os.Signal, func()) {
	wasHUPIgnored := signal.Ignored(syscall.SIGHUP)
	hupCh := make(chan os.Signal, 1)
	signal.Notify(hupCh, syscall.SIGHUP)
	return hupCh, func() {
		signal.Stop(hupCh)
		if wasHUPIgnored {
			signal.Ignore(syscall.SIGHUP)
		}
	}
}

func runPOSIXConfirmationSession(
	ctx context.Context,
	fd int,
	hupCh <-chan os.Signal,
	prompt confirmationPrompt,
	needTrailingCRLF *bool,
) (bool, error) {
	if prompt.Body != "" {
		*needTrailingCRLF = true
		if err := writeAllTTY(ctx, fd, hupCh, []byte(normalizeCRLF(prompt.Body))); err != nil {
			return false, err
		}
	}
	discardEndedCR, err := drainPrePromptTTY(ctx, fd, hupCh, needTrailingCRLF)
	if err != nil {
		return false, err
	}
	*needTrailingCRLF = true
	if err := writeAllTTY(ctx, fd, hupCh, []byte(prompt.questionLine())); err != nil {
		return false, err
	}
	return readConfirmationEditorPOSIX(ctx, fd, hupCh, prompt, discardEndedCR)
}

// drainPrePromptTTY drains already-queued bytes non-blockingly before printing
// the question line so prior newlines or typed-ahead text cannot trigger the
// default option. It never invokes TIOCFLUSH or tcflush.
func drainPrePromptTTY(
	ctx context.Context,
	fd int,
	hupCh <-chan os.Signal,
	needTrailingCRLF *bool,
) (bool, error) {
	var one [1]byte
	defer clear(one[:])

	drainedAny := false
	sawCompleteLine := false
	openHalfLine := false
	for range maxConfirmationDrainBytes {
		b, gotByte, err := tryReadTTYByteNonBlocking(ctx, fd, hupCh, one[:])
		if err != nil {
			return false, err
		}
		if !gotByte {
			return finalizePrePromptDrainTTY(ctx, fd, hupCh, drainedAny, sawCompleteLine, openHalfLine, needTrailingCRLF)
		}
		if b == 0x03 {
			return false, context.Canceled
		}
		if b == 0x04 {
			return false, io.EOF
		}
		drainedAny = true
		if b == '\r' || b == '\n' {
			sawCompleteLine = true
			openHalfLine = false
		} else {
			openHalfLine = true
		}
	}
	return false, fmt.Errorf("pre-prompt terminal input flood: %w", errTTYIO)
}

func finalizePrePromptDrainTTY(
	ctx context.Context,
	fd int,
	hupCh <-chan os.Signal,
	drainedAny, sawCompleteLine, openHalfLine bool,
	needTrailingCRLF *bool,
) (bool, error) {
	if !drainedAny {
		return false, nil
	}
	*needTrailingCRLF = true
	if openHalfLine {
		if err := writeAllTTY(ctx, fd, hupCh, []byte(confirmationPreInputPartMsg)); err != nil {
			return false, err
		}
		return discardUntilLineEndTTY(ctx, fd, hupCh)
	}
	if sawCompleteLine {
		if err := writeAllTTY(ctx, fd, hupCh, []byte(confirmationPreInputLineMsg)); err != nil {
			return false, err
		}
	}
	return false, nil
}

func discardUntilLineEndTTY(ctx context.Context, fd int, hupCh <-chan os.Signal) (bool, error) {
	var one [1]byte
	defer clear(one[:])

	for range maxConfirmationDrainBytes {
		b, err := readTTYByteBlocking(ctx, fd, hupCh, one[:])
		if err != nil {
			return false, err
		}
		if b == 0x03 {
			return false, context.Canceled
		}
		if b == 0x04 {
			return false, io.EOF
		}
		if b == '\r' {
			return true, nil
		}
		if b == '\n' {
			return false, nil
		}
	}
	return false, fmt.Errorf("pre-prompt discard exceeded limit: %w", errTTYIO)
}

func readConfirmationEditorPOSIX(
	ctx context.Context,
	fd int,
	hupCh <-chan os.Signal,
	prompt confirmationPrompt,
	discardEndedCR bool,
) (bool, error) {
	ed := newConfirmationEditor(prompt)
	defer ed.resetMemory()
	if discardEndedCR {
		ed.setPendingCR()
	}
	var one [1]byte
	defer clear(one[:])

	for {
		b, gotByte, err := tryReadTTYByteNonBlocking(ctx, fd, hupCh, one[:])
		if err != nil {
			return false, err
		}
		if !gotByte {
			if echo := ed.syncEcho(); len(echo) > 0 {
				if writeErr := writeAllTTY(ctx, fd, hupCh, echo); writeErr != nil {
					return false, writeErr
				}
			}
			if waitErr := waitTTYReady(ctx, fd, hupCh, false, ttyPollInterval); waitErr != nil {
				return false, waitErr
			}
			continue
		}
		done, accepted, err := applyPOSIXEditorByte(ctx, fd, hupCh, prompt, &ed, b)
		if err != nil || done {
			return accepted, err
		}
	}
}

func applyPOSIXEditorByte(
	ctx context.Context,
	fd int,
	hupCh <-chan os.Signal,
	prompt confirmationPrompt,
	ed *confirmationEditor,
	b byte,
) (bool, bool, error) {
	step := ed.feed(b)
	if step.err != nil {
		return true, false, step.err
	}
	if step.retry {
		out := formatRetryOutput(prompt, step.eraseCount)
		if err := writeAllTTY(ctx, fd, hupCh, []byte(out)); err != nil {
			return true, false, err
		}
		return false, false, nil
	}
	if step.decision != confirmPending {
		if echo := ed.syncEcho(); len(echo) > 0 {
			if err := writeAllTTY(ctx, fd, hupCh, echo); err != nil {
				return true, false, err
			}
		}
		return true, step.decision == confirmAccepted, nil
	}
	return false, false, nil
}

func writeAllTTY(ctx context.Context, fd int, hupCh <-chan os.Signal, data []byte) error {
	for len(data) > 0 {
		if err := checkTTYSignalOrCtx(ctx, hupCh); err != nil {
			return err
		}
		n, err := unix.Write(fd, data)
		if n > 0 {
			data = data[n:]
			continue
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
			if waitErr := waitTTYReady(ctx, fd, hupCh, true, ttyPollInterval); waitErr != nil {
				return waitErr
			}
			continue
		}
		return fmt.Errorf("terminal write failed: %w", errTTYIO)
	}
	return nil
}

func writeBoundedTrailingCRLF(fd int) {
	data := []byte("\r\n")
	deadline := time.Now().Add(ttyTrailingCRLFTimeout)
	for len(data) > 0 {
		n, err := unix.Write(fd, data)
		if n > 0 {
			data = data[n:]
			continue
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EWOULDBLOCK) {
			return
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return
		}
		ready, hangup, waitErr := pollTTYOnce(fd, true, remaining)
		if waitErr != nil || hangup || !ready {
			return
		}
	}
}

func readTTYByteBlocking(ctx context.Context, fd int, hupCh <-chan os.Signal, one []byte) (byte, error) {
	for {
		b, gotByte, err := tryReadTTYByteNonBlocking(ctx, fd, hupCh, one)
		if err != nil {
			return 0, err
		}
		if gotByte {
			return b, nil
		}
		if waitErr := waitTTYReady(ctx, fd, hupCh, false, ttyPollInterval); waitErr != nil {
			return 0, waitErr
		}
	}
}

func tryReadTTYByteNonBlocking(ctx context.Context, fd int, hupCh <-chan os.Signal, one []byte) (byte, bool, error) {
	for {
		if err := checkTTYSignalOrCtx(ctx, hupCh); err != nil {
			return 0, false, err
		}
		n, err := unix.Read(fd, one)
		if n > 0 {
			b := one[0]
			one[0] = 0
			return b, true, nil
		}
		if n == 0 && err == nil {
			return 0, false, io.EOF
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("terminal read failed: %w", errTTYIO)
	}
}

func checkTTYSignalOrCtx(ctx context.Context, hupCh <-chan os.Signal) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-hupCh:
		return io.EOF
	default:
		return nil
	}
}

func waitTTYReady(ctx context.Context, fd int, hupCh <-chan os.Signal, forWrite bool, slice time.Duration) error {
	for {
		if err := checkTTYSignalOrCtx(ctx, hupCh); err != nil {
			return err
		}
		ready, hangup, err := pollTTYOnce(fd, forWrite, slice)
		if err != nil {
			return err
		}
		if ready {
			return nil
		}
		if hangup {
			return io.EOF
		}
	}
}

func pollTTYOnce(fd int, forWrite bool, timeout time.Duration) (bool, bool, error) {
	if fd < 0 || fd > math.MaxInt32 {
		return false, false, fmt.Errorf("terminal descriptor out of range: %w", errTTYIO)
	}
	events := int16(unix.POLLIN)
	if forWrite {
		events = int16(unix.POLLOUT)
	}
	fds := []unix.PollFd{{Fd: int32(fd), Events: events}}
	n, err := unix.Poll(fds, int(timeout.Milliseconds()))
	if errors.Is(err, unix.EINTR) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("terminal poll failed: %w", errTTYIO)
	}
	if n == 0 {
		return false, false, nil
	}
	revents := fds[0].Revents
	// On macOS, poll(2) returns POLLNVAL for /dev/tty; fall back to select(2).
	if revents&unix.POLLNVAL != 0 {
		return selectTTYOnce(fd, forWrite, timeout)
	}
	if revents&events != 0 {
		return true, false, nil
	}
	if revents&unix.POLLHUP != 0 {
		return false, true, nil
	}
	if revents&unix.POLLERR != 0 {
		return false, false, fmt.Errorf("terminal poll error: %w", errTTYIO)
	}
	return false, false, nil
}

func selectTTYOnce(fd int, forWrite bool, timeout time.Duration) (bool, bool, error) {
	if fd < 0 || fd >= unix.FD_SETSIZE {
		return false, false, fmt.Errorf("terminal descriptor exceeds select limit: %w", errTTYIO)
	}
	var readSet, writeSet unix.FdSet
	var rPtr, wPtr *unix.FdSet
	if forWrite {
		writeSet.Set(fd)
		wPtr = &writeSet
	} else {
		readSet.Set(fd)
		rPtr = &readSet
	}
	tv := unix.NsecToTimeval(timeout.Nanoseconds())
	n, err := unix.Select(fd+1, rPtr, wPtr, nil, &tv)
	if errors.Is(err, unix.EINTR) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("terminal select failed: %w", errTTYIO)
	}
	if n == 0 {
		return false, false, nil
	}
	if forWrite && writeSet.IsSet(fd) {
		return true, false, nil
	}
	if !forWrite && readSet.IsSet(fd) {
		return true, false, nil
	}
	return false, false, nil
}
