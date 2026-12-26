//go:build linux || darwin

package e2e_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	iam "github.com/felinics/memoh/v2/server/domains/iam/public"
	ws "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

func TestWorkspaceTeamAccessFollowsRoleDowngrade(t *testing.T) {
	app := harness.StartOSSApp(t, harness.WithNoviceOSSDefaults(), harness.WithPlainHTTP())
	app.Flags.ReplaceSnapshot(nil, []flags.ReleaseRule{{Key: "workspace.enabled", Scope: flags.ScopeTenant, Enabled: true, RolloutBasisPt: flags.MaxRolloutBasisPoints}}, nil)
	a, b := app.NewBrowser(t), app.NewBrowser(t)
	admin := registerPasswordUser(t, a, "admin@example.com", selfHostInitialPassword, "Admin", "")
	tenant := admin.GetActiveTenantId()
	asAdmin := func() context.Context { return harness.BrowserTenantContext(t.Context(), a, tenant) }
	invite, err := a.CreateTenantInvitation(asAdmin(), &iamv1.CreateTenantInvitationRequest{Email: "device@example.com", Role: string(iam.RoleMember)})
	member := registerPasswordUser(t, b, "device@example.com", selfHostMemberPassword, "Member", extractInviteToken(t, harness.Must(t, invite, err).GetManualInvitePath()))
	other := workspacev1connect.NewWorkspaceServiceClient(rpckit.NewClient(a.Client, app.Public.URL))
	team, err := other.CreateWorkspace(asAdmin(), &pb.CreateWorkspaceRequest{Name: "team", Ownership: pb.WorkspaceOwnership_WORKSPACE_OWNERSHIP_TENANT})
	harness.Must(t, team, err)
	personal, err := other.CreateWorkspace(asAdmin(), &pb.CreateWorkspaceRequest{Name: "private"})
	privateID, err := ws.ParseWorkspaceID(harness.Must(t, personal, err).GetWorkspace().GetId())
	if err != nil {
		t.Fatal(err)
	}
	api := app.Assembly.Workspace.API()
	wid, e := ws.ParseWorkspaceID(team.GetWorkspace().GetId())
	if e != nil {
		t.Fatal(e)
	}
	tid, e := iam.ParseTenantID(tenant)
	if e != nil {
		t.Fatal(e)
	}
	uid, e := iam.ParseUserID(member.GetUser().GetId())
	if e != nil {
		t.Fatal(e)
	}
	setRole := func(role iam.Role) {
		t.Helper()
		updated, updateErr := a.UpdateTenantMemberRole(asAdmin(), &iamv1.UpdateTenantMemberRoleRequest{UserId: uid.String(), Role: string(role)})
		harness.Must(t, updated, updateErr)
	}
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"session", authctxtest.WithCustomer(t.Context(), uid.UUID(), tid.UUID(), ws.DefaultOwnerPermissions()...)},
		{"PAT", authctxtest.WithMachine(t.Context(), uid.UUID(), tid.UUID(), authctx.CredentialPAT, ws.PermTeam, ws.PermRead, ws.PermExecute)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setRole(iam.RoleAdmin)
			ctx := tc.ctx
			_, e := api.Open(ctx, privateID)
			_ = apperrtest.RequireCode(t, e, ws.CodeNotFound)
			opened, e := api.Open(ctx, wid)
			if e != nil {
				t.Fatal(e)
			}
			env := requireProcessCapability[ws.EnvironmentReader](t, opened)
			if _, e = env.Environment(ctx); e != nil {
				t.Fatal(e)
			}
			prepared := opened.Command("echo", "unexpected")
			setRole(iam.RoleMember)
			_, e = env.Environment(ctx)
			_ = apperrtest.RequireCode(t, e, authctx.CodeForbidden)
			_, e = prepared.Spawn(ctx)
			_ = apperrtest.RequireCode(t, e, authctx.CodeForbidden)
			_, e = api.Open(ctx, wid)
			_ = apperrtest.RequireCode(t, e, authctx.CodeForbidden)
			for _, hidden := range []ws.WorkspaceID{privateID, ws.NewWorkspaceID()} {
				_, e = api.Open(ctx, hidden)
				_ = apperrtest.RequireCode(t, e, ws.CodeNotFound)
			}
		})
	}
	t.Run("session retains only the explicit grant", func(t *testing.T) {
		setAccess := func(access pb.WorkspaceAccessLevel) {
			t.Helper()
			resp, grantErr := other.SetWorkspaceAccess(asAdmin(), &pb.SetWorkspaceAccessRequest{WorkspaceId: wid.String(), UserId: uid.String(), Access: access})
			harness.Must(t, resp, grantErr)
		}
		setAccess(pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_READ)
		setRole(iam.RoleAdmin)
		// A prior member grant is not an owner-imposed administrator ceiling.
		promoted := workspacev1connect.NewWorkspaceServiceClient(rpckit.NewClient(b.Client, app.Public.URL))
		renamed, e := promoted.RenameWorkspace(harness.BrowserTenantContext(t.Context(), b, tenant), &pb.RenameWorkspaceRequest{WorkspaceId: wid.String(), Name: "promoted"})
		harness.Must(t, renamed, e)
		ctx := authctxtest.WithCustomer(t.Context(), uid.UUID(), tid.UUID(), ws.DefaultOwnerPermissions()...)
		handle, openErr := api.Open(ctx, wid)
		if openErr != nil {
			t.Fatal(openErr)
		}
		env := requireProcessCapability[ws.EnvironmentReader](t, handle)
		cmd := handle.Command("echo", "unexpected")
		setRole(iam.RoleMember)
		if _, readErr := env.Environment(ctx); readErr != nil {
			t.Fatal("explicit read grant was lost on demotion", readErr)
		}
		_, err := cmd.Spawn(ctx)
		_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
		setAccess(pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_NONE)
		_, err = env.Environment(ctx)
		_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	})
	t.Run("owner limits a team administrator across sessions and keys", func(t *testing.T) {
		setRole(iam.RoleAdmin)
		asManager := harness.BrowserTenantContext(t.Context(), b, tenant)
		rpc := rpckit.NewClient(b.Client, app.Public.URL)
		manager := workspacev1connect.NewWorkspaceServiceClient(rpc)
		adjust := func(access pb.WorkspaceAccessLevel) {
			t.Helper()
			changed, e := other.SetWorkspaceAccess(asAdmin(), &pb.SetWorkspaceAccessRequest{WorkspaceId: wid.String(), UserId: uid.String(), Access: access})
			harness.Must(t, changed, e)
		}
		adjust(pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_INHERIT)
		extra, e := manager.CreateWorkspace(asManager, &pb.CreateWorkspaceRequest{Name: "unrestricted", Ownership: pb.WorkspaceOwnership_WORKSPACE_OWNERSHIP_TENANT})
		unrestricted := harness.Must(t, extra, e).GetWorkspace().GetId()
		_, e = manager.SetWorkspaceAccess(asManager, &pb.SetWorkspaceAccessRequest{WorkspaceId: unrestricted, UserId: admin.GetUser().GetId(), Access: pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_NONE})
		harness.AssertCode(t, e, connect.CodePermissionDenied, authctx.CodeForbidden)
		rename := func(id string) error {
			_, renameErr := manager.RenameWorkspace(asManager, &pb.RenameWorkspaceRequest{WorkspaceId: id, Name: "managed"})
			return renameErr
		}
		if e = rename(wid.String()); e != nil {
			t.Fatal(e)
		}
		retained, e := api.Open(authctxtest.WithCustomer(t.Context(), uid.UUID(), tid.UUID(), ws.DefaultOwnerPermissions()...), wid)
		if e != nil {
			t.Fatal(e)
		}
		session := authctxtest.WithCustomer(t.Context(), uid.UUID(), tid.UUID(), ws.DefaultOwnerPermissions()...)
		pat := authctxtest.WithMachine(t.Context(), uid.UUID(), tid.UUID(), authctx.CredentialPAT, ws.PermRead, ws.PermExecute, ws.PermTeam)
		adjust(pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_READ)
		harness.AssertCode(t, rename(wid.String()), connect.CodePermissionDenied, authctx.CodeForbidden)
		if e = rename(unrestricted); e != nil {
			t.Fatal(e)
		}
		_, e = manager.DisableWorkspace(asManager, &pb.DisableWorkspaceRequest{WorkspaceId: wid.String()})
		harness.AssertCode(t, e, connect.CodePermissionDenied, authctx.CodeForbidden)
		_, e = manager.IssueWorkspaceCredential(asManager, &pb.IssueWorkspaceCredentialRequest{WorkspaceId: wid.String()})
		harness.AssertCode(t, e, connect.CodePermissionDenied, authctx.CodeForbidden)
		for _, target := range []string{uid.String(), iam.NewUserID().String()} {
			_, e = manager.SetWorkspaceAccess(asManager, &pb.SetWorkspaceAccessRequest{WorkspaceId: wid.String(), UserId: target, Access: pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_INHERIT})
			harness.AssertCode(t, e, connect.CodePermissionDenied, authctx.CodeForbidden)
		}
		for _, ctx := range []context.Context{session, pat} {
			if _, e = api.Open(ctx, wid); e != nil {
				t.Fatal(e)
			}
			_, e = retained.Command("true").Spawn(ctx)
			_ = apperrtest.RequireCode(t, e, authctx.CodeForbidden)
		}
		key, e := b.CreateTenantAPIKey(asManager, &iamv1.CreateTenantAPIKeyRequest{Name: "limited key", Scopes: []string{string(ws.PermRead), string(ws.PermTeam), string(ws.PermExecute)}})
		keyCtx := harness.MachineContext(t.Context(), harness.Must(t, key, e).GetRawKey(), tenant)
		machineRPC := rpckit.NewClient(app.Public.Client(), app.Public.URL)
		machine := workspacev1connect.NewWorkspaceServiceClient(machineRPC)
		lookup := &pb.GetWorkspaceRequest{WorkspaceId: wid.String()}
		item, e := machine.GetWorkspace(keyCtx, lookup)
		harness.Must(t, item, e)
		_, e = workspacev1connect.NewProcessServiceClient(machineRPC).SpawnProcess(keyCtx, &pb.SpawnProcessRequest{WorkspaceId: wid.String(), Argv: []string{"true"}})
		harness.AssertCode(t, e, connect.CodePermissionDenied, authctx.CodeForbidden)
		adjust(pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_NONE)
		for _, ctx := range []context.Context{session, pat} {
			_, e = api.Open(ctx, wid)
			_ = apperrtest.RequireCode(t, e, ws.CodeNotFound)
		}
		for _, caller := range []struct {
			client workspacev1connect.WorkspaceServiceClient
			ctx    context.Context
		}{{manager, asManager}, {machine, keyCtx}} {
			_, e = caller.client.GetWorkspace(caller.ctx, lookup)
			harness.AssertCode(t, e, connect.CodeNotFound, ws.CodeNotFound)
			page, err := caller.client.ListWorkspaces(caller.ctx, &pb.ListWorkspacesRequest{PageSize: 1})
			listed := harness.Must(t, page, err)
			if len(listed.GetItems()) != 1 || listed.GetItems()[0].GetId() != unrestricted || listed.GetNextPageToken() != "" {
				t.Fatal("denied workspace leaked into pages")
			}
		}
		adjust(pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_INHERIT)
		if e = rename(wid.String()); e != nil {
			t.Fatal("default management not restored", e)
		}
		setRole(iam.RoleMember)
		_, e = machine.GetWorkspace(keyCtx, lookup)
		harness.AssertCode(t, e, connect.CodePermissionDenied, authctx.CodeForbidden)
	})
	t.Run("revocation while the administrator is suspended survives reinstatement", func(t *testing.T) {
		setRole(iam.RoleAdmin)
		host := app.Assembly.IAM.HostAdminAdapter()
		adminRW := app.Stack.DB.OpenRolePools(t).AdminRW
		change := func(suspend bool) {
			t.Helper()
			if err := adminRW.WithinGlobalTx(t.Context(), nil, func(ctx context.Context, tx db.GlobalTx) error {
				if suspend {
					_, _, e := host.SuspendUserTx(ctx, tx, uid, time.Now().UTC())
					return e
				}
				_, e := host.UnsuspendUserTx(ctx, tx, uid, time.Now().UTC())
				return e
			}); err != nil {
				t.Fatal(err)
			}
		}
		ownerClient := workspacev1connect.NewWorkspaceServiceClient(rpckit.NewClient(b.Client, app.Public.URL))
		asOwner := harness.BrowserTenantContext(t.Context(), b, tenant)
		res, e := ownerClient.CreateWorkspace(asOwner, &pb.CreateWorkspaceRequest{Name: "private admin machine"})
		id := harness.Must(t, res, e).GetWorkspace().GetId()
		personalID, e := ws.ParseWorkspaceID(id)
		if e != nil {
			t.Fatal(e)
		}
		session := authctxtest.WithCustomer(t.Context(), uid.UUID(), tid.UUID(), ws.DefaultOwnerPermissions()...)
		handle, e := api.Open(session, personalID)
		if e != nil {
			t.Fatal(e)
		}
		reader := requireProcessCapability[ws.EnvironmentReader](t, handle)
		hidden := func() {
			t.Helper()
			_, getErr := other.GetWorkspace(asAdmin(), &pb.GetWorkspaceRequest{WorkspaceId: id})
			harness.AssertCode(t, getErr, connect.CodeNotFound, ws.CodeNotFound)
			page, listErr := other.ListWorkspaces(asAdmin(), &pb.ListWorkspacesRequest{PageSize: 1})
			visible := harness.Must(t, page, listErr)
			if len(visible.GetItems()) != 1 || visible.GetItems()[0].GetId() == id || visible.GetNextPageToken() == "" {
				t.Fatal("a private registration occupied the first page")
			}
		}
		hidden()
		change(true)
		hidden()
		_, e = reader.Environment(session)
		_ = apperrtest.RequireCode(t, e, authctx.CodeForbidden)
		revoke, e := other.SetWorkspaceAccess(asAdmin(), &pb.SetWorkspaceAccessRequest{WorkspaceId: wid.String(), UserId: uid.String(), Access: pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_NONE})
		harness.Must(t, revoke, e)
		change(false)
		hidden()
		if _, e = reader.Environment(session); e != nil {
			t.Fatal("reinstated owner lost access to their own workspace", e)
		}
		_, e = api.Open(session, wid)
		_ = apperrtest.RequireCode(t, e, ws.CodeNotFound)
	})
}

func TestWorkspacePersonalAccessRequiresActiveOwner(t *testing.T) {
	for _, action := range []string{"remove", "erase"} {
		t.Run(action, func(t *testing.T) { personalLifecycle(t, action) })
	}
}

func personalLifecycle(t *testing.T, action string) {
	t.Helper()
	app := harness.StartOSSApp(t, harness.WithNoviceOSSDefaults(), harness.WithPlainHTTP())
	app.Flags.ReplaceSnapshot(nil, []flags.ReleaseRule{{Key: "workspace.enabled", Scope: flags.ScopeTenant, Enabled: true, RolloutBasisPt: flags.MaxRolloutBasisPoints}}, nil)
	a, b := app.NewBrowser(t), app.NewBrowser(t)
	admin := registerPasswordUser(t, a, "admin@example.com", selfHostInitialPassword, "Admin", "")
	tenant := admin.GetActiveTenantId()
	asAdmin := func() context.Context { return harness.BrowserTenantContext(t.Context(), a, tenant) }
	invite, err := a.CreateTenantInvitation(asAdmin(), &iamv1.CreateTenantInvitationRequest{Email: "device@example.com", Role: string(iam.RoleMember)})
	member := registerPasswordUser(t, b, "device@example.com", selfHostMemberPassword, "Member", extractInviteToken(t, harness.Must(t, invite, err).GetManualInvitePath()))
	asMember := func() context.Context { return harness.BrowserTenantContext(t.Context(), b, tenant) }
	ar, br := rpckit.NewClient(a.Client, app.Public.URL), rpckit.NewClient(b.Client, app.Public.URL)
	other, owner := workspacev1connect.NewWorkspaceServiceClient(ar), workspacev1connect.NewWorkspaceServiceClient(br)
	created, err := owner.CreateWorkspace(asMember(), &pb.CreateWorkspaceRequest{Name: "personal"})
	item := harness.Must(t, created, err).GetWorkspace()
	if item.GetOwnership() != pb.WorkspaceOwnership_WORKSPACE_OWNERSHIP_PERSONAL {
		t.Fatal("default is not private")
	}
	id := item.GetId()
	get := &pb.GetWorkspaceRequest{WorkspaceId: id}
	_, err = other.GetWorkspace(asAdmin(), get)
	harness.AssertCode(t, err, connect.CodeNotFound, ws.CodeNotFound)
	page, err := other.ListWorkspaces(asAdmin(), &pb.ListWorkspacesRequest{})
	if len(harness.Must(t, page, err).GetItems()) != 0 {
		t.Fatal("tenant owner discovered private device")
	}
	issue := &pb.IssueWorkspaceCredentialRequest{WorkspaceId: id}
	_, err = other.IssueWorkspaceCredential(asAdmin(), issue)
	harness.AssertCode(t, err, connect.CodeNotFound, ws.CodeNotFound)
	issued, err := owner.IssueWorkspaceCredential(asMember(), issue)
	harness.Must(t, issued, err)
	revoke := &pb.RevokeWorkspaceCredentialRequest{CredentialId: issued.GetCredential().GetId()}
	_, err = other.RevokeWorkspaceCredential(asAdmin(), revoke)
	harness.AssertCode(t, err, connect.CodeNotFound, ws.CodeNotFound)
	grant := func(user string, level pb.WorkspaceAccessLevel) error {
		_, e := owner.SetWorkspaceAccess(asMember(), &pb.SetWorkspaceAccessRequest{WorkspaceId: id, UserId: user, Access: level})
		return e
	}
	harness.AssertCode(t, grant(iam.NewUserID().String(), pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_WRITE), connect.CodePermissionDenied, authctx.CodeForbidden)
	for _, level := range []pb.WorkspaceAccessLevel{
		pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_READ,
		pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_WRITE,
		pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_EXECUTE,
		pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_WRITE_EXECUTE,
		pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_NONE,
		pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_INHERIT,
	} {
		harness.AssertCode(t, grant(admin.GetUser().GetId(), level), connect.CodePermissionDenied, authctx.CodeForbidden)
	}
	pg := app.Stack.DB.OpenSuperuser(t)
	aid, err := iam.ParseUserID(admin.GetUser().GetId())
	if err != nil {
		t.Fatal(err)
	}
	wid, err := ws.ParseWorkspaceID(id)
	if err != nil {
		t.Fatal(err)
	}
	harness.AssertCount(t, pg.QueryRow(t.Context(), `SELECT count(*) FROM public.ws_workspace_grants WHERE workspace_id=$1`, wid.UUID()), 0)
	detail, err := owner.GetWorkspace(asMember(), get)
	if got := harness.Must(t, detail, err).GetWorkspace(); !proto.Equal(item, got) {
		t.Fatal("rejected access changes modified the personal registration")
	}
	mine, err := owner.ListWorkspaces(asMember(), &pb.ListWorkspacesRequest{})
	if items := harness.Must(t, mine, err).GetItems(); len(items) != 1 || !proto.Equal(item, items[0]) {
		t.Fatal("owner list and detail disagree")
	}
	_, err = other.GetWorkspace(asAdmin(), get)
	harness.AssertCode(t, err, connect.CodeNotFound, ws.CodeNotFound)
	_, err = other.SetWorkspaceAccess(asAdmin(), &pb.SetWorkspaceAccessRequest{WorkspaceId: id, UserId: member.GetUser().GetId(), Access: pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_WRITE})
	harness.AssertCode(t, err, connect.CodeNotFound, ws.CodeNotFound)
	team, err := other.CreateWorkspace(asAdmin(), &pb.CreateWorkspaceRequest{Name: "team", Ownership: pb.WorkspaceOwnership_WORKSPACE_OWNERSHIP_TENANT})
	harness.Must(t, team, err)
	extra, err := other.CreateWorkspace(asAdmin(), &pb.CreateWorkspaceRequest{Name: "private"})
	extraID := harness.Must(t, extra, err).GetWorkspace().GetId()
	page, err = other.ListWorkspaces(asAdmin(), &pb.ListWorkspacesRequest{PageSize: 1})
	if items := harness.Must(t, page, err).GetItems(); len(items) != 1 || items[0].GetId() != extraID || page.GetNextPageToken() == "" {
		t.Fatal("missing own registration or team machine")
	}
	next := &pb.ListWorkspacesRequest{PageSize: 1, PageToken: page.GetNextPageToken()}
	_, err = owner.ListWorkspaces(asMember(), next)
	harness.AssertCode(t, err, connect.CodeInvalidArgument, pagination.CodeInvalidPageToken)
	key, err := a.CreateTenantAPIKey(asAdmin(), &iamv1.CreateTenantAPIKeyRequest{Name: "team inventory", Scopes: []string{string(ws.PermRead), string(ws.PermTeam)}})
	machine := workspacev1connect.NewWorkspaceServiceClient(rpckit.NewClient(app.Public.Client(), app.Public.URL))
	inventory, err := machine.ListWorkspaces(harness.MachineContext(t.Context(), harness.Must(t, key, err).GetRawKey(), tenant), &pb.ListWorkspacesRequest{})
	if items := harness.Must(t, inventory, err).GetItems(); len(items) != 1 || items[0].GetId() != team.GetWorkspace().GetId() {
		t.Fatal("key inherited personal access")
	}
	root := t.TempDir()
	if err = os.WriteFile(filepath.Join(root, "marker"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &memohdFixture{app: app, owner: owner, processes: workspacev1connect.NewProcessServiceClient(br), asOwner: asMember, workspaceID: id, credential: issued, bin: buildWorkspaceBinary(t, "./daemon/memohd"), stateDir: t.TempDir(), pg: pg}
	daemon := f.startAt(t, app.Public.URL, "--file-root", root, "--workdir", root)
	terminal := f.runToEnd(t, daemon, "echo", "original")
	tid, err := iam.ParseTenantID(tenant)
	if err != nil {
		t.Fatal(err)
	}
	uid, err := iam.ParseUserID(member.GetUser().GetId())
	if err != nil {
		t.Fatal(err)
	}
	api := app.Assembly.Workspace.API()
	otherSession := authctxtest.WithCustomer(t.Context(), aid.UUID(), tid.UUID(), ws.DefaultOwnerPermissions()...)
	_, err = api.Open(otherSession, wid)
	_ = apperrtest.RequireCode(t, err, ws.CodeNotFound)
	_, err = other.GetWorkspaceCredential(asAdmin(), &pb.GetWorkspaceCredentialRequest{WorkspaceId: id})
	harness.AssertCode(t, err, connect.CodeNotFound, ws.CodeNotFound)
	intruder := workspacev1connect.NewProcessServiceClient(ar)
	_, err = intruder.GetProcess(asAdmin(), &pb.GetProcessRequest{WorkspaceId: id, ProcessRef: terminal.GetRef()})
	harness.AssertCode(t, err, connect.CodeNotFound, ws.CodeNotFound)
	_, err = intruder.SpawnProcess(asAdmin(), &pb.SpawnProcessRequest{WorkspaceId: id, Argv: []string{"touch", "unexpected"}})
	harness.AssertCode(t, err, connect.CodeNotFound, ws.CodeNotFound)
	ctx, cancel := context.WithTimeout(authctxtest.WithCustomer(t.Context(), uid.UUID(), tid.UUID(), ws.PermRead, ws.PermWrite, ws.PermExecute), 20*time.Second)
	defer cancel()
	opened, err := api.Open(ctx, wid)
	if err != nil {
		t.Fatal(err)
	}
	if data, e := opened.Files().ReadFile(ctx, "marker"); e != nil || string(data) != "ok" {
		t.Fatal("owner's read failed", e)
	}
	if _, err = opened.Files().ReadFile(otherSession, "marker"); err == nil {
		t.Fatal("owner's handle leaked file access")
	}
	if _, err = opened.Attach(otherSession, ws.ProcessRef(terminal.GetRef()), nil); err == nil {
		t.Fatal("owner's handle leaked process access")
	}
	after, err := other.ListWorkspaces(asAdmin(), next)
	if items := harness.Must(t, after, err).GetItems(); len(items) != 1 || items[0].GetId() != team.GetWorkspace().GetId() || after.GetNextPageToken() != "" {
		t.Fatal("private registration leaked into the next page")
	}
	if f.processCount(t) != 1 {
		t.Fatal("unauthorized process registered")
	}
	prepared := opened.Command("touch", "unexpected")
	res, err := owner.RevokeWorkspaceCredential(asMember(), revoke)
	harness.Must(t, res, err)
	observer := requireProcessCapability[ws.EnvironmentReader](t, opened)
	if _, err = observer.Environment(ctx); err != nil {
		t.Fatal(err)
	}
	replacement, err := owner.IssueWorkspaceCredential(asMember(), issue)
	harness.Must(t, replacement, err)
	kept, err := other.IssueWorkspaceCredential(asAdmin(), &pb.IssueWorkspaceCredentialRequest{WorkspaceId: team.GetWorkspace().GetId()})
	harness.Must(t, kept, err)
	shared, err := other.SetWorkspaceAccess(asAdmin(), &pb.SetWorkspaceAccessRequest{WorkspaceId: team.GetWorkspace().GetId(), UserId: member.GetUser().GetId(), Access: pb.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_READ})
	harness.Must(t, shared, err)
	if action == "erase" {
		browserCtx := harness.BrowserContext(t.Context(), b)
		verified, e := b.VerifyStepUp(browserCtx, &iamv1.VerifyStepUpRequest{Password: selfHostMemberPassword})
		harness.Must(t, verified, e)
		deleted, e := b.DeleteMyAccount(browserCtx, &iamv1.DeleteMyAccountRequest{})
		harness.Must(t, deleted, e)
	} else {
		removed, e := a.RemoveTenantMember(asAdmin(), &iamv1.RemoveTenantMemberRequest{UserId: member.GetUser().GetId()})
		harness.Must(t, removed, e)
	}
	if _, err = observer.Environment(ctx); err == nil {
		t.Fatal("owner handle survived membership removal")
	}
	if _, err = prepared.Spawn(ctx); err == nil {
		t.Fatal("prepared command survived membership removal")
	}
	_, err = other.GetWorkspace(asAdmin(), get)
	harness.AssertCode(t, err, connect.CodeNotFound, ws.CodeNotFound)
	visible, err := other.ListWorkspaces(asAdmin(), &pb.ListWorkspacesRequest{PageSize: 2})
	if items := harness.Must(t, visible, err).GetItems(); len(items) != 2 || items[0].GetId() != extraID || items[1].GetId() != team.GetWorkspace().GetId() || visible.GetNextPageToken() != "" {
		t.Fatal("departed owner's registration affected pagination")
	}
	_, _, err = openWorkspaceLink(t, app, replacement.GetToken(), id)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, ws.CodeCredentialRevoked)
	remaining, err := other.GetWorkspaceCredential(asAdmin(), &pb.GetWorkspaceCredentialRequest{WorkspaceId: team.GetWorkspace().GetId()})
	if harness.Must(t, remaining, err).GetCredential().GetId() != kept.GetCredential().GetId() {
		t.Fatal("unrelated credential changed")
	}
	harness.AssertCount(t, f.pg.QueryRow(t.Context(), `SELECT count(*) FROM public.ws_workspace_grants`), 0)
}
