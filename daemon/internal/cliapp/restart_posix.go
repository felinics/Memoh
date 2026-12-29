//go:build linux || darwin

package cliapp

import (
	"io"
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/felinics/memoh/v2/daemon/internal/service"
)

const exeSuffix = ""

func trustedEntry(_ string, info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	mode := info.Mode()
	return ok && os.Getuid() == os.Geteuid() && int(stat.Uid) == os.Geteuid() &&
		mode&(os.ModeSetuid|os.ModeSetgid|0o022) == 0 && mode&0o100 != 0 &&
		(info.IsDir() || stat.Nlink == 1)
}

func restartPlatform(launcher string, pinned *service.Executable, minimum uint64, args []string, token string, stderr io.Writer) int {
	path, err := pinned.ExecutionPath()
	if err != nil {
		return refuseLauncher(stderr)
	}
	stdin, err := restartPipe(token)
	if err != nil {
		return restartFailed(stderr)
	}
	defer func() { _ = stdin.Close() }()
	argv := make([]string, 0, 5+len(args))
	argv = append(argv, launcher, "--minimum-release", strconv.FormatUint(minimum, 10), daemonCmd, daemonRunCmd)
	_ = replaceDaemonWithEnv(path, append(argv, args...), stdin, os.Environ())
	return restartFailed(stderr)
}

func replaceDaemonWithEnv(path string, argv []string, stdin *os.File, env []string) error {
	// Replace the reserved null device, clearing close-on-exec on stdin only.
	if err := unix.Dup2(int(stdin.Fd()), 0); err != nil {
		return err
	}
	defer func() { _ = unix.Close(0) }()
	return syscall.Exec(path, argv, env) //nolint:gosec // G204: the kernel path refers to the original open launcher, not argv[0].
}

// A verified upgrade passes the already validated credential exactly once.
// Its size limit fits in an empty pipe, so no writer must survive exec.
func restartPipe(token string) (*os.File, error) {
	if len(token) == 0 || len(token) > maxCredentialBytes {
		return nil, os.ErrInvalid
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	_, err = w.WriteString(token)
	if closeErr := w.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	return r, nil
}
