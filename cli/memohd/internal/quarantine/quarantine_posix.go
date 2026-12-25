//go:build linux || darwin

package quarantine

import (
	"os"
	"syscall"
)

func privateToUser(path string, info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid() && info.Mode().Perm()&0o077 == 0 && (info.IsDir() || stat.Nlink == 1) && noExtraACL(path, info.IsDir())
}
