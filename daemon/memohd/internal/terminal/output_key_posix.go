//go:build darwin || linux

package terminal

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

func outputKey(file *os.File) (string, error) {
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || st.Nlink != 1 {
		return "", fs.ErrInvalid
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino), nil
}
