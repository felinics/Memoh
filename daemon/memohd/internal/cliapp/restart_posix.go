//go:build linux || darwin

package cliapp

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

const exeSuffix = ""

func trustedEntry(_ string, info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	mode := info.Mode()
	return ok && os.Getuid() == os.Geteuid() && int(stat.Uid) == os.Geteuid() &&
		mode&(os.ModeSetuid|os.ModeSetgid|0o022) == 0 && mode&0o100 != 0 &&
		(info.IsDir() || stat.Nlink == 1)
}

func replaceDaemon(path string, argv []string, stdin *os.File) error {
	return replaceDaemonWithEnv(path, argv, stdin, os.Environ())
}

func replaceDaemonWithEnv(path string, argv []string, stdin *os.File, env []string) error {
	// Replace the reserved null device, clearing close-on-exec on stdin only.
	if err := unix.Dup2(int(stdin.Fd()), 0); err != nil {
		return err
	}
	defer func() { _ = unix.Close(0) }()
	return syscall.Exec(path, argv, env) //nolint:gosec // G204: the kernel path refers to the original open launcher, not argv[0].
}
