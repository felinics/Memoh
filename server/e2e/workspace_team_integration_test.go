//go:build linux || darwin

package e2e_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	iam "github.com/felinics/memoh/v2/server/domains/iam/public"
	ws "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

func TestWorkspaceTeamGrantsFollowIndividualMember(t *testing.T) {
	f := newMemohdFixture(t)
	tenant, err := iam.ParseTenantID(f.tenant)
	if err != nil {
		t.Fatal(err)
	}
	invite := func(name string) (harness.Browser, iam.UserID) {
		t.Helper()
		browser := f.app.NewBrowser(t)
		email := name + "@example.com"
		invitation, e := f.browser.CreateTenantInvitation(f.asOwner(), &iamv1.CreateTenantInvitationRequest{Email: email, Role: string(iam.RoleMember)})
		member := registerPasswordUser(t, browser, email, selfHostMemberPassword, name, extractInviteToken(t, harness.Must(t, invitation, e).GetManualInvitePath()))
		uid, e := iam.ParseUserID(member.GetUser().GetId())
		if e != nil {
			t.Fatal(e)
		}
		return browser, uid
	}
	bob, uid := invite("bob")
	peer, peerID := invite("peer")
	asBob := harness.BrowserTenantContext(t.Context(), bob, f.tenant)
	rpc := rpckit.NewClient(bob.Client, f.app.Public.URL)
	catalog := workspacev1connect.NewWorkspaceServiceClient(rpc)
	processes := workspacev1connect.NewProcessServiceClient(rpc)
	create := func(name string) string {
		t.Helper()
		res, e := f.owner.CreateWorkspace(f.asOwner(), &pb.CreateWorkspaceRequest{Name: name, Ownership: pb.WorkspaceOwnership_WORKSPACE_OWNERSHIP_TENANT})
		return harness.Must(t, res, e).GetWorkspace().GetId()
	}
	a, c, b := f.workspaceID, create("hidden"), create("reader")
	grant := func(id string, user iam.UserID, level pb.WorkspaceAccessLevel) {
		t.Helper()
		res, e := f.owner.SetWorkspaceAccess(f.asOwner(), &pb.SetWorkspaceAccessRequest{WorkspaceId: id, UserId: user.String(), Access: level})
		harness.Must(t, res, e)
	}
	grant(a, uid, pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_WRITE_EXECUTE)
	grant(b, uid, pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_READ)
	grant(a, peerID, pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_READ)
	page := func(token string) *pb.ListWorkspacesResponse {
		t.Helper()
		res, e := catalog.ListWorkspaces(asBob, &pb.ListWorkspacesRequest{PageSize: 1, PageToken: token})
		return harness.Must(t, res, e)
	}
	first := page("")
	if len(first.GetItems()) != 1 || first.GetNextPageToken() == "" {
		t.Fatal("missing visible team resources")
	}
	last := page(first.GetNextPageToken())
	if len(last.GetItems()) != 1 || last.GetNextPageToken() != "" || last.GetPrevPageToken() == "" {
		t.Fatal("wrong last page")
	}
	back := page(last.GetPrevPageToken())
	one, two := first.GetItems()[0].GetId(), last.GetItems()[0].GetId()
	if one != max(a, b) || two != min(a, b) || len(back.GetItems()) != 1 || back.GetItems()[0].GetId() != one {
		t.Fatal("visible team resources changed across pages")
	}
	tokenToA := first.GetNextPageToken()
	if one == a {
		tokenToA = last.GetPrevPageToken()
	}
	_, err = catalog.GetWorkspace(asBob, &pb.GetWorkspaceRequest{WorkspaceId: c})
	harness.AssertCode(t, err, connect.CodeNotFound, ws.CodeNotFound)
	_, err = catalog.SetWorkspaceAccess(asBob, &pb.SetWorkspaceAccessRequest{WorkspaceId: a, UserId: peerID.String(), Access: pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_WRITE})
	harness.AssertCode(t, err, connect.CodeNotFound, ws.CodeNotFound)
	_, err = catalog.IssueWorkspaceCredential(asBob, &pb.IssueWorkspaceCredentialRequest{WorkspaceId: a})
	harness.AssertCode(t, err, connect.CodeNotFound, ws.CodeNotFound)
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
	issued, err := f.owner.IssueWorkspaceCredential(f.asOwner(), &pb.IssueWorkspaceCredentialRequest{WorkspaceId: b})
	second.credential = harness.Must(t, issued, err)
	start(&second, "B")
	ctx, cancel := context.WithTimeout(authctxtest.WithCustomer(t.Context(), uid.UUID(), tenant.UUID(), ws.PermRead, ws.PermWrite, ws.PermExecute, ws.PermManage), 20*time.Second)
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
	writable, reader := open(a), open(b)
	read := func(w ws.Workspace, want string) {
		t.Helper()
		if data, e := w.Files().ReadFile(ctx, "marker"); e != nil || string(data) != want {
			t.Fatal("wrong project marker", e)
		}
	}
	read(reader, "B")
	err = reader.Files().WriteFile(ctx, "marker", nil, 0o600)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = processes.SpawnProcess(asBob, &pb.SpawnProcessRequest{WorkspaceId: b, Argv: []string{"true"}})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	if err = writable.Files().WriteFile(ctx, "marker", []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := writable.Command("cat", "marker")
	out, err := cmd.Output(ctx)
	if err != nil || string(out) != "changed" {
		t.Fatal("command failed", err)
	}
	defer cmd.Process.Detach()
	ref := cmd.Process.Ref()
	lookup := func(id string) error {
		_, e := processes.GetProcess(asBob, &pb.GetProcessRequest{WorkspaceId: id, ProcessRef: string(ref)})
		return e
	}
	if err = lookup(a); err != nil {
		t.Fatal(err)
	}
	harness.AssertCode(t, lookup(c), connect.CodeNotFound, ws.CodeNotFound)
	for _, kind := range []authctx.CredentialKind{authctx.CredentialPAT, authctx.CredentialTenantAPIKey} {
		machine := authctxtest.WithMachine(ctx, uid.UUID(), tenant.UUID(), kind, ws.PermRead, ws.PermWrite, ws.PermExecute)
		_, err = api.Open(machine, writable.ID())
		_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	}
	grant(a, uid, pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_WRITE)
	if e := writable.Files().WriteFile(ctx, "other", []byte("ok"), 0o600); e != nil {
		t.Fatal(e)
	}
	harness.AssertCode(t, lookup(a), connect.CodePermissionDenied, authctx.CodeForbidden)
	_, err = writable.Command("true").Spawn(ctx)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	grant(a, uid, pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_EXECUTE)
	if e := lookup(a); e != nil {
		t.Fatal(e)
	}
	err = writable.Files().WriteFile(ctx, "marker", nil, 0o600)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	read(writable, "changed")
	prepared := writable.Command("touch", "unexpected")
	grant(a, uid, pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_READ)
	read(writable, "changed")
	_, err = prepared.Spawn(ctx)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = writable.Attach(ctx, ref, nil)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = cmd.Process.Wait(ctx)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	harness.AssertCode(t, lookup(a), connect.CodePermissionDenied, authctx.CodeForbidden)
	grant(a, uid, pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_NONE)
	_, err = writable.Files().ReadFile(ctx, "marker")
	_ = apperrtest.RequireCode(t, err, ws.CodeNotFound)
	for _, item := range page(tokenToA).GetItems() {
		if item.GetId() != b {
			t.Fatal("cursor restored revoked access")
		}
	}
	if items := page("").GetItems(); len(items) != 1 || items[0].GetId() != b {
		t.Fatal("wrong remaining resource")
	}
	read(reader, "B")
	peerClient := workspacev1connect.NewWorkspaceServiceClient(rpckit.NewClient(peer.Client, f.app.Public.URL))
	other, e := peerClient.GetWorkspace(harness.BrowserTenantContext(t.Context(), peer, f.tenant), &pb.GetWorkspaceRequest{WorkspaceId: a})
	harness.Must(t, other, e)
	if f.processCount(t) != 3 {
		t.Fatal("unexpected command registered")
	}
	grant(a, uid, pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_EXECUTE)
	quiet, err := writable.Command("sh", "-c", "printf ready; exec sleep 30").Spawn(ctx)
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
			grant(a, uid, pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_READ)
		}
	}
	if !sawOutput || !denied {
		t.Fatal("silent observation did not stop on downgrade")
	}
	status, err := f.processes.GetProcess(f.asOwner(), &pb.GetProcessRequest{WorkspaceId: a, ProcessRef: string(quiet.Ref())})
	if got := harness.Must(t, status, err).GetProcess(); got.GetKillRequested() || got.Result != nil {
		t.Fatal("revoking the observer stopped the program")
	}
	stopped, err := f.processes.KillProcess(f.asOwner(), &pb.KillProcessRequest{WorkspaceId: a, ProcessRef: string(quiet.Ref())})
	harness.Must(t, stopped, err)
	removed, err := f.browser.RemoveTenantMember(f.asOwner(), &iamv1.RemoveTenantMemberRequest{UserId: uid.String()})
	harness.Must(t, removed, err)
	if _, err = api.Open(ctx, reader.ID()); err == nil {
		t.Fatal("removed member retained access")
	}
	harness.AssertCount(t, f.pg.QueryRow(t.Context(), `SELECT count(*) FROM public.ws_workspace_grants WHERE user_id=$1`, uid.UUID()), 0)
	grant(b, uid, pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_NONE)
}
