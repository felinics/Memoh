//go:build unix

package release

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// A sticky directory protects an existing child owned by root or this user.
// Check every child as well, including the private installation root.
func trustedParents(path string) bool { return TrustedDirectory(path) }

// TrustedDirectory checks ownership, permissions and ACLs of the entire path.
func TrustedDirectory(path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	if os.Getuid() != os.Geteuid() || os.Getgid() != os.Getegid() {
		return false
	}
	for {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || !protected(path) {
			return false
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || (stat.Uid != 0 && int(stat.Uid) != os.Geteuid()) ||
			(info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0) {
			return false
		}
		if path == "/" {
			return true
		}
		path = filepath.Dir(path)
	}
}

func openRead(dir *os.Root, name string) (*os.File, error) {
	return dir.Open(name)
}

func safeMode(path string, info os.FileInfo, private bool) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() || info.Mode()&(os.ModeSetuid|os.ModeSetgid|0o022) != 0 || !protected(path) {
		return false
	}
	if private {
		return info.Mode().Perm() == 0o700
	}
	if info.IsDir() {
		return info.Mode()&0o100 != 0
	}
	return stat.Nlink == 1
}

func safeFile(f *os.File, info os.FileInfo, executable bool) bool {
	return safeMode(f.Name(), info, false) && (!executable || info.Mode()&0o100 != 0)
}

// ExecutionPath addresses the open object, not the name used to open it.
// Keep f open through exec; a filesystem without stable IDs is not supported.
func ExecutionPath(f *os.File) (string, error) {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", errUnsafe
	}
	path := imagePath(f, info)
	actual, err := os.Stat(path)
	if err != nil || !os.SameFile(info, actual) {
		return "", errUnsafe
	}
	return path, nil
}

// Lock the pinned directory itself. Closing the descriptor (including
// on process exit) releases the lock without a stale file to recover.
func tryLock(dir *os.Root, shared bool) (*os.File, error) {
	f, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	mode := syscall.LOCK_EX
	if shared {
		mode = syscall.LOCK_SH
	}
	err = syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB)
	if err == nil {
		return f, nil
	}
	_ = f.Close()
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR) {
		return nil, errBusy
	}
	return nil, err
}

// Directory sync is best effort on filesystems that don't support it.
func syncRoot(dir *os.Root) {
	if f, err := dir.Open("."); err == nil {
		_ = f.Sync()
		_ = f.Close()
	}
}
