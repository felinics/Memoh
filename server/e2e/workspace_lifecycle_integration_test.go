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
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	ws "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/e2e/harness/workspacedevice"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

func TestWorkspaceLifecycleThroughPublicListener(t *testing.T) {
	f := newMemohdFixture(t)
	tenant, id := f.workspaceIDs(t)
	ctx, cancel := context.WithTimeout(authctxtest.WithCustomer(t.Context(), f.actorID, tenant.UUID(), ws.PermUse), 45*time.Second)
	defer cancel()
	root := t.TempDir()
	api := f.app.Assembly.Workspace.API()
	offline, err := api.Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	old := offline.Command("touch unexpected")
	daemon := f.startAt(t, f.app.Public.URL, "--file-root", root, "--workdir", root)
	final := f.runToEnd(t, daemon, "exit 7")
	pid, rawID := f.startLoop(t, daemon)
	executionID := requireExecutionID(t, rawID)
	during := f.create(t, daemon, `while [ ! -f finish ]; do sleep 0.05; done; : > exited; exit 13`)
	handle, err := api.Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	retained, err := handle.Attach(ctx, executionID, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer retained.Detach()
	files := handle.Files()
	if err = files.WriteFile(ctx, "kept", []byte("safe"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = f.workspaces.RenameWorkspace(f.asOwner(), &pb.RenameWorkspaceRequest{WorkspaceId: f.workspaceID, Name: " \t "})
	harness.AssertCode(t, err, connect.CodeInvalidArgument, ws.CodeInvalidInput)
	rename, err := f.workspaces.RenameWorkspace(f.asOwner(), &pb.RenameWorkspaceRequest{WorkspaceId: f.workspaceID, Name: "  renamed  "})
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
		resp, e := f.workspaces.DisableWorkspace(f.asOwner(), &pb.DisableWorkspaceRequest{WorkspaceId: f.workspaceID})
		item := harness.Must(t, resp, e).GetWorkspace()
		env := item.GetEnvironment()
		if item.GetLifecycle() != pb.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_DISABLED || env.GetProcess() || env.GetFiles() || env.GetPty() || env.GetProcessInspection() || env.GetOutputHistory() || env.GetPtyViewers() {
			t.Fatal("disabled resource advertised capabilities", item)
		}
	}
	if err = os.WriteFile(filepath.Join(root, "finish"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the paused machine script to finish", func() bool {
		_, statErr := os.Stat(filepath.Join(root, "exited"))
		return statErr == nil
	})
	_ = apperrtest.RequireCode(t, retained.Kill(ctx), ws.CodeWorkspaceDisabled)
	if e := syscall.Kill(pid, 0); e != nil {
		t.Fatal("pause interrupted execution", e)
	}
	_, err = api.Open(ctx, id)
	_ = apperrtest.RequireCode(t, err, ws.CodeWorkspaceDisabled)
	_, err = files.ReadFile(ctx, "kept")
	_ = apperrtest.RequireCode(t, err, ws.CodeWorkspaceDisabled)
	bindings := workspacev1connect.NewWorkspaceNativeBindingServiceClient(rpckit.NewClient(f.browser.Client, f.app.Public.URL))
	paused, err := bindings.GetWorkspaceNativeBinding(f.asOwner(), &pb.GetWorkspaceNativeBindingRequest{WorkspaceId: f.workspaceID})
	if harness.Must(t, paused, err).GetBound() || paused.GetAccessRevision() != 1 {
		t.Fatal("disabled registration advertised an active binding")
	}
	_, err = f.processes.SpawnProcess(f.asOwner(), &pb.SpawnProcessRequest{WorkspaceId: f.workspaceID, Script: "true"})
	harness.AssertCode(t, err, connect.CodeFailedPrecondition, ws.CodeWorkspaceDisabled)
	lookup := &pb.GetProcessRequest{WorkspaceId: f.workspaceID, ExecutionId: final.GetExecutionId()}
	_, err = f.processes.GetProcess(f.asOwner(), lookup)
	harness.AssertCode(t, err, connect.CodeFailedPrecondition, ws.CodeWorkspaceDisabled)
	for range 2 {
		resp, e := f.workspaces.EnableWorkspace(f.asOwner(), &pb.EnableWorkspaceRequest{WorkspaceId: f.workspaceID})
		if item := harness.Must(t, resp, e).GetWorkspace(); item.GetLifecycle() != pb.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_REGISTERED || item.GetName() != "renamed" || item.GetEnvironment().GetAvailability() != pb.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_ONLINE {
			t.Fatal("enable lost the still-connected machine", item)
		}
	}
	if e := retained.Kill(ctx); !errors.Is(e, ws.ErrWorkspaceRestarted) {
		t.Fatal("old attachment survived a pause", e)
	}
	requireProcessExit(t, f.waitForProcess(t, during.GetExecutionId()), 13)
	requireProcessExit(t, f.ownerProcess(t, final.GetExecutionId()), 7)
	if got := f.ownerProcess(t, rawID); got.GetAccessRevokedAt() != nil || !got.GetCanInput() || got.GetOutcome() != nil {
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
	resumed, err := current.Attach(ctx, executionID, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Detach()
	if err = resumed.Kill(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the resumed process to terminate", func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) })
	f.waitForProcess(t, rawID)
	victim, _ := f.startLoop(t, daemon)
	disabled, err := f.workspaces.DisableWorkspace(f.asOwner(), &pb.DisableWorkspaceRequest{WorkspaceId: f.workspaceID})
	harness.Must(t, disabled, err)
	previous := f.binding
	previous.Revoke(t, f.browser, f.tenant)
	workspacedevice.Standby(t, daemon.owner)
	if daemon.stop(t) != 0 {
		t.Fatal("shutdown after revoke")
	}
	waitFor(t, "the revoked machine to terminate the child", func() bool { return errors.Is(syscall.Kill(victim, 0), syscall.ESRCH) })
	enabled, err := f.workspaces.EnableWorkspace(f.asOwner(), &pb.EnableWorkspaceRequest{WorkspaceId: f.workspaceID})
	if item := harness.Must(t, enabled, err).GetWorkspace(); item.GetEnvironment().GetAvailability() != pb.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_OFFLINE {
		t.Fatal("revoked route restored", item)
	}
	currentBinding, err := bindings.GetWorkspaceNativeBinding(f.asOwner(), &pb.GetWorkspaceNativeBindingRequest{WorkspaceId: f.workspaceID})
	if harness.Must(t, currentBinding, err).GetBound() {
		t.Fatal("revoked binding restored")
	}
	f.stateDir = t.TempDir()
	replacement := f.startAt(t, f.app.Public.URL, "--file-root", root, "--workdir", root)
	if f.binding == previous {
		t.Fatal("reused revoked binding")
	}
	deletedPID, _ := f.startLoop(t, replacement)
	if n := f.processCount(t); n != 5 {
		t.Fatalf("executions before delete = %d, want 5", n)
	}
	deleted, err := f.workspaces.DeleteWorkspace(f.asOwner(), &pb.DeleteWorkspaceRequest{WorkspaceId: f.workspaceID})
	harness.Must(t, deleted, err)
	workspacedevice.Standby(t, replacement.owner)
	waitFor(t, "deletion to stop the child", func() bool { return errors.Is(syscall.Kill(deletedPID, 0), syscall.ESRCH) })
	_, err = current.Files().ReadFile(ctx, "kept")
	_ = apperrtest.RequireCode(t, err, ws.CodeNotFound)
	_, err = f.processes.GetProcess(f.asOwner(), lookup)
	harness.AssertCode(t, err, connect.CodeNotFound, ws.CodeNotFound)
	_, err = f.executions.ListExecutions(f.asOwner(), &pb.ListExecutionsRequest{WorkspaceId: f.workspaceID})
	harness.AssertCode(t, err, connect.CodeNotFound, ws.CodeNotFound)
	_, err = f.workspaces.GetWorkspace(f.asOwner(), &pb.GetWorkspaceRequest{WorkspaceId: f.workspaceID})
	harness.AssertCode(t, err, connect.CodeNotFound, ws.CodeNotFound)
	_, err = f.workspaces.EnableWorkspace(f.asOwner(), &pb.EnableWorkspaceRequest{WorkspaceId: f.workspaceID})
	harness.AssertCode(t, err, connect.CodeNotFound, ws.CodeNotFound)
	page, err := f.workspaces.ListWorkspaces(f.asOwner(), &pb.ListWorkspacesRequest{})
	if len(harness.Must(t, page, err).GetItems()) != 0 {
		t.Fatal("deleted registration remained visible")
	}
	if _, statErr := os.Stat(filepath.Join(root, "unexpected")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("offline command ran during lifecycle transitions: %v", statErr)
	}
	f.requireNoSpawnTask(t)
	if data, e := os.ReadFile(filepath.Join(root, "kept")); e != nil || string(data) != "safe" {
		t.Fatal("unexpected project change", e)
	}
}
