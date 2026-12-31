//go:build linux || darwin

package cliapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const (
	ttyDevicePath      = "/dev/tty"
	ttyPollInterval    = 100 * time.Millisecond
	ttyDrainIdleWindow = 50 * time.Millisecond
)

func confirmReplacement(ctx context.Context, s replacementSummary) error {
	return confirmOnTTYFile(ctx, ttyDevicePath, s)
}

func confirmOnTTYFile(ctx context.Context, ttyPath string, s replacementSummary) error {
	if ctx.Err() != nil {
		return fmt.Errorf("%w: interrupted", ErrReplacementDeclined)
	}
	fd, err := unix.Open(ttyPath, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nonInteractiveConfirmationError()
	}
	defer func() { _ = unix.Close(fd) }()
	if err := verifyForegroundTTY(fd); err != nil {
		return err
	}
	return readConfirmationFromFD(ctx, fd, s)
}

func verifyForegroundTTY(fd int) error {
	if !term.IsTerminal(fd) {
		return nonInteractiveConfirmationError()
	}
	fgPgrp, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	if err != nil || fgPgrp <= 0 || fgPgrp != unix.Getpgrp() {
		return nonInteractiveConfirmationError()
	}
	return nil
}

func readConfirmationFromFD(ctx context.Context, fd int, s replacementSummary) error {
	if ctx.Err() != nil {
		return fmt.Errorf("%w: interrupted", ErrReplacementDeclined)
	}
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return nonInteractiveConfirmationError()
	}
	defer func() {
		_, _ = unix.Write(fd, []byte("\r\n"))
		_ = term.Restore(fd, oldState)
	}()

	prompt := strings.ReplaceAll(formatReplacementPrompt(s), "\n", "\r\n")
	if writeErr := writeAllTTY(ctx, fd, []byte(prompt)); writeErr != nil {
		return writeErr
	}
	line, err := readConfirmationLinePOSIX(ctx, fd)
	if err != nil {
		return err
	}
	if !parseConfirmationAnswer(line) {
		return ErrReplacementDeclined
	}
	return nil
}

func writeAllTTY(ctx context.Context, fd int, data []byte) error {
	for len(data) > 0 {
		if ctx.Err() != nil {
			return fmt.Errorf("%w: interrupted", ErrReplacementDeclined)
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
			if waitErr := waitTTYReady(ctx, fd, true, ttyPollInterval); waitErr != nil {
				return wrapTTYReadErr(waitErr)
			}
			continue
		}
		return fmt.Errorf("%w: terminal write failed", ErrReplacementDeclined)
	}
	return nil
}

func readConfirmationLinePOSIX(ctx context.Context, fd int) (string, error) {
	buf := make([]byte, 0, maxConfirmationLineBytes)
	defer clear(buf)
	var one [1]byte
	defer clear(one[:])

	for {
		b, err := readTTYByte(ctx, fd, one[:])
		if err != nil {
			return "", err
		}
		switch b {
		case 0x03:
			return "", fmt.Errorf("%w: interrupted", ErrReplacementDeclined)
		case 0x04:
			return "", fmt.Errorf("%w: terminal closed before confirmation", ErrReplacementDeclined)
		case '\r', '\n':
			return string(buf), nil
		case 0x7f, 0x08:
			if len(buf) > 0 {
				buf[len(buf)-1] = 0
				buf = buf[:len(buf)-1]
			}
		default:
			if len(buf) >= maxConfirmationLineBytes {
				clear(buf)
				drainOverflowTTY(ctx, fd, one[:])
				return "", fmt.Errorf("%w: response too long", ErrReplacementDeclined)
			}
			buf = append(buf, b)
		}
	}
}

func readTTYByte(ctx context.Context, fd int, one []byte) (byte, error) {
	for {
		if ctx.Err() != nil {
			return 0, fmt.Errorf("%w: interrupted", ErrReplacementDeclined)
		}
		n, err := unix.Read(fd, one)
		if n > 0 {
			return one[0], nil
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
			if waitErr := waitTTYReady(ctx, fd, false, ttyPollInterval); waitErr != nil {
				return 0, wrapTTYReadErr(waitErr)
			}
			continue
		}
		return 0, fmt.Errorf("%w: terminal closed before confirmation", ErrReplacementDeclined)
	}
}

// drainOverflowTTY silently consumes the remainder of an overlong line so an
// accidentally pasted secret does not spill back to the caller's shell.
func drainOverflowTTY(ctx context.Context, fd int, one []byte) {
	for range maxConfirmationDrainBytes {
		if ctx.Err() != nil {
			return
		}
		n, err := unix.Read(fd, one)
		if n > 0 {
			b := one[0]
			one[0] = 0
			if b == '\r' || b == '\n' || b == 0x03 || b == 0x04 {
				return
			}
			continue
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
			ready, hangup, waitErr := pollTTYOnce(fd, false, ttyDrainIdleWindow)
			if waitErr != nil || hangup || !ready {
				return
			}
			continue
		}
		return
	}
}

func wrapTTYReadErr(err error) error {
	if errors.Is(err, ErrReplacementDeclined) {
		return err
	}
	return fmt.Errorf("%w: terminal closed before confirmation", ErrReplacementDeclined)
}

func waitTTYReady(ctx context.Context, fd int, forWrite bool, slice time.Duration) error {
	for {
		if ctx.Err() != nil {
			return fmt.Errorf("%w: interrupted", ErrReplacementDeclined)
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
		return false, false, io.EOF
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
		return false, false, err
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
	if revents&(unix.POLLERR|unix.POLLHUP) != 0 {
		return false, true, nil
	}
	return false, false, nil
}

func selectTTYOnce(fd int, forWrite bool, timeout time.Duration) (bool, bool, error) {
	if fd < 0 || fd >= unix.FD_SETSIZE {
		return false, false, io.EOF
	}
	var readSet, writeSet, errSet unix.FdSet
	var rPtr, wPtr *unix.FdSet
	if forWrite {
		writeSet.Set(fd)
		wPtr = &writeSet
	} else {
		readSet.Set(fd)
		rPtr = &readSet
	}
	errSet.Set(fd)
	tv := unix.NsecToTimeval(timeout.Nanoseconds())
	n, err := unix.Select(fd+1, rPtr, wPtr, &errSet, &tv)
	if errors.Is(err, unix.EINTR) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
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
	if errSet.IsSet(fd) {
		return false, true, nil
	}
	return false, false, nil
}
