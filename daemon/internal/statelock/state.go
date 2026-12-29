package statelock

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// PrivateState binds the checked path to an open directory and its original database.
// Close Root only after SQLite and the daemon lock are both closed.
type PrivateState struct {
	Root     *os.Root
	Path     string
	Database os.FileInfo

	name string
	dir  os.FileInfo
}

// OpenPrivate pins an existing directory and database for the duration of a locked operation.
func OpenPrivate(name, database string) *PrivateState {
	dir, err := filepath.Abs(name)
	if err != nil || strings.HasPrefix(filepath.ToSlash(dir), "//") {
		return nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil
	}
	info, err := root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil
	}
	s := &PrivateState{name: database, Root: root, dir: info, Path: statePath(dir, info)}
	s.Database, err = root.Lstat(s.name)
	if err != nil || !s.Matches(nil) {
		_ = root.Close()
		return nil
	}
	return s
}

// Matches rechecks the directory, database, sidecars and lock against the pinned state.
func (s *PrivateState) Matches(lock *Lock) bool {
	if s.Path == "" || !s.sameDirectory(s.Root.Name()) || !s.sameDirectory(s.Path) {
		return false
	}
	info, err := s.Root.Stat(".")
	if err != nil || !PrivateToUser(s.Path, info) {
		return false
	}
	for _, name := range []string{s.name, FileName, s.name + "-wal", s.name + "-shm", s.name + "-journal"} {
		if !s.PrivateFile(name, lock) {
			return false
		}
	}
	return true
}

// PrivateFile rejects links, shared files and replacements of the lock or database.
func (s *PrivateState) PrivateFile(name string, lock *Lock) bool {
	info, err := s.Root.Lstat(name)
	if err != nil {
		optional := (name == FileName && lock == nil) || name == s.name+"-wal" || name == s.name+"-shm" || name == s.name+"-journal"
		return optional && errors.Is(err, os.ErrNotExist)
	}
	if !info.Mode().IsRegular() || !PrivateToUser(filepath.Join(s.Path, name), info) {
		return false
	}
	switch name {
	case s.name:
		return os.SameFile(s.Database, info)
	case FileName:
		return lock == nil || lock.Matches(info)
	default:
		return true
	}
}

// Check the operator's path as well as the path used by SQLite. The root
// handle continues to refer to the original directory after a rename.
func (s *PrivateState) sameDirectory(path string) bool {
	// Darwin volume paths resolve only as a whole. Never follow a final symlink.
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && os.SameFile(s.dir, info)
}
