package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
)

type fakeDriver struct {
	started    bool
	waitedPID  int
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
	if f.onActivate != nil {
		return f.onActivate(oldNative, newNative)
	}
	return nil
}

func (f *fakeDriver) CleanupUpdater(_ context.Context, txID string) error {
	f.cleanedID = txID
	return nil
}

func makeRelease(t *testing.T, baseURL, version string, payload []byte, platform string) clientdist.ResolvedRelease {
	t.Helper()
	channel, relNum, err := clientdist.ValidateVersion(version)
	if err != nil {
		t.Fatal(err)
	}
	binSum := sha256.Sum256(payload)
	binDigest := hex.EncodeToString(binSum[:])
	emptyDigest := strings.Repeat("a", 64)
	platforms := []string{"darwin-amd64", "darwin-arm64", "linux-amd64", "linux-arm64", "windows-amd64", "windows-arm64"}
	artifacts := make(map[string]clientdist.Artifact, len(platforms))
	for _, plat := range platforms {
		localName, _ := clientdist.ExpectedBinaryName(plat)
		ext := strings.TrimPrefix(localName, clientdist.ProductName)
		artifacts[plat] = clientdist.Artifact{
			File:   clientdist.ProductName + "-" + version + "-" + plat + ext,
			Size:   10,
			SHA256: emptyDigest,
		}
	}
	binName, ok := clientdist.ExpectedBinaryName(platform)
	if !ok {
		t.Fatalf("unsupported platform %s", platform)
	}
	artifacts[platform] = clientdist.Artifact{
		File:   clientdist.ProductName + "-" + version + "-" + platform + strings.TrimPrefix(binName, clientdist.ProductName),
		Size:   int64(len(payload)),
		SHA256: binDigest,
	}
	manifest := clientdist.Manifest{
		Schema:        clientdist.SchemaVersion,
		Product:       clientdist.ProductName,
		Channel:       channel,
		Version:       version,
		ClientRelease: strconv.FormatUint(relNum, 10),
		Commit:        strings.Repeat("b", 40),
		Artifacts:     artifacts,
		Installers: clientdist.Installers{
			POSIX:      clientdist.Artifact{File: "install-" + version + ".sh", Size: 10, SHA256: strings.Repeat("c", 64)},
			PowerShell: clientdist.Artifact{File: "install-" + version + ".ps1", Size: 10, SHA256: strings.Repeat("d", 64)},
		},
	}
	rawManifest, err := json.Marshal(manifest, json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	parsedManifest, err := clientdist.ParseManifest(rawManifest)
	if err != nil {
		t.Fatal(err)
	}
	return clientdist.ResolvedRelease{
		BaseURL:  baseURL,
		Manifest: parsedManifest,
	}
}

func TestBackoffAndSchedulerPolicies(t *testing.T) {
	if got := BackoffDelay(1, 0); got != time.Minute {
		t.Fatalf("failure 1 delay = %v, want 1m", got)
	}
	if got := BackoffDelay(2, 0); got != 2*time.Minute {
		t.Fatalf("failure 2 delay = %v, want 2m", got)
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

	platform, _, ok := PlatformID(runtime.GOOS, runtime.GOARCH)
	if !ok {
		t.Fatalf("unsupported platform %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	inst := Installation{Schema: 1, Source: SourceOSSHTTPS, BaseURL: "https://cdn.example.com/cli", Channel: clientdist.ChannelStable, Platform: platform, AutoUpdate: true}
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	sched := NewScheduler(State{Schema: 1, State: StateIdle}, func() time.Time { return now }, func() float64 { return 0 })

	// Dev, invalid, or mismatched version/release-number builds never fetch manifests.
	for _, tc := range []struct {
		version string
		release uint64
	}{
		{"dev", 0},
		{"0.0.0", 0},
		{"0.0.1-SNAPSHOT.1", 1},
	} {
		if _, ran := sched.Check(t.Context(), inst, tc.version, tc.release, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
			t.Fatalf("invalid build (%q, %d) must not fetch", tc.version, tc.release)
			return clientdist.ResolvedRelease{}, nil
		}); ran {
			t.Fatalf("invalid build (%q, %d) ran background update check", tc.version, tc.release)
		}
	}

	// Valid snapshots update monotonically and accept cross-type upgrades from the same origin.
	snapInst := inst
	snapInst.Channel = clientdist.ChannelSnapshot
	relSnap1 := makeRelease(t, inst.BaseURL, "1.0.0-SNAPSHOT.1", []byte("snap1"), platform)
	relSnap2 := makeRelease(t, inst.BaseURL, "1.0.0-SNAPSHOT.2", []byte("snap2"), platform)
	relStable100 := makeRelease(t, inst.BaseURL, "1.0.0", []byte("rel100"), platform)
	relNextSnap := makeRelease(t, inst.BaseURL, "1.1.0-SNAPSHOT.1", []byte("nextsnap"), platform)
	relStable110 := makeRelease(t, inst.BaseURL, "1.1.0", []byte("rel110"), platform)
	for _, tc := range []struct {
		name       string
		inst       Installation
		curVer     string
		curRel     uint64
		latest     clientdist.ResolvedRelease
		wantUpdate bool
	}{
		{"snapshot forward", snapInst, "1.0.0-SNAPSHOT.1", 0, relSnap2, true},
		{"snapshot equal", snapInst, "1.0.0-SNAPSHOT.2", 0, relSnap2, false},
		{"snapshot downgrade", snapInst, "1.0.0-SNAPSHOT.2", 0, relSnap1, false},
		{"snapshot to stable", snapInst, "1.0.0-SNAPSHOT.1", 0, relStable100, true},
		{"stable to higher snapshot", inst, "1.0.0", 1_000_000_000_000, relNextSnap, true},
		{"stable ignores older snapshot", inst, "1.1.0", 1_000_001_000_000, relNextSnap, false},
		{"historical channel does not gate snapshot", inst, "1.0.0-SNAPSHOT.1", 0, relSnap2, true},
		{"historical channel does not gate stable", snapInst, "1.0.0", 1_000_000_000_000, relStable110, true},
	} {
		dec, ran := sched.Check(t.Context(), tc.inst, tc.curVer, tc.curRel, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
			return tc.latest, nil
		})
		if !ran || (dec.Plan != nil) != tc.wantUpdate {
			t.Fatalf("%s: ran=%t plan=%+v, wantUpdate=%t", tc.name, ran, dec.Plan, tc.wantUpdate)
		}
	}

	rel200 := makeRelease(t, inst.BaseURL, "2.0.0", []byte("bin200"), platform)
	dec, ran := sched.Check(t.Context(), inst, "2.0.0", 2_000_000_000_000, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
		return rel200, nil
	})
	if !ran || dec.Plan != nil || dec.State.State != StateIdle {
		t.Fatalf("expected idle on equal latest, got %+v", dec)
	}

	// Downgrade is ignored.
	rel199 := makeRelease(t, inst.BaseURL, "1.9.9", []byte("bin199"), platform)
	dec, ran = sched.Check(t.Context(), inst, "2.0.0", 2_000_000_000_000, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
		return rel199, nil
	})
	if !ran || dec.Plan != nil || dec.State.State != StateIdle {
		t.Fatalf("expected idle on older release, got %+v", dec)
	}

	// Mandatory minimum backs off with minimum_not_published when latest < required.
	sched.RecordRequired(2_000_000_000_005)
	if got := sched.RecordRequired(2_000_000_000_002); got != 2_000_000_000_005 {
		t.Fatalf("required floor regressed: %d", got)
	}
	dec, ran = sched.Check(t.Context(), inst, "2.0.0", 2_000_000_000_000, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
		return rel200, nil
	})
	if !ran || dec.Plan != nil || dec.State.State != StateBackoff || dec.State.ErrorCode != ErrCodeMinimumNotPublished {
		t.Fatalf("expected minimum_not_published backoff, got %+v", dec)
	}

	// Check failure records check_failed backoff.
	now = now.Add(2 * time.Minute)
	dec, ran = sched.Check(t.Context(), inst, "2.0.0", 2_000_000_000_000, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
		return clientdist.ResolvedRelease{}, errors.New("manifest digest mismatch")
	})
	if !ran || dec.State.ErrorCode != ErrCodeCheckFailed {
		t.Fatalf("expected check_failed on metadata error, got %+v", dec)
	}

	// Cross-environment base URL mismatch from fetcher is rejected.
	now = now.Add(5 * time.Minute)
	otherEnvRel := makeRelease(t, "https://snapshot.example.com/cli", "2.0.5", []byte("bin205"), platform)
	if _, _, err := ResolveLatest(t.Context(), inst, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
		return otherEnvRel, nil
	}); err == nil {
		t.Fatal("ResolveLatest accepted release from a different base URL")
	}

	rel205 := makeRelease(t, inst.BaseURL, "2.0.5", []byte("bin205"), platform)
	dec, ran = sched.Check(t.Context(), inst, "2.0.0", 2_000_000_000_000, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
		return rel205, nil
	})
	if !ran || dec.Plan == nil || !dec.Plan.Mandatory || dec.Plan.TargetVersion != "2.0.5" {
		t.Fatalf("expected mandatory plan for 2.0.5, got %+v", dec)
	}

	// Positive minimum_client_release cannot be satisfied by prerelease release=0 and never auto-downgrades.
	now = now.Add(5 * time.Minute)
	relHigherSnap := makeRelease(t, inst.BaseURL, "2.1.0-SNAPSHOT.1", []byte("snap210"), platform)
	dec, ran = sched.Check(t.Context(), snapInst, "1.0.0-SNAPSHOT.1", 0, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
		return relHigherSnap, nil
	})
	if !ran || dec.Plan != nil || dec.State.ErrorCode != ErrCodeMinimumNotPublished {
		t.Fatalf("prerelease release=0 must not satisfy positive minimum: %+v", dec)
	}
	if st := sched.RecordSuccess("2.1.0-SNAPSHOT.1"); st.RequiredRelease != "2000000000005" {
		t.Fatalf("RecordSuccess for prerelease cleared required floor: %+v", st)
	}
	now = now.Add(5 * time.Minute)
	dec, ran = sched.Check(t.Context(), snapInst, "2.1.0-SNAPSHOT.1", 0, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
		return rel205, nil
	})
	if !ran || dec.Plan != nil || dec.State.ErrorCode != ErrCodeMinimumNotPublished {
		t.Fatalf("mandatory minimum must not auto-downgrade higher prerelease: %+v", dec)
	}
	now = now.Add(5 * time.Minute)
	dec, ran = sched.Check(t.Context(), snapInst, "1.0.0-SNAPSHOT.1", 0, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
		return rel205, nil
	})
	if !ran || dec.Plan == nil || !dec.Plan.Mandatory || dec.Plan.TargetVersion != "2.0.5" {
		t.Fatalf("expected mandatory upgrade from lower snapshot to 2.0.5, got %+v", dec)
	}

	// ResolveLatest rejects inconsistent channel or client_release metadata.
	badMeta := relSnap2
	badMeta.Manifest.Channel = clientdist.ChannelStable
	if _, _, err := ResolveLatest(t.Context(), inst, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
		return badMeta, nil
	}); err == nil {
		t.Fatal("ResolveLatest accepted snapshot version with stable channel metadata")
	}
	badRelNum := relSnap2
	badRelNum.Manifest.ClientRelease = "1"
	if _, _, err := ResolveLatest(t.Context(), inst, func(context.Context, Installation) (clientdist.ResolvedRelease, error) {
		return badRelNum, nil
	}); err == nil {
		t.Fatal("ResolveLatest accepted snapshot version with nonzero client_release")
	}
}

func TestAutoUpdateDisabledPolicy(t *testing.T) {
	base := Installation{Schema: 1, Source: SourceOSSHTTPS, BaseURL: "https://cdn.example.com/cli", Channel: clientdist.ChannelStable, AutoUpdate: true}
	if AutoUpdateEnabled(Installation{AutoUpdate: false, Channel: clientdist.ChannelStable, BaseURL: base.BaseURL}, nil) {
		t.Fatal("persisted auto_update=false must disable updates")
	}
	if !AutoUpdateEnabled(Installation{AutoUpdate: true, Channel: clientdist.ChannelSnapshot, BaseURL: base.BaseURL}, nil) {
		t.Fatal("historical snapshot channel must not disable background updates")
	}
	if AutoUpdateEnabled(Installation{AutoUpdate: true, Channel: clientdist.ChannelStable, BaseURL: ""}, nil) {
		t.Fatal("empty base URL must disable background updates")
	}
	if AutoUpdateEnabled(base, func(k string) (string, bool) { return "1", k == NoAutoUpdateEnv }) {
		t.Fatal("MEMOH_NO_AUTO_UPDATE=1 must disable updates")
	}
	if !AutoUpdateEnabled(base, func(string) (string, bool) { return "", false }) {
		t.Fatal("expected updates enabled for stable release with base URL")
	}

	prevBuild := clientversion.Build
	t.Cleanup(func() { clientversion.Build = prevBuild })
	for _, tc := range []struct {
		build      string
		baseURL    string
		autoUpdate bool
		wantCh     string
		wantOn     bool
	}{
		{"2.3.4", base.BaseURL, true, clientdist.ChannelStable, true},
		{"0.0.1-SNAPSHOT.1", base.BaseURL, true, clientdist.ChannelSnapshot, true},
		{"0.0.1-SNAPSHOT.1", base.BaseURL, false, clientdist.ChannelSnapshot, false},
		{"0.0.1-SNAPSHOT.1", "", true, clientdist.ChannelSnapshot, false},
		{"dev", base.BaseURL, true, clientdist.ChannelStable, false},
		{"0.0.0", base.BaseURL, true, clientdist.ChannelStable, false},
	} {
		clientversion.Build = tc.build
		ch, on := resolveChannelAndPolicy(tc.baseURL, tc.autoUpdate)
		if ch != tc.wantCh || on != tc.wantOn {
			t.Errorf("resolveChannelAndPolicy(%q, %q, %t) = (%q, %t), want (%q, %t)", tc.build, tc.baseURL, tc.autoUpdate, ch, on, tc.wantCh, tc.wantOn)
		}
	}
}

func TestLegacyMigrationAndStaleCleanup(t *testing.T) {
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
	serviceRoot, err := os.OpenRoot(serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = serviceRoot.Close() }()

	if err = os.WriteFile(filepath.Join(serviceDir, LegacyInstallationFile), []byte(`{"schema":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, loadErr := Load(serviceRoot); loadErr != nil || ok {
		t.Fatalf("Load must ignore legacy npm-installation.json, got ok=%t err=%v", ok, loadErr)
	}

	platform, binName, _ := PlatformID(runtime.GOOS, runtime.GOARCH)
	inst := Installation{
		Schema:     1,
		Source:     SourceOSSHTTPS,
		BaseURL:    "https://cdn.example.com/cli",
		Channel:    clientdist.ChannelStable,
		Platform:   platform,
		Native:     filepath.Join(binDir, binName),
		AutoUpdate: true,
	}
	if err = Save(serviceRoot, inst); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	if _, statErr := os.Lstat(filepath.Join(serviceDir, LegacyInstallationFile)); !os.IsNotExist(statErr) {
		t.Fatal("Save did not remove legacy npm-installation.json")
	}

	txID := NewTransactionID()
	stale := filepath.Join(binDir, stagedTempPrefix+txID+stagedTempOldSuffix)
	unrelated := filepath.Join(binDir, "keep-me")
	for _, f := range []string{stale, unrelated} {
		if err = os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	CleanupStaleArtifacts(filepath.Join(binDir, binName))
	if _, statErr := os.Lstat(stale); !os.IsNotExist(statErr) {
		t.Fatal("CleanupStaleArtifacts left stale temp file")
	}
	if _, statErr := os.Lstat(unrelated); statErr != nil {
		t.Fatal("CleanupStaleArtifacts removed unrelated file")
	}
}

func TestDownloadRejectsDigestOrSizeMismatch(t *testing.T) {
	platform, binName, _ := PlatformID(runtime.GOOS, runtime.GOARCH)
	flatName := clientdist.ProductName + "-2.0.1-" + platform + strings.TrimPrefix(binName, clientdist.ProductName)
	good := []byte("valid-binary-bytes")
	body := []byte("tampered-bytes-xyz")
	legacyOnly := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if legacyOnly {
			if r.URL.Path == "/v1/releases/2.0.1/"+platform+"/"+binName {
				_, _ = w.Write(good)
				return
			}
			http.NotFound(w, r)
			return
		}
		if r.URL.Path != "/"+flatName {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	rel := makeRelease(t, srv.URL, "2.0.1", good, platform)
	dst := filepath.Join(t.TempDir(), "staged-memoh")
	if _, _, err := DefaultDownloader(nil)(t.Context(), rel, platform, dst); err == nil {
		t.Fatal("DefaultDownloader accepted tampered binary bytes")
	}
	if _, statErr := os.Lstat(dst); !os.IsNotExist(statErr) {
		t.Fatal("DefaultDownloader left unverified file on disk")
	}

	legacyOnly = true
	if _, _, err := DefaultDownloader(nil)(t.Context(), rel, platform, dst); err == nil {
		t.Fatal("DefaultDownloader fell back to legacy nested binary path")
	}
	legacyOnly = false

	for _, badFile := range []string{binName, platform + "/" + binName, "memoh-2.0.2-" + platform} {
		badRel := rel
		badArtifacts := make(map[string]clientdist.Artifact, len(rel.Manifest.Artifacts))
		maps.Copy(badArtifacts, rel.Manifest.Artifacts)
		art := badArtifacts[platform]
		art.File = badFile
		badArtifacts[platform] = art
		badRel.Manifest.Artifacts = badArtifacts
		if _, _, err := DefaultDownloader(nil)(t.Context(), badRel, platform, dst); err == nil {
			t.Errorf("DefaultDownloader accepted invalid artifact file %q", badFile)
		}
	}

	body = good
	size, digest, err := DefaultDownloader(nil)(t.Context(), rel, platform, dst)
	if err != nil || size != int64(len(good)) || digest != rel.Manifest.Artifacts[platform].SHA256 {
		t.Fatalf("DefaultDownloader valid flat download failed: size=%d digest=%q err=%v", size, digest, err)
	}
	if got, rErr := os.ReadFile(dst); rErr != nil || string(got) != string(good) {
		t.Fatalf("downloaded file not written to local dstPath: %q (%v)", got, rErr)
	}
}

func writeTestExecutable(path string, data []byte) error {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	f, err := root.OpenFile(filepath.Base(path), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return errors.Join(err, root.Close())
	}
	_, writeErr := f.Write(data)
	if writeErr == nil {
		writeErr = setExecMode(f)
	}
	return errors.Join(writeErr, f.Close(), root.Close())
}

func TestTransactionAtomicSwapAndRollback(t *testing.T) {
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
	platform, binName, _ := PlatformID(runtime.GOOS, runtime.GOARCH)
	native := filepath.Join(binDir, binName)
	if err = writeTestExecutable(native, []byte("old-binary")); err != nil {
		t.Fatal(err)
	}
	regPath := filepath.Join(serviceDir, "registration.json")
	if err = os.WriteFile(regPath, []byte(`{"workspace_id":"wks_keep"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	serviceRoot, err := os.OpenRoot(serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = serviceRoot.Close() }()

	newBytes := []byte("new-binary-v2")
	rel201 := makeRelease(t, "https://cdn.example.com/cli", "2.0.1", newBytes, platform)
	inst := Installation{
		Schema:     1,
		Source:     SourceOSSHTTPS,
		BaseURL:    rel201.BaseURL,
		Channel:    clientdist.ChannelStable,
		Platform:   platform,
		Native:     native,
		AutoUpdate: true,
	}
	dlOK := func(_ context.Context, _ clientdist.ResolvedRelease, _, dstPath string) (int64, string, error) {
		if wErr := writeTestExecutable(dstPath, newBytes); wErr != nil {
			return 0, "", wErr
		}
		sum := sha256.Sum256(newBytes)
		return int64(len(newBytes)), hex.EncodeToString(sum[:]), nil
	}
	verifyOK := func(_ context.Context, _, _ string, _ uint64) error { return nil }

	tx, txDir, err := CreateTransaction(serviceRoot, inst, "2.0.0", Plan{TargetVersion: "2.0.1", TargetRelease: 2_000_000_000_001, RequiredRelease: 2_000_000_000_001, Mandatory: true, Release: rel201}, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = Stage(t.Context(), txDir, &tx, rel201, dlOK, verifyOK); err != nil {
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
	if err = RunUpdaterTransaction(t.Context(), serviceDir, tx.ID, driver, verifyOK); err != nil {
		t.Fatalf("RunUpdaterTransaction failed: %v", err)
	}
	got, err := os.ReadFile(native)
	if err != nil || string(got) != string(newBytes) {
		t.Fatalf("native binary = %q (%v), want %q", got, err, newBytes)
	}
	st, err := LoadState(serviceRoot)
	if err != nil || st.State != StateHealthy || st.CurrentVersion != "2.0.1" {
		t.Fatalf("unexpected post-update state: %+v (%v)", st, err)
	}

	// Verification failure after swap triggers atomic rollback without touching registration.json.
	badBytes := []byte("bad-binary-v3")
	rel202 := makeRelease(t, inst.BaseURL, "2.0.2", badBytes, platform)
	dlBad := func(_ context.Context, _ clientdist.ResolvedRelease, _, dstPath string) (int64, string, error) {
		if wErr := writeTestExecutable(dstPath, badBytes); wErr != nil {
			return 0, "", wErr
		}
		sum := sha256.Sum256(badBytes)
		return int64(len(badBytes)), hex.EncodeToString(sum[:]), nil
	}
	tx2, txDir2, err := CreateTransaction(serviceRoot, inst, "2.0.1", Plan{TargetVersion: "2.0.2", TargetRelease: 2_000_000_000_002, Release: rel202}, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = Stage(t.Context(), txDir2, &tx2, rel202, dlBad, verifyOK); err != nil {
		t.Fatal(err)
	}
	if err = Backup(txDir2, &tx2); err != nil {
		t.Fatal(err)
	}
	tx2.Phase = PhaseHandingOff
	if err = SaveTransaction(txDir2, tx2); err != nil {
		t.Fatal(err)
	}
	verifyCalls := 0
	verifyFailAfterSwap := func(_ context.Context, path, _ string, _ uint64) error {
		verifyCalls++
		if path == native {
			return errors.New("broken executable")
		}
		return nil
	}
	if err = RunUpdaterTransaction(t.Context(), serviceDir, tx2.ID, &fakeDriver{}, verifyFailAfterSwap); err == nil {
		t.Fatal("expected rollback error after post-swap validation failure")
	}
	restored, err := os.ReadFile(native)
	if err != nil || string(restored) != string(newBytes) {
		t.Fatalf("restored binary = %q (%v), want %q", restored, err, newBytes)
	}
	regData, err := os.ReadFile(regPath)
	if err != nil || !strings.Contains(string(regData), "wks_keep") {
		t.Fatal("rollback modified registration.json")
	}
	st, err = LoadState(serviceRoot)
	if err != nil || st.State != StateBackoff || st.ErrorCode != ErrCodeValidationFailed {
		t.Fatalf("expected backoff after rollback, got %+v (%v)", st, err)
	}
	if verifyCalls < 2 {
		t.Fatalf("expected both staged and post-swap verification, got %d calls", verifyCalls)
	}
}

func TestRestorePreservesTargetOnBackupMismatchAndSaveFailureReturned(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(base, "bin")
	serviceDir := filepath.Join(base, "service")
	for _, d := range []string{binDir, serviceDir} {
		if err = os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	_, binName, _ := PlatformID(runtime.GOOS, runtime.GOARCH)
	native := filepath.Join(binDir, binName)
	backup := filepath.Join(binDir, ".memoh."+NewTransactionID()+".old")
	if err = writeTestExecutable(native, []byte("live-binary")); err != nil {
		t.Fatal(err)
	}
	if err = writeTestExecutable(backup, []byte("corrupted-backup")); err != nil {
		t.Fatal(err)
	}
	if restoreErr := restoreBinaryAtomic(native, backup, strings.Repeat("0", 64)); restoreErr == nil {
		t.Fatal("restoreBinaryAtomic accepted corrupted backup")
	}
	live, err := os.ReadFile(native)
	if err != nil || string(live) != "live-binary" {
		t.Fatalf("failed restore modified or deleted live binary: %q (%v)", live, err)
	}

	serviceRoot, err := os.OpenRoot(serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = serviceRoot.Close() }()
	// Make installation.json a directory so Save fails and restartAndConfirm propagates it.
	if err = os.Mkdir(filepath.Join(serviceDir, InstallationFile), 0o700); err != nil {
		t.Fatal(err)
	}
	txDir := TxDir(serviceDir, NewTransactionID())
	if err = os.MkdirAll(txDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tx := Transaction{
		Schema:        txSchema,
		ID:            filepath.Base(txDir),
		Phase:         PhaseValidating,
		FromVersion:   "2.0.0",
		TargetVersion: "2.0.1",
		Installation:  Installation{Schema: 1, Source: SourceOSSHTTPS, BaseURL: "https://cdn.example.com/cli", Channel: clientdist.ChannelStable, Native: native},
		CreatedAt:     time.Now().UTC().Format(time.RFC3339),
	}
	driver := &fakeDriver{onActivate: func(_, _ string) error {
		return WriteHealthReceipt(serviceDir, tx.ID, "2.0.1")
	}}
	if rcErr := restartAndConfirm(t.Context(), serviceRoot, txDir, &tx, driver); rcErr == nil {
		t.Fatal("restartAndConfirm ignored Save failure")
	}
}

func TestSnapshotTransactionAndVerifier(t *testing.T) {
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
	platform, binName, _ := PlatformID(runtime.GOOS, runtime.GOARCH)
	native := filepath.Join(binDir, binName)
	if err = writeTestExecutable(native, []byte("snap1")); err != nil {
		t.Fatal(err)
	}
	serviceRoot, err := os.OpenRoot(serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = serviceRoot.Close() }()

	snapBytes := []byte("snap2")
	relSnap2 := makeRelease(t, "https://cdn.example.com/cli", "0.0.1-SNAPSHOT.2", snapBytes, platform)
	rawSnap2, err := json.Marshal(relSnap2.Manifest, json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/latest.json" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(rawSnap2)
	}))
	t.Cleanup(srv.Close)

	// DefaultFetcher ignores historical Channel and trusts valid latest.json from BaseURL.
	inst := Installation{
		Schema:     1,
		Source:     SourceOSSHTTPS,
		BaseURL:    srv.URL,
		Channel:    clientdist.ChannelStable,
		Platform:   platform,
		Native:     native,
		AutoUpdate: true,
	}
	fetched, err := DefaultFetcher(nil)(t.Context(), inst)
	if err != nil || fetched.Manifest.Version != "0.0.1-SNAPSHOT.2" || fetched.Manifest.Channel != clientdist.ChannelSnapshot {
		t.Fatalf("DefaultFetcher failed to accept valid snapshot latest.json: %+v (%v)", fetched, err)
	}

	if _, _, err = CreateTransaction(serviceRoot, inst, "dev", Plan{TargetVersion: "0.0.1-SNAPSHOT.2", TargetRelease: 0, Release: fetched}, 0, ""); err == nil {
		t.Fatal("CreateTransaction accepted dev source version")
	}
	if _, _, err = CreateTransaction(serviceRoot, inst, "0.0.1-SNAPSHOT.2", Plan{TargetVersion: "0.0.1-SNAPSHOT.1", TargetRelease: 0, Release: fetched}, 0, ""); err == nil {
		t.Fatal("CreateTransaction accepted snapshot downgrade")
	}
	if _, _, err = CreateTransaction(serviceRoot, inst, "0.0.1-SNAPSHOT.1", Plan{TargetVersion: "0.0.1-SNAPSHOT.2", TargetRelease: 0, RequiredRelease: 1, Release: fetched}, 0, ""); err == nil {
		t.Fatal("CreateTransaction accepted prerelease below positive required release")
	}

	dlSnap := func(_ context.Context, _ clientdist.ResolvedRelease, _, dstPath string) (int64, string, error) {
		if wErr := writeTestExecutable(dstPath, snapBytes); wErr != nil {
			return 0, "", wErr
		}
		sum := sha256.Sum256(snapBytes)
		return int64(len(snapBytes)), hex.EncodeToString(sum[:]), nil
	}
	verifyOK := func(_ context.Context, _, ver string, rel uint64) error {
		if ver != "0.0.1-SNAPSHOT.2" || rel != 0 {
			return errors.New("unexpected verify target")
		}
		return nil
	}
	tx, txDir, err := CreateTransaction(serviceRoot, inst, "0.0.1-SNAPSHOT.1", Plan{TargetVersion: "0.0.1-SNAPSHOT.2", TargetRelease: 0, Release: fetched}, 0, "")
	if err != nil {
		t.Fatalf("CreateTransaction for snapshot failed: %v", err)
	}
	if _, err = Stage(t.Context(), txDir, &tx, fetched, dlSnap, verifyOK); err != nil {
		t.Fatalf("Stage for snapshot failed: %v", err)
	}
	if err = VerifyStagedBeforeSwap(t.Context(), &tx, verifyOK); err != nil {
		t.Fatalf("VerifyStagedBeforeSwap for snapshot failed: %v", err)
	}
	if err = WriteHealthReceipt(serviceDir, tx.ID, "0.0.1-SNAPSHOT.2"); err != nil {
		t.Fatalf("WriteHealthReceipt for snapshot failed: %v", err)
	}
	if !VerifyHealthReceipt(txDir, tx.ID, "0.0.1-SNAPSHOT.2") {
		t.Fatal("VerifyHealthReceipt rejected valid snapshot receipt")
	}
	if err = DefaultVerifier(t.Context(), native, "dev", 0); err == nil {
		t.Fatal("DefaultVerifier accepted dev version")
	}
	if err = DefaultVerifier(t.Context(), native, "0.0.1-SNAPSHOT.2", 1); err == nil {
		t.Fatal("DefaultVerifier accepted mismatched release number for snapshot")
	}
}
