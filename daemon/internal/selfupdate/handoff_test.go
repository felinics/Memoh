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
	"testing"

	"github.com/felinics/memoh/v2/cli/clientdist"
)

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
