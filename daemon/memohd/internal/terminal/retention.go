package terminal

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
)

// TrimOutput removes only the two known streams of a confirmed, finished
// terminal. A failed removal leaves a receipt for the next pass.
func (m *Manager) TrimOutput(ctx context.Context, before time.Time) error {
	var after store.OutputFiles
	var failed error
	for {
		page, err := m.store.ExpiredOutput(ctx, before, after)
		if err != nil || len(page) == 0 {
			return errors.Join(failed, err)
		}
		for _, f := range page {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err = m.trimOne(ctx, f); err != nil && failed == nil {
				failed = err
			}
			after = f
		}
	}
}

func (m *Manager) trimOne(ctx context.Context, f store.OutputFiles) error {
	id := f.ID
	if err := ValidateID(id); err != nil {
		return err
	}
	defer m.lock(id)()
	m.mu.Lock()
	running := m.running[id] != nil
	m.mu.Unlock()
	if running {
		return nil
	}
	if err := m.unlinkStreams(f); err != nil {
		return err
	}
	return m.store.ForgetOutput(ctx, f)
}

func (m *Manager) unlinkStreams(f store.OutputFiles) error {
	id := f.ID
	info, err := os.Lstat(m.outputDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fs.ErrInvalid
	}
	root, err := os.OpenRoot(m.outputDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	entry, err := root.Lstat(id)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !entry.IsDir() {
		return fs.ErrInvalid
	}
	dir, err := root.OpenRoot(id)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if err = m.trimDirectory(dir, entry, f); err != nil {
		return err
	}
	if now, statErr := root.Lstat(id); statErr == nil && os.SameFile(entry, now) {
		_ = root.Remove(id)
	}
	return nil
}

func (m *Manager) trimDirectory(dir *os.Root, entry fs.FileInfo, f store.OutputFiles) error {
	current, err := dir.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(entry, current) || ValidateID(f.Stage) != nil {
		return fs.ErrInvalid
	}
	// The private staging name survives crashes. Recheck each file after
	// moving it away from the public stream name, never unlink that name.
	stage := ".expire-" + f.Stage
	if err = dir.Mkdir(stage, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	staging, err := dir.Lstat(stage)
	if err != nil {
		return err
	}
	if !staging.IsDir() {
		return fs.ErrInvalid
	}
	if err = m.trimStream(dir, stage, stdoutFile, f.Stdout, f.AckedAt); err != nil {
		return err
	}
	if err = m.trimStream(dir, stage, stderrFile, f.Stderr, f.AckedAt); err != nil {
		return err
	}
	_ = dir.Remove(stage)
	return nil
}

func (m *Manager) trimStream(dir *os.Root, stage, name, key string, ackedAt int64) error {
	moved := filepath.Join(stage, name)
	if _, err := dir.Lstat(moved); errors.Is(err, fs.ErrNotExist) {
		// Leave previously replaced files exactly where they were found.
		if _, err = checkedOutput(dir, name, key, ackedAt); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		if err = dir.Rename(name, moved); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	size, err := checkedOutput(dir, moved, key, ackedAt)
	if err != nil {
		// A concurrent replacement may have won the rename. Restore it only
		// if the original path is free. Otherwise leave the staged data intact.
		if info, e := dir.Lstat(moved); e == nil && info.Mode().IsRegular() && dir.Link(moved, name) == nil {
			_ = dir.Remove(moved)
		}
		return fmt.Errorf("terminal: staged output changed at %s: %w", moved, err)
	}
	if err = dir.Remove(moved); err != nil {
		return err
	}
	m.budget.release(size)
	return nil
}

func checkedOutput(dir *os.Root, name, key string, ackedAt int64) (int64, error) {
	info, err := dir.Lstat(name)
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() || info.ModTime().UnixNano() > ackedAt {
		return 0, fs.ErrInvalid
	}
	file, err := dir.Open(name)
	if err != nil {
		return 0, err
	}
	defer func() { _ = file.Close() }()
	actual, err := outputKey(file)
	if err != nil || actual != key {
		return 0, fs.ErrInvalid
	}
	return info.Size(), nil
}
