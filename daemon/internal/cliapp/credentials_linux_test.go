package cliapp

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
)

func TestLinuxRejectsExposedPairingBeforeExchangeAndOnRestart(t *testing.T) {
	const server = "https://connector.example"
	base := connectTestRoot(t)
	project := filepath.Join(base, "project")
	separate := filepath.Join(base, "separate")
	bin := filepath.Join(base, "install", "bin")
	configHome := filepath.Join(base, "config")
	serviceDir := filepath.Join(configHome, appName, "service")
	for _, dir := range []string{project, separate, bin} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("XDG_CONFIG_HOME", configHome)
	local, err := openInstallation(filepath.Join(bin, "memoh"+exeSuffix), serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(local.close)

	t.Setenv("XDG_STATE_HOME", project)
	if _, prepErr := local.prepare(registration{Connector: server, Workdir: project}); prepErr == nil || !strings.Contains(prepErr.Error(), "credential directory") {
		t.Fatal("expected a safe refusal before redeeming the enrollment code")
	}
	if err = os.MkdirAll(filepath.Join(project, "memoh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = local.write(registration{Server: server, Connector: server, Workspace: testWorkspace, Workdir: separate}); err != nil {
		t.Fatal(err)
	}
	args := []string{"--server", server, "--workspace", testWorkspace, "--state-dir", t.TempDir(), "--file-root", project}
	cfg, err := savedConfig(t.Context(), args, io.Discard)
	if clikit.ExitCode(err) != clikit.ExitConfig || cfg.workspaceID != "" {
		t.Fatal("accepted a file root containing the saved credential")
	}
	if omittedCfg, omitErr := savedConfig(t.Context(), args[:len(args)-2], io.Discard); clikit.ExitCode(omitErr) != clikit.ExitConfig || omittedCfg.workspaceID != "" {
		t.Fatal("accepted savedConfig without --file-root")
	}
	args[len(args)-1] = separate
	if cfg, err = savedConfig(t.Context(), args, io.Discard); err != nil || cfg.workspaceID != testWorkspace {
		t.Fatal("could not resume with a separate project", err)
	}
}

func TestLinuxAllowsHomeWithExcludedCredentials(t *testing.T) {
	const server = "https://connector.example"
	base := connectTestRoot(t)
	home := filepath.Join(base, "home")
	bin := filepath.Join(home, ".local", "bin")
	serviceDir := filepath.Join(home, ".config", "memohd", "service")
	xdgState := filepath.Join(home, ".local", "state")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_STATE_HOME", xdgState)

	local, err := openInstallation(filepath.Join(bin, "memoh"+exeSuffix), serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(local.close)

	credDir, err := vault.FileDirectory()
	if err != nil || credDir != filepath.Join(xdgState, "memoh", "credentials") {
		t.Fatalf("unexpected credential directory %q: %v", credDir, err)
	}
	if _, statErr := os.Lstat(credDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected credential directory to be absent before prepare: %v", statErr)
	}
	cmd, err := local.prepare(registration{Connector: server, Workdir: home})
	if err != nil {
		t.Fatalf("prepare rejected home directory with nested future credential dir: %v", err)
	}
	if _, _, root := cmd.Pairing(); root != home {
		t.Fatalf("prepare paired root %q, want %q", root, home)
	}

	if err = local.write(registration{Server: server, Connector: server, Workspace: testWorkspace, Workdir: home}); err != nil {
		t.Fatal(err)
	}

	stateDir := filepath.Join(serviceDir, testWorkspace)
	args := []string{"--server", server, "--workspace", testWorkspace, "--state-dir", stateDir, "--workdir", home, "--file-root", home}
	cfg, err := savedConfig(t.Context(), args, io.Discard)
	if err != nil || cfg.workspaceID != testWorkspace {
		t.Fatalf("savedConfig rejected home workdir/file-root: err=%v cfg=%+v", err, cfg)
	}

	credSub := filepath.Join(credDir, "nested")
	if err = os.MkdirAll(credSub, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, badRoot := range []string{credDir, credSub} {
		args[len(args)-1] = badRoot
		rejected, rejErr := savedConfig(t.Context(), args, io.Discard)
		if clikit.ExitCode(rejErr) != clikit.ExitConfig || rejected.workspaceID != "" {
			t.Fatalf("savedConfig accepted credential file root %q: err=%v", badRoot, rejErr)
		}
	}
}
