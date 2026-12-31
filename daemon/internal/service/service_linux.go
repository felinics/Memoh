// Package service manages the installed client's per-user systemd unit.
package service

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

// run receives the stable launcher verified by the installed core's entry point.
func (cmd Command) run(ctx context.Context, launcher string, stdout io.Writer) error {
	m, _, err := linuxUserManager(launcher)
	if err != nil {
		return err
	}
	return m.execute(ctx, cmd, stdout)
}

func linuxUserManager(launcher string) (manager, string, error) {
	config, err := os.UserConfigDir()
	if err != nil || !filepath.IsAbs(config) {
		return manager{}, "", errors.New("cannot locate the systemd user directory")
	}
	runtimeDir := "/run/user/" + strconv.Itoa(os.Geteuid())
	m := manager{
		launcher:     launcher,
		unit:         filepath.Join(config, "systemd/user", unitName),
		systemctl:    systemctlPath,
		xdgStateHome: os.Getenv(stateHomeEnv),
		env: []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + os.Getenv("HOME"),
			"XDG_CONFIG_HOME=" + config,
			"XDG_RUNTIME_DIR=" + runtimeDir,
			"LC_ALL=C",
		},
	}
	return m, runtimeDir, nil
}
