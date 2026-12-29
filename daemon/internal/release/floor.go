package release

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"strconv"
)

// This private record can only raise the selection floor. A release still
// needs its own signed manifest and verified binary, including after repair.
const floorFile = ".installed-release"

func releaseNumber(s string) (uint64, error) {
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil || n == 0 || s != strconv.FormatUint(n, 10) {
		return 0, errUnsafe
	}
	return n, nil
}

func installedFloor(root *os.Root) (uint64, error) {
	if _, err := root.Lstat(floorFile); errors.Is(err, os.ErrNotExist) {
		// A freshly unpacked bundle has only the launcher's build floor.
		return 0, nil
	}
	f, err := openRegular(root, floorFile)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, 21)) // At most 20 decimal digits.
	if err != nil {
		return 0, errUnsafe
	}
	return releaseNumber(string(data))
}

func (s *store) prepareFloor(number uint64) (string, error) {
	tmp := floorFile + "-" + rand.Text()
	f, err := s.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(strconv.FormatUint(number, 10))
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		_ = s.root.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

// An explicit update can confirm a bundled release without downloading it.
// Record it only after checking both the signed manifest and the local image.
func (s *store) confirm(ctx context.Context, current manifest) error {
	number, err := s.highest()
	if err != nil || number != current.Release {
		return errUnsafe
	}
	name := strconv.FormatUint(number, 10)
	info, err := s.dir.Lstat(name)
	if err != nil || !info.IsDir() {
		return errUnsafe
	}
	confirmed, err := s.check(name, number)
	if err != nil || confirmed != current {
		return errUnsafe
	}
	floor, err := installedFloor(s.root)
	if err != nil || floor > number {
		return errUnsafe
	}
	if floor == number {
		return nil
	}
	return s.commit(ctx, name, info, number)
}

// Keep readers out only for the final recheck and both renames, including
// rollback. The versions lock already excludes other installers.
func (s *store) commit(ctx context.Context, source string, info os.FileInfo, number uint64) error {
	tmp, err := s.prepareFloor(number)
	if err != nil {
		return err
	}
	defer func() { _ = s.root.Remove(tmp) }()
	lock, err := acquire(ctx, s.root, false)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	return s.commitLocked(source, info, number, tmp)
}

func (s *store) commitLocked(source string, info os.FileInfo, number uint64, tmp string) error {
	name := strconv.FormatUint(number, 10)
	prior, err := s.highest()
	if err != nil || !matches(s.dir, source, info) {
		return errUnsafe
	}
	if source == name {
		// A confirmed installation only needs the floor, never a replacement.
		if prior != number {
			return errUnsafe
		}
		if err = s.root.Rename(tmp, floorFile); err != nil {
			return err
		}
		syncRoot(s.root)
		return nil
	}
	if prior >= number {
		return errUnsafe
	}
	if err = s.dir.Rename(source, name); err != nil {
		return err
	}
	if !matches(s.dir, name, info) || !s.current() {
		return errUnsafe
	}
	syncRoot(s.dir)
	if err = s.root.Rename(tmp, floorFile); err != nil {
		// Only undo our own publication, never an existing or replaced version.
		if !matches(s.dir, name, info) {
			return errUnsafe
		}
		return errors.Join(err, s.dir.Rename(name, source))
	}
	syncRoot(s.root)
	return nil
}
