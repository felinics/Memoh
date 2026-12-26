//go:build linux || darwin

package proc

import (
	"fmt"
	"os"

	"github.com/creack/pty"
)

// PTY is the daemon side of an interactive process's pseudo-terminal.
type PTY struct {
	f *os.File
}

// Read reads terminal output.
func (t *PTY) Read(b []byte) (int, error) {
	return t.f.Read(b)
}

// Write writes terminal input.
func (t *PTY) Write(b []byte) (int, error) {
	return t.f.Write(b)
}

// Resize changes the terminal size; the kernel notifies the foreground
// process group with SIGWINCH.
func (t *PTY) Resize(size Size) error {
	if err := pty.Setsize(t.f, &pty.Winsize{Rows: size.Rows, Cols: size.Cols}); err != nil {
		return fmt.Errorf("proc: resize pty: %w", err)
	}
	return nil
}

// Close closes the daemon side of the terminal.
func (t *PTY) Close() error {
	return t.f.Close()
}

// openPTY opens a pseudo-terminal of the given size and returns the daemon
// side and the terminal side.
func openPTY(size Size) (*PTY, *os.File, error) {
	ptmx, tty, err := pty.Open()
	if err != nil {
		return nil, nil, fmt.Errorf("proc: open pty: %w", err)
	}
	t := &PTY{f: ptmx}
	if err := t.Resize(size); err != nil {
		_ = ptmx.Close()
		_ = tty.Close()
		return nil, nil, err
	}
	return t, tty, nil
}
