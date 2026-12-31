//go:build darwin

package cliapp

import (
	"os"
	"syscall"
)

func fileDevIno(info os.FileInfo) (uint64, uint64, bool) {
	if info == nil {
		return 0, 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Dev < 0 {
		return 0, 0, false
	}
	return uint64(st.Dev), st.Ino, true
}
