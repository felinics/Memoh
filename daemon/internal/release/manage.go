package release

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const retiredPrefix = ".install-retired-"

// InstallStatus reports read-only state of a private client installation.
type InstallStatus struct {
	LauncherBuild  uint64
	ManifestURL    string
	KeyConfigured  bool
	Floor          uint64
	Active         Installed
	CachedReleases []uint64
}

// CleanResult summarizes what Clean removed or skipped without affecting the
// active release or any version held by a running process.
type CleanResult struct {
	KeptRelease     uint64
	RemovedReleases []uint64
	SkippedInUse    []uint64
}

// HoldVersion pins the running core's version directory with a shared lock so
// concurrent Clean calls never remove a binary that an active daemon still uses
// for managed PTY tool symlinks. Close releases the lock; exec releases it
// automatically via close-on-exec.
func HoldVersion() (func(), error) {
	exe, err := Executable()
	if err != nil {
		return nil, err
	}
	number := Number()
	if number == 0 || !filepath.IsAbs(exe) {
		return func() {}, nil
	}
	versionDir := filepath.Dir(exe)
	if filepath.Base(versionDir) != strconv.FormatUint(number, 10) ||
		filepath.Base(filepath.Dir(versionDir)) != versions {
		return func() {}, nil
	}
	dir, err := os.OpenRoot(versionDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	lock, err := tryLock(dir, true)
	if err != nil {
		return nil, err
	}
	if info, statErr := dir.Lstat(filepath.Base(exe)); statErr != nil || !info.Mode().IsRegular() {
		_ = lock.Close()
		return nil, errUnsafe
	}
	return func() { _ = lock.Close() }, nil
}

// Status inspects a private installation without writing or contacting the publisher.
func Status(ctx context.Context, cache string) (InstallStatus, error) {
	_, keyErr := trustKey()
	st := InstallStatus{
		LauncherBuild: Number(),
		KeyConfigured: keyErr == nil,
	}
	if source, err := publisher(); err == nil {
		st.ManifestURL = source.String()
	}
	s, err := openStore(cache, false)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return InstallStatus{}, err
	}
	defer s.close()

	lock, err := acquire(ctx, s.root, true)
	if err != nil {
		return InstallStatus{}, err
	}
	defer func() { _ = lock.Close() }()
	return s.status(st)
}

func (s *store) status(st InstallStatus) (InstallStatus, error) {
	floor, err := installedFloor(s.root)
	if err != nil {
		return InstallStatus{}, err
	}
	st.Floor = floor

	cached, err := s.listVersions()
	if err != nil {
		return InstallStatus{}, err
	}
	st.CachedReleases = cached

	highest, err := s.highest()
	if err != nil {
		return InstallStatus{}, err
	}
	if highest == 0 {
		return st, nil
	}
	m, checkErr := s.check(strconv.FormatUint(highest, 10), highest)
	if checkErr != nil {
		return st, checkErr
	}
	st.Active = s.installed(m)
	return st, nil
}

// Clean removes only superseded releases, preserving running versions and the floor.
func Clean(ctx context.Context, cache string) (CleanResult, error) {
	s, err := openStore(cache, false)
	if errors.Is(err, os.ErrNotExist) {
		return CleanResult{}, nil
	}
	if err != nil {
		return CleanResult{}, err
	}
	defer s.close()

	// Serialize with concurrent installs on versions, never blocking readers long.
	vlock, err := acquire(ctx, s.dir, false)
	if err != nil {
		return CleanResult{}, err
	}
	defer func() { _ = vlock.Close() }()
	if err := s.resumeCleanup(); err != nil {
		return CleanResult{}, err
	}
	return s.clean(ctx)
}

func (s *store) resumeCleanup() error {
	entries, err := fs.ReadDir(s.dir.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		n, retired := strings.CutPrefix(entry.Name(), retiredPrefix)
		if !retired || !entry.IsDir() {
			continue
		}
		if _, err = releaseNumber(n); err != nil {
			return err
		}
		if err = s.discardRetired(entry.Name()); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) clean(ctx context.Context) (CleanResult, error) {
	highest, err := s.highest()
	if err != nil {
		return CleanResult{}, err
	}
	res := CleanResult{KeptRelease: highest}

	// Never prune if the highest entry cannot be verified.
	if highest != 0 {
		if _, checkErr := s.check(strconv.FormatUint(highest, 10), highest); checkErr != nil {
			return CleanResult{}, checkErr
		}
	}

	numbers, err := s.listVersions()
	if err != nil {
		return CleanResult{}, err
	}
	for _, n := range numbers {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if n >= highest {
			continue
		}
		if removeErr := s.removeUnusedVersion(n); errors.Is(removeErr, errBusy) {
			res.SkippedInUse = append(res.SkippedInUse, n)
			continue
		} else if removeErr != nil {
			return res, removeErr
		}
		res.RemovedReleases = append(res.RemovedReleases, n)
	}

	syncRoot(s.dir)
	return res, nil
}

// Never recursively delete a numbered directory: it might also hold user files.
func (s *store) removeUnusedVersion(n uint64) error {
	name := strconv.FormatUint(n, 10)
	dir, err := openDir(s.dir, name)
	if err != nil {
		return err
	}
	lock, err := tryLock(dir, false)
	if err != nil {
		_ = dir.Close()
		return err
	}
	defer func() { _ = lock.Close() }()
	defer func() { _ = dir.Close() }()
	if _, err = s.check(name, n); err != nil {
		return err
	}
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil || len(entries) != 2 {
		return errUnsafe
	}
	// Retire atomically. A crash during removal must not leave a broken
	// numbered release that blocks subsequent clean operations.
	retired := retiredPrefix + name
	if err := s.dir.Rename(name, retired); err != nil {
		return err
	}
	_ = dir.Close()
	_ = lock.Close()
	return s.discardRetired(retired)
}

// Interrupted cleanup may leave either file. Never remove unrelated entries.
func (s *store) discardRetired(name string) error {
	dir, err := openDir(s.dir, name)
	if err != nil {
		return err
	}
	for _, file := range []string{binaryName(), manifestFile} {
		if err := dir.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			_ = dir.Close()
			return err
		}
	}
	_ = dir.Close()
	return s.dir.Remove(name)
}

func (s *store) listVersions() ([]uint64, error) {
	f, err := s.dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	var nums []uint64
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if n, parseErr := releaseNumber(entry.Name()); parseErr == nil {
			nums = append(nums, n)
		}
	}
	slices.Sort(nums)
	return nums, nil
}
