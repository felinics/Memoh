//go:build windows

package cliapp

import (
	"bytes"
	"context"
	"errors"
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	winPipePollSlice    = 25 * time.Millisecond
	pipeModeNoWait      = 0x00000001
	pipeReadModeMessage = 0x00000002
)

var (
	modPipeKernel32             = windows.NewLazySystemDLL("kernel32.dll")
	procGetNamedPipeHandleState = modPipeKernel32.NewProc("GetNamedPipeHandleStateW")
	procSetNamedPipeHandleState = modPipeKernel32.NewProc("SetNamedPipeHandleState")
)

// readBoundedTokenPipe switches the Windows pipe handle to PIPE_NOWAIT for the
// duration of the read so ReadFile never blocks past ctx cancellation or
// timeout even if another reader drains the pipe concurrently, then restores
// the original pipe mode before closing stdin.
func readBoundedTokenPipe(ctx context.Context, stdin *os.File, limit int, timeout time.Duration) ([]byte, error) {
	if timeout <= 0 {
		timeout = tokenPipeReadTimeout
	}
	handle := windows.Handle(stdin.Fd())
	origState, stateErr := getWindowsPipeState(handle)
	if stateErr != nil {
		_ = stdin.Close()
		return nil, stateErr
	}
	origMode := origState & (pipeModeNoWait | pipeReadModeMessage)
	wasNoWait := origMode&pipeModeNoWait != 0
	if !wasNoWait {
		if setErr := setWindowsPipeMode(handle, origMode|pipeModeNoWait); setErr != nil {
			_ = stdin.Close()
			return nil, setErr
		}
	}
	out, err := readBoundedWindowsPipeHandle(ctx, handle, limit, time.Now().Add(timeout))
	if !wasNoWait {
		_ = setWindowsPipeMode(handle, origMode)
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

func readBoundedWindowsPipeHandle(ctx context.Context, handle windows.Handle, limit int, deadline time.Time) ([]byte, error) {
	buf := make([]byte, 0, limit)
	chunk := make([]byte, limit)
	defer clear(chunk)

	for len(buf) < limit {
		if ctxErr := ctx.Err(); ctxErr != nil {
			clear(buf)
			return nil, ctxErr
		}
		n, eof, noData, readErr := readNonBlockingWindowsPipe(handle, chunk[:limit-len(buf)])
		if readErr != nil {
			clear(buf)
			return nil, readErr
		}
		if noData {
			if waitErr := waitWindowsPipeSlice(ctx, deadline); waitErr != nil {
				clear(buf)
				return nil, waitErr
			}
			continue
		}
		if eof || n == 0 {
			return buf, nil
		}
		buf = append(buf, chunk[:n]...)
		if bytes.IndexByte(buf, '\n') < 0 {
			continue
		}
		return appendWindowsPipePeek(handle, buf, chunk, limit)
	}
	return buf, nil
}

func readNonBlockingWindowsPipe(handle windows.Handle, dst []byte) (int, bool, bool, error) {
	var n uint32
	if err := windows.ReadFile(handle, dst, &n, nil); err != nil {
		if errors.Is(err, windows.ERROR_NO_DATA) {
			return 0, false, true, nil
		}
		if errors.Is(err, windows.ERROR_BROKEN_PIPE) || errors.Is(err, windows.ERROR_PIPE_NOT_CONNECTED) {
			return 0, true, false, nil
		}
		return 0, false, false, err
	}
	return int(n), n == 0, false, nil
}

// Stop at the first newline without waiting for EOF; do one non-blocking read
// to catch any extra bytes already buffered in the pipe (for multi-line rejection).
func appendWindowsPipePeek(handle windows.Handle, buf, chunk []byte, limit int) ([]byte, error) {
	if len(buf) >= limit {
		return buf, nil
	}
	extraRead, eof, noData, extraErr := readNonBlockingWindowsPipe(handle, chunk[:limit-len(buf)])
	if extraErr != nil {
		clear(buf)
		return nil, extraErr
	}
	if eof || noData || extraRead == 0 {
		return buf, nil
	}
	return append(buf, chunk[:extraRead]...), nil
}

func getWindowsPipeState(handle windows.Handle) (uint32, error) {
	var state uint32
	r1, _, callErr := procGetNamedPipeHandleState.Call(
		uintptr(handle),
		uintptr(unsafe.Pointer(&state)), //nolint:gosec // G103: Win32 GetNamedPipeHandleStateW requires pointer to output DWORD.
		0,
		0,
		0,
		0,
		0,
	)
	if r1 != 0 {
		return state, nil
	}
	return 0, callErr
}

func setWindowsPipeMode(handle windows.Handle, mode uint32) error {
	r1, _, callErr := procSetNamedPipeHandleState.Call(
		uintptr(handle),
		uintptr(unsafe.Pointer(&mode)), //nolint:gosec // G103: Win32 SetNamedPipeHandleState requires pointer to mode DWORD.
		0,
		0,
	)
	if r1 != 0 {
		return nil
	}
	return callErr
}

func waitWindowsPipeSlice(ctx context.Context, deadline time.Time) error {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return errTokenPipeTimeout
	}
	timer := time.NewTimer(min(remaining, winPipePollSlice))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
