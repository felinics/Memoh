package cliapp

import (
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
