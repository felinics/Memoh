//go:build darwin

package vault

import (
	"os"

	"golang.org/x/sys/unix"

	"github.com/felinics/memoh/v2/daemon/internal/trustedpath"
)

func directoryOpenFlags(bool) int {
	return unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
}

func secureDirectoryFD(fd int, private bool) bool {
	return os.Getuid() != 0 && os.Geteuid() != 0 && trustedpath.ProtectedFD(fd, private)
}

func secureFileFD(fd int) bool {
	return os.Getuid() != 0 && os.Geteuid() != 0 && trustedpath.ProtectedFD(fd, true)
}

func publishExclusive(dir int, temporary, target string) error {
	return unix.RenameatxNp(dir, temporary, dir, target, unix.RENAME_EXCL)
}
