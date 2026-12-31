//go:build linux

package service

import (
	"context"
	"os"
)

// ProbeUserManager inspects the user's systemd user manager and memohd.service
// strictly read-only, without writing any unit file or executing mutating actions.
func ProbeUserManager(ctx context.Context, launcher string) UserManagerProbe {
	m, runtimeDir, err := linuxUserManager(launcher)
	if err != nil {
		return UserManagerProbe{
			Status:        UserManagerError,
			Reason:        "config_dir_unavailable",
			UnitOwnership: UnitUnknown,
			Err:           err,
		}
	}
	return probeSpec{
		manager:    m,
		runtimeDir: runtimeDir,
		dbusAddr:   os.Getenv("DBUS_SESSION_BUS_ADDRESS"),
	}.probe(ctx)
}

// CheckOwnedActive verifies that memohd.service is loaded, owned by launcher,
// matches expected unit file without drop-ins/modifications, and is active with
// the given PID (if expectedPID > 0, MainPID must equal expectedPID; otherwise MainPID > 0).
func CheckOwnedActive(ctx context.Context, launcher string, expectedPID int) error {
	m, _, err := linuxUserManager(launcher)
	if err != nil {
		return err
	}
	return m.checkOwnedActive(ctx, expectedPID)
}
