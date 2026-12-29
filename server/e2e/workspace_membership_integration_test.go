//go:build linux || darwin

package e2e_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	ws "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

func TestWorkspaceMembersShareMachinesUntilRemoval(t *testing.T) {
	f := newMemohdFixture(t)
	tenant, _ := f.workspaceIDs(t)
	bob, uid := inviteWorkspaceMember(t, f.app, f.browser, f.tenant, "bob")
	peer, _ := inviteWorkspaceMember(t, f.app, f.browser, f.tenant, "peer")
	asBob := harness.BrowserTenantContext(t.Context(), bob, f.tenant)
	rpc := rpckit.NewClient(bob.Client, f.app.Public.URL)
	catalog := workspacev1connect.NewWorkspaceServiceClient(rpc)
	credentials := workspacev1connect.NewMachineCredentialServiceClient(rpc)
	processes := workspacev1connect.NewProcessControlServiceClient(rpc)
	executions := workspacev1connect.NewExecutionServiceClient(rpc)
	a := f.workspaceID
	registered, err := f.workspaces.RegisterMachine(f.asOwner(), &pb.RegisterMachineRequest{Name: "builder", OwnerScope: pb.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT})
	b := harness.Must(t, registered, err).GetWorkspace().GetId()
	page := func(token string) *pb.ListWorkspacesResponse {
		t.Helper()
		res, e := catalog.ListWorkspaces(asBob, &pb.ListWorkspacesRequest{PageSize: 1, PageToken: token})
		return harness.Must(t, res, e)
	}
	first := page("")
	if len(first.GetItems()) != 1 || first.GetNextPageToken() == "" {
		t.Fatal("missing shared machines")
	}
	last := page(first.GetNextPageToken())
	if len(last.GetItems()) != 1 || last.GetNextPageToken() != "" || last.GetPrevPageToken() == "" {
		t.Fatal("wrong last page")
	}
	back := page(last.GetPrevPageToken())
	one, two := first.GetItems()[0].GetId(), last.GetItems()[0].GetId()
	if one != max(a, b) || two != min(a, b) || len(back.GetItems()) != 1 || back.GetItems()[0].GetId() != one {
		t.Fatal("shared machines changed across pages")
	}
	start := func(machine *memohdFixture, marker string) {
		t.Helper()
		root := t.TempDir()
		if e := os.WriteFile(filepath.Join(root, "marker"), []byte(marker), 0o600); e != nil {
			t.Fatal(e)
		}
		daemon := machine.startAt(t, f.app.Public.URL, "--file-root", root, "--workdir", root)
		machine.runToEnd(t, daemon, "true")
	}
	start(f, "A")
	second := *f
	second.workspaceID, second.stateDir = b, t.TempDir()
	_, err = credentials.IssueWorkspaceCredential(asBob, &pb.IssueWorkspaceCredentialRequest{WorkspaceId: b})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	issued, err := f.credentials.IssueWorkspaceCredential(f.asOwner(), &pb.IssueWorkspaceCredentialRequest{WorkspaceId: b})
	second.credential = harness.Must(t, issued, err)
	start(&second, "B")
	ctx, cancel := context.WithTimeout(authctxtest.WithCustomer(t.Context(), uid.UUID(), tenant.UUID(), ws.PermUse), 20*time.Second)
	defer cancel()
	api := f.app.Assembly.Workspace.API()
	open := func(id string) ws.Workspace {
		t.Helper()
		wid, e := ws.ParseWorkspaceID(id)
		if e != nil {
			t.Fatal(e)
		}
		handle, e := api.Open(ctx, wid)
		if e != nil {
			t.Fatal(e)
		}
		return handle
	}
	firstHandle, secondHandle := open(a), open(b)
	read := func(w ws.Workspace, want string) {
		t.Helper()
		if data, e := w.Files().ReadFile(ctx, "marker"); e != nil || string(data) != want {
			t.Fatal("wrong project marker", e)
		}
	}
	read(firstHandle, "A")
	read(secondHandle, "B")
	if err = secondHandle.Files().WriteFile(ctx, "marker", []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = firstHandle.Files().WriteFile(ctx, "marker", []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := firstHandle.Command("cat marker")
	out, err := cmd.Output(ctx)
	if err != nil || string(out) != "changed" {
		t.Fatal("command failed", err)
	}
	defer cmd.Process.Detach()
	commandID := cmd.Process.ExecutionID()
	finished := recoverExecution(asBob, t, executions, a, uid.String(), pb.ExecutionPhase_EXECUTION_PHASE_FINISHED)
	executionID := finished.GetExecutionId()
	if finished.ExitCode == nil || finished.GetExitCode() != 0 || executionID != commandID.String() {
		t.Fatal("history did not identify the command started through the workspace handle")
	}
	lookup := func(id string) error {
		t.Helper()
		resp, e := processes.GetProcess(asBob, &pb.GetProcessRequest{WorkspaceId: id, ExecutionId: executionID})
		if e == nil {
			if resp.GetProcess().GetExecutionId() != executionID || resp.GetProcess().GetWorkspaceId() != id {
				t.Fatal("process lookup changed execution identity")
			}
			requireProcessExit(t, resp.GetProcess(), 0)
		}
		return e
	}
	if err = lookup(a); err != nil {
		t.Fatal(err)
	}
	history := &pb.ReadOutputRequest{WorkspaceId: a, ExecutionId: executionID, MaxBytes: 32}
	output, err := processes.ReadOutput(asBob, history)
	if got := harness.Must(t, output, err); string(got.GetData()) != "changed" || !got.GetEof() {
		t.Fatal("unexpected output for the authorized reader", got)
	}
	harness.AssertCode(t, lookup(ws.NewWorkspaceID().String()), connect.CodeNotFound, ws.CodeNotFound)
	// Access to both workspaces does not make execution IDs interchangeable.
	_, err = executions.GetExecution(asBob, &pb.GetExecutionRequest{WorkspaceId: b, ExecutionId: executionID})
	harness.AssertCode(t, err, connect.CodeNotFound, ws.CodeNotFound)
	_, err = f.processes.GetProcess(f.asOwner(), &pb.GetProcessRequest{WorkspaceId: b, ExecutionId: executionID})
	harness.AssertCode(t, err, connect.CodeNotFound, ws.CodeNotFound)
	if proc, e := secondHandle.Attach(ctx, commandID, 0); proc != nil || !errors.Is(e, ws.ErrProcessNotFound) {
		t.Fatalf("attach crossed workspace boundaries: %v", e)
	}
	results := requireProcessCapability[ws.ProcessResultReader](t, secondHandle)
	if state, e := results.ProcessResult(ctx, commandID); state != nil || !errors.Is(e, ws.ErrProcessNotFound) {
		t.Fatalf("result lookup crossed workspace boundaries: %v", e)
	}
	read(firstHandle, "changed")
	read(secondHandle, "second")
	prepared := firstHandle.Command("touch unexpected")
	peerCtx := harness.BrowserTenantContext(t.Context(), peer, f.tenant)
	peerRPC := rpckit.NewClient(peer.Client, f.app.Public.URL)
	peerHistory := workspacev1connect.NewExecutionServiceClient(peerRPC)
	peerControl := workspacev1connect.NewProcessControlServiceClient(peerRPC)
	shared, err := peerControl.ReadOutput(peerCtx, history)
	if got := harness.Must(t, shared, err); string(got.GetData()) != "changed" || !got.GetEof() {
		t.Fatal("other member could not read the original output")
	}
	if executionCount(f.asOwner(), t, f.executions, a) != 2 || executionCount(f.asOwner(), t, f.executions, b) != 1 {
		t.Fatal("observing the machines created another execution")
	}
	quiet, err := firstHandle.Command("printf ready; exec sleep 30").Spawn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer quiet.Detach()
	observe, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	var sawOutput, denied bool
	for chunk, e := range quiet.Output(observe) {
		if e != nil {
			_ = apperrtest.RequireCode(t, e, authctx.CodeForbidden)
			denied = true
			break
		}
		if len(chunk.Data) > 0 && !sawOutput {
			sawOutput = true
			removed, removeErr := f.browser.RemoveTenantMember(f.asOwner(), &iamv1.RemoveTenantMemberRequest{UserId: uid.String()})
			harness.Must(t, removed, removeErr)
		}
	}
	if !sawOutput || !denied {
		t.Fatal("silent observation did not stop on removal")
	}
	_, err = prepared.Spawn(ctx)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = firstHandle.Attach(ctx, commandID, 0)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = cmd.Process.Wait(ctx)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = firstHandle.Files().ReadFile(ctx, "marker")
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	err = secondHandle.Files().WriteFile(ctx, "marker", nil, 0o600)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = api.Open(ctx, secondHandle.ID())
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = catalog.ListWorkspaces(asBob, &pb.ListWorkspacesRequest{PageSize: 1, PageToken: first.GetNextPageToken()})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeTenantRequired)
	_, err = executions.GetExecution(asBob, &pb.GetExecutionRequest{WorkspaceId: a, ExecutionId: executionID})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeTenantRequired)
	_, err = executions.ListExecutions(asBob, &pb.ListExecutionsRequest{WorkspaceId: a})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeTenantRequired)
	_, err = processes.ReadOutput(asBob, history)
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeTenantRequired)
	_, err = processes.SpawnProcess(asBob, &pb.SpawnProcessRequest{WorkspaceId: b, Script: "true"})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeTenantRequired)
	running := recoverExecution(peerCtx, t, peerHistory, a, uid.String(), pb.ExecutionPhase_EXECUTION_PHASE_RUNNING)
	quietID := running.GetExecutionId()
	if quietID == executionID || quietID != quiet.ExecutionID().String() {
		t.Fatal("history returned a different process after removal")
	}
	get := &pb.GetProcessRequest{WorkspaceId: a, ExecutionId: quietID}
	kill := &pb.KillProcessRequest{WorkspaceId: a, ExecutionId: quietID}
	_, err = processes.GetProcess(asBob, get)
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeTenantRequired)
	_, err = processes.ReadOutput(asBob, &pb.ReadOutputRequest{WorkspaceId: a, ExecutionId: quietID, MaxBytes: 32})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeTenantRequired)
	_, err = processes.SendInput(asBob, &pb.SendInputRequest{WorkspaceId: a, ExecutionId: quietID, Data: []byte("denied")})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeTenantRequired)
	_, err = processes.KillProcess(asBob, kill)
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeTenantRequired)
	status, err := f.processes.GetProcess(f.asOwner(), get)
	if got := harness.Must(t, status, err).GetProcess(); got.GetExecutionId() != quietID || got.GetCanInput() || got.GetOutcome() != nil || got.GetAccessRevokedAt() != nil {
		t.Fatal("revoking the observer stopped the program or granted input")
	}
	stopped, err := peerControl.KillProcess(peerCtx, kill)
	if got := harness.Must(t, stopped, err).GetProcess(); got.GetExecutionId() != quietID {
		t.Fatal("another member did not request termination of the original execution")
	}
	if f.waitForProcess(t, quietID).GetOutcome().GetKind() != pb.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_KILLED ||
		executionCount(peerCtx, t, peerHistory, a) != 3 ||
		executionCount(peerCtx, t, peerHistory, b) != 1 {
		t.Fatal("expected the original command to stop without another start")
	}
	detail, err := peerHistory.GetExecution(peerCtx, &pb.GetExecutionRequest{WorkspaceId: a, ExecutionId: quietID})
	summary := harness.Must(t, detail, err).GetExecution()
	if summary.GetExecutionId() != quietID || summary.GetInitiatorId() != uid.String() ||
		summary.GetPhase() != pb.ExecutionPhase_EXECUTION_PHASE_FINISHED || summary.GetTerminationReason() != pb.ExecutionTerminationReason_EXECUTION_TERMINATION_REASON_KILL {
		t.Fatal("the original initiator or confirmed termination was lost after membership removal")
	}
}
