//go:build darwin

package cliapp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
)

func openDarwinHomeFixture(t *testing.T) (*installation, string, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	binDir := filepath.Join(home, ".local", "bin")
	serviceDir := filepath.Join(home, "Library", "Application Support", appName, "service")
	for _, dir := range []string{home, binDir} {
		if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
			t.Fatal(mkErr)
		}
	}
	t.Setenv("HOME", home)
	local, err := openInstallation(filepath.Join(binDir, "memoh"+exeSuffix), serviceDir)
	if err != nil {
		t.Fatal(err)
	}
	local.confirm = func(context.Context, replacementSummary) error { return nonInteractiveConfirmationError() }
	local.inspectService = func(context.Context, string) (service.Snapshot, error) {
		return service.Snapshot{State: service.SnapshotAbsent}, nil
	}
	t.Cleanup(local.close)
	return local, home, serviceDir
}

func TestDarwinAllowsHomeWithExcludedCredentials(t *testing.T) {
	const server = "https://connector.example"
	const otherWorkspace = "wks_01j9bjq7rkf0tbgt3a5c7w2nce"
	local, home, serviceDir := openDarwinHomeFixture(t)

	credDir, err := vault.FileDirectory()
	wantCredDir := filepath.Join(home, "Library", "Application Support", "memoh", "credentials")
	if err != nil || credDir != wantCredDir {
		t.Fatalf("vault.FileDirectory() = (%q, %v), want %q", credDir, err, wantCredDir)
	}
	if _, statErr := os.Lstat(credDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected credential directory absent before prepare: %v", statErr)
	}

	cmd, err := local.prepare(registration{Connector: server, Workdir: home})
	if err != nil {
		t.Fatalf("prepare rejected home directory with nested future credential dir: %v", err)
	}
	if _, _, root := cmd.Pairing(); root != home {
		t.Fatalf("prepare paired root %q, want %q", root, home)
	}

	ctx := t.Context()
	if err = local.write(registration{Server: server, Connector: server, Workspace: testWorkspace, Workdir: home}); err != nil {
		t.Fatalf("local.write() = %v", err)
	}

	stateDir := filepath.Join(serviceDir, testWorkspace)
	args := []string{"--server", server, "--workspace", testWorkspace, "--state-dir", stateDir, "--workdir", home, "--file-root", home}
	cfg, err := savedConfig(ctx, args, io.Discard)
	if err != nil || cfg.workspaceID != testWorkspace {
		t.Fatalf("savedConfig rejected home workdir/file-root: err=%v cfg=%+v", err, cfg)
	}

	altState, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	altArgs := []string{"--server", server, "--workspace", testWorkspace, "--state-dir", altState, "--workdir", home, "--file-root", home}
	altCfg, err := savedConfig(ctx, altArgs, io.Discard)
	if err != nil || altCfg.workspaceID != testWorkspace {
		t.Fatalf("savedConfig failed with alternate state dir: err=%v cfg=%+v", err, altCfg)
	}

	credSub := filepath.Join(credDir, "nested")
	if err = os.MkdirAll(credSub, 0o700); err != nil {
		t.Fatal(err)
	}
	appSupport := filepath.Join(home, "Library", "Application Support")
	memohDir := filepath.Join(appSupport, "memoh")
	for _, badRoot := range []string{credDir, credSub, appSupport, memohDir} {
		badArgs := []string{"--server", server, "--workspace", otherWorkspace, "--state-dir", altState, "--file-root", badRoot}
		rejected, rejErr := savedConfig(ctx, badArgs, io.Discard)
		if clikit.ExitCode(rejErr) != clikit.ExitConfig || rejected.workspaceID != "" {
			t.Fatalf("savedConfig(%q) did not fail boundary check: err=%v cfg=%+v", badRoot, rejErr, rejected)
		}
	}
}

func TestDarwinSetupUnsafeStoreAndSingleRedemption(t *testing.T) {
	t.Run("session-only setup redeems once across repeated setup and lifecycle actions", func(t *testing.T) {
		local, home, _ := openDarwinHomeFixture(t)
		svc := &fakePairingServer{onRedeem: func(req *workspacev1.RedeemWorkspaceEnrollmentRequest) (*workspacev1.RedeemWorkspaceEnrollmentResponse, error) {
			return &workspacev1.RedeemWorkspaceEnrollmentResponse{
				WorkspaceId:   testWorkspace,
				WorkspaceName: "Darwin Home",
				TenantId:      "tnt_darwin_1",
				OwnerScope:    req.GetOwnerScope(),
				AttemptId:     req.GetAttemptId(),
			}, nil
		}}
		srv := enrollmentServer(t, svc, false)
		p := pairing{
			scope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
			server:    srv.URL,
			connector: "https://connector.example",
			name:      "Darwin Home",
			workdir:   home,
		}
		local.manage = func(service.Command, context.Context, string, io.Writer) error { return nil }
		var out bytes.Buffer
		rawCode := enrollmentToken(t)
		if err := local.setup(t.Context(), p, credentialPipe(t, rawCode+"\n"), &out, &out); err != nil {
			t.Fatalf("initial setup failed: %v", err)
		}
		if err := local.setup(t.Context(), p, nil, &out, &out); clikit.ExitCode(err) != clikit.ExitConfig {
			t.Fatalf("repeat setup without confirmation = %v, want config error", err)
		}
		local = reopenTestInstallation(t, local)
		for _, action := range []string{registerCommand, "start", "restart"} {
			if err := local.resume(t.Context(), action, "", &out); err != nil {
				t.Fatalf("resume(%s) failed: %v", action, err)
			}
		}
		if svc.calls.Load() != 1 {
			t.Fatalf("redemption count = %d, want 1", svc.calls.Load())
		}
		if combined := out.String(); strings.Contains(combined, rawCode) {
			t.Fatal("setup or resume output leaked a secret")
		}
	})

	t.Run("project under home writes no legacy static credential files", func(t *testing.T) {
		local, home, serviceDir := openDarwinHomeFixture(t)
		project := filepath.Join(home, "project")
		if err := os.MkdirAll(project, 0o700); err != nil {
			t.Fatal(err)
		}
		credDir, err := vault.FileDirectory()
		if err != nil {
			t.Fatal(err)
		}
		svc := &fakePairingServer{onRedeem: func(req *workspacev1.RedeemWorkspaceEnrollmentRequest) (*workspacev1.RedeemWorkspaceEnrollmentResponse, error) {
			return &workspacev1.RedeemWorkspaceEnrollmentResponse{
				WorkspaceId:   testWorkspace,
				WorkspaceName: "Project Mac",
				TenantId:      "tnt_darwin_1",
				OwnerScope:    req.GetOwnerScope(),
				AttemptId:     req.GetAttemptId(),
			}, nil
		}}
		srv := enrollmentServer(t, svc, false)
		p := pairing{
			scope:     workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER,
			server:    srv.URL,
			connector: "https://connector.example",
			name:      "Project Mac",
			workdir:   project,
		}
		local.manage = func(service.Command, context.Context, string, io.Writer) error { return nil }
		if setupErr := local.setup(t.Context(), p, credentialPipe(t, enrollmentToken(t)+"\n"), io.Discard, io.Discard); setupErr != nil {
			t.Fatalf("project setup failed: %v", setupErr)
		}
		rawReg, rawErr := local.root.ReadFile(registrationFile)
		if rawErr != nil || bytes.Contains(rawReg, []byte("no_files")) {
			t.Fatalf("unexpected registration file content: err=%v body=%q", rawErr, rawReg)
		}
		if _, statErr := os.Lstat(credDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("session-only setup must not create legacy credential directory %q: %v", credDir, statErr)
		}
		for _, dir := range []string{project, serviceDir} {
			if _, statErr := os.Lstat(filepath.Join(dir, "credentials")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("unexpected credentials directory under %q: %v", dir, statErr)
			}
		}
	})
}
