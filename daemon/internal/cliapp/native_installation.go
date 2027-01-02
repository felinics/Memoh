package cliapp

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/clientcmd"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/ownerauth"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/owneripc"
)

const (
	updateCommand         = "__self-update"
	jsonFlag              = "--json"
	defaultReadyWait      = 30 * time.Second
	defaultMandatoryRetry = time.Minute
)

var (
	discoverInstallationFunc = selfupdate.Discover
	errUpdateDeferred        = errors.New("update deferred due to concurrent operation")
	errHandoffUncertain      = errors.New("updater handoff outcome is uncertain")
)

type updaterExitWatcher interface {
	UpdaterDone(txID string) <-chan struct{}
	UpdaterExited(txID string) bool
}

type daemonUpdater struct {
	serviceDir         string
	serviceRoot        *os.Root
	native             string
	serviceDefPath     string
	detachedInstanceID string
	inst               selfupdate.Installation
	sched              *selfupdate.Scheduler
	lookupEnv          func(string) (string, bool)
	driver             selfupdate.HandoffDriver
	fetcher            selfupdate.Fetcher
	downloader         selfupdate.Downloader
	verifier           selfupdate.Verifier
	readyTimeout       time.Duration
	mandatoryRetry     time.Duration
	enabled            bool

	mu             sync.Mutex
	drainSignal    chan struct{}
	drainClosed    bool
	planReady      chan selfupdate.Plan
	periodicCancel context.CancelFunc
	periodicWG     sync.WaitGroup
}

func defaultServiceDir() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil || !filepath.IsAbs(dir) {
		return "", clikit.Configf("cannot locate user configuration directory")
	}
	return filepath.Join(dir, appName, "service"), nil
}

func runUpdateCommand(args []string, stderr io.Writer) int {
	if !clientcmd.CleanEnvironment() || !clientcmd.PersonalAccount() {
		_, _ = fmt.Fprintln(stderr, "memoh: updater requires a clean unelevated user account")
		return clikit.ExitConfig
	}
	if err := checkMachineHome(); err != nil {
		return daemonFailure(stderr, err)
	}
	fs := flag.NewFlagSet(updateCommand, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	txID := fs.String("transaction", "", "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || !selfupdate.ValidTransactionID(*txID) {
		_, _ = fmt.Fprintln(stderr, "memoh: invalid update transaction invocation")
		return clikit.ExitUsage
	}
	serviceDir, err := defaultServiceDir()
	if err != nil {
		return daemonFailure(stderr, err)
	}
	ctx, stop := daemonContext()
	defer stop()
	err = runPlatformUpdater(ctx, serviceDir, *txID)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "memoh: update failed (%s)\n", err)
		return clikit.ExitUnavailable
	}
	return clikit.ExitOK
}

func (i *installation) writeInstallation(inst selfupdate.Installation) error {
	return selfupdate.Save(i.root, inst)
}

func (i *installation) describeUpdateState(out io.Writer) {
	if i == nil || i.root == nil {
		_, _ = fmt.Fprintln(out, selfupdate.FormatStatusSummary(selfupdate.State{Schema: 1, State: selfupdate.StateIdle}))
		return
	}
	st, err := selfupdate.LoadState(i.root)
	if err != nil {
		_, _ = fmt.Fprintln(out, "Update state: unavailable")
		return
	}
	_, _ = fmt.Fprintln(out, selfupdate.FormatStatusSummary(st))
}

func (i *installation) statusJSON(ctx context.Context, native string, stdout, stderr io.Writer) int {
	if i.hosting.nonSystemd {
		report, _, _ := i.linuxStatusReport(ctx, os.LookupEnv)
		data, marshalErr := json.Marshal(report)
		if marshalErr != nil {
			return daemonFailure(stderr, marshalErr)
		}
		_, _ = fmt.Fprintln(stdout, string(data))
		if report.Service != string(instanceStateRunning) {
			return clikit.ExitUnavailable
		}
		return clikit.ExitOK
	}
	cmd, err := service.Parse("status", nil)
	if err != nil {
		return daemonFailure(stderr, err)
	}
	serviceState := "running"
	runErr := i.manage(cmd, ctx, native, io.Discard)
	if runErr != nil {
		serviceState = "stopped"
	}
	payload := daemonStatusJSON{
		Service:      serviceState,
		Mode:         platformDefaultHostingMode(),
		AutoStart:    true,
		UpdatePolicy: string(effectiveSystemUpdatePolicy(i.root, os.LookupEnv)),
		Update:       loadStatusUpdateState(i.root),
	}
	i.populateOwnerWorkspaceStatus(ctx, &payload)
	data, marshalErr := json.Marshal(payload)
	if marshalErr != nil {
		return daemonFailure(stderr, marshalErr)
	}
	_, _ = fmt.Fprintln(stdout, string(data))
	if runErr != nil {
		return clikit.ExitUnavailable
	}
	return clikit.ExitOK
}

func loadStatusUpdateState(root *os.Root) selfupdate.State {
	if root == nil {
		return selfupdate.State{Schema: 1, State: selfupdate.StateIdle}
	}
	st, err := selfupdate.LoadState(root)
	if err != nil {
		return selfupdate.State{Schema: 1, State: selfupdate.StateInstallationInvalid, ErrorCode: selfupdate.ErrCodeInstallationInvalid}
	}
	return st
}

func openDaemonUpdater(native string, policy updatePolicy, lookupEnv func(string) (string, bool)) *daemonUpdater {
	return openDaemonUpdaterWithDriver(native, policy, service.UpdateDriver(native), service.ServiceDefPath(), "", lookupEnv)
}

func openDaemonUpdaterWithDriver(
	native string,
	policy updatePolicy,
	driver selfupdate.HandoffDriver,
	serviceDefPath string,
	detachedInstanceID string,
	lookupEnv func(string) (string, bool),
) *daemonUpdater {
	if policy != updatePolicyAuto || native == "" || clientversion.ValidateBuildVersion(clientversion.Build) != nil {
		return nil
	}
	serviceDir, err := defaultServiceDir()
	if err != nil {
		return nil
	}
	root, err := os.OpenRoot(serviceDir)
	if err != nil {
		return nil
	}
	inst, ok, err := selfupdate.Load(root)
	if err == nil && !ok {
		_ = root.Close()
		return nil
	}
	if err != nil || inst.Validate(native) != nil {
		markInstallationInvalid(root)
		_ = root.Close()
		return nil
	}
	return newDaemonUpdaterWithDriver(serviceDir, root, native, inst, driver, serviceDefPath, detachedInstanceID, lookupEnv)
}

func newDaemonUpdaterWithDriver(
	serviceDir string,
	root *os.Root,
	native string,
	inst selfupdate.Installation,
	driver selfupdate.HandoffDriver,
	serviceDefPath string,
	detachedInstanceID string,
	lookupEnv func(string) (string, bool),
) *daemonUpdater {
	st, err := selfupdate.LoadState(root)
	if err != nil {
		st = selfupdate.State{Schema: 1, State: selfupdate.StateIdle}
	}
	return &daemonUpdater{
		serviceDir:         serviceDir,
		serviceRoot:        root,
		native:             native,
		serviceDefPath:     serviceDefPath,
		detachedInstanceID: detachedInstanceID,
		inst:               inst,
		sched:              selfupdate.NewScheduler(st, nil, nil),
		lookupEnv:          lookupEnv,
		driver:             driver,
		fetcher:            selfupdate.DefaultFetcher(nil),
		downloader:         selfupdate.DefaultDownloader(nil),
		verifier:           selfupdate.DefaultVerifier,
		readyTimeout:       defaultReadyWait,
		mandatoryRetry:     defaultMandatoryRetry,
		drainSignal:        make(chan struct{}),
		planReady:          make(chan selfupdate.Plan, 1),
		enabled:            selfupdate.AutoUpdateEnabled(inst, lookupEnv),
	}
}

func markInstallationInvalid(root *os.Root) {
	st, _ := selfupdate.LoadState(root)
	st.State = selfupdate.StateInstallationInvalid
	st.ErrorCode = selfupdate.ErrCodeInstallationInvalid
	_ = selfupdate.SaveState(root, st)
}

func (u *daemonUpdater) close() {
	if u == nil {
		return
	}
	u.stopPeriodic()
	if u.serviceRoot != nil {
		_ = u.serviceRoot.Close()
	}
}

func (u *daemonUpdater) reloadState() {
	if u == nil || u.serviceRoot == nil {
		return
	}
	st, err := selfupdate.LoadState(u.serviceRoot)
	if err != nil {
		st = selfupdate.State{Schema: 1, State: selfupdate.StateIdle}
	}
	u.mu.Lock()
	u.sched = selfupdate.NewScheduler(st, nil, nil)
	u.mu.Unlock()
}

func (u *daemonUpdater) scheduler() *selfupdate.Scheduler {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.sched
}

func (u *daemonUpdater) drainChan() <-chan struct{} {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.drainSignal
}

func (u *daemonUpdater) signalPlan(plan selfupdate.Plan) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.drainClosed {
		return
	}
	select {
	case u.planReady <- plan:
		close(u.drainSignal)
		u.drainClosed = true
	default:
	}
}

func (u *daemonUpdater) takePlan() (selfupdate.Plan, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	select {
	case plan := <-u.planReady:
		return plan, true
	default:
		return selfupdate.Plan{}, false
	}
}

func (u *daemonUpdater) resetDrain() {
	u.mu.Lock()
	defer u.mu.Unlock()
	select {
	case <-u.planReady:
	default:
	}
	u.drainSignal = make(chan struct{})
	u.drainClosed = false
}

func (u *daemonUpdater) recordStartupReceipt() {
	if u == nil {
		return
	}
	version := clientversion.SemVer()
	if txID := selfupdate.FindPendingRestartTransaction(u.serviceDir, version); txID != "" {
		_ = selfupdate.WriteHealthReceipt(u.serviceDir, txID, version)
	}
	serviceRoot, err := os.OpenRoot(u.serviceDir)
	if err != nil {
		return
	}
	defer func() { _ = serviceRoot.Close() }()
	// Acquire the nonblocking update lock so cleanup never races an in-flight
	// updater transaction; skip cleanup when the lock is held.
	_ = selfupdate.WithUpdateLock(serviceRoot, func() error {
		selfupdate.CleanupCompleted(u.serviceDir)
		if !selfupdate.HasActiveTransaction(u.serviceDir) {
			selfupdate.CleanupStaleArtifacts(u.native)
		}
		return nil
	})
}

func (u *daemonUpdater) startPeriodic(ctx context.Context) {
	if u == nil || !u.enabled || u.fetcher == nil {
		return
	}
	u.stopPeriodic()
	pCtx, cancel := context.WithCancel(ctx)
	u.mu.Lock()
	u.periodicCancel = cancel
	u.mu.Unlock()
	u.periodicWG.Go(func() {
		delay := selfupdate.FirstCheckDelay()
		for {
			timer := time.NewTimer(delay)
			select {
			case <-pCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			u.runCheck(pCtx)
			delay = u.scheduler().NextCheckDelay()
		}
	})
}

func (u *daemonUpdater) stopPeriodic() {
	if u == nil {
		return
	}
	u.mu.Lock()
	cancel := u.periodicCancel
	u.periodicCancel = nil
	u.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	u.periodicWG.Wait()
}

func (u *daemonUpdater) runCheck(ctx context.Context) {
	if u.fetcher == nil {
		return
	}
	if checkNoActiveUpdate(u.serviceRoot) != nil {
		return
	}
	dec, ran := u.scheduler().Check(ctx, u.inst, clientversion.SemVer(), clientversion.Number(), u.fetcher)
	if !ran {
		return
	}
	_ = u.saveStateIfNoActiveUpdate(dec.State)
	if dec.Plan != nil {
		u.signalPlan(*dec.Plan)
	}
}

func (u *daemonUpdater) saveStateIfNoActiveUpdate(st selfupdate.State) error {
	if u == nil || u.serviceRoot == nil {
		return nil
	}
	return selfupdate.WithUpdateLock(u.serviceRoot, func() error {
		if checkErr := checkNoActiveUpdateStateAndTx(u.serviceRoot); checkErr != nil {
			return checkErr
		}
		return selfupdate.SaveState(u.serviceRoot, st)
	})
}

func (u *daemonUpdater) handleMandatory(ctx context.Context, minimum uint64, stderr io.Writer) int {
	u.stopPeriodic()
	if u == nil || !u.enabled || u.driver == nil || u.fetcher == nil {
		if u != nil {
			st := u.scheduler().RecordManualRequired(clientversion.SemVer(), minimum)
			_ = u.saveStateIfNoActiveUpdate(st)
		}
		_, _ = fmt.Fprintln(stderr, "memoh: server requires a newer client; download and run the official installer for your platform")
		<-ctx.Done()
		return clikit.ExitOK
	}
	_, code := u.runMandatoryLoop(ctx, minimum, stderr)
	return code
}

func (u *daemonUpdater) handleDetachedMandatory(ctx context.Context, minimum uint64, stderr io.Writer) (bool, int) {
	u.stopPeriodic()
	if u == nil || !u.enabled || u.driver == nil || u.fetcher == nil {
		return false, clikit.ExitUnavailable
	}
	return u.runMandatoryLoop(ctx, minimum, stderr)
}

func (u *daemonUpdater) runMandatoryLoop(ctx context.Context, minimum uint64, stderr io.Writer) (bool, int) {
	sched := u.scheduler()
	sched.RecordRequired(minimum)
	retryDelay := u.mandatoryRetry
	if retryDelay <= 0 {
		retryDelay = defaultMandatoryRetry
	}
	for ctx.Err() == nil {
		if handedOff, code, done := u.attemptMandatoryCheck(ctx, sched, stderr); done {
			return handedOff, code
		}
		waitTimer := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			waitTimer.Stop()
			return false, clikit.ExitOK
		case <-waitTimer.C:
		}
	}
	return false, clikit.ExitOK
}

func (u *daemonUpdater) attemptMandatoryCheck(ctx context.Context, sched *selfupdate.Scheduler, stderr io.Writer) (bool, int, bool) {
	dec, ran := sched.Check(ctx, u.inst, clientversion.SemVer(), clientversion.Number(), u.fetcher)
	if !ran {
		return false, 0, false
	}
	_ = u.saveStateIfNoActiveUpdate(dec.State)
	if dec.Plan == nil {
		return false, 0, false
	}
	err := u.handoff(ctx, *dec.Plan)
	if err == nil {
		return true, clikit.ExitOK, true
	}
	if errors.Is(err, errHandoffUncertain) {
		_, _ = fmt.Fprintf(stderr, "memohd: mandatory update handoff uncertain (%s)\n", err)
		return false, clikit.ExitUnavailable, true
	}
	return false, 0, false
}

func (u *daemonUpdater) handoff(ctx context.Context, plan selfupdate.Plan) error {
	if u == nil || u.driver == nil {
		return errors.New(selfupdate.ErrCodeHandoffFailed)
	}
	tx, txDir, updaterExe, err := u.prepareTransaction(ctx, plan)
	if err != nil {
		return err
	}
	if err = u.driver.StartUpdater(ctx, tx, updaterExe); err != nil {
		return u.reconcileFailedHandoff(ctx, tx, txDir, updaterExe, true)
	}
	if err = u.waitForUpdaterReady(ctx, txDir, tx.ID); err != nil {
		if readyFileMatches(txDir, tx.ID) {
			return nil
		}
		return u.reconcileFailedHandoff(ctx, tx, txDir, updaterExe, false)
	}
	return nil
}

func (u *daemonUpdater) prepareTransaction(ctx context.Context, plan selfupdate.Plan) (selfupdate.Transaction, string, string, error) {
	gLock, err := statelock.AcquireAt(u.serviceRoot)
	if errors.Is(err, statelock.ErrHeld) {
		return selfupdate.Transaction{}, "", "", errUpdateDeferred
	}
	if err != nil {
		return selfupdate.Transaction{}, "", "", err
	}
	releaseG := sync.OnceFunc(func() { _ = gLock.Release() })
	defer releaseG()

	var tx selfupdate.Transaction
	var txDir, updaterExe string
	lockErr := selfupdate.WithUpdateLock(u.serviceRoot, func() error {
		var prepErr error
		tx, txDir, prepErr = u.reserveTransactionLocked(plan)
		if prepErr != nil {
			return prepErr
		}
		releaseG()
		updaterExe, prepErr = u.stageBackupAndHandOffLocked(ctx, txDir, &tx, plan)
		return prepErr
	})
	if errors.Is(lockErr, selfupdate.ErrUpdateLocked) {
		return selfupdate.Transaction{}, "", "", errUpdateDeferred
	}
	if lockErr != nil {
		return selfupdate.Transaction{}, "", "", lockErr
	}
	return tx, txDir, updaterExe, nil
}

func (u *daemonUpdater) reserveTransactionLocked(plan selfupdate.Plan) (selfupdate.Transaction, string, error) {
	if hasActiveReplacementInDir(u.serviceRoot) {
		return selfupdate.Transaction{}, "", errUpdateDeferred
	}
	if err := checkNoActiveUpdateStateAndTx(u.serviceRoot); err != nil {
		return selfupdate.Transaction{}, "", err
	}
	if u.detachedInstanceID != "" {
		host, hasHost, hostErr := readHostingRecord(u.serviceRoot)
		if hostErr != nil || !hasHost || host.Mode != hostingModeDetached ||
			host.Phase != hostingPhaseReady || host.InstanceID != u.detachedInstanceID || host.Launcher != u.native {
			return selfupdate.Transaction{}, "", errors.New(selfupdate.ErrCodeHandoffFailed)
		}
	}
	tx, txDir, err := selfupdate.CreateTransaction(u.serviceRoot, u.inst, clientversion.SemVer(), plan, os.Getpid(), u.serviceDefPath)
	if err != nil {
		u.recordHandoffFailure(plan.TargetVersion, selfupdate.ErrCodeStageFailed)
		return selfupdate.Transaction{}, "", err
	}
	if u.detachedInstanceID != "" {
		tx.DetachedInstanceID = u.detachedInstanceID
		if saveErr := selfupdate.SaveTransaction(txDir, tx); saveErr != nil {
			u.abortPreHandoff(txDir, &tx, "", plan.TargetVersion, selfupdate.ErrCodeStageFailed)
			return selfupdate.Transaction{}, "", saveErr
		}
	}
	st := u.scheduler().State()
	st.State = selfupdate.StateStaging
	st.TargetVersion = plan.TargetVersion
	if saveErr := selfupdate.SaveState(u.serviceRoot, st); saveErr != nil {
		u.abortPreHandoff(txDir, &tx, "", plan.TargetVersion, selfupdate.ErrCodeStageFailed)
		return selfupdate.Transaction{}, "", saveErr
	}
	return tx, txDir, nil
}

func (u *daemonUpdater) stageBackupAndHandOffLocked(
	ctx context.Context,
	txDir string,
	tx *selfupdate.Transaction,
	plan selfupdate.Plan,
) (string, error) {
	if _, stageErr := selfupdate.Stage(ctx, txDir, tx, plan.Release, u.downloader, u.verifier); stageErr != nil {
		u.abortPreHandoff(txDir, tx, "", plan.TargetVersion, selfupdate.ErrCodeStageFailed)
		return "", stageErr
	}
	if backupErr := selfupdate.Backup(txDir, tx); backupErr != nil {
		u.abortPreHandoff(txDir, tx, "", plan.TargetVersion, selfupdate.ErrCodeStageFailed)
		return "", backupErr
	}
	updaterExe, _, copyErr := selfupdate.CopyUpdaterBinary(txDir, u.inst.Native)
	if copyErr != nil {
		u.abortPreHandoff(txDir, tx, updaterExe, plan.TargetVersion, selfupdate.ErrCodeHandoffFailed)
		return "", copyErr
	}
	tx.Phase = selfupdate.PhaseHandingOff
	if saveErr := selfupdate.SaveTransaction(txDir, *tx); saveErr != nil {
		u.abortPreHandoff(txDir, tx, updaterExe, plan.TargetVersion, selfupdate.ErrCodeHandoffFailed)
		return "", saveErr
	}
	st := u.scheduler().State()
	st.State = selfupdate.StateHandingOff
	st.TargetVersion = plan.TargetVersion
	_ = selfupdate.SaveState(u.serviceRoot, st)
	return updaterExe, nil
}

func (u *daemonUpdater) waitForUpdaterReady(ctx context.Context, txDir, txID string) error {
	timeout := u.readyTimeout
	if timeout <= 0 {
		timeout = defaultReadyWait
	}
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if watcher, ok := u.driver.(updaterExitWatcher); ok {
		if done := watcher.UpdaterDone(txID); done != nil {
			go func() {
				select {
				case <-done:
					cancel()
				case <-waitCtx.Done():
				}
			}()
		}
	}
	return selfupdate.WaitReady(waitCtx, txDir, txID, timeout)
}

func (u *daemonUpdater) reconcileFailedHandoff(
	ctx context.Context,
	tx selfupdate.Transaction,
	txDir string,
	updaterExe string,
	provenNotStarted bool,
) error {
	gLock, err := statelock.AcquireAt(u.serviceRoot)
	if err != nil {
		if readyFileMatches(txDir, tx.ID) {
			return nil
		}
		return errHandoffUncertain
	}
	defer func() { _ = gLock.Release() }()

	var outcome error
	lockErr := selfupdate.WithUpdateLock(u.serviceRoot, func() error {
		outcome = u.reconcileFailedHandoffLocked(ctx, tx, txDir, updaterExe, provenNotStarted)
		return nil
	})
	if lockErr != nil {
		if readyFileMatches(txDir, tx.ID) {
			return nil
		}
		return errHandoffUncertain
	}
	return outcome
}

func (u *daemonUpdater) reconcileFailedHandoffLocked(
	ctx context.Context,
	tx selfupdate.Transaction,
	txDir string,
	updaterExe string,
	provenNotStarted bool,
) error {
	curTx, loadErr := selfupdate.LoadTransaction(txDir)
	if loadErr != nil {
		return errHandoffUncertain
	}
	unconsumed := curTx.Phase == selfupdate.PhaseHandingOff || curTx.Phase == selfupdate.PhaseBackedUp
	if readyFileMatches(txDir, tx.ID) {
		if unconsumed {
			return nil
		}
		return errHandoffUncertain
	}
	if !unconsumed {
		return errHandoffUncertain
	}
	proven := provenNotStarted
	if !proven {
		if watcher, ok := u.driver.(updaterExitWatcher); ok {
			proven = watcher.UpdaterExited(tx.ID)
		}
	}
	if !proven {
		return errHandoffUncertain
	}
	_ = u.driver.CleanupUpdater(context.WithoutCancel(ctx), tx.ID)
	u.abortPreHandoff(txDir, &curTx, updaterExe, tx.TargetVersion, selfupdate.ErrCodeHandoffFailed)
	return errors.New(selfupdate.ErrCodeHandoffFailed)
}

func (u *daemonUpdater) abortPreHandoff(txDir string, tx *selfupdate.Transaction, updaterExe, targetVersion, code string) {
	if tx != nil && txDir != "" {
		tx.Phase = selfupdate.PhaseRolledBack
		_ = selfupdate.SaveTransaction(txDir, *tx)
		u.removeOwnedTransactionArtifacts(*tx, updaterExe)
	}
	u.recordHandoffFailure(targetVersion, code)
}

func (u *daemonUpdater) removeOwnedTransactionArtifacts(tx selfupdate.Transaction, updaterExe string) {
	if tx.StagedPath != "" && tx.StagedPath == selfupdate.StagedBinaryPath(tx.Installation.Native, tx.ID) {
		_ = os.Remove(tx.StagedPath)
	}
	if tx.BackupPath != "" && tx.BackupPath == selfupdate.BackupBinaryPath(tx.Installation.Native, tx.ID) {
		_ = os.Remove(tx.BackupPath)
	}
	if updaterExe != "" && filepath.Dir(updaterExe) == selfupdate.TxDir(u.serviceDir, tx.ID) {
		_ = os.Remove(updaterExe)
	}
}

func readyFileMatches(txDir, txID string) bool {
	if !selfupdate.ValidTransactionID(txID) || txDir == "" {
		return false
	}
	data, err := os.ReadFile(filepath.Join(txDir, selfupdate.ReadyFile)) //nolint:gosec // G304: private transaction directory created by this user.
	return err == nil && string(data) == txID+"\n"
}

func (u *daemonUpdater) recordHandoffFailure(targetVersion, code string) {
	st := u.scheduler().RecordFailure(targetVersion, code)
	_ = selfupdate.SaveState(u.serviceRoot, st)
}

func (i *installation) populateOwnerWorkspaceStatus(ctx context.Context, payload *daemonStatusJSON) {
	if payload == nil {
		return
	}
	payload.OwnerMode = string(owneripc.ModeSignedOut)
	payload.RegistrationState = owneripc.RegistrationStateNone
	payload.LinkState = owneripc.LinkStateStopped
	if i == nil || i.root == nil {
		return
	}
	serviceDir := i.root.Name()
	i.populateLocalRegistrationStatus(serviceDir, payload)
	populateLiveIPCStatus(ctx, serviceDir, payload)
}

func (i *installation) populateLocalRegistrationStatus(serviceDir string, payload *daemonStatusJSON) {
	if reg, hasReg, err := i.read(); err == nil && hasReg {
		payload.WorkspaceID = reg.Workspace
		switch {
		case reg.legacyNoFilesDisabled:
			payload.RegistrationState = owneripc.RegistrationStateLegacyNoFiles
		case reg.Workspace != "":
			payload.RegistrationState = owneripc.RegistrationStateRegistered
		default:
			payload.RegistrationState = owneripc.RegistrationStatePendingEnrollment
		}
	} else if _, hasPending, pErr := i.readPendingEnrollment(); pErr == nil && hasPending {
		payload.RegistrationState = owneripc.RegistrationStatePendingEnrollment
	}
	if sum, found, err := ownerauth.ReadStateSummary(serviceDir); err == nil && found {
		payload.OwnerMode = string(sum.Mode)
		payload.Authenticated = sum.Mode == owneripc.ModeActive
		if sum.Mode == owneripc.ModeActive && sum.LinkBinding != nil && payload.WorkspaceID != "" && sum.LinkBinding.WorkspaceID == payload.WorkspaceID {
			payload.LinkBound = true
		}
	}
}

func populateLiveIPCStatus(ctx context.Context, serviceDir string, payload *daemonStatusJSON) {
	probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	client := owneripc.NewClient(owneripc.ClientConfig{
		ServiceDir:     serviceDir,
		RequestTimeout: 500 * time.Millisecond,
	})
	if st, err := client.Status(probeCtx, owneripc.StatusRequest{}); err == nil {
		payload.OwnerMode = string(st.Mode)
		payload.Authenticated = st.Mode == owneripc.ModeActive
	}
	if ws, err := client.WorkspaceStatus(probeCtx); err == nil {
		if ws.WorkspaceID != "" {
			payload.WorkspaceID = ws.WorkspaceID
		}
		if ws.RegistrationState != "" {
			payload.RegistrationState = ws.RegistrationState
		}
		payload.LinkBound = ws.Bound
		if ws.LinkState != "" {
			payload.LinkState = ws.LinkState
		}
		payload.Ready = ws.Ready
	}
}

func (i *installation) describeOwnerStatus(ctx context.Context, out io.Writer) {
	if out == nil {
		return
	}
	var report daemonStatusJSON
	i.populateOwnerWorkspaceStatus(ctx, &report)
	_, _ = fmt.Fprintf(out, "Owner mode: %s (authenticated: %t)\n", report.OwnerMode, report.Authenticated)
	_, _ = fmt.Fprintf(out, "Registration: %s · Link bound: %t · Link state: %s · Ready: %t\n",
		report.RegistrationState, report.LinkBound, report.LinkState, report.Ready)
}
