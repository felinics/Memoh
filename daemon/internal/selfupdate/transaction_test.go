package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clientdist"
)

func TestDetachedTransactionRoundTripAndValidation(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	serviceDir := filepath.Join(base, "service")
	binDir := filepath.Join(base, "bin")
	for _, d := range []string{serviceDir, binDir} {
		if err = os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	platform, binName, ok := PlatformID(runtime.GOOS, runtime.GOARCH)
	if !ok {
		t.Fatalf("unsupported platform %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	native := filepath.Join(binDir, binName)
	if err = writeTestExecutable(native, []byte("old-bin")); err != nil {
		t.Fatal(err)
	}
	serviceRoot, err := os.OpenRoot(serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serviceRoot.Close() })

	newBytes := []byte("new-bin")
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
	tx, txDir, err := CreateTransaction(
		serviceRoot,
		inst,
		"2.0.0",
		Plan{TargetVersion: "2.0.1", TargetRelease: 2_000_000_000_001, Release: rel},
		1234,
		"",
	)
	if err != nil {
		t.Fatal(err)
	}

	// Non-detached transaction omits detached_instance_id from JSON.
	rawNonDetached, err := os.ReadFile(filepath.Join(txDir, TransactionFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawNonDetached), "detached_instance_id") {
		t.Fatalf("non-detached transaction JSON unexpectedly included detached_instance_id: %s", rawNonDetached)
	}

	// Detached transaction with empty service definition fields stages, backs up, and reloads cleanly.
	tx.DetachedInstanceID = "0123456789abcdef0123456789abcdef"
	if err = SaveTransaction(txDir, tx); err != nil {
		t.Fatalf("SaveTransaction detached failed: %v", err)
	}
	dl := func(_ context.Context, _ clientdist.ResolvedRelease, _, dstPath string) (int64, string, error) {
		if wErr := writeTestExecutable(dstPath, newBytes); wErr != nil {
			return 0, "", wErr
		}
		sum := sha256.Sum256(newBytes)
		return int64(len(newBytes)), hex.EncodeToString(sum[:]), nil
	}
	verifyOK := func(context.Context, string, string, uint64) error { return nil }
	if _, err = Stage(t.Context(), txDir, &tx, rel, dl, verifyOK); err != nil {
		t.Fatalf("Stage detached failed: %v", err)
	}
	if err = Backup(txDir, &tx); err != nil {
		t.Fatalf("Backup detached failed: %v", err)
	}
	loaded, err := LoadTransaction(txDir)
	if err != nil {
		t.Fatalf("LoadTransaction detached failed: %v", err)
	}
	if loaded.DetachedInstanceID != tx.DetachedInstanceID || loaded.ServiceDefPath != "" || loaded.ServiceBackup != "" {
		t.Fatalf("unexpected detached transaction reload: %+v", loaded)
	}

	// Reject detached transaction referencing service definition or backup files.
	badSvc := loaded
	badSvc.ServiceDefPath = filepath.Join(base, "memohd.service")
	if err = SaveTransaction(txDir, badSvc); err == nil {
		t.Fatal("SaveTransaction accepted detached transaction with ServiceDefPath")
	}
	if err = Backup(txDir, &badSvc); err == nil {
		t.Fatal("Backup accepted detached transaction with ServiceDefPath")
	}

	badBackup := loaded
	badBackup.ServiceBackup = filepath.Join(txDir, serviceBackupFile)
	if err = SaveTransaction(txDir, badBackup); err == nil {
		t.Fatal("SaveTransaction accepted detached transaction with ServiceBackup")
	}

	for _, badID := range []string{"../escape", "has space", "bad/slash", strings.Repeat("a", 65)} {
		badTx := loaded
		badTx.DetachedInstanceID = badID
		if err = SaveTransaction(txDir, badTx); err == nil {
			t.Errorf("SaveTransaction accepted invalid DetachedInstanceID %q", badID)
		}
	}

	// Tampered on-disk detached transaction with service_def_path is rejected by LoadTransaction.
	tampered := `{"schema":1,"id":"` + tx.ID + `","phase":"handing_off","from_version":"2.0.0","target_version":"2.0.1","target_release":"2000000000001","required_release":"0","old_pid":1,"detached_instance_id":"0123456789abcdef0123456789abcdef","installation":{"schema":1,"source":"oss-https","base_url":"https://cdn.example.com/cli","channel":"stable","platform":"` + platform + `","native":"` + filepath.ToSlash(native) + `","auto_update":true},"old_native_digest":"` + tx.OldNativeDigest + `","service_def_path":"/tmp/unit","created_at":"2026-12-31T00:00:00Z"}`
	if err = os.WriteFile(filepath.Join(txDir, TransactionFile), []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = LoadTransaction(txDir); err == nil {
		t.Fatal("LoadTransaction accepted detached transaction with service_def_path")
	}

	// Unknown JSON member remains strictly rejected.
	unknownMember := `{"schema":1,"id":"` + tx.ID + `","phase":"handing_off","unknown_field":true}`
	if err = os.WriteFile(filepath.Join(txDir, TransactionFile), []byte(unknownMember), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = LoadTransaction(txDir); err == nil {
		t.Fatal("LoadTransaction accepted unknown JSON member")
	}
}

func TestHasActiveTransaction(t *testing.T) {
	serviceDir, txDir, tx, _ := prepareHandingOffTx(t)
	for _, phase := range []string{PhaseHandingOff, PhaseRestarting, PhaseRollbackRequired} {
		tx.Phase = phase
		if err := SaveTransaction(txDir, tx); err != nil {
			t.Fatal(err)
		}
		if !HasActiveTransaction(serviceDir) {
			t.Fatalf("HasActiveTransaction(%s) = false; want true", phase)
		}
	}
	for _, terminal := range []string{PhaseHealthy, PhaseRolledBack} {
		tx.Phase = terminal
		if err := SaveTransaction(txDir, tx); err != nil {
			t.Fatal(err)
		}
		if HasActiveTransaction(serviceDir) {
			t.Fatalf("HasActiveTransaction(%s) = true; want false", terminal)
		}
	}
	// Corrupted transaction.json fails safe as active.
	if err := os.WriteFile(filepath.Join(txDir, TransactionFile), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !HasActiveTransaction(serviceDir) {
		t.Fatal("HasActiveTransaction(corrupt tx) = false; want true")
	}
	// Restore valid terminal tx then clean up.
	tx.Phase = PhaseHealthy
	if err := SaveTransaction(txDir, tx); err != nil {
		t.Fatal(err)
	}
	CleanupCompleted(serviceDir)
	if HasActiveTransaction(serviceDir) {
		t.Fatal("HasActiveTransaction(after cleanup) = true; want false")
	}
	// Missing update root dir is not active; unreadable/non-directory update root fails safe as active.
	emptyDir := t.TempDir()
	if HasActiveTransaction(emptyDir) {
		t.Fatal("HasActiveTransaction(missing update dir) = true; want false")
	}
	if err := os.WriteFile(filepath.Join(emptyDir, UpdateDir), []byte("not-a-dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !HasActiveTransaction(emptyDir) {
		t.Fatal("HasActiveTransaction(unreadable update root) = false; want true")
	}
}
