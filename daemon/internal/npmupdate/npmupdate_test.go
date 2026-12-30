package npmupdate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

type fakeDriver struct {
	started    bool
	waitedPID  int
	activated  []string
	cleanedID  string
	onActivate func(oldNative, newNative string) error
}

func (f *fakeDriver) StartUpdater(_ context.Context, _ Transaction, _ string) error {
	f.started = true
	return nil
}

func (f *fakeDriver) WaitOldExit(_ context.Context, pid int) error {
	f.waitedPID = pid
	return nil
}

func (f *fakeDriver) ActivateService(_ context.Context, _ Installation, oldNative, newNative string) error {
	f.activated = append(f.activated, oldNative+"->"+newNative)
	if f.onActivate != nil {
		return f.onActivate(oldNative, newNative)
	}
	return nil
}

func (f *fakeDriver) CleanupUpdater(_ context.Context, txID string) error {
	f.cleanedID = txID
	return nil
}

func TestInstallArgsIsolationAndNoUnsafeFlags(t *testing.T) {
	args, err := InstallArgs("/tmp/user-prefix", "2.0.1")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"install",
		"--global",
		"--prefix",
		"/tmp/user-prefix",
		"--registry=https://registry.npmjs.org/",
		"--@felinics:registry=https://registry.npmjs.org/",
		"--include=optional",
		"--ignore-scripts",
		"--no-audit",
		"--no-fund",
		"--no-update-notifier",
		"@felinics/memoh@2.0.1",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("InstallArgs missing %q: %v", want, args)
		}
	}
	for _, forbidden := range []string{"--force", "--unsafe-perm", "sudo", "RunAs"} {
		if slices.Contains(args, forbidden) {
			t.Errorf("InstallArgs must not contain %q", forbidden)
		}
	}
	if _, err := InstallArgs("/tmp/user-prefix", "2.0.1-alpha.1"); err == nil {
		t.Fatal("expected prerelease version rejection")
	}
	if _, err := InstallArgs("relative/prefix", "2.0.1"); err == nil {
		t.Fatal("expected relative prefix rejection")
	}
}

func TestBackoffAndSchedulerDecisions(t *testing.T) {
	if got := BackoffDelay(1, 0); got != time.Minute {
		t.Fatalf("failure 1 delay = %v, want 1m", got)
	}
	if got := BackoffDelay(2, 0); got != 2*time.Minute {
		t.Fatalf("failure 2 delay = %v, want 2m", got)
	}
	if got := BackoffDelay(3, 0); got != 4*time.Minute {
		t.Fatalf("failure 3 delay = %v, want 4m", got)
	}
	if got := BackoffDelay(20, 0); got != 6*time.Hour {
		t.Fatalf("capped delay = %v, want 6h", got)
	}
	if got := BackoffDelay(1, -0.5); got != 48*time.Second {
		t.Fatalf("clamped min jitter = %v, want 48s", got)
	}
	if got := BackoffDelay(1, 0.5); got != 72*time.Second {
		t.Fatalf("clamped max jitter = %v, want 72s", got)
	}

	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	sched := NewScheduler(State{Schema: 1, State: StateIdle}, func() time.Time { return now }, func() float64 { return 0 })

	// Equal latest means no periodic update.
	dec, ran := sched.Check(t.Context(), Installation{}, t.TempDir(), "2.0.0", 2_000_000_000_000, func(context.Context, Installation, string, ...string) ([]byte, error) {
		return []byte(`"2.0.0"`), nil
	})
	if !ran || dec.Plan != nil || dec.State.State != StateIdle {
		t.Fatalf("expected idle on equal latest, got %+v", dec)
	}

	// Merge repeated UpgradeRequired values to the max.
	sched.RecordRequired(2_000_000_000_005)
	if got := sched.RecordRequired(2_000_000_000_002); got != 2_000_000_000_005 {
		t.Fatalf("required floor regressed: %d", got)
	}

	// latest < required backs off with minimum_not_published instead of looping.
	dec, ran = sched.Check(t.Context(), Installation{}, t.TempDir(), "2.0.0", 2_000_000_000_000, func(context.Context, Installation, string, ...string) ([]byte, error) {
		return []byte(`"2.0.0"`), nil
	})
	if !ran || dec.Plan != nil || dec.State.State != StateBackoff || dec.State.ErrorCode != ErrCodeMinimumNotPublished {
		t.Fatalf("expected minimum_not_published backoff, got %+v", dec)
	}

	// Backoff blocks immediate retry across checks.
	if _, retryRan := sched.Check(t.Context(), Installation{}, t.TempDir(), "2.0.0", 2_000_000_000_000, func(context.Context, Installation, string, ...string) ([]byte, error) {
		t.Error("check executed during backoff window")
		return nil, nil
	}); retryRan {
		t.Fatal("expected check skipped during backoff")
	}

	// Advance past 1m backoff and publish required version.
	now = now.Add(2 * time.Minute)
	dec, ran = sched.Check(t.Context(), Installation{}, t.TempDir(), "2.0.0", 2_000_000_000_000, func(context.Context, Installation, string, ...string) ([]byte, error) {
		return []byte(`"2.0.0.5"`), nil
	})
	if !ran || dec.State.ErrorCode != ErrCodeNpmCheckFailed {
		t.Fatalf("invalid semver should fail check: %+v", dec)
	}
	now = now.Add(5 * time.Minute)
	dec, ran = sched.Check(t.Context(), Installation{}, t.TempDir(), "2.0.0", 2_000_000_000_000, func(context.Context, Installation, string, ...string) ([]byte, error) {
		return []byte(`"0.0.1"`), nil
	})
	if !ran || dec.State.ErrorCode != ErrCodeMinimumNotPublished {
		t.Fatalf("stale release below floor should back off: %+v", dec)
	}
	now = now.Add(10 * time.Minute)
	dec, ran = sched.Check(t.Context(), Installation{}, t.TempDir(), "2.0.0", 2_000_000_000_000, func(context.Context, Installation, string, ...string) ([]byte, error) {
		return []byte(`"2.0.5"`), nil
	})
	if !ran || dec.Plan == nil || !dec.Plan.Mandatory || dec.Plan.TargetVersion != "2.0.5" {
		t.Fatalf("expected mandatory plan for 2.0.5, got %+v", dec)
	}
}

func TestAutoUpdateDisabledRespectsEnvAndPersistedFlag(t *testing.T) {
	if AutoUpdateEnabled(Installation{AutoUpdate: false}, nil) {
		t.Fatal("persisted auto_update=false must disable updates")
	}
	if AutoUpdateEnabled(Installation{AutoUpdate: true}, func(k string) (string, bool) {
		return "1", k == NoAutoUpdateEnv
	}) {
		t.Fatal("MEMOH_NO_AUTO_UPDATE=1 must disable updates")
	}
	if !AutoUpdateEnabled(Installation{AutoUpdate: true}, func(string) (string, bool) { return "", false }) {
		t.Fatal("expected updates enabled by default")
	}
}

func TestTransactionSuccessAndRollback(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	serviceDir := filepath.Join(base, "service")
	prefix := filepath.Join(base, "prefix")
	globalRoot := PrefixGlobalRoot(prefix)
	pkgRoot := filepath.Join(globalRoot, "@felinics", "memoh")
	platName, platPkg, binName, ok := PlatformID(runtime.GOOS, runtime.GOARCH)
	if !ok {
		t.Fatalf("unsupported platform: %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	platRoot := filepath.Join(pkgRoot, "node_modules", filepath.FromSlash(platPkg))
	native := filepath.Join(platRoot, "bin", binName)
	for _, d := range []string{serviceDir, filepath.Dir(native)} {
		if err = os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err = os.WriteFile(filepath.Join(pkgRoot, "package.json"), []byte(`{"name":"@felinics/memoh","version":"2.0.0"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(native, []byte("old-binary"), 0o700); err != nil { //nolint:gosec // G306: private test fixture binary.
		t.Fatal(err)
	}
	serviceRoot, err := os.OpenRoot(serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = serviceRoot.Close() }()
	inst := Installation{
		Schema:      1,
		Package:     PackageName,
		Platform:    platName,
		Node:        native,
		NpmCLI:      native,
		Prefix:      prefix,
		GlobalRoot:  globalRoot,
		PackageRoot: pkgRoot,
		Native:      native,
		AutoUpdate:  true,
	}

	// Success flow with receipt confirmation.
	tx, txDir, err := CreateTransaction(serviceRoot, inst, "2.0.0", Plan{TargetVersion: "2.0.1", TargetRelease: 2_000_000_000_001, RequiredRelease: 2_000_000_000_001, Mandatory: true}, 1234, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = Backup(txDir, &tx); err != nil {
		t.Fatal(err)
	}
	tx.Phase = PhaseHandingOff
	if err = SaveTransaction(txDir, tx); err != nil {
		t.Fatal(err)
	}
	driver := &fakeDriver{
		onActivate: func(_, _ string) error {
			return WriteHealthReceipt(serviceDir, tx.ID, "2.0.1")
		},
	}
	runOK := func(_ context.Context, _ Installation, _ string, _ ...string) ([]byte, error) {
		return nil, os.WriteFile(native, []byte("new-binary"), 0o700) //nolint:gosec // G306: private test fixture binary.
	}
	verifyOK := func(_ context.Context, _, _, _, want string, _ uint64) (string, uint64, error) {
		if want != "2.0.1" {
			return "", 0, errors.New("bad version")
		}
		return native, 2_000_000_000_001, nil
	}
	if err = RunUpdaterTransaction(t.Context(), serviceDir, tx.ID, driver, runOK, verifyOK); err != nil {
		t.Fatalf("RunUpdaterTransaction failed: %v", err)
	}
	if driver.waitedPID != 1234 || driver.cleanedID != tx.ID {
		t.Fatalf("driver did not wait/clean properly: %+v", driver)
	}
	st, err := LoadState(serviceRoot)
	if err != nil || st.State != StateHealthy || st.CurrentVersion != "2.0.1" {
		t.Fatalf("unexpected post-update state: %+v (%v)", st, err)
	}

	// Failure triggers restore of old binary and backoff without wiping registration.
	regPath := filepath.Join(serviceDir, "registration.json")
	if err = os.WriteFile(regPath, []byte(`{"workspace_id":"wks_keep"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	tx2, txDir2, err := CreateTransaction(serviceRoot, inst, "2.0.1", Plan{TargetVersion: "2.0.2", TargetRelease: 2_000_000_000_002, RequiredRelease: 0}, 5678, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = Backup(txDir2, &tx2); err != nil {
		t.Fatal(err)
	}
	tx2.Phase = PhaseHandingOff
	if err = SaveTransaction(txDir2, tx2); err != nil {
		t.Fatal(err)
	}
	runFail := func(_ context.Context, _ Installation, _ string, _ ...string) ([]byte, error) {
		_ = os.WriteFile(native, []byte("corrupted"), 0o700) //nolint:gosec // G306: simulate broken install.
		return nil, errors.New("npm failed")
	}
	driver2 := &fakeDriver{}
	if err = RunUpdaterTransaction(t.Context(), serviceDir, tx2.ID, driver2, runFail, verifyOK); err == nil {
		t.Fatal("expected install failure")
	}
	restored, err := os.ReadFile(native)
	if err != nil || string(restored) != "new-binary" {
		t.Fatalf("expected restored binary %q, got %q (%v)", "new-binary", restored, err)
	}
	regData, err := os.ReadFile(regPath)
	if err != nil || !strings.Contains(string(regData), "wks_keep") {
		t.Fatal("rollback modified registration.json")
	}
	st, err = LoadState(serviceRoot)
	if err != nil || st.State != StateBackoff || st.ErrorCode != ErrCodeNpmInstallFailed {
		t.Fatalf("expected backoff after rollback, got %+v (%v)", st, err)
	}
}
