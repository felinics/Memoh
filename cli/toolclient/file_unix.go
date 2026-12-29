//go:build unix

package toolclient

import (
	"os"
	"syscall"
)

func openLocalRegular(path string) (*os.File, error) {
	// O_NONBLOCK prevents hanging if the path is replaced with a FIFO before open.
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // Reads local user-specified --file in the user's own terminal.
}
