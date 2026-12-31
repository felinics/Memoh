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
	config, err := os.UserConfigDir()
	if err != nil || !filepath.IsAbs(config) {
		return errors.New("cannot locate the systemd user directory")
	}
	m := manager{
		launcher: launcher, unit: filepath.Join(config, "systemd/user", unitName),
		systemctl:    "/usr/bin/systemctl",
		xdgStateHome: os.Getenv(stateHomeEnv),
		env: []string{
			"PATH=/usr/bin:/bin", "HOME=" + os.Getenv("HOME"), "XDG_CONFIG_HOME=" + config,
			"XDG_RUNTIME_DIR=/run/user/" + strconv.Itoa(os.Geteuid()),
		},
	}
	return m.execute(ctx, cmd, stdout)
}
