package db

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	opOpen    = "open"
	opReadDir = "readdir"
	opStat    = "stat"
)

type mergedMigrationEntry struct {
	source fs.FS
	entry  fs.DirEntry
}

type mergedMigrationFS struct {
	files   map[string]mergedMigrationEntry
	entries []fs.DirEntry
}

type mergedRootDirFile struct {
	entries []fs.DirEntry
	offset  int
}

type mergedRootDirInfo struct{}

// MergeMigrationFS combines top-level SQL migration files from multiple fs.FS sources
// into a single flat read-only filesystem for unified Goose execution.
// It fails closed if no sources are provided, any source is nil or contains zero SQL files,
// any source contains a non-hidden subdirectory, any SQL file lacks a positive numeric Goose
// version prefix with a non-empty slug, or any filename or numeric version collides across sources.
func MergeMigrationFS(sources ...fs.FS) (fs.FS, error) {
	if len(sources) == 0 {
		return nil, errors.New("db: merge migration fs requires at least one source")
	}

	files := make(map[string]mergedMigrationEntry)
	seenVersions := make(map[int64]string)

	for idx, src := range sources {
		if err := collectMergedMigrationSource(idx, src, files, seenVersions); err != nil {
			return nil, err
		}
	}

	entries := make([]fs.DirEntry, 0, len(files))
	for _, item := range files {
		entries = append(entries, item.entry)
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int {
		return strings.Compare(a.Name(), b.Name())
	})

	return &mergedMigrationFS{
		files:   files,
		entries: entries,
	}, nil
}

func collectMergedMigrationSource(
	idx int,
	src fs.FS,
	files map[string]mergedMigrationEntry,
	seenVersions map[int64]string,
) error {
	if src == nil {
		return fmt.Errorf("db: merge migration fs source %d is nil", idx)
	}
	dirEntries, err := fs.ReadDir(src, ".")
	if err != nil {
		return fmt.Errorf("db: read migration fs source %d: %w", idx, err)
	}
	sqlCount := 0
	for _, entry := range dirEntries {
		name := entry.Name()
		if entry.IsDir() {
			if !strings.HasPrefix(name, ".") {
				return fmt.Errorf("db: merge migration fs source %d contains unexpected subdirectory %q (flat migration directories required)", idx, name)
			}
			continue
		}
		if !strings.HasSuffix(name, ".sql") {
			if strings.HasSuffix(strings.ToLower(name), ".sql") {
				return fmt.Errorf("db: merge migration fs source %d migration file %q must use lowercase .sql suffix", idx, name)
			}
			continue
		}
		version, parseErr := parseMigrationVersion(name)
		if parseErr != nil {
			return fmt.Errorf("db: merge migration fs source %d: %w", idx, parseErr)
		}
		if _, dup := files[name]; dup {
			return fmt.Errorf("db: duplicate migration filename %q across sources", name)
		}
		if prev, dup := seenVersions[version]; dup {
			return fmt.Errorf("db: duplicate migration version %d (%q conflicts with %q)", version, name, prev)
		}
		seenVersions[version] = name
		files[name] = mergedMigrationEntry{source: src, entry: entry}
		sqlCount++
	}
	if sqlCount == 0 {
		return fmt.Errorf("db: merge migration fs source %d contains no SQL migrations", idx)
	}
	return nil
}

func parseMigrationVersion(name string) (int64, error) {
	if !fs.ValidPath(name) || strings.ContainsAny(name, `/\`) {
		return 0, fmt.Errorf("migration file %q has invalid filename", name)
	}
	stem := strings.TrimSuffix(name, ".sql")
	prefix, slug, hasUnderscore := strings.Cut(stem, "_")
	if !hasUnderscore || prefix == "" || slug == "" {
		return 0, fmt.Errorf("migration file %q must have <numeric_version>_<slug>.sql format", name)
	}
	for i := range len(prefix) {
		if prefix[i] < '0' || prefix[i] > '9' {
			return 0, fmt.Errorf("migration file %q has non-numeric version prefix %q", name, prefix)
		}
	}
	version, err := strconv.ParseInt(prefix, 10, 64)
	if err != nil || version <= 0 {
		return 0, fmt.Errorf("migration file %q has invalid numeric version %q", name, prefix)
	}
	return version, nil
}

func (m *mergedMigrationFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: opOpen, Path: name, Err: fs.ErrInvalid}
	}
	if name == "." {
		return &mergedRootDirFile{entries: m.entries}, nil
	}
	item, ok := m.files[name]
	if !ok {
		return nil, &fs.PathError{Op: opOpen, Path: name, Err: fs.ErrNotExist}
	}
	return item.source.Open(name)
}

func (m *mergedMigrationFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: opReadDir, Path: name, Err: fs.ErrInvalid}
	}
	if name == "." {
		return slices.Clone(m.entries), nil
	}
	if _, ok := m.files[name]; ok {
		return nil, &fs.PathError{Op: opReadDir, Path: name, Err: errors.New("not a directory")}
	}
	return nil, &fs.PathError{Op: opReadDir, Path: name, Err: fs.ErrNotExist}
}

func (m *mergedMigrationFS) Stat(name string) (fs.FileInfo, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: opStat, Path: name, Err: fs.ErrInvalid}
	}
	if name == "." {
		return mergedRootDirInfo{}, nil
	}
	item, ok := m.files[name]
	if !ok {
		return nil, &fs.PathError{Op: opStat, Path: name, Err: fs.ErrNotExist}
	}
	return fs.Stat(item.source, name)
}

func (f *mergedRootDirFile) Stat() (fs.FileInfo, error) {
	return mergedRootDirInfo{}, nil
}

func (f *mergedRootDirFile) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: ".", Err: errors.New("is a directory")}
}

func (f *mergedRootDirFile) Close() error {
	return nil
}

func (f *mergedRootDirFile) ReadDir(n int) ([]fs.DirEntry, error) {
	if n <= 0 {
		rem := slices.Clone(f.entries[f.offset:])
		f.offset = len(f.entries)
		return rem, nil
	}
	if f.offset >= len(f.entries) {
		return nil, io.EOF
	}
	end := min(f.offset+n, len(f.entries))
	out := slices.Clone(f.entries[f.offset:end])
	f.offset = end
	return out, nil
}

func (mergedRootDirInfo) Name() string       { return "." }
func (mergedRootDirInfo) Size() int64        { return 0 }
func (mergedRootDirInfo) Mode() fs.FileMode  { return fs.ModeDir | 0o555 }
func (mergedRootDirInfo) ModTime() time.Time { return time.Time{} }
func (mergedRootDirInfo) IsDir() bool        { return true }
func (mergedRootDirInfo) Sys() any           { return nil }
