// Package service manages the installed client's per-user systemd unit.
package service

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// Run receives the stable launcher verified by the installed core's entry point.
func Run(ctx context.Context, launcher, action string, args []string, stdout, stderr io.Writer) int {
	config, err := os.UserConfigDir()
	if err != nil || !filepath.IsAbs(config) || os.Getuid() != os.Geteuid() || os.Getgid() != os.Getegid() {
		_, _ = fmt.Fprintln(stderr, "cannot locate the current user's service directory")
		return 78
	}
	m := manager{
		launcher: launcher, unit: filepath.Join(config, "systemd/user", unitName),
		home:      os.Getenv("HOME"),
		systemctl: "/usr/bin/systemctl", replace: replace,
		env: []string{
			"PATH=/usr/bin:/bin", "HOME=" + os.Getenv("HOME"), "XDG_CONFIG_HOME=" + config,
			"XDG_RUNTIME_DIR=/run/user/" + strconv.Itoa(os.Geteuid()),
		},
	}
	if err := m.run(ctx, action, args, stdout); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func replace(path string, input *os.File, argv, env []string) error {
	if err := syscall.Dup3(int(input.Fd()), 0, 0); err != nil {
		return err
	}
	defer func() { _ = syscall.Close(0) }()
	return syscall.Exec(path, argv, env) //nolint:gosec // G204: only the checked descriptor path can replace the unit's main process.
}
