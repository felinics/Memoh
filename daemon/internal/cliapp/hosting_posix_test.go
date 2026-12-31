//go:build linux || darwin

package cliapp

import (
	"io"
	"os"
	"testing"

	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
)

func TestRegisteredNoArgDaemonRunAndCanonicalStateDir(t *testing.T) {
	f := newLinuxHostingFixture(t)
	r := registration{
		Server:    "https://api.example",
		Connector: "https://connector.example",
		Workspace: testWorkspace,
		Workdir:   f.project,
	}
	if err := f.local.write(r); err != nil {
		t.Fatal(err)
	}
	secret := machineCredential(t)
	target, err := vault.NewTarget(r.Connector, r.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err = target.Store(t.Context(), secret); err != nil {
		t.Fatal(err)
	}
	wantStateDir, err := service.CanonicalStateDir(r.Workspace)
	if err != nil {
		t.Fatal(err)
	}

	// No-arg savedConfigForLauncher derives everything from saved registration + vault.
	cfg, err := savedConfigForLauncher(t.Context(), f.launcher, nil, io.Discard)
	if err != nil {
		t.Fatalf("no-arg savedConfigForLauncher failed: %v", err)
	}
	if cfg.server != r.Connector || cfg.workspaceID != r.Workspace || cfg.workdir != r.Workdir ||
		cfg.fileRoot != r.Workdir || cfg.stateDir != wantStateDir || cfg.token != secret {
		t.Fatalf("no-arg config mismatch: %+v want stateDir=%q", cfg, wantStateDir)
	}

	// Explicit flags with omitted --state-dir also resolve to CanonicalStateDir(workspace).
	explicitCfg, err := savedConfigForLauncher(t.Context(), f.launcher, []string{
		"--server", r.Connector,
		"--workspace", r.Workspace,
		"--workdir", r.Workdir,
		"--file-root", r.Workdir,
	}, io.Discard)
	if err != nil {
		t.Fatalf("explicit savedConfigForLauncher without --state-dir failed: %v", err)
	}
	if explicitCfg.stateDir != wantStateDir {
		t.Fatalf("explicit omitted state-dir = %q, want %q", explicitCfg.stateDir, wantStateDir)
	}

	// Pipe failure NEVER falls back to saved credentials.
	pipeCfg, fromPipe, pipeErr := startupConfig(f.launcher, nil, credentialPipe(t, "not-a-valid-token\n"), io.Discard, os.LookupEnv)
	if pipeErr == nil || !fromPipe || pipeCfg.token != "" {
		t.Fatalf("pipe failure fell back or succeeded: fromPipe=%t tokenEmpty=%t err=%v", fromPipe, pipeCfg.token == "", pipeErr)
	}

	// Legacy no_files: true registration is rejected for no-arg reuse.
	legacyJSON := []byte(`{"server":"https://api.example","connector":"https://connector.example","workspace_id":"` + testWorkspace + `","workdir":` + jsonQuote(t, f.project) + `,"no_files":true}`)
	if err = store.WriteAtomicPrivate(f.local.root, registrationFile, legacyJSON); err != nil {
		t.Fatal(err)
	}
	if badCfg, badErr := savedConfigForLauncher(t.Context(), f.launcher, nil, io.Discard); badErr == nil || badCfg.token != "" {
		t.Fatalf("legacy no_files registration accepted for no-arg daemon run: err=%v", badErr)
	}
}
