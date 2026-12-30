package npmupdate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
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

// RunUpdaterTransaction executes the detached one-shot __npm-update flow.
// It never touches registration.json or machine credentials.
func RunUpdaterTransaction(
	ctx context.Context,
	serviceDir string,
	txID string,
	driver HandoffDriver,
	run Runner,
	verify Verifier,
) error {
	if !ValidTransactionID(txID) {
		return errors.New("invalid transaction id")
	}
	serviceRoot, err := os.OpenRoot(serviceDir)
	if err != nil {
		return err
	}
	defer func() { _ = serviceRoot.Close() }()
	defer func() {
		if driver != nil {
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
	return executeLockedTransaction(ctx, serviceRoot, txDir, &tx, driver, run, verify)
}

func executeLockedTransaction(
	ctx context.Context,
	serviceRoot *os.Root,
	txDir string,
	tx *Transaction,
	driver HandoffDriver,
	run Runner,
	verify Verifier,
) error {
	if err := WriteReady(txDir, tx.ID); err != nil {
		return failWithBackoff(serviceRoot, txDir, tx, ErrCodeHandoffFailed)
	}
	if err := driver.WaitOldExit(ctx, tx.OldPID); err != nil {
		return failWithBackoff(serviceRoot, txDir, tx, ErrCodeHandoffFailed)
	}
	if err := checkBinaryWritable(tx.Installation.Native); err != nil {
		if errors.Is(err, ErrBinaryBusy) {
			return failAndRestartOld(ctx, serviceRoot, txDir, tx, driver, ErrCodeBinaryBusy)
		}
		return failAndRestartOld(ctx, serviceRoot, txDir, tx, driver, ErrCodeNpmInstallFailed)
	}
	newNative, err := installAndVerifyGlobal(ctx, txDir, tx, run, verify)
	if err != nil {
		return rollbackAndReport(ctx, serviceRoot, txDir, tx, driver, err.Error())
	}
	return restartAndConfirm(ctx, serviceRoot, txDir, tx, driver, newNative)
}

func installAndVerifyGlobal(ctx context.Context, txDir string, tx *Transaction, run Runner, verify Verifier) (string, error) {
	tx.Phase = PhaseInstalling
	if err := SaveTransaction(txDir, *tx); err != nil {
		return "", errors.New(ErrCodeNpmInstallFailed)
	}
	args, err := InstallArgs(tx.Installation.Prefix, tx.TargetVersion)
	if err != nil {
		return "", errors.New(ErrCodeNpmInstallFailed)
	}
	ictx, cancel := context.WithTimeout(ctx, InstallTimeout)
	defer cancel()
	if _, runErr := run(ictx, tx.Installation, txDir, args...); runErr != nil {
		return "", errors.New(ErrCodeNpmInstallFailed)
	}
	tx.Phase = PhaseValidating
	if saveErr := SaveTransaction(txDir, *tx); saveErr != nil {
		return "", errors.New(ErrCodeValidationFailed)
	}
	reqRelease, _ := strconv.ParseUint(tx.RequiredRelease, 10, 64)
	nativePath, gotRel, err := verify(ictx, tx.Installation.Prefix, tx.Installation.GlobalRoot, tx.Installation.Platform, tx.TargetVersion, reqRelease)
	if err != nil {
		return "", errors.New(ErrCodeValidationFailed)
	}
	wantRel, _ := clientversion.Encode(tx.TargetVersion)
	if gotRel != wantRel || gotRel < reqRelease {
		return "", errors.New(ErrCodeValidationFailed)
	}
	return nativePath, nil
}

func restartAndConfirm(
	ctx context.Context,
	serviceRoot *os.Root,
	txDir string,
	tx *Transaction,
	driver HandoffDriver,
	newNative string,
) error {
	tx.Phase = PhaseRestarting
	if err := SaveTransaction(txDir, *tx); err != nil {
		return rollbackAndReport(ctx, serviceRoot, txDir, tx, driver, ErrCodeRestartFailed)
	}
	if err := driver.ActivateService(ctx, tx.Installation, tx.Installation.Native, newNative); err != nil {
		return rollbackAndReport(ctx, serviceRoot, txDir, tx, driver, ErrCodeRestartFailed)
	}
	if !waitHealthReceipt(ctx, txDir, tx.ID, tx.TargetVersion, receiptWaitTimeout) {
		return rollbackAndReport(ctx, serviceRoot, txDir, tx, driver, ErrCodeRestartFailed)
	}
	tx.Phase = PhaseHealthy
	_ = SaveTransaction(txDir, *tx)
	updatedInst := tx.Installation
	updatedInst.Native = newNative
	_ = Save(serviceRoot, updatedInst)
	sched := newStateFromRoot(serviceRoot)
	_ = SaveState(serviceRoot, sched.RecordSuccess(tx.TargetVersion))
	return nil
}

func failWithBackoff(serviceRoot *os.Root, txDir string, tx *Transaction, code string) error {
	tx.Phase = PhaseRolledBack
	_ = SaveTransaction(txDir, *tx)
	sched := newStateFromRoot(serviceRoot)
	_ = SaveState(serviceRoot, sched.RecordFailure(tx.TargetVersion, code))
	return errors.New(code)
}

func failAndRestartOld(ctx context.Context, serviceRoot *os.Root, txDir string, tx *Transaction, driver HandoffDriver, code string) error {
	_ = driver.ActivateService(ctx, tx.Installation, tx.Installation.Native, tx.Installation.Native)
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
	if err := Restore(tx); err != nil {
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
	_ = driver.ActivateService(ctx, tx.Installation, tx.Installation.Native, tx.Installation.Native)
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
