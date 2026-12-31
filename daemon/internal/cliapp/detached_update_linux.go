//go:build linux

package cliapp

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/trustedpath"
)

const (
	detachedExitWaitTimeout    = 2 * time.Minute
	detachedExitPollInterval   = 50 * time.Millisecond
	detachedSettleTimeout      = 30 * time.Second
	detachedSettlePollInterval = 50 * time.Millisecond
)

var (
	_ selfupdate.HandoffDriver     = (*detachedUpdateDriver)(nil)
	_ selfupdate.GuardedActivation = (*detachedUpdateDriver)(nil)
	_ updaterExitWatcher           = (*detachedUpdateDriver)(nil)
)

type detachedUpdateDriver struct {
	lookupEnv func(string) (string, bool)

	mu          sync.Mutex
	updaterDone map[string]chan struct{}
	updaterErr  map[string]error

	local         *installation
	reg           registration
	tx            selfupdate.Transaction
	oldHost       hostingRecord
	oldProc       processRecord
	stateDir      string
	candidateHost *hostingRecord
	candidate     *processRecord
	restoring     bool
}

func newDetachedUpdateDriverForDaemon(lookupEnv func(string) (string, bool)) *detachedUpdateDriver {
	return &detachedUpdateDriver{
		lookupEnv:   lookupEnv,
		updaterDone: make(map[string]chan struct{}),
		updaterErr:  make(map[string]error),
	}
}

func newDetachedUpdateDriverForUpdater(local *installation, lookupEnv func(string) (string, bool)) *detachedUpdateDriver {
	return &detachedUpdateDriver{
		lookupEnv:   lookupEnv,
		updaterDone: make(map[string]chan struct{}),
		updaterErr:  make(map[string]error),
		local:       local,
	}
}

func runLinuxDetachedUpdater(ctx context.Context, serviceDir, registeredLauncher, txID string) error {
	if registeredLauncher == "" || !filepath.IsAbs(registeredLauncher) || !trustedpath.TrustedFile(registeredLauncher, true) {
		return clikit.Configf("registered detached launcher is invalid for self-update")
	}
	local, err := openInstallation(registeredLauncher, serviceDir)
	if err != nil {
		return err
	}
	defer local.close()
	driver := newDetachedUpdateDriverForUpdater(local, os.LookupEnv)
	return selfupdate.RunUpdaterTransactionWithGate(ctx, serviceDir, txID, driver, selfupdate.DefaultVerifier, driver.eligibilityGate)
}

func (d *detachedUpdateDriver) StartUpdater(ctx context.Context, tx selfupdate.Transaction, updaterExe string) error {
	if !selfupdate.ValidTransactionID(tx.ID) || !validInstanceID(tx.DetachedInstanceID) ||
		tx.ServiceDefPath != "" || tx.ServiceBackup != "" || !trustedpath.TrustedFile(updaterExe, true) {
		return errors.New(selfupdate.ErrCodeHandoffFailed)
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return errors.New(selfupdate.ErrCodeHandoffFailed)
	}
	defer func() { _ = devNull.Close() }()

	cmd := exec.CommandContext(context.WithoutCancel(ctx), updaterExe, updateCommand, "--transaction", tx.ID) //nolint:gosec // G204: executes the verified per-transaction updater binary copy directly without a shell.
	cmd.Env = detachedChildEnv(d.lookupEnv)
	cmd.Stdin = devNull
	cmd.Stdout = devNull
	cmd.Stderr = devNull
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if startErr := cmd.Start(); startErr != nil {
		return errors.New(selfupdate.ErrCodeHandoffFailed)
	}
	done := make(chan struct{})
	d.mu.Lock()
	if d.updaterDone == nil {
		d.updaterDone = make(map[string]chan struct{})
		d.updaterErr = make(map[string]error)
	}
	d.updaterDone[tx.ID] = done
	d.mu.Unlock()
	go d.reapUpdater(tx.ID, cmd, done)
	return nil
}

func (d *detachedUpdateDriver) WaitOldExit(ctx context.Context, oldPID int) error {
	if d.local == nil || d.oldProc.PID <= 0 || d.stateDir == "" || (oldPID > 0 && oldPID != d.oldProc.PID) {
		return errors.New(selfupdate.ErrCodeHandoffFailed)
	}
	waitCtx, cancel := context.WithTimeout(ctx, detachedExitWaitTimeout)
	defer cancel()
	ticker := time.NewTicker(detachedExitPollInterval)
	defer ticker.Stop()
	for {
		if d.oldProcessExitedAndFree() {
			return nil
		}
		select {
		case <-waitCtx.Done():
			return errors.New(selfupdate.ErrCodeHandoffFailed)
		case <-ticker.C:
		}
	}
}

func (d *detachedUpdateDriver) ActivateService(ctx context.Context, inst selfupdate.Installation, _, newNative string) error {
	if d.local == nil || newNative == "" || newNative != inst.Native || newNative != d.local.launcher ||
		!trustedpath.TrustedFile(newNative, true) {
		return errors.New(selfupdate.ErrCodeRestartFailed)
	}
	restoring := d.isRestoringPhase()
	hostRec, procRec, err := d.local.launchDetachedForUpdate(ctx, d.reg, d.tx, restoring)
	if !restoring && hostRec.InstanceID != "" {
		hostCopy := hostRec
		d.candidateHost = &hostCopy
	}
	if err != nil {
		return err
	}
	if restoring {
		d.candidate = nil
		d.candidateHost = nil
		return nil
	}
	procCopy := procRec
	d.candidate = &procCopy
	return nil
}

func (d *detachedUpdateDriver) ConfirmActivation(ctx context.Context, tx selfupdate.Transaction) error {
	if d.local == nil || d.candidate == nil || d.candidateHost == nil || d.restoring {
		return errors.New(selfupdate.ErrCodeRestartFailed)
	}
	host, err := d.verifyCandidateRecordsOnDisk(tx.Installation.Native)
	if err != nil {
		return err
	}
	state, inspectErr := d.local.hosting.verifyProcessIdentity(ctx, host, *d.candidate, d.stateDir)
	if inspectErr != nil || state != instanceStateRunning {
		if inspectErr != nil {
			return inspectErr
		}
		return errIdentityMismatch
	}
	return nil
}

func (d *detachedUpdateDriver) BeforeRollback(ctx context.Context, _ selfupdate.Transaction) error {
	d.restoring = true
	if d.local == nil || d.stateDir == "" {
		return errors.New(selfupdate.ErrCodeRollbackRequired)
	}
	candHost := d.candidateHost
	candProc := d.candidate
	if candProc == nil && candHost != nil {
		if diskProc, hasProc, err := readProcessRecord(d.local.root); err == nil && hasProc && diskProc.InstanceID == candHost.InstanceID {
			procCopy := diskProc
			candProc = &procCopy
		}
	}
	if candHost != nil && candProc != nil {
		if err := d.stopCandidateBeforeRollback(ctx, *candHost, *candProc); err != nil {
			return err
		}
	} else if candHost != nil {
		if err := d.ensureWorkspaceLockFree(); err != nil {
			return err
		}
		candHost.Phase = hostingPhaseStopped
		_ = writeHostingRecord(d.local.root, *candHost)
		_ = removeProcessRecordIfMatch(d.local.root, candHost.InstanceID)
	}
	d.candidate = nil
	d.candidateHost = nil
	return d.ensureWorkspaceLockFree()
}

func (d *detachedUpdateDriver) CleanupUpdater(_ context.Context, txID string) error {
	d.mu.Lock()
	delete(d.updaterDone, txID)
	delete(d.updaterErr, txID)
	d.mu.Unlock()
	return nil
}

func (d *detachedUpdateDriver) UpdaterDone(txID string) <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.updaterDone[txID]
}

func (d *detachedUpdateDriver) UpdaterExited(txID string) bool {
	done := d.UpdaterDone(txID)
	if done == nil {
		return false
	}
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func (d *detachedUpdateDriver) verifyCandidateRecordsOnDisk(nativePath string) (hostingRecord, error) {
	host, hasHost, hostErr := readHostingRecord(d.local.root)
	if hostErr != nil || !hasHost || host.Mode != hostingModeDetached || host.Phase != hostingPhaseReady ||
		host.InstanceID != d.candidate.InstanceID || host.Launcher != nativePath {
		return hostingRecord{}, errIdentityMismatch
	}
	procRec, hasProc, procErr := readProcessRecord(d.local.root)
	if procErr != nil || !hasProc || procRec != *d.candidate || procRec.StateDir != d.stateDir {
		return hostingRecord{}, errIdentityMismatch
	}
	info, statErr := os.Stat(nativePath)
	if statErr != nil {
		return hostingRecord{}, errIdentityMismatch
	}
	if dev, ino, ok := fileDevIno(info); !ok || dev != d.candidate.ExeDev || ino != d.candidate.ExeIno {
		return hostingRecord{}, errIdentityMismatch
	}
	return host, nil
}

func (d *detachedUpdateDriver) eligibilityGate(ctx context.Context, tx selfupdate.Transaction) error {
	if d.local == nil || d.local.root == nil {
		return clikit.Configf("installation lock is unavailable for detached self-update")
	}
	res, err := checkLinuxDetachedUpdaterEligibility(
		ctx, d.local.root, d.local.launcher, tx, d.local.hosting, d.lookupEnv, os.Getppid(),
	)
	if err != nil {
		return err
	}
	d.reg = res.reg
	d.tx = tx
	d.oldHost = res.host
	d.oldProc = res.proc
	d.stateDir = res.stateDir
	return nil
}

func (d *detachedUpdateDriver) isRestoringPhase() bool {
	if d.restoring {
		return true
	}
	if d.local == nil || d.local.root == nil || !selfupdate.ValidTransactionID(d.tx.ID) {
		return false
	}
	curTx, err := selfupdate.LoadTransaction(selfupdate.TxDir(d.local.root.Name(), d.tx.ID))
	return err == nil && curTx.Phase != selfupdate.PhaseRestarting
}

func (d *detachedUpdateDriver) oldProcessExitedAndFree() bool {
	if d.local.hosting.bootID != nil {
		if curBoot, err := d.local.hosting.bootID(); err == nil && curBoot != "" && curBoot != d.oldProc.BootID {
			lockState, _, _, lockErr := d.local.hosting.checkLock(d.stateDir)
			return lockErr == nil && lockState == lockProbeFree
		}
	}
	return d.local.hosting.isDetachedExitedAndFree(d.oldProc, d.stateDir)
}

func (d *detachedUpdateDriver) stopCandidateBeforeRollback(ctx context.Context, host hostingRecord, procRec processRecord) error {
	state, inspectErr := d.local.hosting.verifyProcessIdentity(ctx, host, procRec, d.stateDir)
	switch state {
	case instanceStateStopped:
		if !d.local.hosting.isDetachedExitedAndFree(procRec, d.stateDir) {
			return errors.New("candidate workspace lock is still held before rollback")
		}
	case instanceStateRunning, instanceStateStarting, instanceStateStopping:
		host.Phase = hostingPhaseStopping
		_ = writeHostingRecord(d.local.root, host)
		if err := d.local.hosting.stopVerifiedDetached(ctx, host, procRec, d.stateDir); err != nil {
			return err
		}
	default:
		if inspectErr != nil {
			return inspectErr
		}
		return errIdentityMismatch
	}
	host.Phase = hostingPhaseStopped
	if err := writeHostingRecord(d.local.root, host); err != nil {
		return err
	}
	return removeProcessRecordIfMatch(d.local.root, host.InstanceID)
}

func (d *detachedUpdateDriver) ensureWorkspaceLockFree() error {
	lockState, _, _, lockErr := d.local.hosting.checkLock(d.stateDir)
	if lockErr != nil || lockState != lockProbeFree {
		return errors.New("workspace lock is still held or unverifiable before rollback")
	}
	return nil
}

func (d *detachedUpdateDriver) reapUpdater(txID string, cmd *exec.Cmd, done chan struct{}) {
	waitErr := cmd.Wait()
	d.mu.Lock()
	if d.updaterErr != nil {
		d.updaterErr[txID] = waitErr
	}
	d.mu.Unlock()
	close(done)
}
