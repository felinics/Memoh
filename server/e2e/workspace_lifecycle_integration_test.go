//go:build linux || darwin

package e2e_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	iam "github.com/felinics/memoh/v2/server/domains/iam/public"
	ws "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

func TestWorkspaceLifecycleThroughPublicListener(t *testing.T) {
	f := newMemohdFixture(t)
	id, err := ws.ParseWorkspaceID(f.workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	tenant, err := iam.ParseTenantID(f.tenant)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(authctxtest.WithCustomer(t.Context(), f.actorID, tenant.UUID(), ws.DefaultOwnerPermissions()...), 45*time.Second)
	defer cancel()
	root := t.TempDir()
	api := f.app.Assembly.Workspace.API()
	offline, err := api.Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	old := offline.Command("touch", "unexpected")
	daemon := f.startAt(t, f.app.Public.URL, "--file-root", root, "--workdir", root)
	final := f.runToEnd(t, daemon, "sh", "-c", "exit 7")
	pid, ref := f.startLoop(t, daemon)
	during := f.create(t, daemon, "sh", "-c", "while [ ! -f finish ]; do sleep 0.05; done; exit 13")
	handle, err := api.Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	retained, err := handle.Attach(ctx, ws.ProcessRef(ref), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer retained.Detach()
	files := handle.Files()
	if err = files.WriteFile(ctx, "kept", []byte("safe"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = f.owner.RenameWorkspace(f.asOwner(), &pb.RenameWorkspaceRequest{WorkspaceId: f.workspaceID, Name: " \t "})
	harness.AssertCode(t, err, connect.CodeInvalidArgument, ws.CodeInvalidInput)
	rename, err := f.owner.RenameWorkspace(f.asOwner(), &pb.RenameWorkspaceRequest{WorkspaceId: f.workspaceID, Name: "  renamed  "})
	if item := harness.Must(t, rename, err).GetWorkspace(); item.GetName() != "renamed" || item.GetId() != f.workspaceID || item.GetEnvironment().GetAvailability() != pb.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_ONLINE {
		t.Fatal("rename changed the binding", item)
	}
	if data, e := files.ReadFile(ctx, "kept"); e != nil || string(data) != "safe" {
		t.Fatal(e)
	}
	if err = syscall.Kill(pid, 0); err != nil {
		t.Fatal("rename interrupted execution", err)
	}
	for range 2 {
		resp, e := f.owner.DisableWorkspace(f.asOwner(), &pb.DisableWorkspaceRequest{WorkspaceId: f.workspaceID})
		if item := harness.Must(t, resp, e).GetWorkspace(); item.GetLifecycle() != pb.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_DISABLED || item.GetEnvironment().GetProcess() || item.GetEnvironment().GetFiles() {
			t.Fatal("disabled resource advertised capabilities", item)
		}
	}
	if err = os.WriteFile(filepath.Join(root, "finish"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the paused machine to report a completed process", func() bool {
		var ok bool
		e := f.pg.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ws_terminals WHERE process_ref=$1 AND exit_code=13 AND access_revoked_at IS NULL)`, during.GetRef()).Scan(&ok)
		if e != nil {
			t.Fatal(e)
		}
		return ok
	})
	_ = apperrtest.RequireCode(t, retained.Kill(ctx), ws.CodeWorkspaceDisabled)
	if e := syscall.Kill(pid, 0); e != nil {
		t.Fatal("pause interrupted execution", e)
	}
	_, err = api.Open(ctx, id)
	_ = apperrtest.RequireCode(t, err, ws.CodeWorkspaceDisabled)
	_, err = files.ReadFile(ctx, "kept")
	_ = apperrtest.RequireCode(t, err, ws.CodeWorkspaceDisabled)
	issue := &pb.IssueWorkspaceCredentialRequest{WorkspaceId: f.workspaceID}
	_, err = f.owner.IssueWorkspaceCredential(f.asOwner(), issue)
	harness.AssertCode(t, err, connect.CodeFailedPrecondition, ws.CodeWorkspaceDisabled)
	_, err = f.processes.SpawnProcess(f.asOwner(), &pb.SpawnProcessRequest{WorkspaceId: f.workspaceID, Argv: []string{"true"}})
	harness.AssertCode(t, err, connect.CodeFailedPrecondition, ws.CodeWorkspaceDisabled)
	lookup := func(ref string) (*pb.GetProcessResponse, error) {
		return f.processes.GetProcess(f.asOwner(), &pb.GetProcessRequest{WorkspaceId: f.workspaceID, ProcessRef: ref})
	}
	_, err = lookup(final.GetRef())
	harness.AssertCode(t, err, connect.CodeFailedPrecondition, ws.CodeWorkspaceDisabled)
	for range 2 {
		resp, e := f.owner.EnableWorkspace(f.asOwner(), &pb.EnableWorkspaceRequest{WorkspaceId: f.workspaceID})
		if item := harness.Must(t, resp, e).GetWorkspace(); item.GetLifecycle() != pb.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_REGISTERED || item.GetName() != "renamed" || item.GetEnvironment().GetAvailability() != pb.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_ONLINE {
			t.Fatal("enable lost the still-connected machine", item)
		}
	}
	if e := retained.Kill(ctx); !errors.Is(e, ws.ErrWorkspaceRestarted) {
		t.Fatal("old attachment survived a pause", e)
	}
	completed, err := lookup(during.GetRef())
	if harness.Must(t, completed, err).GetProcess().GetExitCode() != 13 {
		t.Fatal("lost result during pause")
	}
	prior, err := lookup(final.GetRef())
	if got := harness.Must(t, prior, err).GetProcess(); got.GetExitCode() != 7 || got.GetResult() != pb.ProcessResult_PROCESS_RESULT_EXIT {
		t.Fatal("lost original result", got)
	}
	unfinished, err := lookup(ref)
	if got := harness.Must(t, unfinished, err).GetProcess(); got.GetAccessRevokedAt() != nil || got.GetKillRequested() || got.Result != nil {
		t.Fatal("pause revoked the process", got)
	}
	if err = old.Run(ctx); !errors.Is(err, ws.ErrWorkspaceRestarted) {
		t.Fatal("offline handle survived a pause", err)
	}
	if _, err = files.ReadFile(ctx, "kept"); !errors.Is(err, ws.ErrWorkspaceRestarted) {
		t.Fatal("old file view survived", err)
	}
	current, err := api.Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if data, e := current.Files().ReadFile(ctx, "kept"); e != nil || string(data) != "safe" {
		t.Fatal("project was not preserved", e)
	}
	resumed, err := current.Attach(ctx, ws.ProcessRef(ref), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Detach()
	if err = resumed.Kill(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the resumed process to terminate", func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) })
	f.waitForProcess(t, ref)
	victim, _ := f.startLoop(t, daemon)
	disabled, err := f.owner.DisableWorkspace(f.asOwner(), &pb.DisableWorkspaceRequest{WorkspaceId: f.workspaceID})
	harness.Must(t, disabled, err)
	revoked, err := f.owner.RevokeWorkspaceCredential(f.asOwner(), &pb.RevokeWorkspaceCredentialRequest{CredentialId: f.credential.GetCredential().GetId()})
	harness.Must(t, revoked, err)
	if code := daemon.wait(t); code != memohdExitNoPerm {
		t.Fatal("explicit revocation retained daemon", code)
	}
	waitFor(t, "the revoked machine to terminate the child", func() bool { return errors.Is(syscall.Kill(victim, 0), syscall.ESRCH) })
	enabled, err := f.owner.EnableWorkspace(f.asOwner(), &pb.EnableWorkspaceRequest{WorkspaceId: f.workspaceID})
	if item := harness.Must(t, enabled, err).GetWorkspace(); item.GetEnvironment().GetAvailability() != pb.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_OFFLINE {
		t.Fatal("revoked route restored", item)
	}
	_, _, err = openWorkspaceLink(t, f.app, f.credential.GetToken(), f.workspaceID)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, ws.CodeCredentialRevoked)
	fresh, err := f.owner.IssueWorkspaceCredential(f.asOwner(), issue)
	f.credential = harness.Must(t, fresh, err)
	f.stateDir = t.TempDir()
	replacement := f.startAt(t, f.app.Public.URL, "--file-root", root, "--workdir", root)
	deletedPID, _ := f.startLoop(t, replacement)
	deleted, err := f.owner.DeleteWorkspace(f.asOwner(), &pb.DeleteWorkspaceRequest{WorkspaceId: f.workspaceID})
	harness.Must(t, deleted, err)
	if code := replacement.wait(t); code != memohdExitNoPerm {
		t.Fatal("deleted resource remained connected", code)
	}
	waitFor(t, "deletion to stop the child", func() bool { return errors.Is(syscall.Kill(deletedPID, 0), syscall.ESRCH) })
	_, err = current.Files().ReadFile(ctx, "kept")
	_ = apperrtest.RequireCode(t, err, ws.CodeNotFound)
	_, err = lookup(final.GetRef())
	harness.AssertCode(t, err, connect.CodeNotFound, ws.CodeNotFound)
	_, err = f.owner.GetWorkspace(f.asOwner(), &pb.GetWorkspaceRequest{WorkspaceId: f.workspaceID})
	harness.AssertCode(t, err, connect.CodeNotFound, ws.CodeNotFound)
	_, err = f.owner.EnableWorkspace(f.asOwner(), &pb.EnableWorkspaceRequest{WorkspaceId: f.workspaceID})
	harness.AssertCode(t, err, connect.CodeNotFound, ws.CodeNotFound)
	page, err := f.owner.ListWorkspaces(f.asOwner(), &pb.ListWorkspacesRequest{})
	if len(harness.Must(t, page, err).GetItems()) != 0 {
		t.Fatal("deleted registration remained visible")
	}
	if data, e := os.ReadFile(filepath.Join(root, "kept")); e != nil || string(data) != "safe" || f.processCount(t) != 5 {
		t.Fatal("unexpected project or execution change", e)
	}
}
