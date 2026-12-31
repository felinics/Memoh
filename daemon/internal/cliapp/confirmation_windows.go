//go:build windows

package cliapp

import (
	"context"
	"fmt"
	"io"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/felinics/memoh/v2/cli/memohcli"
)

const (
	winConsoleKeyEvent      uint16 = 0x0001
	winConsoleWriteChunkMax int    = 1024
	winConsolePollMS        uint32 = 100
	maxConsoleDrainEvents   int    = maxConfirmationDrainBytes * 4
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

type windowsConsoleIO interface {
	writeText(text string) error
	pollReady(timeoutMS uint32) (bool, error)
	readRecord(rec *consoleInputRecord) (uint32, error)
}

type win32ConsoleIO struct {
	conIn  windows.Handle
	conOut windows.Handle
}

func (c win32ConsoleIO) writeText(text string) error {
	if err := writeConsoleText(c.conOut, text); err != nil {
		return fmt.Errorf("console write failed: %w", errTTYIO)
	}
	return nil
}

func (c win32ConsoleIO) pollReady(timeoutMS uint32) (bool, error) {
	state, err := windows.WaitForSingleObject(c.conIn, timeoutMS)
	if err != nil {
		return false, fmt.Errorf("console wait failed: %w", errTTYIO)
	}
	switch state {
	case windows.WAIT_OBJECT_0:
		return true, nil
	case uint32(windows.WAIT_TIMEOUT):
		return false, nil
	default:
		return false, fmt.Errorf("console wait failed: %w", errTTYIO)
	}
}

func (c win32ConsoleIO) readRecord(rec *consoleInputRecord) (uint32, error) {
	count, err := readConsoleInputRecord(c.conIn, rec)
	if err != nil {
		return 0, fmt.Errorf("console read failed: %w", errTTYIO)
	}
	return count, nil
}

func confirmReplacement(ctx context.Context, s replacementSummary) error {
	accepted, err := promptControllingTerminalYesNo(ctx, buildReplacementPrompt(s))
	if err != nil {
		return mapReplacementPromptError(err)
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

func promptControllingTerminalYesNo(ctx context.Context, prompt confirmationPrompt) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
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

	return runPromptWithConsoleHandles(ctx, conIn, conOut, oldInMode, prompt)
}

func runPromptWithConsoleHandles(
	ctx context.Context,
	conIn, conOut windows.Handle,
	oldInMode uint32,
	prompt confirmationPrompt,
) (bool, error) {
	newInMode := oldInMode &^ (windows.ENABLE_ECHO_INPUT | windows.ENABLE_LINE_INPUT | windows.ENABLE_PROCESSED_INPUT)
	if modeErr := windows.SetConsoleMode(conIn, newInMode); modeErr != nil {
		return false, errNoControllingTerminal
	}
	restored := false
	needTrailingCRLF := false
	defer func() {
		if !restored {
			_ = windows.SetConsoleMode(conIn, oldInMode)
		}
	}()
	defer func() {
		if needTrailingCRLF {
			_ = writeConsoleText(conOut, "\r\n")
		}
	}()

	cio := win32ConsoleIO{conIn: conIn, conOut: conOut}
	accepted, runErr := runWindowsConfirmationSession(ctx, cio, prompt, &needTrailingCRLF)
	if needTrailingCRLF {
		_ = writeConsoleText(conOut, "\r\n")
		needTrailingCRLF = false
	}
	restoreErr := windows.SetConsoleMode(conIn, oldInMode)
	restored = true
	if runErr != nil {
		return false, runErr
	}
	if restoreErr != nil {
		return false, fmt.Errorf("console restore failed: %w", errTTYIO)
	}
	return accepted, nil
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

func runWindowsConfirmationSession(
	ctx context.Context,
	cio windowsConsoleIO,
	prompt confirmationPrompt,
	needTrailingCRLF *bool,
) (bool, error) {
	if prompt.Body != "" {
		*needTrailingCRLF = true
		if err := cio.writeText(normalizeCRLF(prompt.Body)); err != nil {
			return false, err
		}
	}
	discardEndedCR, err := drainPrePromptWindows(ctx, cio, needTrailingCRLF)
	if err != nil {
		return false, err
	}
	*needTrailingCRLF = true
	if err := cio.writeText(prompt.questionLine()); err != nil {
		return false, err
	}
	return readConfirmationEditorWindows(ctx, cio, prompt, discardEndedCR)
}

// drainPrePromptWindows drains already-queued console key events with a zero
// timeout without invoking FlushConsoleInputBuffer.
func drainPrePromptWindows(ctx context.Context, cio windowsConsoleIO, needTrailingCRLF *bool) (bool, error) {
	var rec consoleInputRecord
	defer func() { rec = consoleInputRecord{} }()

	drainedAny := false
	sawCompleteLine := false
	openHalfLine := false
	for range maxConsoleDrainEvents {
		b, hasKey, queueEmpty, err := readPrePromptConsoleKey(ctx, cio, &rec)
		if err != nil {
			return false, err
		}
		if queueEmpty {
			return finalizePrePromptDrainWindows(ctx, cio, drainedAny, sawCompleteLine, openHalfLine, needTrailingCRLF)
		}
		if !hasKey {
			continue
		}
		drainedAny = true
		if b == '\r' || b == '\n' {
			sawCompleteLine = true
			openHalfLine = false
		} else {
			openHalfLine = true
		}
	}
	return false, fmt.Errorf("pre-prompt console input flood: %w", errTTYIO)
}

func readPrePromptConsoleKey(
	ctx context.Context,
	cio windowsConsoleIO,
	rec *consoleInputRecord,
) (byte, bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, false, err
	}
	ready, err := cio.pollReady(0)
	if err != nil {
		return 0, false, false, err
	}
	if !ready {
		return 0, false, true, nil
	}
	count, err := cio.readRecord(rec)
	if err != nil {
		return 0, false, false, err
	}
	if count == 0 {
		return 0, false, true, nil
	}
	if !isActionableConsoleKey(*rec) {
		return 0, false, false, nil
	}
	if int(rec.repeatCount) > maxConfirmationDrainBytes {
		return 0, false, false, memohcli.ErrConfirmationInvalidInput
	}
	b, err := translateConsoleChar(rec.unicodeChar)
	if err != nil {
		return 0, false, false, err
	}
	return b, true, false, nil
}

func finalizePrePromptDrainWindows(
	ctx context.Context,
	cio windowsConsoleIO,
	drainedAny, sawCompleteLine, openHalfLine bool,
	needTrailingCRLF *bool,
) (bool, error) {
	if !drainedAny {
		return false, nil
	}
	*needTrailingCRLF = true
	if openHalfLine {
		if err := cio.writeText(confirmationPreInputPartMsg); err != nil {
			return false, err
		}
		return discardUntilLineEndWindows(ctx, cio)
	}
	if sawCompleteLine {
		if err := cio.writeText(confirmationPreInputLineMsg); err != nil {
			return false, err
		}
	}
	return false, nil
}

func discardUntilLineEndWindows(ctx context.Context, cio windowsConsoleIO) (bool, error) {
	var rec consoleInputRecord
	defer func() { rec = consoleInputRecord{} }()

	for range maxConsoleDrainEvents {
		if err := waitConsoleInput(ctx, cio); err != nil {
			return false, err
		}
		count, err := cio.readRecord(&rec)
		if err != nil {
			return false, err
		}
		if count == 0 || !isActionableConsoleKey(rec) {
			continue
		}
		b, err := translateConsoleChar(rec.unicodeChar)
		if err != nil {
			return false, err
		}
		if b == '\r' {
			return true, nil
		}
		if b == '\n' {
			return false, nil
		}
	}
	return false, fmt.Errorf("pre-prompt console discard exceeded limit: %w", errTTYIO)
}

func readConfirmationEditorWindows(
	ctx context.Context,
	cio windowsConsoleIO,
	prompt confirmationPrompt,
	discardEndedCR bool,
) (bool, error) {
	ed := newConfirmationEditor(prompt)
	defer ed.resetMemory()
	if discardEndedCR {
		ed.setPendingCR()
	}
	var rec consoleInputRecord
	defer func() { rec = consoleInputRecord{} }()

	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		ready, err := cio.pollReady(0)
		if err != nil {
			return false, err
		}
		if !ready {
			if echo := ed.syncEcho(); len(echo) > 0 {
				if writeErr := cio.writeText(string(echo)); writeErr != nil {
					return false, writeErr
				}
			}
			if waitErr := waitConsoleInput(ctx, cio); waitErr != nil {
				return false, waitErr
			}
			continue
		}
		count, err := cio.readRecord(&rec)
		if err != nil {
			return false, err
		}
		if count == 0 || !isActionableConsoleKey(rec) {
			continue
		}
		done, accepted, err := applyConsoleRecord(cio, prompt, &ed, rec)
		if err != nil || done {
			return accepted, err
		}
	}
}

func applyConsoleRecord(
	cio windowsConsoleIO,
	prompt confirmationPrompt,
	ed *confirmationEditor,
	rec consoleInputRecord,
) (bool, bool, error) {
	repeat := max(int(rec.repeatCount), 1)
	if repeat > maxConfirmationDrainBytes {
		return true, false, memohcli.ErrConfirmationInvalidInput
	}
	b, err := translateConsoleChar(rec.unicodeChar)
	if err != nil {
		return true, false, err
	}
	for range repeat {
		step := ed.feed(b)
		if step.err != nil {
			return true, false, step.err
		}
		if step.retry {
			if writeErr := cio.writeText(formatRetryOutput(prompt, step.eraseCount)); writeErr != nil {
				return true, false, writeErr
			}
			continue
		}
		if step.decision != confirmPending {
			if echo := ed.syncEcho(); len(echo) > 0 {
				if writeErr := cio.writeText(string(echo)); writeErr != nil {
					return true, false, writeErr
				}
			}
			return true, step.decision == confirmAccepted, nil
		}
	}
	return false, false, nil
}

func isActionableConsoleKey(rec consoleInputRecord) bool {
	return rec.eventType == winConsoleKeyEvent && rec.keyDown != 0 && rec.unicodeChar != 0
}

func translateConsoleChar(ch uint16) (byte, error) {
	switch ch {
	case 0x03:
		return 0, context.Canceled
	case 0x04, 0x1a:
		return 0, io.EOF
	default:
		if ch < 0x80 {
			return byte(ch), nil
		}
		return 0xff, nil
	}
}

func waitConsoleInput(ctx context.Context, cio windowsConsoleIO) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ready, err := cio.pollReady(winConsolePollMS)
		if err != nil {
			return err
		}
		if ready {
			return nil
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
