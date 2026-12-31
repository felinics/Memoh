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
	local, project := testInstallation(t)
	t.Setenv("XDG_STATE_HOME", project)
	if _, err := local.prepare(registration{Connector: server, Workdir: project}); err == nil || !strings.Contains(err.Error(), "credential directory") {
		t.Fatal("expected a safe refusal before redeeming the enrollment code")
	}
	if err := os.MkdirAll(filepath.Join(project, "memoh"), 0o700); err != nil {
		t.Fatal(err)
	}
	target, err := vault.NewTarget(server, testWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	token := machineCredential(t)
	if err = target.Store(t.Context(), token); err != nil {
		t.Fatal(err)
	}
	args := []string{"--server", server, "--workspace", testWorkspace, "--state-dir", t.TempDir(), "--file-root", project}
	cfg, err := savedConfig(t.Context(), args, io.Discard)
	if clikit.ExitCode(err) != clikit.ExitConfig || cfg.token != "" {
		t.Fatal("accepted a file root containing the saved credential")
	}
	args[len(args)-1] = t.TempDir()
	if cfg, err = savedConfig(t.Context(), args, io.Discard); err != nil || cfg.token != token {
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

	target, err := vault.NewTarget(server, testWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	token := machineCredential(t)
	if err = target.Store(t.Context(), token); err != nil {
		t.Fatal(err)
	}

	stateDir := filepath.Join(serviceDir, testWorkspace)
	args := []string{"--server", server, "--workspace", testWorkspace, "--state-dir", stateDir, "--workdir", home, "--file-root", home}
	cfg, err := savedConfig(t.Context(), args, io.Discard)
	if err != nil || cfg.token != token {
		t.Fatalf("savedConfig rejected home workdir/file-root: err=%v tokenMatch=%t", err, cfg.token == token)
	}

	credSub := filepath.Join(credDir, "nested")
	if err = os.MkdirAll(credSub, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, badRoot := range []string{credDir, credSub} {
		args[len(args)-1] = badRoot
		rejected, rejErr := savedConfig(t.Context(), args, io.Discard)
		if clikit.ExitCode(rejErr) != clikit.ExitConfig || rejected.token != "" || strings.Contains(rejErr.Error(), token) {
			t.Fatalf("savedConfig accepted credential file root %q: err=%v", badRoot, rejErr)
		}
	}
}
