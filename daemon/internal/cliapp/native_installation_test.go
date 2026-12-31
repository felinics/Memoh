package cliapp

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
)

func TestOpenDaemonUpdaterVersionAndChannelPolicy(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", base)
	t.Setenv("HOME", base)
	t.Setenv("AppData", base)

	serviceDir, err := defaultServiceDir()
	if err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(base, "bin")
	for _, d := range []string{serviceDir, binDir} {
		if err = os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	platform, binName, ok := selfupdate.PlatformID(runtime.GOOS, runtime.GOARCH)
	if !ok {
		t.Fatalf("unsupported platform %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	native := filepath.Join(binDir, binName)
	binRoot, err := os.OpenRoot(binDir)
	if err != nil {
		t.Fatal(err)
	}
	binFile, err := binRoot.OpenFile(binName, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		_ = binRoot.Close()
		t.Fatal(err)
	}
	if _, err = binFile.WriteString("bin"); err == nil {
		err = binFile.Chmod(0o700)
	}
	if closeErr := binFile.Close(); err == nil {
		err = closeErr
	}
	if closeErr := binRoot.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })

	prevBuild := clientversion.Build
	t.Cleanup(func() { clientversion.Build = prevBuild })

	saveInst := func(channel string, autoUpdate bool) {
		t.Helper()
		inst := selfupdate.Installation{
			Schema:     1,
			Source:     selfupdate.SourceOSSHTTPS,
			BaseURL:    "https://cdn.example.com/cli",
			Channel:    channel,
			Platform:   platform,
			Native:     native,
			AutoUpdate: autoUpdate,
		}
		if saveErr := selfupdate.Save(root, inst); saveErr != nil {
			t.Fatal(saveErr)
		}
	}

	saveInst(clientdist.ChannelSnapshot, true)
	clientversion.Build = "0.0.1-SNAPSHOT.1"
	if u := openDaemonUpdater(native, true, nil); u != nil {
		u.close()
		t.Fatal("openDaemonUpdater must return nil for pipe launch")
	}
	if u := openDaemonUpdater("", false, nil); u != nil {
		u.close()
		t.Fatal("openDaemonUpdater must return nil for empty native path")
	}
	for _, bad := range []string{"dev", "0.0.0"} {
		clientversion.Build = bad
		if u := openDaemonUpdater(native, false, nil); u != nil {
			u.close()
			t.Fatalf("openDaemonUpdater must return nil for invalid build %q", bad)
		}
	}

	clientversion.Build = "0.0.1-SNAPSHOT.1"
	for _, ch := range []string{clientdist.ChannelSnapshot, clientdist.ChannelStable} {
		saveInst(ch, true)
		u := openDaemonUpdater(native, false, nil)
		if u == nil || !u.enabled {
			if u != nil {
				u.close()
			}
			t.Fatalf("expected enabled updater for valid snapshot with historical channel %q", ch)
		}
		u.close()
	}

	disabled := openDaemonUpdater(native, false, func(k string) (string, bool) {
		return "1", k == selfupdate.NoAutoUpdateEnv
	})
	if disabled == nil || disabled.enabled {
		if disabled != nil {
			disabled.close()
		}
		t.Fatal("expected disabled updater when MEMOH_NO_AUTO_UPDATE=1")
	}
	disabled.close()

	saveInst(clientdist.ChannelSnapshot, false)
	optOut := openDaemonUpdater(native, false, nil)
	if optOut == nil || optOut.enabled {
		if optOut != nil {
			optOut.close()
		}
		t.Fatal("expected disabled updater when persisted auto_update=false")
	}
	optOut.close()
}

func TestUpdaterMetadataAndMissingCredentialHealthReceipt(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", base)
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("HOME", base)
	t.Setenv("AppData", base)

	serviceDir, err := defaultServiceDir()
	if err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(base, "bin")
	for _, d := range []string{serviceDir, binDir} {
		if err = os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	platform, binName, ok := selfupdate.PlatformID(runtime.GOOS, runtime.GOARCH)
	if !ok {
		t.Fatalf("unsupported platform %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	native := filepath.Join(binDir, binName)
	if err = os.WriteFile(native, []byte("bin"), 0o700); err != nil { //nolint:gosec // G306: owner-only fixture binary in temp dir.
		t.Fatal(err)
	}
	root, err := os.OpenRoot(serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })

	prevBuild := clientversion.Build
	clientversion.Build = "0.0.1-SNAPSHOT.2"
	t.Cleanup(func() { clientversion.Build = prevBuild })

	var credFile string
	var origCred []byte
	var origMode os.FileMode
	secret := machineCredential(t)
	if usesCredentialFile() {
		target, targetErr := vault.NewTarget("https://connector.example", testWorkspace)
		if targetErr != nil {
			t.Fatal(targetErr)
		}
		if storeErr := target.Store(t.Context(), secret); storeErr != nil {
			t.Fatal(storeErr)
		}
		credDir, dirErr := vault.FileDirectory()
		if dirErr != nil {
			t.Fatal(dirErr)
		}
		entries, readErr := os.ReadDir(credDir)
		if readErr != nil || len(entries) != 1 {
			t.Fatalf("expected 1 credential file in %q, got %v %v", credDir, entries, readErr)
		}
		credFile = filepath.Join(credDir, entries[0].Name())
		origCred, err = os.ReadFile(credFile)
		if err != nil {
			t.Fatal(err)
		}
		info, statErr := os.Stat(credFile)
		if statErr != nil {
			t.Fatal(statErr)
		}
		origMode = info.Mode().Perm()
	}

	inst := selfupdate.Installation{
		Schema:     1,
		Source:     selfupdate.SourceOSSHTTPS,
		BaseURL:    "https://cdn.example.com/cli",
		Channel:    clientdist.ChannelSnapshot,
		Platform:   platform,
		Native:     native,
		AutoUpdate: true,
	}
	if err = selfupdate.Save(root, inst); err != nil {
		t.Fatal(err)
	}
	u := openDaemonUpdater(native, false, nil)
	if u == nil {
		t.Fatal("expected openDaemonUpdater to succeed")
	}
	u.close()

	for _, name := range []string{selfupdate.InstallationFile, selfupdate.StateFile} {
		data, readErr := root.ReadFile(name)
		if errors.Is(readErr, os.ErrNotExist) {
			continue
		}
		if readErr != nil {
			t.Fatal(readErr)
		}
		text := string(data)
		if strings.Contains(text, secret) || strings.Contains(text, "mc_wk_") || strings.Contains(text, "mc_enr_") {
			t.Fatalf("%s unexpectedly contained credential material", name)
		}
	}
	if credFile != "" {
		after, readErr := os.ReadFile(credFile)
		if readErr != nil || string(after) != string(origCred) {
			t.Fatalf("credential file mutated by updater metadata or init: err=%v", readErr)
		}
		info, statErr := os.Stat(credFile)
		if statErr != nil || info.Mode().Perm() != origMode {
			t.Fatalf("credential file mode changed: got=%o want=%o err=%v", info.Mode().Perm(), origMode, statErr)
		}
	}

	txID := selfupdate.NewTransactionID()
	txDir := selfupdate.TxDir(serviceDir, txID)
	if err = os.MkdirAll(txDir, 0o700); err != nil {
		t.Fatal(err)
	}
	version := clientversion.SemVer()
	tx := selfupdate.Transaction{
		Schema:        1,
		ID:            txID,
		Phase:         selfupdate.PhaseRestarting,
		TargetVersion: version,
	}
	if err = selfupdate.SaveTransaction(txDir, tx); err != nil {
		t.Fatal(err)
	}
	if got := selfupdate.FindPendingRestartTransaction(serviceDir, version); got != txID {
		t.Fatalf("FindPendingRestartTransaction = %q, want %q", got, txID)
	}

	const missingWorkspace = "wks_01j9bjq7rkf0tbgt3a5c7w2nce"
	if _, loadErr := loadSavedCredential(t.Context(), "https://connector.example", missingWorkspace, base); loadErr == nil {
		t.Fatal("expected loadSavedCredential with missing credential to fail")
	}
	nonPipe, err := os.CreateTemp(base, "stdin")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nonPipe.Close() })
	cfg, fromPipe, startErr := startupConfig(native, []string{
		"--server", "https://connector.example",
		"--workspace", missingWorkspace,
		"--state-dir", filepath.Join(base, "daemon-state"),
	}, nonPipe, io.Discard, os.LookupEnv)
	if startErr == nil || fromPipe || cfg.token != "" {
		t.Fatalf("expected startupConfig with missing credential to fail: fromPipe=%t err=%v", fromPipe, startErr)
	}
	if selfupdate.VerifyHealthReceipt(txDir, txID, version) {
		t.Fatal("missing-credential startup produced a valid health receipt")
	}
	if _, statErr := os.Lstat(filepath.Join(txDir, selfupdate.HealthReceiptFile)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected no health receipt file after failed startup, got: %v", statErr)
	}
}
