package vault

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	keySize   = sha256.Size * 2
	maxRecord = keySize + 1 + maxSecret
)

// Exercise the same filesystem operations before spending a single-use code.
// The probe contains no credentials.
func available(ctx context.Context) error {
	probe := []byte(rand.Text())
	digest := sha256.Sum256(probe)
	key := hex.EncodeToString(digest[:])
	dir, err := openVault(ctx, key, true)
	if err != nil {
		return ErrUnavailable
	}
	defer func() { _ = unix.Close(dir) }()
	name := ".probe-" + key
	if publish(ctx, dir, name, probe) != nil {
		return ErrUnavailable
	}
	data, _, err := readFile(dir, name)
	if unix.Unlinkat(dir, name, 0) != nil || unix.Fsync(dir) != nil || err != nil || !bytes.Equal(data, probe) {
		return ErrUnavailable
	}
	return nil
}

// Linux relies on file permissions, not encryption. Repeat the target digest
// in the file so an accidentally renamed entry cannot select a different peer.
func put(ctx context.Context, key string, secret []byte) error {
	dir, err := openVault(ctx, key, true)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dir) }()
	record := append([]byte(key+"\n"), secret...)
	defer clear(record)
	return publish(ctx, dir, key, record)
}

func get(ctx context.Context, key string) ([]byte, error) {
	dir, err := openVault(ctx, key, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(dir) }()
	data, _, err := readRecord(dir, key)
	return data, err
}

func readRecord(dir int, key string) ([]byte, unix.Stat_t, error) {
	data, info, err := readFile(dir, key)
	if err != nil {
		return nil, info, err
	}
	token, ok := bytes.CutPrefix(data, []byte(key+"\n"))
	if !ok || !Valid(string(token)) {
		clear(data)
		return nil, info, ErrInvalid
	}
	return token, info, nil
}

func remove(ctx context.Context, key string) error {
	dir, err := openVault(ctx, key, false)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dir) }()
	// Serialize unpairs from the first read through unlink. A concurrent
	// setup can only publish after the old file has been removed.
	if unix.Flock(dir, unix.LOCK_EX|unix.LOCK_NB) != nil {
		return ErrUnavailable
	}
	data, original, err := readRecord(dir, key)
	clear(data)
	if err != nil {
		return err
	}
	var st unix.Stat_t
	if ctx.Err() != nil || unix.Fstatat(dir, key, &st, unix.AT_SYMLINK_NOFOLLOW) != nil ||
		!privateFile(st) || st.Dev != original.Dev || st.Ino != original.Ino {
		return ErrUnavailable
	}
	if unix.Unlinkat(dir, key, 0) != nil || unix.Fsync(dir) != nil {
		return ErrUnavailable
	}
	return nil
}

// Walk from / with pinned descriptors. A sticky ancestor (e.g. /tmp) protects
// an already checked child owned by this user or root. Never follow links.
func openVault(ctx context.Context, key string, create bool) (int, error) {
	if len(key) != keySize {
		return -1, ErrInvalid
	}
	// Only a canonical lower-case digest may name a credential file.
	if _, err := hex.DecodeString(key); err != nil || key != strings.ToLower(key) {
		return -1, ErrInvalid
	}
	base, err := FileDirectory()
	if err != nil || base == "" ||
		os.Getuid() != os.Geteuid() || os.Getgid() != os.Getegid() || ctx.Err() != nil {
		return -1, ErrUnavailable
	}
	dir, err := unix.Open("/", unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_PATH, 0)
	if err != nil {
		return -1, ErrUnavailable
	}
	parts := strings.Split(strings.TrimPrefix(base, "/"), "/")
	for i, part := range parts {
		next, nextErr := openChild(dir, part, create, i == len(parts)-1)
		_ = unix.Close(dir)
		if nextErr != nil {
			return -1, nextErr
		}
		dir = next
	}
	return dir, nil
}

func openChild(parent int, name string, create, private bool) (int, error) {
	flags := unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	if !private {
		flags |= unix.O_PATH
	}
	fd, err := unix.Openat(parent, name, flags, 0)
	if create && errors.Is(err, unix.ENOENT) {
		if err = unix.Mkdirat(parent, name, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
			return -1, ErrUnavailable
		}
		fd, err = unix.Openat(parent, name, flags, 0)
	}
	if err != nil {
		return -1, lookupError(err)
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || !safeDirectory(st, private) {
		_ = unix.Close(fd)
		return -1, ErrUnavailable
	}
	return fd, nil
}

func safeDirectory(st unix.Stat_t, private bool) bool {
	owner := int(st.Uid) == os.Geteuid()
	if private {
		return owner && st.Mode&0o7777 == 0o700
	}
	return (owner || st.Uid == 0) && (st.Mode&0o022 == 0 || st.Mode&unix.S_ISVTX != 0)
}

func privateFile(st unix.Stat_t) bool {
	return int(st.Uid) == os.Geteuid() && st.Mode == unix.S_IFREG|0o600 && st.Nlink == 1
}

func lookupError(err error) error {
	if errors.Is(err, unix.ENOENT) {
		return ErrNotFound
	}
	return ErrUnavailable
}

func readFile(dir int, key string) ([]byte, unix.Stat_t, error) {
	var st unix.Stat_t
	fd, err := unix.Openat(dir, key, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, st, lookupError(err)
	}
	f := os.NewFile(uintptr(fd), key)
	defer func() { _ = f.Close() }()
	if unix.Fstat(fd, &st) != nil || !privateFile(st) {
		return nil, st, ErrUnavailable
	}
	if st.Size <= 0 || st.Size > maxRecord {
		return nil, st, ErrInvalid
	}
	data, err := io.ReadAll(io.LimitReader(f, maxRecord+1))
	if err != nil || int64(len(data)) != st.Size {
		clear(data)
		return nil, st, ErrInvalid
	}
	return data, st, nil
}

// Publish only a complete private file. Concurrent setups must not replace an
// existing credential, even if the server returns the same workspace twice.
func publish(ctx context.Context, dir int, key string, data []byte) error {
	name := ".tmp-" + rand.Text()
	fd, err := unix.Openat(dir, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return ErrUnavailable
	}
	defer func() { _ = unix.Unlinkat(dir, name, 0) }()
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || !privateFile(st) || ctx.Err() != nil {
		_ = unix.Close(fd)
		return ErrUnavailable
	}
	n, err := unix.Write(fd, data)
	ok := err == nil && n == len(data) && unix.Fsync(fd) == nil
	if unix.Close(fd) != nil || !ok || ctx.Err() != nil {
		return ErrUnavailable
	}
	err = unix.Renameat2(dir, name, dir, key, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.EEXIST) {
		return ErrExists
	}
	if err != nil || unix.Fsync(dir) != nil {
		return ErrUnavailable
	}
	return nil
}
