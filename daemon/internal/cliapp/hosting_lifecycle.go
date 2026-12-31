package cliapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/service"
)

func (i *installation) selectSetupHostingMode(ctx context.Context, plan service.Command, foreground bool) (hostingMode, error) {
	if err := checkNoActiveUpdate(i.root); err != nil {
		return "", clikit.ConfigWithHint(err.Error(), "your setup code was not used. Resolve the pending update before running setup.")
	}
	if err := i.requireNoExistingRuntime(); err != nil {
		return "", clikit.ConfigWithHint(err.Error(), "your setup code was not used. Check memoh daemon status before running setup.")
	}
	if i.hosting.probe == nil {
		return "", clikit.ConfigWithHint("cannot probe user service manager", "your setup code was not used. Check your system configuration and try again.")
	}
	probe := i.hosting.probe(ctx, i.launcher)
	if foreground {
		return i.selectForegroundSetupMode(probe)
	}
	return i.selectDefaultLinuxSetupMode(ctx, plan, probe)
}

func (i *installation) requireNoExistingRuntime() error {
	if _, hasHost, err := readHostingRecord(i.root); err != nil || hasHost {
		return clikit.Configf("conflicting or unverifiable runtime hosting record is already present")
	}
	if _, hasProc, err := readProcessRecord(i.root); err != nil || hasProc {
		return clikit.Configf("conflicting or unverifiable runtime process record is already present")
	}
	return nil
}

func (i *installation) selectForegroundSetupMode(probe userManagerProbeResult) (hostingMode, error) {
	if probe.unitOwnership != unitAbsent {
		return "", clikit.ConfigWithHint(
			"an existing or unverifiable systemd user unit conflicts with foreground mode",
			"your setup code was not used. Unregister any existing service first.",
		)
	}
	rtRoot, _, err := openRuntimeRoot(i.root, true)
	if err != nil {
		return "", clikit.ConfigWithHint(err.Error(), "your setup code was not used. Check permissions on the service directory.")
	}
	_ = rtRoot.Close()
	return hostingModeForeground, nil
}

func (i *installation) selectDefaultLinuxSetupMode(ctx context.Context, plan service.Command, probe userManagerProbeResult) (hostingMode, error) {
	switch probe.status {
	case userManagerAvailable:
		if probe.unitOwnership != unitAbsent {
			return "", clikit.ConfigWithHint(
				"another daemon systemd unit is already present or unverifiable",
				"your setup code was not used. Inspect it with memoh daemon status.",
			)
		}
		if err := i.manage(plan, ctx, i.launcher, io.Discard); err != nil {
			return "", clikit.ConfigWithHint(err.Error(), "your setup code was not used. Check the login service and try again.")
		}
		return hostingModeSystemd, nil
	case userManagerUnavailable:
		if probe.unitOwnership != unitAbsent {
			return "", clikit.ConfigWithHint(
				"cannot use detached mode while a systemd unit is present or unverifiable",
				"your setup code was not used. Remove or inspect the existing unit before retrying.",
			)
		}
		rtRoot, _, err := openRuntimeRoot(i.root, true)
		if err != nil {
			return "", clikit.ConfigWithHint(err.Error(), "your setup code was not used. Check permissions on the service directory.")
		}
		_ = rtRoot.Close()
		return hostingModeDetached, nil
	default:
		reason := probe.reason
		if reason == "" {
			reason = string(probe.status)
		}
		return "", clikit.ConfigWithHint(
			fmt.Sprintf("systemd user manager check failed (%s); refusing to fall back to detached mode", reason),
			"your setup code was not used. Fix the user service manager or pass --foreground to run explicitly in the foreground.",
		)
	}
}

func (i *installation) resolveHosting(ctx context.Context, reg registration, hasReg bool) resolvedHosting {
	host, hasHost, hostErr := readHostingRecord(i.root)
	if hostErr != nil {
		return resolvedHosting{mode: hostingModeUnknown, conflict: hostErr}
	}
	procRec, hasProc, procErr := readProcessRecord(i.root)
	if procErr != nil {
		return resolvedHosting{mode: hostingModeUnknown, conflict: procErr}
	}
	probe := userManagerProbeResult{status: userManagerUnknown, unitOwnership: unitUnknown}
	if i.hosting.probe != nil {
		probe = i.hosting.probe(ctx, i.launcher)
	}
	stateDir := i.resolveStateDir(reg, hasReg, host, hasHost)
	if probe.unitOwnership == unitForeign || probe.unitOwnership == unitUnknown {
		return resolvedHosting{
			mode: hostingModeUnknown, host: host, hasHost: hasHost, proc: procRec, hasProc: hasProc,
			probe: probe, stateDir: stateDir, foreign: probe.unitOwnership == unitForeign,
			conflict: clikit.Configf("systemd unit belongs to another installation or could not be verified"),
		}
	}
	if hasHost {
		return i.resolveWithHostRecord(reg, hasReg, host, procRec, hasProc, probe, stateDir)
	}
	return i.resolveLegacyWithoutHost(procRec, hasProc, probe, stateDir)
}

func (i *installation) resolveStateDir(reg registration, hasReg bool, host hostingRecord, hasHost bool) string {
	if i == nil || i.root == nil {
		return ""
	}
	workspace := ""
	if hasReg && reg.Workspace != "" {
		workspace = reg.Workspace
	} else if hasHost && host.Workspace != "" {
		workspace = host.Workspace
	}
	if workspace == "" {
		return ""
	}
	dir, err := canonicalWorkspaceStateDir(i.root.Name(), workspace)
	if err != nil {
		return ""
	}
	return dir
}

func (i *installation) resolveWithHostRecord(
	reg registration,
	hasReg bool,
	host hostingRecord,
	procRec processRecord,
	hasProc bool,
	probe userManagerProbeResult,
	stateDir string,
) resolvedHosting {
	res := resolvedHosting{
		mode: host.Mode, host: host, hasHost: true, proc: procRec, hasProc: hasProc,
		probe: probe, stateDir: stateDir, foreign: host.Launcher != i.launcher,
	}
	if hasReg && reg.Workspace != "" && (host.Workspace != reg.Workspace || host.Connector != reg.Connector) {
		res.mode = hostingModeUnknown
		res.conflict = clikit.Configf("runtime hosting record does not match the saved registration")
		return res
	}
	if host.Mode == hostingModeSystemd {
		if hasProc {
			res.mode = hostingModeUnknown
			res.conflict = clikit.Configf("conflicting non-systemd process record exists for systemd hosting")
		}
		return res
	}
	if probe.unitOwnership != unitAbsent {
		res.mode = hostingModeUnknown
		res.conflict = clikit.Configf("conflicting systemd unit exists alongside %s hosting", host.Mode)
	}
	return res
}

func (i *installation) resolveLegacyWithoutHost(
	procRec processRecord,
	hasProc bool,
	probe userManagerProbeResult,
	stateDir string,
) resolvedHosting {
	if probe.unitOwnership == unitOwned {
		res := resolvedHosting{mode: hostingModeSystemd, proc: procRec, hasProc: hasProc, probe: probe, stateDir: stateDir}
		if hasProc {
			res.mode = hostingModeUnknown
			res.conflict = clikit.Configf("conflicting non-systemd process record exists alongside an owned systemd unit")
		}
		return res
	}
	if hasProc {
		return resolvedHosting{
			mode: hostingModeUnknown, proc: procRec, hasProc: true, probe: probe, stateDir: stateDir,
			conflict: clikit.Configf("unmanaged process record exists without a hosting record"),
		}
	}
	if stateDir != "" {
		lockState, _, _, lockErr := i.hosting.checkLock(stateDir)
		if lockErr != nil || lockState != lockProbeFree {
			return resolvedHosting{
				mode: hostingModeUnknown, probe: probe, stateDir: stateDir,
				conflict: clikit.Configf("workspace lock is held without a recognized hosting record or systemd unit"),
			}
		}
	}
	return resolvedHosting{mode: hostingModeUnmanaged, probe: probe, stateDir: stateDir}
}

func (i *installation) inspectResolved(ctx context.Context, res resolvedHosting) (instanceCheckState, string, error) {
	state, exitReason, _, err := i.inspectResolvedDetailed(ctx, res)
	return state, exitReason, err
}

func (i *installation) inspectResolvedDetailed(ctx context.Context, res resolvedHosting) (instanceCheckState, string, updatePolicy, error) {
	if res.conflict != nil {
		return instanceStateUnknown, "", "", res.conflict
	}
	switch res.mode {
	case hostingModeUnmanaged:
		return instanceStateStopped, "", "", nil
	case hostingModeSystemd:
		state, err := inspectSystemdProbe(res.probe)
		return state, "", "", err
	case hostingModeDetached, hostingModeForeground:
		return i.inspectNonSystemdHostingDetailed(ctx, res)
	default:
		return instanceStateUnknown, "", "", clikit.Configf("cannot determine hosting state")
	}
}

func inspectSystemdProbe(probe userManagerProbeResult) (instanceCheckState, error) {
	if probe.status != userManagerAvailable {
		return instanceStateUnknown, clikit.Configf("systemd user manager is unavailable (%s)", probe.reason)
	}
	if probe.unitOwnership == unitAbsent {
		return instanceStateStopped, nil
	}
	switch probe.activeState {
	case "active":
		if probe.mainPID != "" && probe.mainPID != "0" {
			return instanceStateRunning, nil
		}
		return instanceStateUnknown, clikit.Configf("systemd unit is active without a main process")
	case "activating":
		return instanceStateStarting, nil
	case "deactivating":
		return instanceStateStopping, nil
	case "inactive", "failed":
		return instanceStateStopped, nil
	default:
		return instanceStateUnknown, clikit.Configf("systemd unit state could not be verified")
	}
}

func (i *installation) inspectNonSystemdHostingDetailed(ctx context.Context, res resolvedHosting) (instanceCheckState, string, updatePolicy, error) {
	if res.foreign {
		return instanceStateUnknown, "", "", clikit.Configf("existing %s hosting belongs to another installation", res.mode)
	}
	if res.stateDir == "" {
		return instanceStateUnknown, "", "", clikit.Configf("cannot determine workspace state directory")
	}
	if res.hasProc {
		st, livePolicy, err := i.hosting.verifyProcessIdentityDetailed(ctx, res.host, res.proc, res.stateDir)
		return st, res.proc.ExitReason, livePolicy, err
	}
	lockState, _, _, lockErr := i.hosting.checkLock(res.stateDir)
	if lockErr != nil || lockState == lockProbeError {
		return instanceStateUnknown, "", "", clikit.Configf("cannot inspect workspace lock")
	}
	if lockState == lockProbeHeld {
		return instanceStateUnknown, "", "", clikit.Configf("workspace lock is held without a matching process record")
	}
	switch res.host.Phase {
	case hostingPhaseStarting:
		return instanceStateStarting, "", "", nil
	case hostingPhaseStopping:
		return instanceStateStopping, "", "", nil
	default:
		return instanceStateStopped, "", "", nil
	}
}

func openLinuxStatusInstallation(native string) (*installation, error) {
	serviceDir, err := defaultServiceDir()
	if err != nil {
		return nil, err
	}
	exists, err := isExclusiveRegistrationDir(serviceDir)
	if err != nil {
		return nil, err
	}
	if !exists {
		return &installation{
			launcher: native,
			hosting:  defaultHostingOps(),
		}, nil
	}
	root, err := openVerifiedServiceRootReadOnly(serviceDir)
	if err != nil {
		return nil, err
	}
	return &installation{
		root:     root,
		launcher: native,
		hosting:  defaultHostingOps(),
	}, nil
}

func (i *installation) linuxStatusReport(ctx context.Context, lookupEnv func(string) (string, bool)) (daemonStatusJSON, string, error) {
	reg, hasReg, regErr := i.read()
	if regErr != nil {
		return daemonStatusJSON{
			Service:      string(instanceStateUnknown),
			Mode:         string(hostingModeUnknown),
			AutoStart:    false,
			UpdatePolicy: string(updatePolicyManual),
			Update:       loadStatusUpdateState(i.root),
		}, "", regErr
	}
	res := i.resolveHosting(ctx, reg, hasReg)
	state, exitReason, livePolicy, err := i.inspectResolvedDetailed(ctx, res)
	autoStart := res.mode == hostingModeSystemd
	var policy updatePolicy
	switch res.mode {
	case hostingModeSystemd:
		policy = effectiveSystemUpdatePolicy(i.root, lookupEnv)
	case hostingModeDetached:
		if livePolicy != "" {
			policy = livePolicy
		} else {
			policy = effectiveDetachedUpdatePolicy(i.root, lookupEnv)
		}
	default:
		policy = updatePolicyManual
	}
	report := daemonStatusJSON{
		Service:      string(state),
		Mode:         string(res.mode),
		AutoStart:    autoStart,
		UpdatePolicy: string(policy),
		Update:       loadStatusUpdateState(i.root),
	}
	return report, exitReason, err
}

func (i *installation) printLinuxStatus(ctx context.Context, stdout io.Writer, lookupEnv func(string) (string, bool)) error {
	i.describe(stdout)
	report, exitReason, inspectErr := i.linuxStatusReport(ctx, lookupEnv)
	autoText := "disabled"
	if report.AutoStart {
		autoText = "enabled"
	}
	_, _ = fmt.Fprintf(stdout, "Hosting mode: %s (auto-start: %s, updates: %s)\n", report.Mode, autoText, report.UpdatePolicy)
	if exitReason != "" && report.Service == string(instanceStateStopped) {
		_, _ = fmt.Fprintf(stdout, "Service state: %s (%s)\n", report.Service, exitReason)
	} else {
		_, _ = fmt.Fprintf(stdout, "Service state: %s\n", report.Service)
	}
	i.describeUpdateState(stdout)
	if report.Service == string(instanceStateRunning) {
		return nil
	}
	if inspectErr != nil {
		return &clikit.ExitError{Code: clikit.ExitUnavailable, Err: inspectErr}
	}
	return &clikit.ExitError{Code: clikit.ExitUnavailable, Err: fmt.Errorf("daemon is %s", report.Service)}
}

func (i *installation) launchDetached(ctx context.Context, r registration) error {
	wsDir, err := i.prepareDetachedLaunchAuthorized(ctx, r, true)
	if err != nil {
		return err
	}
	hostRec, err := i.recordDetachedStarting(r)
	if err != nil {
		return err
	}
	if i.hosting.startDetached == nil {
		return clikit.Configf("detached hosting is unavailable on this platform")
	}
	if err = i.hosting.startDetached(ctx, i, r, hostRec.InstanceID, wsDir); err != nil {
		return i.handleDetachedLaunchError(err, hostRec, wsDir)
	}
	return nil
}

func (i *installation) launchDetachedForUpdate(
	ctx context.Context,
	r registration,
	tx selfupdate.Transaction,
	restoring bool,
) (hostingRecord, processRecord, error) {
	if err := i.validateUpdateLaunchTx(tx); err != nil {
		return hostingRecord{}, processRecord{}, err
	}
	wsDir, err := i.prepareDetachedLaunchAuthorized(ctx, r, false)
	if err != nil {
		return hostingRecord{}, processRecord{}, err
	}
	hostRec, err := i.recordDetachedStarting(r)
	if err != nil {
		return hostingRecord{}, processRecord{}, err
	}
	if i.hosting.startDetachedWithCommit == nil {
		return hostRec, processRecord{}, clikit.Configf("detached update launcher is unavailable on this platform")
	}
	commit := detachedUpdateCommit(tx.ID, restoring)
	if err = i.hosting.startDetachedWithCommit(ctx, i, r, hostRec.InstanceID, wsDir, commit); err != nil {
		return hostRec, processRecord{}, i.handleDetachedLaunchError(err, hostRec, wsDir)
	}
	return i.readVerifiedDetachedLaunch(hostRec)
}

func (i *installation) validateUpdateLaunchTx(tx selfupdate.Transaction) error {
	if !selfupdate.ValidTransactionID(tx.ID) || !validInstanceID(tx.DetachedInstanceID) ||
		tx.ServiceDefPath != "" || tx.ServiceBackup != "" || i.launcher != tx.Installation.Native {
		return clikit.Configf("unauthorized detached update launch")
	}
	return nil
}

func detachedUpdateCommit(txID string, restoring bool) detachedCommitMsg {
	kind := activationKindUpdateTarget
	if restoring {
		kind = activationKindUpdateRollback
	}
	return detachedCommitMsg{
		TransactionID:  txID,
		ActivationKind: kind,
	}
}

func (i *installation) readVerifiedDetachedLaunch(hostRec hostingRecord) (hostingRecord, processRecord, error) {
	readyHost, hasHost, hostErr := readHostingRecord(i.root)
	if hostErr != nil || !hasHost || readyHost.InstanceID != hostRec.InstanceID || readyHost.Phase != hostingPhaseReady {
		return hostRec, processRecord{}, errIdentityMismatch
	}
	procRec, hasProc, procErr := readProcessRecord(i.root)
	if procErr != nil || !hasProc || procRec.InstanceID != hostRec.InstanceID {
		return hostRec, processRecord{}, errIdentityMismatch
	}
	return readyHost, procRec, nil
}

func (i *installation) prepareDetachedLaunchAuthorized(ctx context.Context, r registration, checkUpdate bool) (string, error) {
	if r.legacyNoFilesDisabled {
		return "", i.legacyNoFilesError(r)
	}
	if err := i.requireCredential(ctx, r); err != nil {
		return "", err
	}
	if checkUpdate {
		if err := checkNoActiveUpdate(i.root); err != nil {
			return "", err
		}
	}
	if !i.valid() {
		return "", clikit.Configf("registration changed during startup")
	}
	wsDir, err := canonicalWorkspaceStateDir(i.root.Name(), r.Workspace)
	if err != nil {
		return "", err
	}
	if lockState, _, _, lockErr := i.hosting.checkLock(wsDir); lockErr != nil || lockState != lockProbeFree {
		return "", clikit.Configf("workspace state lock is already held or unverifiable; refusing to start a duplicate daemon")
	}
	if rmErr := removeProcessRecord(i.root); rmErr != nil {
		return "", rmErr
	}
	return wsDir, nil
}

func (i *installation) recordDetachedStarting(r registration) (hostingRecord, error) {
	instanceID, err := newInstanceID()
	if err != nil {
		return hostingRecord{}, clikit.Configf("cannot generate detached instance identifier")
	}
	hostRec := hostingRecord{
		Schema:     runtimeRecordSchema,
		Mode:       hostingModeDetached,
		Workspace:  r.Workspace,
		Connector:  r.Connector,
		Workdir:    r.Workdir,
		Launcher:   i.launcher,
		Phase:      hostingPhaseStarting,
		InstanceID: instanceID,
	}
	if err = writeHostingRecord(i.root, hostRec); err != nil {
		return hostingRecord{}, err
	}
	return hostRec, nil
}

func (i *installation) handleDetachedLaunchError(err error, hostRec hostingRecord, wsDir string) error {
	if errors.Is(err, errHandshakeAckLost) {
		return &clikit.ExitError{
			Code: clikit.ExitUnavailable,
			Err: clikit.ConfigWithHint(
				"detached daemon startup confirmation was lost; outcome is unknown",
				"Inspect the running state before retrying:\n  "+i.launcherCommand()+" daemon status",
			),
		}
	}
	if st, _, _, lErr := i.hosting.checkLock(wsDir); lErr == nil && st == lockProbeFree {
		hostRec.Phase = hostingPhaseStopped
		_ = writeHostingRecord(i.root, hostRec)
		_ = removeProcessRecordIfMatch(i.root, hostRec.InstanceID)
	}
	return err
}

func (i *installation) stopDetachedHosting(ctx context.Context, res resolvedHosting) error {
	if res.foreign {
		return clikit.Configf("existing detached hosting belongs to another installation")
	}
	state, _, inspectErr := i.inspectResolved(ctx, res)
	if state == instanceStateStopped {
		res.host.Phase = hostingPhaseStopped
		if err := writeHostingRecord(i.root, res.host); err != nil {
			return err
		}
		return removeProcessRecord(i.root)
	}
	if state == instanceStateUnknown || !res.hasProc {
		if inspectErr == nil {
			inspectErr = errIdentityMismatch
		}
		return &clikit.ExitError{Code: clikit.ExitUnavailable, Err: inspectErr}
	}
	res.host.Phase = hostingPhaseStopping
	if err := writeHostingRecord(i.root, res.host); err != nil {
		return err
	}
	if err := i.hosting.stopVerifiedDetached(ctx, res.host, res.proc, res.stateDir); err != nil {
		return &clikit.ExitError{Code: clikit.ExitUnavailable, Err: err}
	}
	res.host.Phase = hostingPhaseStopped
	if err := writeHostingRecord(i.root, res.host); err != nil {
		return err
	}
	return removeProcessRecord(i.root)
}

func (i *installation) linuxStop(ctx context.Context, stdout io.Writer) error {
	if err := checkNoActiveUpdate(i.root); err != nil {
		return err
	}
	reg, hasReg, err := i.read()
	if err != nil {
		return err
	}
	res := i.resolveHosting(ctx, reg, hasReg)
	if res.conflict != nil {
		return res.conflict
	}
	switch res.mode {
	case hostingModeSystemd:
		cmd, parseErr := service.Parse("stop", nil)
		if parseErr != nil {
			return parseErr
		}
		return i.manage(cmd, ctx, i.launcher, stdout)
	case hostingModeDetached:
		return i.stopDetachedHosting(ctx, res)
	case hostingModeForeground:
		return clikit.ConfigWithHint(
			"daemon is running in foreground mode and cannot be stopped remotely",
			"Stop the foreground process from your terminal or external supervisor (SIGTERM/SIGINT).",
		)
	case hostingModeUnmanaged:
		return clikit.Configf("no registered background daemon is configured")
	default:
		return clikit.Configf("cannot verify current hosting mode")
	}
}

func (i *installation) linuxUnregister(ctx context.Context, stdout io.Writer) error {
	if err := checkNoActiveUpdate(i.root); err != nil {
		return err
	}
	reg, hasReg, err := i.read()
	if err != nil {
		return err
	}
	res := i.resolveHosting(ctx, reg, hasReg)
	if res.conflict != nil {
		return res.conflict
	}
	switch res.mode {
	case hostingModeSystemd:
		cmd, parseErr := service.Parse("unregister", nil)
		if parseErr != nil {
			return parseErr
		}
		if err = i.manage(cmd, ctx, i.launcher, stdout); err != nil {
			return err
		}
		return removeHostingRecord(i.root)
	case hostingModeDetached:
		if err = i.stopDetachedHosting(ctx, res); err != nil {
			return err
		}
		if err = removeProcessRecord(i.root); err != nil {
			return err
		}
		return removeHostingRecord(i.root)
	case hostingModeForeground:
		return i.unregisterForeground(ctx, res)
	case hostingModeUnmanaged:
		return nil
	default:
		return clikit.Configf("cannot verify current hosting mode")
	}
}

func (i *installation) unregisterForeground(ctx context.Context, res resolvedHosting) error {
	if res.foreign {
		return clikit.Configf("existing foreground hosting belongs to another installation")
	}
	state, _, inspectErr := i.inspectResolved(ctx, res)
	if state != instanceStateStopped {
		if inspectErr != nil && state == instanceStateUnknown {
			return &clikit.ExitError{Code: clikit.ExitUnavailable, Err: inspectErr}
		}
		return clikit.ConfigWithHint(
			"foreground daemon is still active",
			"Stop the foreground process from your terminal or external supervisor first, then run memoh daemon unregister.",
		)
	}
	if err := removeProcessRecord(i.root); err != nil {
		return err
	}
	return removeHostingRecord(i.root)
}

func (i *installation) linuxResumeInstallation(ctx context.Context, args []string, out, stderr io.Writer) int {
	workdir := ""
	if len(args) > 1 {
		if args[0] != registerCommand || len(args) != 3 || args[1] != "--workdir" || strings.TrimSpace(args[2]) == "" {
			return daemonFailure(stderr, clikit.Usagef("use daemon register [--workdir <project>], start or restart"))
		}
		workdir = args[2]
	}
	if err := checkNoActiveUpdate(i.root); err != nil {
		return daemonFailure(stderr, err)
	}
	r, previous, plan, err := i.preflightLinuxResume(ctx, workdir)
	if err != nil {
		return daemonFailure(stderr, err)
	}
	res := i.resolveHosting(ctx, r, true)
	if res.conflict != nil {
		return daemonFailure(stderr, res.conflict)
	}
	if res.foreign {
		return daemonFailure(stderr, i.foreignServiceError(errors.New("foreign hosting installation")))
	}
	if err = i.dispatchLinuxResume(ctx, args[0], r, previous, plan, res, out); err != nil {
		return daemonFailure(stderr, err)
	}
	return clikit.ExitOK
}

func (i *installation) preflightLinuxResume(ctx context.Context, workdir string) (registration, string, service.Command, error) {
	r, ok, err := i.read()
	if err != nil {
		return registration{}, "", service.Command{}, err
	}
	if ok && r.legacyNoFilesDisabled {
		return registration{}, "", service.Command{}, i.legacyNoFilesError(r)
	}
	if !ok || r.Workspace == "" {
		return registration{}, "", service.Command{}, clikit.Configf("no confirmed local registration; check Workspaces before setup")
	}
	previous := r.Workdir
	if workdir != "" {
		r.Workdir, err = projectDir(workdir)
		if err != nil {
			return registration{}, "", service.Command{}, err
		}
	}
	plan, err := i.prepare(r)
	if err != nil {
		return registration{}, "", service.Command{}, err
	}
	if err = i.requireCredential(ctx, r); err != nil {
		return registration{}, "", service.Command{}, err
	}
	return r, previous, plan, nil
}

func (i *installation) dispatchLinuxResume(
	ctx context.Context,
	action string,
	r registration,
	previous string,
	plan service.Command,
	res resolvedHosting,
	out io.Writer,
) error {
	switch res.mode {
	case hostingModeForeground:
		return foregroundActionError(action)
	case hostingModeSystemd:
		return i.resumeLinuxSystemd(ctx, action, r, previous, plan, out)
	case hostingModeDetached:
		return i.resumeLinuxDetached(ctx, action, r, previous, res, out)
	case hostingModeUnmanaged:
		return i.resumeLinuxUnmanaged(ctx, action, r, previous, plan, res.probe, out)
	default:
		return clikit.Configf("cannot determine hosting mode")
	}
}

func foregroundActionError(action string) error {
	if action == registerCommand {
		return clikit.ConfigWithHint(
			"refusing to replace foreground hosting with background registration",
			"Stop the foreground process and run memoh daemon unregister first.",
		)
	}
	return clikit.ConfigWithHint(
		"foreground daemon is managed externally",
		"Start or restart it via your terminal or external supervisor (exec memoh daemon run </dev/null).",
	)
}

func (i *installation) resumeLinuxSystemd(
	ctx context.Context,
	action string,
	r registration,
	previous string,
	plan service.Command,
	out io.Writer,
) error {
	if r.Workdir != previous {
		return clikit.ConfigWithHint("another daemon service is registered", "run memoh daemon unregister before changing the project")
	}
	if action == registerCommand && i.installMeta == nil {
		if err := i.ensureRegisterMetadata(ctx, true); err != nil {
			return err
		}
	}
	if err := i.commitResume(ctx, action, r, previous, plan, out); err != nil {
		return err
	}
	return i.writeSystemdHosting(r)
}

func (i *installation) resumeLinuxDetached(
	ctx context.Context,
	action string,
	r registration,
	previous string,
	res resolvedHosting,
	out io.Writer,
) error {
	if r.Workdir != previous {
		return clikit.ConfigWithHint("a detached daemon hosting is already registered", "run memoh daemon unregister before changing the project")
	}
	if action == registerCommand && i.installMeta == nil {
		if err := i.saveLocalInstallMeta(); err != nil {
			return err
		}
	}
	state, _, inspectErr := i.inspectResolved(ctx, res)
	if action == restartCommand {
		if err := i.stopDetachedHosting(ctx, res); err != nil {
			return err
		}
		r.printDetails(out)
		if err := i.launchDetached(ctx, r); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(out, i.detachedRunningMessage(false))
		return nil
	}
	if state == instanceStateRunning {
		r.printDetails(out)
		_, _ = fmt.Fprintln(out, i.detachedRunningMessage(true))
		return nil
	}
	if state != instanceStateStopped {
		if inspectErr == nil {
			inspectErr = clikit.Configf("detached daemon state is %s; refusing to launch a duplicate instance", state)
		}
		return &clikit.ExitError{Code: clikit.ExitUnavailable, Err: inspectErr}
	}
	r.printDetails(out)
	if err := i.launchDetached(ctx, r); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(out, i.detachedRunningMessage(false))
	return nil
}

func (i *installation) resumeLinuxUnmanaged(
	ctx context.Context,
	action string,
	r registration,
	previous string,
	plan service.Command,
	probe userManagerProbeResult,
	out io.Writer,
) error {
	if action != registerCommand {
		return clikit.ConfigWithHint(
			"no background hosting is registered",
			"Run memoh daemon register to configure background hosting, or memoh daemon run for foreground execution.",
		)
	}
	switch probe.status {
	case userManagerAvailable:
		if probe.unitOwnership != unitAbsent {
			return clikit.Configf("conflicting systemd unit prevents registration")
		}
		if i.installMeta == nil {
			if err := i.ensureRegisterMetadata(ctx, r.Workdir == previous); err != nil {
				return err
			}
		}
		if err := i.commitResume(ctx, action, r, previous, plan, out); err != nil {
			return err
		}
		return i.writeSystemdHosting(r)
	case userManagerUnavailable:
		if probe.unitOwnership != unitAbsent {
			return clikit.Configf("conflicting systemd unit prevents detached registration")
		}
		if r.Workdir != previous {
			if err := i.write(r); err != nil {
				return err
			}
		}
		if i.installMeta == nil {
			if err := i.saveLocalInstallMeta(); err != nil {
				return err
			}
		}
		r.printDetails(out)
		if err := i.launchDetached(ctx, r); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(out, i.detachedRunningMessage(false))
		return nil
	default:
		return clikit.ConfigWithHint(
			fmt.Sprintf("systemd user manager check failed (%s); refusing to fall back to detached mode", probe.reason),
			"Fix the systemd user manager or run memoh daemon run in the foreground.",
		)
	}
}

func (i *installation) writeSystemdHosting(r registration) error {
	return writeHostingRecord(i.root, hostingRecord{
		Schema:    runtimeRecordSchema,
		Mode:      hostingModeSystemd,
		Workspace: r.Workspace,
		Connector: r.Connector,
		Workdir:   r.Workdir,
		Launcher:  i.launcher,
		Phase:     hostingPhaseReady,
	})
}

func (i *installation) saveLocalInstallMeta() error {
	autoUpdate := os.Getenv(selfupdate.NoAutoUpdateEnv) != "1"
	discovered, err := discoverInstallationFunc("", i.launcher, autoUpdate)
	if err != nil {
		return err
	}
	if err = i.writeInstallation(discovered); err != nil {
		return clikit.Configf("cannot save installation metadata")
	}
	i.installMeta = &discovered
	return nil
}

func (i *installation) verifyLinuxUnpairReady(ctx context.Context, r registration) (func() error, error) {
	if err := checkNoActiveUpdate(i.root); err != nil {
		return nil, err
	}
	if _, hasHost, err := readHostingRecord(i.root); err != nil || hasHost {
		return nil, clikit.ConfigWithHint("active local hosting is still registered", "run memoh daemon unregister before unpairing")
	}
	if _, hasProc, err := readProcessRecord(i.root); err != nil || hasProc {
		return nil, clikit.ConfigWithHint("runtime process state is still present", "run memoh daemon unregister before unpairing")
	}
	if i.hosting.probe == nil {
		return nil, clikit.Configf("cannot verify systemd unit absence")
	}
	probe := i.hosting.probe(ctx, i.launcher)
	if probe.unitOwnership != unitAbsent || (probe.status != userManagerAvailable && probe.status != userManagerUnavailable) {
		return nil, clikit.ConfigWithHint("cannot confirm background service is absent", "run memoh daemon unregister before unpairing")
	}
	if probe.status == userManagerAvailable {
		if err := i.manage(service.CheckAbsent(), ctx, i.launcher, io.Discard); err != nil {
			return nil, clikit.ConfigWithHint(err.Error(), "run memoh daemon unregister before unpairing")
		}
	}
	return i.acquireWorkspaceLockForUnpair(r)
}

func (i *installation) linuxResumeFromReuse(ctx context.Context, r registration, out io.Writer) error {
	if err := checkNoActiveUpdate(i.root); err != nil {
		return err
	}
	plan, err := i.prepare(r)
	if err != nil {
		return err
	}
	if err = i.requireCredential(ctx, r); err != nil {
		return err
	}
	res := i.resolveHosting(ctx, r, true)
	if res.conflict != nil {
		return res.conflict
	}
	if res.foreign {
		return i.foreignServiceError(errors.New("foreign hosting installation"))
	}
	return i.dispatchLinuxResume(ctx, registerCommand, r, r.Workdir, plan, res, out)
}

func (i *installation) detachedRunningMessage(already bool) string {
	prefix := "Memoh is running in detached mode"
	if already {
		prefix = "Memoh is already running in detached mode"
	}
	if effectiveDetachedUpdatePolicy(i.root, os.LookupEnv) == updatePolicyDisabled {
		return prefix + " (auto-start disabled, automatic updates disabled)."
	}
	return prefix + " (auto-start disabled, automatic updates enabled)."
}
