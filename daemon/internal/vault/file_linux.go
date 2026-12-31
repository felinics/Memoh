//go:build linux

package vault

import "golang.org/x/sys/unix"

func directoryOpenFlags(private bool) int {
	flags := unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW
	if !private {
		flags |= unix.O_PATH
	}
	return flags
}

func secureDirectoryFD(int, bool) bool {
	return true
}

func secureEntryAt(string, string) error {
	return nil
}
