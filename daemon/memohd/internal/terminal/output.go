package terminal

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

// Output files of a non-interactive command, in the terminal's directory
// under the output directory.
const (
	stdoutFile = "stdout"
	stderrFile = "stderr"
)

// ReadOutputAt reads at most limit bytes of a terminal's output channel from
// offset without waiting for commands on the terminal.
func (m *Manager) ReadOutputAt(terminalID string, ch upstream.Channel, offset int64, limit int) ([]byte, error) {
	if err := ValidateID(terminalID); err != nil {
		return nil, err
	}
	name, err := channelFile(ch)
	if err != nil || offset < 0 || limit <= 0 {
		return nil, fmt.Errorf("%w: %s at %d", ErrInvalidChannel, ch, offset)
	}
	root, err := os.OpenRoot(m.outputDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrUnknownTerminal
	}
	if err != nil {
		return nil, fmt.Errorf("terminal: open output directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(filepath.Join(terminalID, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrUnknownTerminal
	}
	if err != nil {
		return nil, fmt.Errorf("terminal: open output of %s: %w", terminalID, err)
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, limit)
	n, err := f.ReadAt(buf, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("terminal: read output of %s: %w", terminalID, err)
	}
	return buf[:n], nil
}

// createOutput creates empty output files for a terminal.
func (m *Manager) createOutput(id string) (*os.File, *os.File, error) {
	if err := os.MkdirAll(m.outputDir, 0o700); err != nil {
		return nil, nil, fmt.Errorf("terminal: create output directory: %w", err)
	}
	root, err := os.OpenRoot(m.outputDir)
	if err != nil {
		return nil, nil, fmt.Errorf("terminal: open output directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	if mkErr := root.Mkdir(id, 0o700); mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
		return nil, nil, fmt.Errorf("terminal: create output directory of %s: %w", id, mkErr)
	}
	// The command and its background processes append to the files, each
	// write landing at the current end.
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC | os.O_APPEND
	if m.retain {
		flags |= os.O_EXCL
	}
	stdout, err := root.OpenFile(filepath.Join(id, stdoutFile), flags, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("terminal: create stdout of %s: %w", id, err)
	}
	stderr, err := root.OpenFile(filepath.Join(id, stderrFile), flags, 0o600)
	if err != nil {
		_ = stdout.Close()
		return nil, nil, fmt.Errorf("terminal: create stderr of %s: %w", id, err)
	}
	return stdout, stderr, nil
}

func (m *Manager) removeOutput(id string) error {
	root, err := os.OpenRoot(m.outputDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("terminal: open output directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	if err := root.RemoveAll(id); err != nil {
		return fmt.Errorf("terminal: remove output of %s: %w", id, err)
	}
	return nil
}

// outputEnd returns the current lengths of a terminal's output files, or nil
// if the terminal has none.
func (m *Manager) outputEnd(id string, incomplete bool) *upstream.OutputEnd {
	root, err := os.OpenRoot(m.outputDir)
	if err != nil {
		return nil
	}
	defer func() { _ = root.Close() }()
	stdout, err := root.Stat(filepath.Join(id, stdoutFile))
	if err != nil {
		return nil
	}
	stderr, err := root.Stat(filepath.Join(id, stderrFile))
	if err != nil {
		return nil
	}
	return &upstream.OutputEnd{Stdout: stdout.Size(), Stderr: stderr.Size(), Incomplete: incomplete}
}

func channelFile(ch upstream.Channel) (string, error) {
	switch ch {
	case upstream.ChannelStdout:
		return stdoutFile, nil
	case upstream.ChannelStderr:
		return stderrFile, nil
	default:
		return "", ErrInvalidChannel
	}
}
