package selfupdate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/store"
)

const (
	readyWaitTimeout   = 30 * time.Second
	exitWaitTimeout    = 2 * time.Minute
	receiptWaitTimeout = 2 * time.Minute
	pollInterval       = 100 * time.Millisecond
)

// HandoffDriver abstracts OS-specific one-shot updater registration and service restart.
type HandoffDriver interface {
	StartUpdater(ctx context.Context, tx Transaction, updaterExe string) error
	WaitOldExit(ctx context.Context, oldPID int) error
	ActivateService(ctx context.Context, inst Installation, oldNative, newNative string) error
	CleanupUpdater(ctx context.Context, txID string) error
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
		return failWithBackoff(serviceRoot, txDir, tx, ErrCodeHandoffFailed)
	}
	if err := waitForOldDaemonExit(ctx, waiter, driver, tx.OldPID); err != nil {
		return failWithBackoff(serviceRoot, txDir, tx, ErrCodeHandoffFailed)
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
	if err := driver.ActivateService(ctx, tx.Installation, tx.Installation.Native, tx.Installation.Native); err != nil {
		return rollbackAndReport(ctx, serviceRoot, txDir, tx, driver, ErrCodeRestartFailed)
	}
	if !waitHealthReceipt(ctx, txDir, tx.ID, tx.TargetVersion, receiptWaitTimeout) {
		return rollbackAndReport(ctx, serviceRoot, txDir, tx, driver, ErrCodeRestartFailed)
	}
	tx.Phase = PhaseHealthy
	if saveErr := SaveTransaction(txDir, *tx); saveErr != nil {
		return saveErr
	}
	if saveErr := Save(serviceRoot, tx.Installation); saveErr != nil {
		return saveErr
	}
	sched := newStateFromRoot(serviceRoot)
	if saveErr := SaveState(serviceRoot, sched.RecordSuccess(tx.TargetVersion)); saveErr != nil {
		return saveErr
	}
	CleanupStaleArtifacts(tx.Installation.Native)
	return nil
}

func failWithBackoff(serviceRoot *os.Root, txDir string, tx *Transaction, code string) error {
	tx.Phase = PhaseRolledBack
	_ = SaveTransaction(txDir, *tx)
	sched := newStateFromRoot(serviceRoot)
	_ = SaveState(serviceRoot, sched.RecordFailure(tx.TargetVersion, code))
	CleanupStaleArtifacts(tx.Installation.Native)
	return errors.New(code)
}

func failAndRestartOld(ctx context.Context, serviceRoot *os.Root, txDir string, tx *Transaction, driver HandoffDriver, code string) error {
	if driver != nil {
		_ = driver.ActivateService(ctx, tx.Installation, tx.Installation.Native, tx.Installation.Native)
	}
	return failWithBackoff(serviceRoot, txDir, tx, code)
}

func rollbackAndReport(
	ctx context.Context,
	serviceRoot *os.Root,
	txDir string,
	tx *Transaction,
	driver HandoffDriver,
	cause string,
) error {
	binErr := restoreBinaryAtomic(tx.Installation.Native, tx.BackupPath, tx.OldNativeDigest)
	svcErr := restoreServiceDef(tx.ServiceDefPath, tx.ServiceBackup)
	if binErr != nil || svcErr != nil {
		tx.Phase = PhaseRollbackRequired
		_ = SaveTransaction(txDir, *tx)
		st, _ := LoadState(serviceRoot)
		st.State = StateRollbackRequired
		st.CurrentVersion = tx.FromVersion
		st.TargetVersion = tx.TargetVersion
		st.ErrorCode = ErrCodeRollbackRequired
		_ = SaveState(serviceRoot, st)
		return errors.New(ErrCodeRollbackRequired)
	}
	if driver != nil {
		_ = driver.ActivateService(ctx, tx.Installation, tx.Installation.Native, tx.Installation.Native)
	}
	return failWithBackoff(serviceRoot, txDir, tx, cause)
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
