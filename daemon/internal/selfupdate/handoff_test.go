package selfupdate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clientdist"
)

type guardedFakeDriver struct {
	fakeDriver
	onActivateCtx func(ctx context.Context, oldNative, newNative string) error
	onConfirm     func(ctx context.Context, tx Transaction) error
	onBefore      func(ctx context.Context, tx Transaction) error
}

func (g *guardedFakeDriver) ActivateService(ctx context.Context, inst Installation, oldNative, newNative string) error {
	if g.onActivateCtx != nil {
		return g.onActivateCtx(ctx, oldNative, newNative)
	}
	return g.fakeDriver.ActivateService(ctx, inst, oldNative, newNative)
}

func (g *guardedFakeDriver) ConfirmActivation(ctx context.Context, tx Transaction) error {
	if g.onConfirm != nil {
		return g.onConfirm(ctx, tx)
	}
	return nil
}

func (g *guardedFakeDriver) BeforeRollback(ctx context.Context, tx Transaction) error {
	if g.onBefore != nil {
		return g.onBefore(ctx, tx)
	}
	return nil
}

func prepareHandingOffTx(t *testing.T) (string, string, Transaction, []byte) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	serviceDir := filepath.Join(base, "service")
	binDir := filepath.Join(base, "bin")
	unitDir := filepath.Join(base, "units")
	for _, d := range []string{serviceDir, binDir, unitDir} {
		if err = os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	platform, binName, ok := PlatformID(runtime.GOOS, runtime.GOARCH)
	if !ok {
		t.Fatalf("unsupported platform %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	oldBytes := []byte("old-binary-v1")
	newBytes := []byte("new-binary-v2")
	native := filepath.Join(binDir, binName)
	if err = writeTestExecutable(native, oldBytes); err != nil {
		t.Fatal(err)
	}
	serviceDef := filepath.Join(unitDir, "memohd.service")
	if err = os.WriteFile(serviceDef, []byte("[Unit]\nDescription=test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	serviceRoot, err := os.OpenRoot(serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serviceRoot.Close() })

	rel := makeRelease(t, "https://cdn.example.com/cli", "2.0.1", newBytes, platform)
	inst := Installation{
		Schema:     1,
		Source:     SourceOSSHTTPS,
		BaseURL:    rel.BaseURL,
		Channel:    clientdist.ChannelStable,
		Platform:   platform,
		Native:     native,
		AutoUpdate: true,
	}
	dl := func(_ context.Context, _ clientdist.ResolvedRelease, _, dstPath string) (int64, string, error) {
		if wErr := writeTestExecutable(dstPath, newBytes); wErr != nil {
			return 0, "", wErr
		}
		sum := sha256.Sum256(newBytes)
		return int64(len(newBytes)), hex.EncodeToString(sum[:]), nil
	}
	verifyOK := func(_ context.Context, _, _ string, _ uint64) error { return nil }

	tx, txDir, err := CreateTransaction(
		serviceRoot,
		inst,
		"2.0.0",
		Plan{TargetVersion: "2.0.1", TargetRelease: 2_000_000_000_001, RequiredRelease: 2_000_000_000_001, Mandatory: true, Release: rel},
		0,
		serviceDef,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = Stage(t.Context(), txDir, &tx, rel, dl, verifyOK); err != nil {
		t.Fatal(err)
	}
	if err = Backup(txDir, &tx); err != nil {
		t.Fatal(err)
	}
	tx.Phase = PhaseHandingOff
	if err = SaveTransaction(txDir, tx); err != nil {
		t.Fatal(err)
	}
	return serviceDir, txDir, tx, newBytes
}

func TestRunUpdaterTransactionWithGateRejectsIneligibleWithoutMutation(t *testing.T) {
	serviceDir, txDir, tx, _ := prepareHandingOffTx(t)

	txFile := filepath.Join(txDir, TransactionFile)
	snapshotPaths := []string{
		txFile,
		tx.Installation.Native,
		tx.StagedPath,
		tx.BackupPath,
		tx.ServiceDefPath,
		tx.ServiceBackup,
	}
	before := make(map[string][]byte, len(snapshotPaths))
	for _, p := range snapshotPaths {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s before gate: %v", p, err)
		}
		before[p] = data
	}

	activateCalls := 0
	driver := &fakeDriver{
		onActivate: func(_, _ string) error {
			activateCalls++
			return nil
		},
	}
	verifyCalls := 0
	verify := func(_ context.Context, _, _ string, _ uint64) error {
		verifyCalls++
		return nil
	}
	wantErr := errors.New("host not eligible for updater transaction")
	var seenTx Transaction
	err := RunUpdaterTransactionWithGate(t.Context(), serviceDir, tx.ID, driver, verify, func(_ context.Context, loaded Transaction) error {
		seenTx = loaded
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("RunUpdaterTransactionWithGate = %v, want %v", err, wantErr)
	}
	if seenTx.ID != tx.ID || seenTx.Phase != PhaseHandingOff {
		t.Fatalf("eligible received unexpected tx: %+v", seenTx)
	}
	if driver.cleanedID != "" {
		t.Fatalf("CleanupUpdater called with %q despite gate failure", driver.cleanedID)
	}
	if driver.started {
		t.Fatal("StartUpdater called despite gate failure")
	}
	if activateCalls != 0 {
		t.Fatalf("ActivateService called %d times despite gate failure", activateCalls)
	}
	if verifyCalls != 0 {
		t.Fatalf("Verifier called %d times despite gate failure", verifyCalls)
	}
	if _, statErr := os.Lstat(filepath.Join(txDir, ReadyFile)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("ready marker written despite gate failure: %v", statErr)
	}
	if _, statErr := os.Lstat(filepath.Join(serviceDir, StateFile)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("update state file written despite gate failure: %v", statErr)
	}
	for _, p := range snapshotPaths {
		after, readErr := os.ReadFile(p)
		if readErr != nil {
			t.Fatalf("file %s missing after gate failure: %v", p, readErr)
		}
		if !bytes.Equal(before[p], after) {
			t.Fatalf("file %s modified despite gate failure", p)
		}
	}
}

func TestRunUpdaterTransactionWithGateProceedsWhenEligible(t *testing.T) {
	serviceDir, _, tx, newBytes := prepareHandingOffTx(t)

	activateCalls := 0
	driver := &fakeDriver{
		onActivate: func(_, _ string) error {
			activateCalls++
			return WriteHealthReceipt(serviceDir, tx.ID, "2.0.1")
		},
	}
	verifyOK := func(_ context.Context, _, _ string, _ uint64) error { return nil }
	gateCalls := 0
	err := RunUpdaterTransactionWithGate(t.Context(), serviceDir, tx.ID, driver, verifyOK, func(_ context.Context, loaded Transaction) error {
		gateCalls++
		if loaded.ID != tx.ID {
			t.Fatalf("gate tx ID = %q, want %q", loaded.ID, tx.ID)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunUpdaterTransactionWithGate failed: %v", err)
	}
	if gateCalls != 1 {
		t.Fatalf("gateCalls = %d, want 1", gateCalls)
	}
	if activateCalls != 1 {
		t.Fatalf("activateCalls = %d, want 1", activateCalls)
	}
	if driver.cleanedID != tx.ID {
		t.Fatalf("CleanupUpdater = %q, want %q", driver.cleanedID, tx.ID)
	}
	got, err := os.ReadFile(tx.Installation.Native)
	if err != nil || !bytes.Equal(got, newBytes) {
		t.Fatalf("native binary = %q (%v), want %q", got, err, newBytes)
	}
}

func TestWithUpdateLockMutualExclusion(t *testing.T) {
	if err := WithUpdateLock(nil, func() error { return nil }); err == nil {
		t.Fatal("WithUpdateLock(nil, ...) succeeded, want error")
	}

	serviceDir, _, tx, _ := prepareHandingOffTx(t)
	serviceRoot, err := os.OpenRoot(serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serviceRoot.Close() })

	acquired := make(chan struct{})
	release := make(chan struct{})
	firstErr := make(chan error, 1)
	go func() {
		firstErr <- WithUpdateLock(serviceRoot, func() error {
			close(acquired)
			<-release
			return nil
		})
	}()
	<-acquired

	secondCalled := false
	err = WithUpdateLock(serviceRoot, func() error {
		secondCalled = true
		return nil
	})
	if !errors.Is(err, ErrUpdateLocked) {
		t.Fatalf("concurrent WithUpdateLock = %v, want %v", err, ErrUpdateLocked)
	}
	if secondCalled {
		t.Fatal("second WithUpdateLock callback ran while lock was held")
	}

	driver := &fakeDriver{}
	gateCalled := false
	txErr := RunUpdaterTransactionWithGate(t.Context(), serviceDir, tx.ID, driver, func(context.Context, string, string, uint64) error {
		return nil
	}, func(context.Context, Transaction) error {
		gateCalled = true
		return nil
	})
	if !errors.Is(txErr, ErrUpdateLocked) {
		t.Fatalf("RunUpdaterTransactionWithGate while locked = %v, want %v", txErr, ErrUpdateLocked)
	}
	if gateCalled || driver.cleanedID != "" {
		t.Fatalf("locked transaction ran gate=%t or cleanup=%q", gateCalled, driver.cleanedID)
	}

	close(release)
	if err = <-firstErr; err != nil {
		t.Fatalf("first WithUpdateLock failed: %v", err)
	}

	wantErr := errors.New("callback error")
	if err = WithUpdateLock(serviceRoot, func() error { return wantErr }); !errors.Is(err, wantErr) {
		t.Fatalf("WithUpdateLock error propagation = %v, want %v", err, wantErr)
	}
	ranAfter := false
	if err = WithUpdateLock(serviceRoot, func() error {
		ranAfter = true
		return nil
	}); err != nil || !ranAfter {
		t.Fatalf("WithUpdateLock after release = (%v, ran=%t), want (nil, true)", err, ranAfter)
	}
}

func TestGuardedActivationSuccessClearsRejectedAndPersistsStateBeforePhaseHealthy(t *testing.T) {
	serviceDir, txDir, tx, newBytes := prepareHandingOffTx(t)
	serviceRoot, err := os.OpenRoot(serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serviceRoot.Close() })

	if saveErr := SaveState(serviceRoot, State{
		Schema:          stateSchema,
		State:           StateBackoff,
		CurrentVersion:  "2.0.0",
		TargetVersion:   "2.0.1-SNAPSHOT.1",
		RejectedVersion: "2.0.1-SNAPSHOT.1",
		FailureCount:    3,
		ErrorCode:       ErrCodeRestartFailed,
	}); saveErr != nil {
		t.Fatal(saveErr)
	}

	var steps []string
	driver := &guardedFakeDriver{
		onActivateCtx: func(_ context.Context, _, _ string) error {
			steps = append(steps, "activate")
			return WriteHealthReceipt(serviceDir, tx.ID, "2.0.1")
		},
		onConfirm: func(_ context.Context, loaded Transaction) error {
			steps = append(steps, "confirm")
			diskTx, loadErr := LoadTransaction(txDir)
			if loadErr != nil {
				return loadErr
			}
			if diskTx.Phase != PhaseRestarting || loaded.ID != tx.ID {
				t.Errorf("ConfirmActivation saw phase=%q id=%q, want restarting/%q", diskTx.Phase, loaded.ID, tx.ID)
			}
			return nil
		},
		onBefore: func(_ context.Context, _ Transaction) error {
			steps = append(steps, "before_rollback")
			return nil
		},
	}
	verifyOK := func(context.Context, string, string, uint64) error { return nil }
	if err = RunUpdaterTransaction(t.Context(), serviceDir, tx.ID, driver, verifyOK); err != nil {
		t.Fatalf("RunUpdaterTransaction failed: %v", err)
	}
	if !slices.Equal(steps, []string{"activate", "confirm"}) {
		t.Fatalf("steps = %v, want [activate confirm]", steps)
	}
	gotBin, err := os.ReadFile(tx.Installation.Native)
	if err != nil || !bytes.Equal(gotBin, newBytes) {
		t.Fatalf("native binary = %q (%v), want %q", gotBin, err, newBytes)
	}
	st, err := LoadState(serviceRoot)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateHealthy || st.CurrentVersion != "2.0.1" || st.RejectedVersion != "" || st.FailureCount != 0 {
		t.Fatalf("unexpected healthy state: %+v", st)
	}
	finalTx, err := LoadTransaction(txDir)
	if err != nil || finalTx.Phase != PhaseHealthy {
		t.Fatalf("final tx phase = %q (%v), want %q", finalTx.Phase, err, PhaseHealthy)
	}

	// Failure persisting update-state.json must prevent PhaseHealthy from being recorded.
	serviceDir2, txDir2, tx2, _ := prepareHandingOffTx(t)
	serviceRoot2, err := os.OpenRoot(serviceDir2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serviceRoot2.Close() })
	if err = os.Mkdir(filepath.Join(serviceDir2, StateFile), 0o700); err != nil {
		t.Fatal(err)
	}
	driver2 := &guardedFakeDriver{
		onActivateCtx: func(_ context.Context, _, _ string) error {
			return WriteHealthReceipt(serviceDir2, tx2.ID, "2.0.1")
		},
	}
	if err = RunUpdaterTransaction(t.Context(), serviceDir2, tx2.ID, driver2, verifyOK); err == nil {
		t.Fatal("RunUpdaterTransaction succeeded despite SaveState failure")
	}
	afterFailTx, err := LoadTransaction(txDir2)
	if err != nil || afterFailTx.Phase != PhaseRestarting {
		t.Fatalf("tx phase after SaveState failure = %q (%v), want %q", afterFailTx.Phase, err, PhaseRestarting)
	}
}

func TestGuardedActivationConfirmFailureRollsBackAndRecordsRejectedVersion(t *testing.T) {
	serviceDir, txDir, tx, newBytes := prepareHandingOffTx(t)
	serviceRoot, err := os.OpenRoot(serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serviceRoot.Close() })

	oldBytes, err := os.ReadFile(tx.BackupPath)
	if err != nil {
		t.Fatal(err)
	}
	oldServiceDef, err := os.ReadFile(tx.ServiceBackup)
	if err != nil {
		t.Fatal(err)
	}

	var steps []string
	activateCount := 0
	driver := &guardedFakeDriver{
		onActivateCtx: func(ctx context.Context, _, _ string) error {
			activateCount++
			if activateCount == 1 {
				steps = append(steps, "activate_candidate")
				if wErr := os.WriteFile(tx.ServiceDefPath, []byte("modified-unit\n"), 0o600); wErr != nil {
					return wErr
				}
				return WriteHealthReceipt(serviceDir, tx.ID, "2.0.1")
			}
			steps = append(steps, "activate_old")
			if ctx.Err() != nil {
				t.Errorf("rollback ActivateService received canceled context: %v", ctx.Err())
			}
			if _, ok := ctx.Deadline(); !ok {
				t.Error("rollback ActivateService context missing deadline")
			}
			got, rErr := os.ReadFile(tx.Installation.Native)
			if rErr != nil || !bytes.Equal(got, oldBytes) {
				t.Errorf("binary not restored before old ActivateService: %q (%v)", got, rErr)
			}
			return nil
		},
		onConfirm: func(_ context.Context, _ Transaction) error {
			steps = append(steps, "confirm_activation")
			return errors.New("candidate instance mismatch")
		},
		onBefore: func(ctx context.Context, _ Transaction) error {
			steps = append(steps, "before_rollback")
			if ctx.Err() != nil {
				t.Errorf("BeforeRollback received canceled context: %v", ctx.Err())
			}
			if _, ok := ctx.Deadline(); !ok {
				t.Error("BeforeRollback context missing deadline")
			}
			got, rErr := os.ReadFile(tx.Installation.Native)
			if rErr != nil || !bytes.Equal(got, newBytes) {
				t.Errorf("BeforeRollback ran after binary was touched: %q (%v)", got, rErr)
			}
			return nil
		},
	}
	verifyOK := func(context.Context, string, string, uint64) error { return nil }
	err = RunUpdaterTransaction(t.Context(), serviceDir, tx.ID, driver, verifyOK)
	if err == nil || err.Error() != ErrCodeRestartFailed {
		t.Fatalf("RunUpdaterTransaction = %v, want %q", err, ErrCodeRestartFailed)
	}
	wantSteps := []string{"activate_candidate", "confirm_activation", "before_rollback", "activate_old"}
	if !slices.Equal(steps, wantSteps) {
		t.Fatalf("steps = %v, want %v", steps, wantSteps)
	}
	gotBin, err := os.ReadFile(tx.Installation.Native)
	if err != nil || !bytes.Equal(gotBin, oldBytes) {
		t.Fatalf("restored binary = %q (%v), want %q", gotBin, err, oldBytes)
	}
	gotSvc, err := os.ReadFile(tx.ServiceDefPath)
	if err != nil || !bytes.Equal(gotSvc, oldServiceDef) {
		t.Fatalf("restored service def = %q (%v), want %q", gotSvc, err, oldServiceDef)
	}
	st, err := LoadState(serviceRoot)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateBackoff || st.CurrentVersion != "2.0.0" || st.TargetVersion != "2.0.1" ||
		st.RejectedVersion != "2.0.1" || st.ErrorCode != ErrCodeRestartFailed || st.FailureCount != 1 {
		t.Fatalf("unexpected rollback state: %+v", st)
	}
	finalTx, err := LoadTransaction(txDir)
	if err != nil || finalTx.Phase != PhaseRolledBack {
		t.Fatalf("final tx phase = %q (%v), want %q", finalTx.Phase, err, PhaseRolledBack)
	}

	// Verify PhaseRolledBack is only persisted after update-state.json succeeds.
	serviceDir2, txDir2, tx2, _ := prepareHandingOffTx(t)
	activateCount2 := 0
	driver2 := &guardedFakeDriver{
		onActivateCtx: func(_ context.Context, _, _ string) error {
			activateCount2++
			if activateCount2 == 1 {
				return WriteHealthReceipt(serviceDir2, tx2.ID, "2.0.1")
			}
			return os.Mkdir(filepath.Join(serviceDir2, StateFile), 0o700)
		},
		onConfirm: func(_ context.Context, _ Transaction) error {
			return errors.New("confirm failed")
		},
	}
	if err = RunUpdaterTransaction(t.Context(), serviceDir2, tx2.ID, driver2, verifyOK); err == nil {
		t.Fatal("RunUpdaterTransaction succeeded despite rollback SaveState failure")
	}
	txAfterStateFail, err := LoadTransaction(txDir2)
	if err != nil || txAfterStateFail.Phase == PhaseRolledBack {
		t.Fatalf("PhaseRolledBack persisted despite SaveState failure: phase=%q err=%v", txAfterStateFail.Phase, err)
	}
}

func TestGuardedActivationBeforeRollbackFailureAbortsWithoutTouchingBinary(t *testing.T) {
	serviceDir, txDir, tx, newBytes := prepareHandingOffTx(t)
	serviceRoot, err := os.OpenRoot(serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serviceRoot.Close() })

	oldBytes, err := os.ReadFile(tx.BackupPath)
	if err != nil {
		t.Fatal(err)
	}
	beforeErr := errors.New("candidate still holds workspace lock")
	activateCalls := 0
	driver := &guardedFakeDriver{
		onActivateCtx: func(_ context.Context, _, _ string) error {
			activateCalls++
			return WriteHealthReceipt(serviceDir, tx.ID, "2.0.1")
		},
		onConfirm: func(_ context.Context, _ Transaction) error {
			return errors.New("confirm failed")
		},
		onBefore: func(_ context.Context, _ Transaction) error {
			return beforeErr
		},
	}
	verifyOK := func(context.Context, string, string, uint64) error { return nil }
	err = RunUpdaterTransaction(t.Context(), serviceDir, tx.ID, driver, verifyOK)
	if !errors.Is(err, beforeErr) || !strings.Contains(err.Error(), ErrCodeRollbackRequired) {
		t.Fatalf("RunUpdaterTransaction = %v, want rollback_required wrapping %v", err, beforeErr)
	}
	if activateCalls != 1 {
		t.Fatalf("ActivateService called %d times, want 1", activateCalls)
	}
	// Candidate binary on disk must NOT be overwritten blindly.
	gotBin, err := os.ReadFile(tx.Installation.Native)
	if err != nil || !bytes.Equal(gotBin, newBytes) {
		t.Fatalf("native binary modified despite BeforeRollback failure: %q (%v)", gotBin, err)
	}
	// Backup and transaction artifacts must be preserved.
	gotBackup, err := os.ReadFile(tx.BackupPath)
	if err != nil || !bytes.Equal(gotBackup, oldBytes) {
		t.Fatalf("backup binary missing or altered: %q (%v)", gotBackup, err)
	}
	finalTx, err := LoadTransaction(txDir)
	if err != nil || finalTx.Phase != PhaseRollbackRequired {
		t.Fatalf("final tx phase = %q (%v), want %q", finalTx.Phase, err, PhaseRollbackRequired)
	}
	st, err := LoadState(serviceRoot)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateRollbackRequired || st.ErrorCode != ErrCodeRollbackRequired ||
		st.CurrentVersion != "2.0.0" || st.TargetVersion != "2.0.1" {
		t.Fatalf("unexpected rollback_required state: %+v", st)
	}
}

func TestRollbackReactivationFailurePersistsRollbackRequired(t *testing.T) {
	t.Run("rollbackAndReport", func(t *testing.T) {
		serviceDir, txDir, tx, _ := prepareHandingOffTx(t)
		serviceRoot, err := os.OpenRoot(serviceDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = serviceRoot.Close() })

		oldBytes, err := os.ReadFile(tx.BackupPath)
		if err != nil {
			t.Fatal(err)
		}
		reactivateErr := errors.New("old daemon failed to restart")
		activateCalls := 0
		driver := &guardedFakeDriver{
			onActivateCtx: func(_ context.Context, _, _ string) error {
				activateCalls++
				if activateCalls == 1 {
					return WriteHealthReceipt(serviceDir, tx.ID, "2.0.1")
				}
				return reactivateErr
			},
			onConfirm: func(_ context.Context, _ Transaction) error {
				return errors.New("confirm failed")
			},
		}
		verifyOK := func(context.Context, string, string, uint64) error { return nil }
		err = RunUpdaterTransaction(t.Context(), serviceDir, tx.ID, driver, verifyOK)
		if !errors.Is(err, reactivateErr) || !strings.Contains(err.Error(), ErrCodeRollbackRequired) {
			t.Fatalf("RunUpdaterTransaction = %v, want rollback_required wrapping %v", err, reactivateErr)
		}
		if activateCalls != 2 {
			t.Fatalf("ActivateService called %d times, want 2", activateCalls)
		}
		gotBin, err := os.ReadFile(tx.Installation.Native)
		if err != nil || !bytes.Equal(gotBin, oldBytes) {
			t.Fatalf("restored binary = %q (%v), want %q", gotBin, err, oldBytes)
		}
		if _, statErr := os.Lstat(tx.BackupPath); statErr != nil {
			t.Fatalf("backup binary removed on rollback_required: %v", statErr)
		}
		finalTx, err := LoadTransaction(txDir)
		if err != nil || finalTx.Phase != PhaseRollbackRequired {
			t.Fatalf("final tx phase = %q (%v), want %q", finalTx.Phase, err, PhaseRollbackRequired)
		}
		st, err := LoadState(serviceRoot)
		if err != nil || st.State != StateRollbackRequired || st.ErrorCode != ErrCodeRollbackRequired {
			t.Fatalf("unexpected state after reactivation failure: %+v (%v)", st, err)
		}
	})

	t.Run("failAndRestartOld", func(t *testing.T) {
		serviceDir, txDir, tx, _ := prepareHandingOffTx(t)
		serviceRoot, err := os.OpenRoot(serviceDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = serviceRoot.Close() })

		parentCtx, cancel := context.WithCancel(t.Context())
		cancel()
		reactivateErr := errors.New("restart old service failed")
		driver := &guardedFakeDriver{
			onActivateCtx: func(ctx context.Context, _, _ string) error {
				if ctx.Err() != nil {
					t.Errorf("failAndRestartOld passed canceled context: %v", ctx.Err())
				}
				if _, ok := ctx.Deadline(); !ok {
					t.Error("failAndRestartOld context missing deadline")
				}
				return reactivateErr
			},
		}
		err = failAndRestartOld(parentCtx, serviceRoot, txDir, &tx, driver, ErrCodeBinaryBusy)
		if !errors.Is(err, reactivateErr) || !strings.Contains(err.Error(), ErrCodeRollbackRequired) {
			t.Fatalf("failAndRestartOld = %v, want rollback_required wrapping %v", err, reactivateErr)
		}
		if _, statErr := os.Lstat(tx.BackupPath); statErr != nil {
			t.Fatalf("backup binary removed on failAndRestartOld rollback_required: %v", statErr)
		}
		finalTx, err := LoadTransaction(txDir)
		if err != nil || finalTx.Phase != PhaseRollbackRequired {
			t.Fatalf("final tx phase = %q (%v), want %q", finalTx.Phase, err, PhaseRollbackRequired)
		}
		st, err := LoadState(serviceRoot)
		if err != nil || st.State != StateRollbackRequired || st.ErrorCode != ErrCodeRollbackRequired {
			t.Fatalf("unexpected state after failAndRestartOld failure: %+v (%v)", st, err)
		}
	})
}

func TestRollbackUsesUncancelledBoundedContext(t *testing.T) {
	serviceDir, txDir, tx, _ := prepareHandingOffTx(t)
	serviceRoot, err := os.OpenRoot(serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serviceRoot.Close() })

	oldBytes, err := os.ReadFile(tx.BackupPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	activateCalls := 0
	beforeChecked := false
	rollbackActivateChecked := false
	driver := &guardedFakeDriver{
		onActivateCtx: func(callCtx context.Context, _, _ string) error {
			activateCalls++
			if activateCalls == 1 {
				cancel()
				return nil
			}
			if callCtx.Err() != nil {
				t.Errorf("rollback ActivateService got canceled context: %v", callCtx.Err())
			}
			if _, ok := callCtx.Deadline(); !ok {
				t.Error("rollback ActivateService missing deadline")
			}
			rollbackActivateChecked = true
			return nil
		},
		onBefore: func(callCtx context.Context, _ Transaction) error {
			if callCtx.Err() != nil {
				t.Errorf("BeforeRollback got canceled context: %v", callCtx.Err())
			}
			if _, ok := callCtx.Deadline(); !ok {
				t.Error("BeforeRollback missing deadline")
			}
			beforeChecked = true
			return nil
		},
	}
	verifyOK := func(context.Context, string, string, uint64) error { return nil }
	err = RunUpdaterTransaction(ctx, serviceDir, tx.ID, driver, verifyOK)
	if err == nil || err.Error() != ErrCodeRestartFailed {
		t.Fatalf("RunUpdaterTransaction = %v, want %q", err, ErrCodeRestartFailed)
	}
	if !beforeChecked || !rollbackActivateChecked {
		t.Fatalf("recovery hooks not checked: before=%t activate=%t", beforeChecked, rollbackActivateChecked)
	}
	gotBin, err := os.ReadFile(tx.Installation.Native)
	if err != nil || !bytes.Equal(gotBin, oldBytes) {
		t.Fatalf("restored binary = %q (%v), want %q", gotBin, err, oldBytes)
	}
	st, err := LoadState(serviceRoot)
	if err != nil || st.RejectedVersion != "2.0.1" {
		t.Fatalf("unexpected state after canceled-ctx rollback: %+v (%v)", st, err)
	}
	finalTx, err := LoadTransaction(txDir)
	if err != nil || finalTx.Phase != PhaseRolledBack {
		t.Fatalf("final tx phase = %q (%v), want %q", finalTx.Phase, err, PhaseRolledBack)
	}
}
