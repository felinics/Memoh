//go:build unix

package cliapp

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

const (
	tokenPipePollSlice = 50 * time.Millisecond
	maxPipePeekRetries = 4
)

// readBoundedTokenPipe reads up to limit bytes from a POSIX pipe without
// blocking indefinitely on EOF once a complete newline-terminated line arrives.
// The descriptor is switched to O_NONBLOCK for the duration of the read so no
// read(2) call can ever block past ctx cancellation or timeout, then restored
// before closing stdin.
func readBoundedTokenPipe(ctx context.Context, stdin *os.File, limit int, timeout time.Duration) ([]byte, error) {
	rawFD := stdin.Fd()
	if rawFD > math.MaxInt32 {
		_ = stdin.Close()
		return nil, errors.New("pipe descriptor out of range")
	}
	fd := int(rawFD)
	origFlags, flagErr := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if flagErr != nil {
		_ = stdin.Close()
		return nil, flagErr
	}
	wasNonBlock := origFlags&unix.O_NONBLOCK != 0
	if !wasNonBlock {
		if setErr := unix.SetNonblock(fd, true); setErr != nil {
			_ = stdin.Close()
			return nil, setErr
		}
	}
	if timeout <= 0 {
		timeout = tokenPipeReadTimeout
	}
	out, err := readBoundedPipeFD(ctx, fd, limit, time.Now().Add(timeout))
	if !wasNonBlock {
		_ = unix.SetNonblock(fd, false)
	}
	closeErr := stdin.Close()
	if err != nil {
		clear(out)
		return nil, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		clear(out)
		return nil, ctxErr
	}
	if closeErr != nil {
		clear(out)
		return nil, closeErr
	}
	return out, nil
}

func readBoundedPipeFD(ctx context.Context, fd, limit int, deadline time.Time) ([]byte, error) {
	buf := make([]byte, 0, limit)
	chunk := make([]byte, limit)
	defer clear(chunk)

	for len(buf) < limit {
		n, done, readErr := readPipeStep(ctx, fd, chunk[:limit-len(buf)], deadline)
		if readErr != nil {
			clear(buf)
			return nil, readErr
		}
		if n > 0 {
			buf = append(buf, chunk[:n]...)
		}
		if done {
			return buf, nil
		}
		if bytes.IndexByte(buf, '\n') >= 0 {
			peeked, peekErr := appendBufferedPipePeek(ctx, fd, buf, chunk, limit)
			if peekErr != nil {
				clear(buf)
				return nil, peekErr
			}
			return peeked, nil
		}
	}
	return buf, nil
}

func readPipeStep(ctx context.Context, fd int, dst []byte, deadline time.Time) (int, bool, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return 0, false, ctxErr
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return 0, false, errTokenPipeTimeout
	}
	ready, eof, pollErr := pollPipeRead(fd, min(remaining, tokenPipePollSlice))
	if pollErr != nil {
		if errors.Is(pollErr, unix.EINTR) {
			return 0, false, nil
		}
		return 0, false, pollErr
	}
	if eof {
		return 0, true, nil
	}
	if !ready {
		return 0, false, nil
	}
	n, readErr := unix.Read(fd, dst)
	if errors.Is(readErr, unix.EINTR) || errors.Is(readErr, unix.EAGAIN) || errors.Is(readErr, unix.EWOULDBLOCK) {
		return 0, false, nil
	}
	if readErr != nil {
		return 0, false, readErr
	}
	return n, n == 0, nil
}

// Stop at the first newline without waiting for EOF; do one zero-wait poll to
// catch any extra bytes already buffered in the pipe (for multi-line rejection).
func appendBufferedPipePeek(ctx context.Context, fd int, buf, chunk []byte, limit int) ([]byte, error) {
	if len(buf) >= limit {
		return buf, nil
	}
	for range maxPipePeekRetries {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		ready, eof, pollErr := pollPipeRead(fd, 0)
		if pollErr != nil {
			if errors.Is(pollErr, unix.EINTR) {
				continue
			}
			return nil, pollErr
		}
		if !ready || eof {
			return buf, nil
		}
		extra, extraErr := unix.Read(fd, chunk[:limit-len(buf)])
		if errors.Is(extraErr, unix.EINTR) {
			continue
		}
		if errors.Is(extraErr, unix.EAGAIN) || errors.Is(extraErr, unix.EWOULDBLOCK) {
			return buf, nil
		}
		if extraErr != nil {
			return nil, extraErr
		}
		return append(buf, chunk[:extra]...), nil
	}
	return nil, errors.New("interrupted while inspecting enrollment pipe")
}

func pollPipeRead(fd int, timeout time.Duration) (bool, bool, error) {
	ms := int(timeout.Milliseconds())
	if timeout > 0 && ms == 0 {
		ms = 1
	}
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}} //nolint:gosec // G115: fd validated <= math.MaxInt32 by caller.
	n, pollErr := unix.Poll(fds, ms)
	if pollErr != nil {
		return false, false, pollErr
	}
	if n == 0 {
		return false, false, nil
	}
	revents := fds[0].Revents
	if revents&unix.POLLIN != 0 {
		return true, false, nil
	}
	if revents&unix.POLLHUP != 0 {
		return false, true, nil
	}
	if revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
		return false, false, errors.New("pipe poll error")
	}
	return false, false, nil
}
