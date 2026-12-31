package cliapp

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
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
	if u := openDaemonUpdater(native, updatePolicyManual, nil); u != nil {
		u.close()
		t.Fatal("openDaemonUpdater must return nil for manual update policy")
	}
	if u := openDaemonUpdater("", updatePolicyAuto, nil); u != nil {
		u.close()
		t.Fatal("openDaemonUpdater must return nil for empty native path")
	}
	for _, bad := range []string{"dev", "0.0.0"} {
		clientversion.Build = bad
		if u := openDaemonUpdater(native, updatePolicyAuto, nil); u != nil {
			u.close()
			t.Fatalf("openDaemonUpdater must return nil for invalid build %q", bad)
		}
	}

	clientversion.Build = "0.0.1-SNAPSHOT.1"
	for _, ch := range []string{clientdist.ChannelSnapshot, clientdist.ChannelStable} {
		saveInst(ch, true)
		u := openDaemonUpdater(native, updatePolicyAuto, nil)
		if u == nil || !u.enabled {
			if u != nil {
				u.close()
			}
			t.Fatalf("expected enabled updater for valid snapshot with historical channel %q", ch)
		}
		u.close()
	}

	disabled := openDaemonUpdater(native, updatePolicyAuto, func(k string) (string, bool) {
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
	optOut := openDaemonUpdater(native, updatePolicyAuto, nil)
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
	u := openDaemonUpdater(native, updatePolicyAuto, nil)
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
	project := filepath.Join(base, "project")
	if err = os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	missingReg := []byte(`{"server":"https://api.example","connector":"https://connector.example","workspace_id":"` + missingWorkspace + `","workdir":` + jsonQuote(t, project) + `}`)
	if err = store.WriteAtomicPrivate(root, registrationFile, missingReg); err != nil {
		t.Fatal(err)
	}
	if _, loadErr := loadSavedCredential(t.Context(), "https://connector.example", missingWorkspace, project); loadErr == nil {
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
		"--workdir", project,
		"--file-root", project,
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

func TestStartupHealthReceiptRequiresReadyFileRootAndRejectsLegacyNoFiles(t *testing.T) {
	base := connectTestRoot(t)
	home := filepath.Join(base, "home")
	project := filepath.Join(base, "project")
	binDir := filepath.Join(base, "bin")
	for _, dir := range []string{home, project, binDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	setTestHome(t, home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	t.Setenv("AppData", filepath.Join(home, "AppData"))

	serviceDir, err := defaultServiceDir()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(serviceDir, 0o700); err != nil {
		t.Fatal(err)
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
	clientversion.Build = "0.0.1-SNAPSHOT.3"
	t.Cleanup(func() { clientversion.Build = prevBuild })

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
	u := openDaemonUpdater(native, updatePolicyAuto, nil)
	if u == nil {
		t.Fatal("expected openDaemonUpdater to succeed")
	}
	t.Cleanup(u.close)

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

	assertNoReceipt := func(t *testing.T) {
		t.Helper()
		if selfupdate.VerifyHealthReceipt(txDir, txID, version) {
			t.Fatal("unexpected valid health receipt after failed startup")
		}
		if _, statErr := os.Lstat(filepath.Join(txDir, selfupdate.HealthReceiptFile)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected no health receipt file, got: %v", statErr)
		}
	}

	var authRequests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		authRequests.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)

	stateDir := filepath.Join(serviceDir, testWorkspace)
	for name, badRoot := range map[string]string{
		"empty file root":     "",
		"missing file root":   filepath.Join(base, "missing-root"),
		"state dir as root":   stateDir,
		"service dir as root": serviceDir,
	} {
		t.Run(name, func(t *testing.T) {
			cfg := config{
				server:      srv.URL,
				workspaceID: testWorkspace,
				token:       machineCredential(t),
				fileRoot:    badRoot,
				workdir:     badRoot,
				stateDir:    stateDir,
			}
			serveErr := serve(t.Context(), native, cfg, slog.New(slog.DiscardHandler), u, os.LookupEnv)
			if serveErr == nil {
				t.Fatalf("serve with %s succeeded, want error", name)
			}
			if authRequests.Load() != 0 {
				t.Fatalf("serve with %s contacted upstream before opening file root", name)
			}
			assertNoReceipt(t)
		})
	}

	legacyJSON := []byte(`{"server":"https://api.example","connector":"https://connector.example","workspace_id":"` + testWorkspace + `","workdir":` + jsonQuote(t, project) + `,"no_files":true}`)
	if err = store.WriteAtomicPrivate(root, registrationFile, legacyJSON); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--server", "https://connector.example", "--workspace", testWorkspace, "--workdir", project, "--file-root", project, "--state-dir", stateDir},
		{"--server", "https://connector.example", "--workspace", testWorkspace, "--workdir", project, "--state-dir", stateDir},
	} {
		cfg, cfgErr := savedConfig(t.Context(), args, io.Discard)
		if clikit.ExitCode(cfgErr) != clikit.ExitConfig || cfg.token != "" {
			t.Fatalf("savedConfig on legacy no_files(%v) = (tokenEmpty=%t err=%v), want config error", args, cfg.token == "", cfgErr)
		}
		assertNoReceipt(t)
	}

	validCfg := config{
		server:      srv.URL,
		workspaceID: testWorkspace,
		token:       machineCredential(t),
		fileRoot:    project,
		workdir:     project,
		stateDir:    stateDir,
	}
	serveErr := serve(t.Context(), native, validCfg, slog.New(slog.DiscardHandler), u, os.LookupEnv)
	if !errors.Is(serveErr, upstream.ErrUnauthorized) {
		t.Fatalf("serve with valid file root = %v, want ErrUnauthorized from test server", serveErr)
	}
	if !selfupdate.VerifyHealthReceipt(txDir, txID, version) {
		t.Fatal("expected valid health receipt once file root opened, even before online authentication succeeds")
	}
}
