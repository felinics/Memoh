//go:build linux || darwin

package bridgesvc

import (
	"io/fs"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// Every lookup is relative to an already-open directory. A concurrent rename
// cannot turn the next lookup into a walk through a symbolic link. Nonblocking
// open keeps a FIFO from hanging the bridge before it can check the file type.
func openRegularData(root, relative string) (*os.File, error) {
	const flags = unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_RDONLY
	fd, err := unix.Open(root, flags|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	for {
		name, rest, more := strings.Cut(relative, "/")
		mode := flags
		if more {
			mode |= unix.O_DIRECTORY
		}
		next, openErr := unix.Openat(fd, name, mode, 0)
		_ = unix.Close(fd)
		if openErr != nil {
			return nil, openErr
		}
		fd = next
		if !more {
			break
		}
		relative = rest
	}
	file := os.NewFile(uintptr(fd), relative)
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, fs.ErrPermission
	}
	return file, nil
}
