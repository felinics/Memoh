//go:build linux || darwin

package vault

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

var errNotFound = errors.New("legacy credential entry not found")

// purgeLegacyKey validates the private legacy credential directory chain and
// unlinks the exact regular file entry without opening or reading its contents.
func purgeLegacyKey(ctx context.Context, key string) (PurgeResult, error) {
	if !isHex64(key) {
		return PurgeResult{}, ErrInvalid
	}
	dir, base, err := openVaultDir(ctx)
	if errors.Is(err, errNotFound) {
		return PurgeResult{}, nil
	}
	if err != nil {
		return PurgeResult{}, err
	}
	defer func() { _ = unix.Close(dir) }()
	if unix.Flock(dir, unix.LOCK_EX|unix.LOCK_NB) != nil {
		return PurgeResult{}, ErrUnavailable
	}
	if err = verifyLegacyEntry(ctx, dir, base, key); err != nil {
		if errors.Is(err, errNotFound) {
			return PurgeResult{}, nil
		}
		return PurgeResult{}, err
	}
	return unlinkLegacyEntry(dir, key)
}

func verifyLegacyEntry(ctx context.Context, dir int, base, key string) error {
	var st unix.Stat_t
	if err := unix.Fstatat(dir, key, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return lookupError(err)
	}
	if ctx.Err() != nil || !privateFile(st) {
		return ErrUnavailable
	}
	return secureEntryAt(base, key)
}

func unlinkLegacyEntry(dir int, key string) (PurgeResult, error) {
	if err := unix.Unlinkat(dir, key, 0); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return PurgeResult{}, nil
		}
		return PurgeResult{}, ErrUnavailable
	}
	if unix.Fsync(dir) != nil {
		return PurgeResult{}, ErrUnavailable
	}
	return PurgeResult{Removed: true}, nil
}

// Walk from / with pinned descriptors. A sticky ancestor (e.g. /tmp) protects
// an already checked child owned by this user or root. Never follow links and
// never create missing directories.
func openVaultDir(ctx context.Context) (int, string, error) {
	base, err := FileDirectory()
	if err != nil || base == "" ||
		os.Getuid() != os.Geteuid() || os.Getgid() != os.Getegid() || ctx.Err() != nil {
		return -1, "", ErrUnavailable
	}
	dir, err := openRootDir()
	if err != nil {
		return -1, "", err
	}
	parts := strings.Split(strings.TrimPrefix(base, "/"), "/")
	for i, part := range parts {
		next, nextErr := openChild(dir, part, i == len(parts)-1)
		_ = unix.Close(dir)
		if nextErr != nil {
			return -1, "", nextErr
		}
		dir = next
	}
	return dir, base, nil
}

func openRootDir() (int, error) {
	dir, err := unix.Open("/", directoryOpenFlags(false), 0)
	if err != nil {
		return -1, ErrUnavailable
	}
	var st unix.Stat_t
	if unix.Fstat(dir, &st) != nil || !safeDirectory(st, false) || !secureDirectoryFD(dir, false) {
		_ = unix.Close(dir)
		return -1, ErrUnavailable
	}
	return dir, nil
}

func openChild(parent int, name string, private bool) (int, error) {
	flags := directoryOpenFlags(private)
	fd, err := unix.Openat(parent, name, flags, 0)
	if err != nil {
		return -1, lookupError(err)
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || !safeDirectory(st, private) || !secureDirectoryFD(fd, private) {
		_ = unix.Close(fd)
		return -1, ErrUnavailable
	}
	return fd, nil
}

func safeDirectory(st unix.Stat_t, private bool) bool {
	owner := int(st.Uid) == os.Geteuid()
	if private {
		return owner && fs.FileMode(st.Mode&0o7777) == PrivateDirMode
	}
	return (owner || st.Uid == 0) && (st.Mode&0o022 == 0 || st.Mode&unix.S_ISVTX != 0)
}

func privateFile(st unix.Stat_t) bool {
	return int(st.Uid) == os.Geteuid() && st.Mode&unix.S_IFMT == unix.S_IFREG && fs.FileMode(st.Mode&0o7777) == PrivateFileMode && st.Nlink == 1
}

func lookupError(err error) error {
	if errors.Is(err, unix.ENOENT) {
		return errNotFound
	}
	return ErrUnavailable
}
