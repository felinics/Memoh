package terminal

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
)

// outputBudget accounts only for daemon-owned stdout and stderr. Zero leaves
// that limit disabled. Reserve before writing so concurrent pipes cannot each
// consume the last bytes. Never hold the budget lock during file I/O.
type outputBudget struct {
	mu                      sync.Mutex
	perCommand, total, used int64
}

// A capture owns the output of one non-interactive command. Without a
// budget the process writes directly to its files.
type capture struct {
	budget     *outputBudget
	used       int64 // guarded by budget.mu
	readers    [2]*os.File
	done       sync.WaitGroup
	incomplete atomic.Bool
}

// SetOutputLimits configures capture after recovery and before serving any
// commands. Files from earlier runs count toward the shared budget.
func (m *Manager) SetOutputLimits(command, total int64, retain bool) error {
	if command < 0 || total < 0 {
		return errors.New("terminal: negative output limit")
	}
	m.retain = retain
	if command == 0 && total == 0 {
		return nil
	}
	b := &outputBudget{perCommand: command, total: total}
	if total > 0 {
		if err := b.measure(m.outputDir); err != nil {
			return err
		}
	}
	m.budget = b
	return nil
}

func (b *outputBudget) measure(dir string) error {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || ValidateID(entry.Name()) != nil {
			continue
		}
		files, readErr := fs.ReadDir(root.FS(), entry.Name())
		if readErr != nil {
			return readErr
		}
		if err = b.measureStreams(root, entry.Name()); err != nil {
			return err
		}
		for _, file := range files {
			if file.IsDir() && strings.HasPrefix(file.Name(), ".expire-") {
				if err = b.measureStreams(root, filepath.Join(entry.Name(), file.Name())); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (b *outputBudget) measureStreams(root *os.Root, dir string) error {
	for _, name := range []string{stdoutFile, stderrFile} {
		info, statErr := root.Lstat(filepath.Join(dir, name))
		if errors.Is(statErr, fs.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return statErr
		}
		if !info.Mode().IsRegular() || info.Size() > math.MaxInt64-b.used {
			return errors.New("terminal: invalid stored output")
		}
		b.used += info.Size()
	}
	return nil
}

func (b *outputBudget) reserve(c *capture, n int64) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.perCommand > 0 {
		n = min(n, b.perCommand-c.used)
	}
	if b.total > 0 {
		n = min(n, max(0, b.total-b.used))
		b.used += n
	}
	c.used += n
	return n
}

func (b *outputBudget) release(n int64) {
	if b == nil || b.total == 0 {
		return
	}
	b.mu.Lock()
	b.used = max(0, b.used-n)
	b.mu.Unlock()
}

func (m *Manager) captureOutput(ctx context.Context, id string, spec *proc.Spec) (*capture, error) {
	stdout, stderr, err := m.createOutput(id)
	if err != nil {
		return nil, err
	}
	if m.retain {
		err = m.registerOutput(ctx, id, stdout, stderr)
	}
	c := &capture{budget: m.budget}
	if err == nil {
		if c.piped() {
			err = c.pipeOutput(spec, stdout, stderr)
		} else {
			spec.Stdout, spec.Stderr = stdout, stderr
		}
	}
	if err != nil {
		_ = stdout.Close()
		_ = stderr.Close()
		return nil, err
	}
	return c, nil
}

func (m *Manager) registerOutput(ctx context.Context, id string, stdout, stderr *os.File) error {
	out, err := outputKey(stdout)
	if err != nil {
		return err
	}
	errOut, err := outputKey(stderr)
	if err != nil {
		return err
	}
	return m.store.RegisterOutput(ctx, store.OutputFiles{ID: id, Stdout: out, Stderr: errOut})
}

func (c *capture) piped() bool { return c != nil && c.budget != nil }

// Drain both streams even after the quota is exhausted so a full pipe
// cannot prevent the command from exiting.
func (c *capture) pipeOutput(spec *proc.Spec, stdout, stderr *os.File) error {
	out, outWriter, err := os.Pipe()
	if err != nil {
		return err
	}
	errOut, errWriter, err := os.Pipe()
	if err != nil {
		_ = out.Close()
		_ = outWriter.Close()
		return err
	}
	c.readers = [2]*os.File{out, errOut}
	spec.Stdout, spec.Stderr = outWriter, errWriter
	c.done.Go(func() { c.drain(out, stdout) })
	c.done.Go(func() { c.drain(errOut, stderr) })
	return nil
}

func (c *capture) drain(src, dst *os.File) {
	defer func() {
		_ = src.Close()
		if dst.Close() != nil {
			c.incomplete.Store(true)
		}
	}()
	var buf [32 << 10]byte
	discard := false
	for {
		n, err := src.Read(buf[:])
		if n > 0 && !discard {
			allowed := c.budget.reserve(c, int64(n))
			if allowed < int64(n) {
				c.incomplete.Store(true)
				discard = true
			}
			if allowed > 0 {
				written, writeErr := dst.Write(buf[:allowed])
				if writeErr != nil || int64(written) != allowed {
					c.budget.release(allowed - int64(written))
					c.incomplete.Store(true)
					discard = true
				}
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				c.incomplete.Store(true)
			}
			return
		}
	}
}

// A detached descendant may keep a pipe open after the process group exits.
func (c *capture) finish() bool {
	if !c.piped() {
		return false
	}
	timer := time.AfterFunc(2*time.Second, func() {
		for _, reader := range c.readers {
			_ = reader.Close()
		}
	})
	defer timer.Stop()
	c.done.Wait()
	return c.incomplete.Load()
}
