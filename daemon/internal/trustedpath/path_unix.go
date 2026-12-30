//go:build unix

package trustedpath

import (
	"os"
	"path/filepath"
	"syscall"
)

// TrustedDirectory checks ownership, permissions, and ACLs of the entire
// directory chain. Ancestors may be owned by root or the current user and may
// be writable only when sticky.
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

// TrustedOwnedDirectory checks that dir is owned by the current user, not
// writable by group or others, writable by the current user, and has a trusted
// ancestor chain.
func TrustedOwnedDirectory(dir string) bool {
	if !TrustedDirectory(dir) {
		return false
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid() && info.Mode().Perm()&0o022 == 0 && info.Mode().Perm()&0o300 == 0o300
}

// TrustedFile checks that path is a regular file owned by the current user
// with no group/other write bits, no setuid/setgid, single hard link, safe ACL,
// and trusted ancestor directories.
func TrustedFile(path string, executable bool) bool {
	return trustedFile(path, executable, false)
}

// TrustedSystemOrUserFile accepts regular files owned by root or the current
// user, suitable for system-maintained runtimes such as Node.js and npm.
func TrustedSystemOrUserFile(path string, executable bool) bool {
	return trustedFile(path, executable, true)
}

func trustedFile(path string, executable, allowRoot bool) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	if !TrustedDirectory(filepath.Dir(path)) {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || !protected(path) {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !ownerOK(stat.Uid, allowRoot) {
		return false
	}
	if info.Mode()&(os.ModeSetuid|os.ModeSetgid|0o022) != 0 {
		return false
	}
	if !allowRoot && stat.Nlink != 1 {
		return false
	}
	if executable && info.Mode()&0o111 == 0 {
		return false
	}
	return true
}

func ownerOK(uid uint32, allowRoot bool) bool {
	if int(uid) == os.Geteuid() {
		return true
	}
	return allowRoot && uid == 0
}

// SafeMode reports whether info at path is owned by the current user with safe
// permissions and ACLs. When private is true, permissions must be exactly 0700.
func SafeMode(path string, info os.FileInfo, private bool) bool {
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

// SafeFile verifies an already-opened file matches SafeMode and executable requirements.
func SafeFile(f *os.File, info os.FileInfo, executable bool) bool {
	return SafeMode(f.Name(), info, false) && (!executable || info.Mode()&0o100 != 0)
}

// ExecutionPath addresses the open object rather than the directory entry name.
func ExecutionPath(f *os.File) (string, error) {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", ErrUnsafe
	}
	path := ImagePath(f, info)
	actual, err := os.Stat(path)
	if err != nil || !os.SameFile(info, actual) {
		return "", ErrUnsafe
	}
	return path, nil
}
