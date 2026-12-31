//go:build linux

package cliapp

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"syscall"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/service"
)

var defaultProbeUserManager = linuxProbeUserManager

func supportsForegroundSetup() bool {
	return true
}

func platformDefaultHostingMode() string {
	return string(hostingModeSystemd)
}

func defaultHostingOps() hostingOps {
	return hostingOps{
		nonSystemd:              true,
		currentUID:              os.Geteuid,
		bootID:                  linuxBootID,
		probe:                   defaultProbeUserManager,
		inspectProc:             linuxInspectLiveProcess,
		probeLock:               probeWorkspaceLock,
		dialControl:             linuxDialControl,
		peerCred:                linuxPeerCred,
		startDetached:           spawnDetachedChild,
		startDetachedWithCommit: spawnDetachedChildWithCommit,
		runForeground:           runLinuxForeground,
		stopWaitTimeout:         stopWaitTimeout,
		stopPollInterval:        stopPollInterval,
	}
}

func linuxProbeUserManager(ctx context.Context, launcher string) userManagerProbeResult {
	p := service.ProbeUserManager(ctx, launcher)
	return userManagerProbeResult{
		status:        mapUserManagerStatus(p.Status),
		reason:        p.Reason,
		unitOwnership: mapUnitOwnership(p.UnitOwnership),
		activeState:   p.ActiveState,
		mainPID:       p.MainPID,
	}
}

func mapUserManagerStatus(s service.UserManagerStatus) userManagerStatus {
	switch s {
	case service.UserManagerAvailable:
		return userManagerAvailable
	case service.UserManagerUnavailable:
		return userManagerUnavailable
	case service.UserManagerError:
		return userManagerError
	default:
		return userManagerUnknown
	}
}

func mapUnitOwnership(o service.UnitOwnership) unitOwnership {
	switch o {
	case service.UnitAbsent:
		return unitAbsent
	case service.UnitOwned:
		return unitOwned
	case service.UnitForeign:
		return unitForeign
	default:
		return unitUnknown
	}
}

func resolveRunPolicy(ctx context.Context, native string, args []string, fromPipe bool) runPolicy {
	if fromPipe || native == "" || len(args) == 0 {
		return runPolicy{mode: hostingModeForeground, update: updatePolicyManual}
	}
	if isVerifiedLinuxSystemdRun(ctx, native) {
		return runPolicy{mode: hostingModeSystemd, update: updatePolicyAuto}
	}
	return runPolicy{mode: hostingModeForeground, update: updatePolicyManual}
}

func isVerifiedLinuxSystemdRun(ctx context.Context, native string) bool {
	serviceDir, err := defaultServiceDir()
	if err != nil {
		return false
	}
	root, err := openVerifiedServiceRootReadOnly(serviceDir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	if host, hasHost, hostErr := readHostingRecord(root); hostErr != nil || (hasHost && host.Mode != hostingModeSystemd) {
		return false
	}
	if _, hasProc, procErr := readProcessRecord(root); procErr != nil || hasProc {
		return false
	}
	return service.CheckOwnedActive(ctx, native, os.Getpid()) == nil
}

func resolveUpdateGate(serviceDir string) func(context.Context, selfupdate.Transaction) error {
	return func(ctx context.Context, tx selfupdate.Transaction) error {
		return checkLinuxUpdaterEligibility(ctx, serviceDir, tx, defaultProbeUserManager, service.CheckOwnedActive)
	}
}

func runPlatformUpdater(ctx context.Context, serviceDir, txID string) error {
	root, err := openVerifiedServiceRootReadOnly(serviceDir)
	if err != nil {
		return err
	}
	host, hasHost, hostErr := readHostingRecord(root)
	_, hasProc, procErr := readProcessRecord(root)
	_ = root.Close()
	if hostErr != nil || procErr != nil {
		return clikit.Configf("cannot verify hosting mode for self-update")
	}
	if hasHost && host.Mode == hostingModeDetached {
		return runLinuxDetachedUpdater(ctx, serviceDir, host.Launcher, txID)
	}
	if !hasHost || host.Mode == hostingModeSystemd {
		if hasProc {
			return clikit.Configf("automatic self-update refused while non-systemd runtime state is present")
		}
		driver := service.UpdateDriver("")
		if driver == nil {
			return errors.New("user service updater is unavailable on this platform")
		}
		return selfupdate.RunUpdaterTransactionWithGate(ctx, serviceDir, txID, driver, selfupdate.DefaultVerifier, resolveUpdateGate(serviceDir))
	}
	return clikit.Configf("automatic self-update is disabled for %s hosting mode", host.Mode)
}

func foregroundSignalContext() (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop)
	return ctx, stop
}

func fileDevIno(info os.FileInfo) (uint64, uint64, bool) {
	if info == nil {
		return 0, 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return st.Dev, st.Ino, true
}
