//go:build linux

package service

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
)

const (
	systemdRunPath = "/usr/bin/systemd-run"
	systemctlPath  = "/usr/bin/systemctl"
	updateUnitPref = "memohd-update-"
)

type linuxUpdateDriver struct {
	systemctl  string
	systemdRun string
	unit       string
	env        []string
}

// UpdateDriver returns the systemd --user one-shot updater driver.
func UpdateDriver(_ string) selfupdate.HandoffDriver {
	config, err := os.UserConfigDir()
	if err != nil || !filepath.IsAbs(config) {
		return nil
	}
	return linuxUpdateDriver{
		systemctl:  systemctlPath,
		systemdRun: systemdRunPath,
		unit:       filepath.Join(config, "systemd/user", unitName),
		env: []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + os.Getenv("HOME"),
			"XDG_CONFIG_HOME=" + config,
			"XDG_RUNTIME_DIR=/run/user/" + strconv.Itoa(os.Geteuid()),
		},
	}
}

// ServiceDefPath returns the current user's systemd unit file path.
func ServiceDefPath() string {
	config, err := os.UserConfigDir()
	if err != nil || !filepath.IsAbs(config) {
		return ""
	}
	return filepath.Join(config, "systemd/user", unitName)
}

func (d linuxUpdateDriver) StartUpdater(ctx context.Context, tx selfupdate.Transaction, updaterExe string) error {
	if !selfupdate.ValidTransactionID(tx.ID) || !validLauncher(updaterExe) {
		return errInvalid
	}
	unit := updateUnitPref + tx.ID
	argv := []string{
		"--user",
		"--unit=" + unit,
		"--collect",
		"--property=NoNewPrivileges=yes",
		"--property=UMask=0077",
		"--property=LimitCORE=0",
		updaterExe,
		"__self-update",
		"--transaction",
		tx.ID,
	}
	cmd := exec.CommandContext(ctx, d.systemdRun, argv...) //nolint:gosec // G204: fixed systemd-run absolute path and validated transaction ID.
	cmd.Env = d.env
	if err := cmd.Run(); err != nil {
		return errors.New(selfupdate.ErrCodeHandoffFailed)
	}
	return nil
}

func (d linuxUpdateDriver) WaitOldExit(ctx context.Context, oldPID int) error {
	return selfupdate.DefaultWaitOldExit(ctx, oldPID)
}

func (d linuxUpdateDriver) ActivateService(ctx context.Context, _ selfupdate.Installation, oldNative, newNative string) error {
	m := manager{launcher: oldNative, unit: d.unit, systemctl: d.systemctl, env: d.env}
	if newNative != oldNative {
		if err := m.replaceExecutable(ctx, newNative); err != nil {
			return err
		}
		m.launcher = newNative
	} else if _, err := m.readActive(); err != nil {
		return err
	}
	if _, err := m.control(ctx, reload); err != nil {
		return err
	}
	if _, err := m.control(ctx, start, unitName); err != nil {
		return err
	}
	state, err := m.loaded(ctx)
	if err != nil || state[activeState] != systemdActive || state["MainPID"] == "0" {
		return errors.New(selfupdate.ErrCodeRestartFailed)
	}
	return nil
}

func (d linuxUpdateDriver) CleanupUpdater(ctx context.Context, txID string) error {
	if !selfupdate.ValidTransactionID(txID) {
		return nil
	}
	unit := updateUnitPref + txID + ".service"
	stopCmd := exec.CommandContext(ctx, d.systemctl, "--user", "--no-pager", "--no-ask-password", "stop", unit) //nolint:gosec // G204: fixed systemctl path and validated unit name.
	stopCmd.Env = d.env
	_ = stopCmd.Run()
	resetCmd := exec.CommandContext(ctx, d.systemctl, "--user", "--no-pager", "--no-ask-password", "reset-failed", unit) //nolint:gosec // G204: fixed systemctl path and validated unit name.
	resetCmd.Env = d.env
	_ = resetCmd.Run()
	return nil
}

func (m manager) readActive() (registration, error) {
	current, info, err := m.read()
	if err != nil || info == nil {
		return registration{}, errUnit
	}
	r, valid := parseUnit(current, m.launcher)
	if !valid || !r.activeFileRoot() || !r.systemdSafe(m.launcher) || !r.safeTarget(m.launcher, m.unit) {
		return registration{}, errUnit
	}
	return r, nil
}

func (m manager) replaceExecutable(ctx context.Context, newNative string) error {
	if !validLauncher(newNative) {
		return errUnit
	}
	current, info, err := m.read()
	if err != nil || info == nil {
		return errUnit
	}
	r, valid := parseUnit(current, m.launcher)
	if !valid || !r.activeFileRoot() || !r.systemdSafe(newNative) || !r.safeTarget(newNative, m.unit) {
		return errUnit
	}
	if !m.unchanged(current, info) {
		return errUnit
	}
	next := r.text(newNative)
	tmp, err := os.CreateTemp(filepath.Dir(m.unit), ".memoh-upd-*")
	if err != nil {
		return errUnitWrite
	}
	tmpName := tmp.Name()
	_, wErr := tmp.WriteString(next)
	if tmp.Close() != nil || wErr != nil || os.Chmod(tmpName, 0o600) != nil || os.Rename(tmpName, m.unit) != nil {
		_ = os.Remove(tmpName)
		return errUnitWrite
	}
	_, err = m.control(ctx, reload)
	return err
}
