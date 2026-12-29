//go:build windows

package proc

import (
	"errors"
	"fmt"
	"math"
	"os"
	"sync"

	"golang.org/x/sys/windows"
)

// PTY is the daemon side of an interactive process's pseudo console
// (ConPTY). ClosePseudoConsole may wait until pending output has been read,
// so keep reading output until Close returns.
type PTY struct {
	mu      sync.Mutex
	console windows.Handle
	in      *os.File
	out     *os.File
}

// Read reads console output.
func (t *PTY) Read(b []byte) (int, error) {
	return t.out.Read(b)
}

// Write writes console input.
func (t *PTY) Write(b []byte) (int, error) {
	return t.in.Write(b)
}

// Resize changes the console size seen by the process.
func (t *PTY) Resize(size Size) error {
	coord, err := consoleCoord(size)
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.console == 0 {
		return os.ErrClosed
	}
	if err := windows.ResizePseudoConsole(t.console, coord); err != nil {
		return fmt.Errorf("proc: resize pseudo console: %w", err)
	}
	return nil
}

// Close also works when no reader was started: disconnect output before
// waiting for the console host, which might be blocked on a full pipe.
func (t *PTY) Close() error {
	err := t.out.Close()
	t.closeConsole()
	return errors.Join(err, t.in.Close())
}

func (t *PTY) closeConsole() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.console != 0 {
		windows.ClosePseudoConsole(t.console)
		t.console = 0
	}
}

// openPTY creates a pseudo console of the given size.
func openPTY(size Size) (*PTY, error) {
	coord, err := consoleCoord(size)
	if err != nil {
		return nil, err
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("proc: create console input pipe: %w", err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		return nil, fmt.Errorf("proc: create console output pipe: %w", err)
	}
	var console windows.Handle
	err = windows.CreatePseudoConsole(coord, windows.Handle(inR.Fd()), windows.Handle(outW.Fd()), 0, &console)
	// The pseudo console keeps its own duplicates of these ends.
	_ = inR.Close()
	_ = outW.Close()
	if err != nil {
		_ = inW.Close()
		_ = outR.Close()
		return nil, fmt.Errorf("proc: create pseudo console: %w", err)
	}
	return &PTY{console: console, in: inW, out: outR}, nil
}

func consoleCoord(size Size) (windows.Coord, error) {
	if size.Cols == 0 || size.Rows == 0 || size.Cols > math.MaxInt16 || size.Rows > math.MaxInt16 {
		return windows.Coord{}, fmt.Errorf("proc: console size %dx%d out of range", size.Cols, size.Rows)
	}
	return windows.Coord{X: int16(size.Cols), Y: int16(size.Rows)}, nil
}
