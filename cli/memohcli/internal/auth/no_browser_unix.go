//go:build !windows

package auth

import (
	"os"
	"syscall"
)

func isPrivateRegularStderrFile(f *os.File) bool {
	if f == nil {
		return false
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil || int(st.Uid) != os.Geteuid() {
		return false
	}
	name := f.Name()
	if name == "" {
		return false
	}
	linfo, err := os.Lstat(name)
	if err != nil || linfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(info, linfo) {
		return false
	}
	return true
}
