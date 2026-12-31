//go:build windows

package cliapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	winConsoleKeyEvent      uint16 = 0x0001
	winConsoleWriteChunkMax int    = 1024
	winConsolePollMS        uint32 = 100
	winConsoleDrainIdleMS   uint32 = 50
)

var (
	modConfirmationKernel32 = windows.NewLazySystemDLL("kernel32.dll")
	procReadConsoleInputW   = modConfirmationKernel32.NewProc("ReadConsoleInputW")
)

// consoleInputRecord matches Win32 INPUT_RECORD for KEY_EVENT records.
type consoleInputRecord struct {
	eventType       uint16
	_               uint16
	keyDown         int32
	repeatCount     uint16
	virtualKeyCode  uint16
	virtualScanCode uint16
	unicodeChar     uint16
	controlKeyState uint32
}

func confirmReplacement(ctx context.Context, s replacementSummary) error {
	accepted, err := promptControllingTerminalYesNo(ctx, formatReplacementPrompt(s))
	if err != nil {
		return mapReplacementPromptErrorWindows(err)
	}
	if !accepted {
		return ErrReplacementDeclined
	}
	return nil
}

func hasControllingTerminal() bool {
	conIn, _, err := openConsoleHandle("CONIN$")
	if err != nil {
		return false
	}
	_ = windows.CloseHandle(conIn)
	conOut, _, err := openConsoleHandle("CONOUT$")
	if err != nil {
		return false
	}
	_ = windows.CloseHandle(conOut)
	return true
}

func promptControllingTerminalYesNo(ctx context.Context, prompt string) (bool, error) {
	if ctx.Err() != nil {
		return false, context.Canceled
	}
	conIn, oldInMode, err := openConsoleHandle("CONIN$")
	if err != nil {
		return false, errNoControllingTerminal
	}
	defer func() { _ = windows.CloseHandle(conIn) }()

	conOut, _, err := openConsoleHandle("CONOUT$")
	if err != nil {
		return false, errNoControllingTerminal
	}
	defer func() { _ = windows.CloseHandle(conOut) }()

	newInMode := oldInMode &^ windows.ENABLE_ECHO_INPUT
	if modeErr := windows.SetConsoleMode(conIn, newInMode); modeErr != nil {
		return false, errNoControllingTerminal
	}
	defer func() {
		_ = writeConsoleText(conOut, "\r\n")
		_ = windows.SetConsoleMode(conIn, oldInMode)
	}()

	rawPrompt := strings.ReplaceAll(prompt, "\n", "\r\n")
	if writeErr := writeConsoleText(conOut, rawPrompt); writeErr != nil {
		return false, errors.New("console write failed")
	}
	line, err := readConfirmationLineWindows(ctx, conIn)
	if err != nil {
		return false, err
	}
	return parseConfirmationAnswer(line), nil
}

func mapReplacementPromptErrorWindows(err error) error {
	switch {
	case errors.Is(err, errNoControllingTerminal):
		return nonInteractiveConfirmationError()
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("%w: interrupted", ErrReplacementDeclined)
	case errors.Is(err, io.EOF):
		return fmt.Errorf("%w: console closed before confirmation", ErrReplacementDeclined)
	case errors.Is(err, errConfirmationOverflow):
		return fmt.Errorf("%w: response too long", ErrReplacementDeclined)
	default:
		return fmt.Errorf("%w: %w", ErrReplacementDeclined, err)
	}
}

func openConsoleHandle(name string) (windows.Handle, uint32, error) {
	pathPtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, 0, err
	}
	h, err := windows.CreateFile(
		pathPtr,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil,
		windows.OPEN_EXISTING,
		0,
		0,
	)
	if err != nil {
		return 0, 0, err
	}
	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		_ = windows.CloseHandle(h)
		return 0, 0, err
	}
	return h, mode, nil
}

func writeConsoleText(h windows.Handle, text string) error {
	encoded := utf16.Encode([]rune(text))
	for len(encoded) > 0 {
		chunkLen := min(len(encoded), winConsoleWriteChunkMax)
		var written uint32
		if err := windows.WriteConsole(h, &encoded[0], uint32(chunkLen), &written, nil); err != nil {
			return err
		}
		if written == 0 {
			return windows.ERROR_WRITE_FAULT
		}
		encoded = encoded[written:]
	}
	return nil
}

func readConfirmationLineWindows(ctx context.Context, conIn windows.Handle) (string, error) {
	buf := make([]byte, 0, maxConfirmationLineBytes)
	defer clear(buf)
	var rec consoleInputRecord
	defer func() { rec = consoleInputRecord{} }()

	for {
		if err := waitConsoleInput(ctx, conIn); err != nil {
			return "", err
		}
		count, err := readConsoleInputRecord(conIn, &rec)
		if err != nil {
			return "", io.EOF
		}
		if count == 0 || rec.eventType != winConsoleKeyEvent || rec.keyDown == 0 || rec.unicodeChar == 0 {
			continue
		}
		line, done, overflow, err := applyConsoleKey(&buf, rec)
		if err != nil {
			return "", err
		}
		if overflow {
			clear(buf)
			drainOverflowConsole(ctx, conIn)
			return "", errConfirmationOverflow
		}
		if done {
			return line, nil
		}
	}
}

func applyConsoleKey(buf *[]byte, rec consoleInputRecord) (string, bool, bool, error) {
	repeat := max(int(rec.repeatCount), 1)
	if repeat > maxConfirmationLineBytes+1 {
		return "", false, true, nil
	}
	ch := rec.unicodeChar
	switch ch {
	case 0x03:
		return "", false, false, context.Canceled
	case 0x1a:
		return "", false, false, io.EOF
	case '\r', '\n':
		return string(*buf), true, false, nil
	case '\b':
		for range repeat {
			if len(*buf) > 0 {
				(*buf)[len(*buf)-1] = 0
				*buf = (*buf)[:len(*buf)-1]
			}
		}
		return "", false, false, nil
	default:
		var encoded [utf8.UTFMax]byte
		n := utf8.EncodeRune(encoded[:], rune(ch))
		for range repeat {
			if len(*buf)+n > maxConfirmationLineBytes {
				return "", false, true, nil
			}
			*buf = append(*buf, encoded[:n]...)
		}
		return "", false, false, nil
	}
}

func waitConsoleInput(ctx context.Context, conIn windows.Handle) error {
	for {
		if ctx.Err() != nil {
			return context.Canceled
		}
		state, err := windows.WaitForSingleObject(conIn, winConsolePollMS)
		if err != nil {
			return io.EOF
		}
		switch state {
		case windows.WAIT_OBJECT_0:
			return nil
		case uint32(windows.WAIT_TIMEOUT):
			continue
		default:
			return io.EOF
		}
	}
}

func drainOverflowConsole(ctx context.Context, conIn windows.Handle) {
	var rec consoleInputRecord
	defer func() { rec = consoleInputRecord{} }()
	for range maxConfirmationDrainBytes {
		if ctx.Err() != nil {
			return
		}
		state, err := windows.WaitForSingleObject(conIn, winConsoleDrainIdleMS)
		if err != nil || state != windows.WAIT_OBJECT_0 {
			return
		}
		count, err := readConsoleInputRecord(conIn, &rec)
		if err != nil || count == 0 {
			return
		}
		if rec.eventType == winConsoleKeyEvent && rec.keyDown != 0 {
			if rec.unicodeChar == '\r' || rec.unicodeChar == '\n' || rec.unicodeChar == 0x03 || rec.unicodeChar == 0x1a {
				return
			}
		}
	}
}

func readConsoleInputRecord(h windows.Handle, rec *consoleInputRecord) (uint32, error) {
	var count uint32
	r1, _, callErr := procReadConsoleInputW.Call(
		uintptr(h),
		uintptr(unsafe.Pointer(rec)), //nolint:gosec // G103: Win32 ReadConsoleInputW ABI writes into INPUT_RECORD.
		1,
		uintptr(unsafe.Pointer(&count)), //nolint:gosec // G103: Win32 ReadConsoleInputW ABI writes record count.
	)
	if r1 == 0 {
		return 0, callErr
	}
	return count, nil
}
