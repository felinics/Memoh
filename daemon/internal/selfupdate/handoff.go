package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/store"
)

const (
	readyWaitTimeout   = 30 * time.Second
	exitWaitTimeout    = 2 * time.Minute
	receiptWaitTimeout = 2 * time.Minute
	rollbackTimeout    = 2 * time.Minute
	pollInterval       = 100 * time.Millisecond
)

// HandoffDriver abstracts OS-specific one-shot updater registration and service restart.
type HandoffDriver interface {
	StartUpdater(ctx context.Context, tx Transaction, updaterExe string) error
	WaitOldExit(ctx context.Context, oldPID int) error
	ActivateService(ctx context.Context, inst Installation, oldNative, newNative string) error
	CleanupUpdater(ctx context.Context, txID string) error
}

// GuardedActivation is an optional extension of HandoffDriver for hosting modes
// (such as Linux detached mode) that must verify live candidate identity after
// health receipt and cooperatively stop and unlock a failed candidate before
// restoring the backup binary.
type GuardedActivation interface {
	ConfirmActivation(ctx context.Context, tx Transaction) error
	BeforeRollback(ctx context.Context, tx Transaction) error
}

// ServiceDefRollbackRestorer is an optional extension of HandoffDriver for
// drivers that verify or restore the service definition themselves during
// rollback instead of allowing an unconditional rename over tx.ServiceDefPath.
type ServiceDefRollbackRestorer interface {
	RestoreServiceDef(ctx context.Context, tx Transaction) error
}

// WithUpdateLock acquires the nonblocking per-installation update lock under
// serviceRoot, executes fn while holding it, and releases it before returning.
func WithUpdateLock(serviceRoot *os.Root, fn func() error) error {
	if serviceRoot == nil {
		return errors.New("service directory root is required")
	}
	lock, err := acquireUpdateLock(serviceRoot)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()
	if fn == nil {
		return nil
	}
	return fn()
}

// WriteReady signals to the old daemon that the independent updater task owns the transaction.
func WriteReady(txDir, txID string) error {
	root, err := os.OpenRoot(txDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return store.WriteAtomicPrivate(root, ReadyFile, []byte(txID+"\n"))
}

// WaitReady waits until the one-shot updater task writes its ready marker.
func WaitReady(ctx context.Context, txDir, txID string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = readyWaitTimeout
	}
	deadline := time.Now().Add(timeout)
	path := filepath.Join(txDir, ReadyFile)
	want := txID + "\n"
	for {
		if data, err := os.ReadFile(path); err == nil && string(data) == want { //nolint:gosec // G304: private transaction directory created by this user.
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New(ErrCodeHandoffFailed)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// DefaultWaitOldExit waits for oldPID to exit using OS process monitoring.
func DefaultWaitOldExit(ctx context.Context, oldPID int) error {
	wctx, cancel := context.WithTimeout(ctx, exitWaitTimeout)
	defer cancel()
	return waitProcessExit(wctx, oldPID)
}

// RunUpdaterTransaction executes the detached one-shot __self-update flow.
// It never touches registration.json or machine credentials.
func RunUpdaterTransaction(
	ctx context.Context,
	serviceDir string,
	txID string,
	driver HandoffDriver,
	verify Verifier,
) error {
	return RunUpdaterTransactionWithGate(ctx, serviceDir, txID, driver, verify, nil)
}

// RunUpdaterTransactionWithGate executes the detached one-shot __self-update
// flow after running eligible under the update lock. If eligible returns a
// non-nil error, transaction state, backups, and updater cleanup are left
// untouched without invoking driver.CleanupUpdater.
func RunUpdaterTransactionWithGate(
	ctx context.Context,
	serviceDir string,
	txID string,
	driver HandoffDriver,
	verify Verifier,
	eligible func(context.Context, Transaction) error,
) error {
	if !ValidTransactionID(txID) {
		return errors.New("invalid transaction id")
	}
	serviceRoot, err := os.OpenRoot(serviceDir)
	if err != nil {
		return err
	}
	defer func() { _ = serviceRoot.Close() }()

	cleanup := eligible == nil
	defer func() {
		if cleanup && driver != nil {
			_ = driver.CleanupUpdater(context.WithoutCancel(ctx), txID)
		}
	}()

	lock, err := acquireUpdateLock(serviceRoot)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()

	txDir := TxDir(serviceDir, txID)
	tx, err := LoadTransaction(txDir)
	if err != nil {
		return err
	}
	if tx.IsExpired(time.Now().UTC()) || (tx.Phase != PhaseHandingOff && tx.Phase != PhaseBackedUp) {
		return errors.New("transaction is expired or already consumed")
	}
	if eligible != nil {
		if err = eligible(ctx, tx); err != nil {
			return err
		}
		cleanup = true
	}
	return executeLockedTransaction(ctx, serviceRoot, txDir, &tx, driver, verify)
}

func executeLockedTransaction(
	ctx context.Context,
	serviceRoot *os.Root,
	txDir string,
	tx *Transaction,
	driver HandoffDriver,
	verify Verifier,
) error {
	waiter := prepareOldProcessWait(tx.OldPID)
	defer waiter.close()
	if err := WriteReady(txDir, tx.ID); err != nil {
		return failWithBackoff(serviceRoot, txDir, tx, ErrCodeHandoffFailed, false)
	}
	if err := waitForOldDaemonExit(ctx, waiter, driver, tx.OldPID); err != nil {
		return failWithBackoff(serviceRoot, txDir, tx, ErrCodeHandoffFailed, false)
	}
	if err := checkBinaryWritable(tx.Installation.Native); err != nil {
		if errors.Is(err, ErrBinaryBusy) {
			return failAndRestartOld(ctx, serviceRoot, txDir, tx, driver, ErrCodeBinaryBusy)
		}
		return failAndRestartOld(ctx, serviceRoot, txDir, tx, driver, ErrCodeStageFailed)
	}
	if err := swapAndVerifyNative(ctx, txDir, tx, verify); err != nil {
		if errors.Is(err, ErrBinaryBusy) {
			return failAndRestartOld(ctx, serviceRoot, txDir, tx, driver, ErrCodeBinaryBusy)
		}
		return rollbackAndReport(ctx, serviceRoot, txDir, tx, driver, err.Error())
	}
	return restartAndConfirm(ctx, serviceRoot, txDir, tx, driver)
}

func waitForOldDaemonExit(ctx context.Context, waiter oldProcessWaiter, driver HandoffDriver, oldPID int) error {
	if waiter.hasHandle() {
		wctx, cancel := context.WithTimeout(ctx, exitWaitTimeout)
		defer cancel()
		if err := waiter.wait(wctx); err != nil {
			return err
		}
	}
	if driver != nil {
		return driver.WaitOldExit(ctx, oldPID)
	}
	return nil
}

func swapAndVerifyNative(ctx context.Context, txDir string, tx *Transaction, verify Verifier) error {
	if err := VerifyStagedBeforeSwap(ctx, tx, verify); err != nil {
		return errors.New(ErrCodeValidationFailed)
	}
	tx.Phase = PhaseInstalling
	if err := SaveTransaction(txDir, *tx); err != nil {
		return errors.New(ErrCodeStageFailed)
	}
	if err := replaceBinaryAtomic(tx.Installation.Native, tx.StagedPath, tx.BackupPath, tx.ID); err != nil {
		if errors.Is(err, ErrBinaryBusy) {
			return ErrBinaryBusy
		}
		return errors.New(ErrCodeStageFailed)
	}
	tx.Phase = PhaseValidating
	if saveErr := SaveTransaction(txDir, *tx); saveErr != nil {
		return errors.New(ErrCodeValidationFailed)
	}
	_, wantRel, err := validateTransactionTarget(tx)
	if err != nil {
		return errors.New(ErrCodeValidationFailed)
	}
	if err := verify(ctx, tx.Installation.Native, tx.TargetVersion, wantRel); err != nil {
		return errors.New(ErrCodeValidationFailed)
	}
	return nil
}

func restartAndConfirm(
	ctx context.Context,
	serviceRoot *os.Root,
	txDir string,
	tx *Transaction,
	driver HandoffDriver,
) error {
	tx.Phase = PhaseRestarting
	if err := SaveTransaction(txDir, *tx); err != nil {
		return rollbackAndReport(ctx, serviceRoot, txDir, tx, driver, ErrCodeRestartFailed)
	}
	if driver == nil {
		return rollbackAndReport(ctx, serviceRoot, txDir, tx, nil, ErrCodeRestartFailed)
	}
	if err := driver.ActivateService(ctx, tx.Installation, tx.Installation.Native, tx.Installation.Native); err != nil {
		return rollbackAndReport(ctx, serviceRoot, txDir, tx, driver, ErrCodeRestartFailed)
	}
	if !waitHealthReceipt(ctx, txDir, tx.ID, tx.TargetVersion, receiptWaitTimeout) {
		return rollbackAndReport(ctx, serviceRoot, txDir, tx, driver, ErrCodeRestartFailed)
	}
	if ga, ok := driver.(GuardedActivation); ok {
		if err := ga.ConfirmActivation(ctx, *tx); err != nil {
			return rollbackAndReport(ctx, serviceRoot, txDir, tx, driver, ErrCodeRestartFailed)
		}
	}
	if saveErr := Save(serviceRoot, tx.Installation); saveErr != nil {
		return saveErr
	}
	sched := newStateFromRoot(serviceRoot)
	if saveErr := SaveState(serviceRoot, sched.RecordSuccess(tx.TargetVersion)); saveErr != nil {
		return saveErr
	}
	tx.Phase = PhaseHealthy
	if saveErr := SaveTransaction(txDir, *tx); saveErr != nil {
		return saveErr
	}
	CleanupStaleArtifacts(tx.Installation.Native)
	return nil
}

func failWithBackoff(serviceRoot *os.Root, txDir string, tx *Transaction, code string, rejectTarget bool) error {
	sched := newStateFromRoot(serviceRoot)
	var st State
	if rejectTarget {
		st = sched.recordRollback(tx.FromVersion, tx.TargetVersion, code)
	} else {
		st = sched.RecordFailure(tx.TargetVersion, code)
	}
	if saveErr := SaveState(serviceRoot, st); saveErr != nil {
		return errors.Join(errors.New(code), saveErr)
	}
	tx.Phase = PhaseRolledBack
	_ = SaveTransaction(txDir, *tx)
	CleanupStaleArtifacts(tx.Installation.Native)
	return errors.New(code)
}

func failAndRestartOld(ctx context.Context, serviceRoot *os.Root, txDir string, tx *Transaction, driver HandoffDriver, code string) error {
	if driver != nil {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
		defer cancel()
		if actErr := driver.ActivateService(rollbackCtx, tx.Installation, tx.Installation.Native, tx.Installation.Native); actErr != nil {
			persistRollbackRequired(serviceRoot, txDir, tx)
			return fmt.Errorf("%s: %w", ErrCodeRollbackRequired, actErr)
		}
	}
	return failWithBackoff(serviceRoot, txDir, tx, code, false)
}

func rollbackAndReport(
	ctx context.Context,
	serviceRoot *os.Root,
	txDir string,
	tx *Transaction,
	driver HandoffDriver,
	cause string,
) error {
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()

	if ga, ok := driver.(GuardedActivation); ok {
		if beforeErr := ga.BeforeRollback(rollbackCtx, *tx); beforeErr != nil {
			persistRollbackRequired(serviceRoot, txDir, tx)
			return fmt.Errorf("%s: %w", ErrCodeRollbackRequired, beforeErr)
		}
	}

	binErr := restoreBinaryAtomic(tx.Installation.Native, tx.BackupPath, tx.OldNativeDigest)
	var svcErr error
	if restorer, ok := driver.(ServiceDefRollbackRestorer); ok {
		svcErr = restorer.RestoreServiceDef(rollbackCtx, *tx)
	} else {
		svcErr = restoreServiceDef(tx.ServiceDefPath, tx.ServiceBackup)
	}
	if binErr != nil || svcErr != nil {
		persistRollbackRequired(serviceRoot, txDir, tx)
		return fmt.Errorf("%s: %w", ErrCodeRollbackRequired, errors.Join(binErr, svcErr))
	}
	if driver != nil {
		if actErr := driver.ActivateService(rollbackCtx, tx.Installation, tx.Installation.Native, tx.Installation.Native); actErr != nil {
			persistRollbackRequired(serviceRoot, txDir, tx)
			return fmt.Errorf("%s: %w", ErrCodeRollbackRequired, actErr)
		}
	}
	return failWithBackoff(serviceRoot, txDir, tx, cause, true)
}

func persistRollbackRequired(serviceRoot *os.Root, txDir string, tx *Transaction) {
	st, err := LoadState(serviceRoot)
	if err != nil {
		st = State{Schema: stateSchema}
	}
	st.State = StateRollbackRequired
	st.CurrentVersion = tx.FromVersion
	st.TargetVersion = tx.TargetVersion
	st.ErrorCode = ErrCodeRollbackRequired
	st.NextAttemptAt = ""
	_ = SaveState(serviceRoot, st)
	tx.Phase = PhaseRollbackRequired
	_ = SaveTransaction(txDir, *tx)
}

func waitHealthReceipt(ctx context.Context, txDir, txID, version string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if VerifyHealthReceipt(txDir, txID, version) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(pollInterval):
		}
	}
}

func newStateFromRoot(serviceRoot *os.Root) *Scheduler {
	st, err := LoadState(serviceRoot)
	if err != nil {
		st = State{Schema: stateSchema, State: StateIdle}
	}
	return NewScheduler(st, nil, nil)
}
