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

func TestWorkspaceMembershipAndCredentialScopes(t *testing.T) {
	f := newMemohdFixture(t)
	tenant, id := f.workspaceIDs(t)
	browser, uid := inviteWorkspaceMember(t, f.app, f.browser, f.tenant, "operator")
	asMember := harness.BrowserTenantContext(t.Context(), browser, f.tenant)
	setRole := func(role iam.Role) {
		t.Helper()
		updated, err := f.browser.UpdateTenantMemberRole(f.asOwner(), &iamv1.UpdateTenantMemberRoleRequest{UserId: uid.String(), Role: string(role)})
		if harness.Must(t, updated, err).GetMember().GetRole() != string(role) {
			t.Fatal("tenant role did not change")
		}
	}
	setRole(iam.RoleAdmin)
	key, err := browser.CreateTenantAPIKey(asMember, &iamv1.CreateTenantAPIKeyRequest{Name: "automation", Scopes: []string{string(ws.PermUse)}})
	harness.Must(t, key, err)
	pat, err := browser.CreatePersonalAccessToken(harness.BrowserContext(t.Context(), browser), &iamv1.CreatePersonalAccessTokenRequest{
		Name: "automation", ScopedTenantId: f.tenant, Scopes: []string{string(ws.PermUse)},
	})
	harness.Must(t, pat, err)
	keyCtx := harness.MachineContext(t.Context(), key.GetRawKey(), f.tenant)
	patCtx := harness.MachineContext(t.Context(), pat.GetRawToken(), f.tenant)
	narrowKey, err := browser.CreateTenantAPIKey(asMember, &iamv1.CreateTenantAPIKeyRequest{Name: "tenant only", Scopes: []string{string(iam.PermTenantRead)}})
	noWorkspaceKey := harness.MachineContext(t.Context(), harness.Must(t, narrowKey, err).GetRawKey(), f.tenant)
	login := authctxtest.WithCustomer(t.Context(), uid.UUID(), tenant.UUID(), ws.PermUse)
	api := f.app.Assembly.Workspace.API()
	opened, err := api.Open(login, id)
	if err != nil {
		t.Fatal(err)
	}
	reader := requireProcessCapability[ws.EnvironmentReader](t, opened)
	prepared := opened.Command("true")
	setRole(iam.RoleMember)
	registry := workspacev1connect.NewWorkspaceServiceClient(rpckit.NewClient(browser.Client, f.app.Public.URL))
	renamed, err := registry.RenameWorkspace(asMember, &pb.RenameWorkspaceRequest{WorkspaceId: f.workspaceID, Name: "renamed"})
	if harness.Must(t, renamed, err).GetWorkspace().GetName() != "renamed" {
		t.Fatal("ordinary member could not rename an existing registration")
	}
	if _, err = reader.Environment(login); err != nil {
		t.Fatal("role change invalidated a member handle", err)
	}
	_, err = prepared.Spawn(login)
	if !errors.Is(err, ws.ErrWorkspaceOffline) {
		t.Fatalf("member's prepared command on an offline machine: %v", err)
	}
	_, err = api.Open(login, ws.NewWorkspaceID())
	_ = apperrtest.RequireCode(t, err, ws.CodeNotFound)
	machine := rpckit.NewClient(f.app.Public.Client(), f.app.Public.URL)
	catalog := workspacev1connect.NewWorkspaceServiceClient(machine)
	control := workspacev1connect.NewProcessControlServiceClient(machine)
	history := workspacev1connect.NewExecutionServiceClient(machine)
	lookup := &pb.GetWorkspaceRequest{WorkspaceId: f.workspaceID}
	narrow, err := browser.CreatePersonalAccessToken(harness.BrowserContext(t.Context(), browser), &iamv1.CreatePersonalAccessTokenRequest{
		Name: "tenant only", ScopedTenantId: f.tenant, Scopes: []string{string(iam.PermTenantRead)},
	})
	unscoped := harness.MachineContext(t.Context(), harness.Must(t, narrow, err).GetRawToken(), f.tenant)
	// Keep the process alive until the start is confirmed. A short command
	// could otherwise report its result before the start reply arrives.
	req := &pb.SpawnProcessRequest{
		WorkspaceId:  f.workspaceID,
		Script:       `stty -echo; memoh tool list --json; IFS= read -r line; printf '%s\n' "$line"`,
		TimeoutNanos: int64(30 * time.Second),
	}
	for _, denied := range []context.Context{unscoped, noWorkspaceKey} {
		_, err = catalog.GetWorkspace(denied, lookup)
		harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
		_, err = control.SpawnProcess(denied, req)
		harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	}
	if f.processCount(t) != 0 {
		t.Fatal("offline or denied command created an execution")
	}
	daemon := f.start(t)
	requireProcessExit(t, f.runToEnd(t, daemon, "true"), 0)
	operator := workspacev1connect.NewProcessControlServiceClient(rpckit.NewClient(browser.Client, f.app.Public.URL))
	for _, actor := range []struct {
		ctx   context.Context
		other context.Context
	}{{patCtx, keyCtx}, {keyCtx, patCtx}} {
		detail, e := catalog.GetWorkspace(actor.ctx, lookup)
		if harness.Must(t, detail, e).GetWorkspace().GetName() != "renamed" {
			t.Fatal("scoped credential lost access after a tenant role change")
		}
		started, e := control.SpawnProcess(actor.ctx, req)
		execution := harness.Must(t, started, e).GetProcess().GetExecutionId()
		if started.GetOutcome() != pb.OperationOutcome_OPERATION_OUTCOME_OK || !started.GetProcess().GetCanInput() {
			t.Fatal("machine start was not confirmed or not writable")
		}
		ready := awaitOutputContains(actor.ctx, t, control, f.workspaceID, execution, 0, "[\"help\",\"list\"]\n")
		if ready.eof || ready.sawGap {
			t.Fatalf("unexpected ready state before machine input: %+v", ready)
		}
		// Neither the issuing member nor their other credential is the initiator.
		input := &pb.SendInputRequest{WorkspaceId: f.workspaceID, ExecutionId: execution, Data: []byte("input\n")}
		_, e = operator.SendInput(asMember, input)
		harness.AssertCode(t, e, connect.CodePermissionDenied, authctx.CodeForbidden)
		_, e = control.SendInput(actor.other, input)
		harness.AssertCode(t, e, connect.CodePermissionDenied, authctx.CodeForbidden)
		memberView, e := operator.GetProcess(asMember, &pb.GetProcessRequest{WorkspaceId: f.workspaceID, ExecutionId: execution})
		if harness.Must(t, memberView, e).GetProcess().GetCanInput() {
			t.Fatal("issuing member saw can_input=true for machine execution")
		}
		sent, e := control.SendInput(actor.ctx, input)
		if harness.Must(t, sent, e).GetOutcome() != pb.OperationOutcome_OPERATION_OUTCOME_OK {
			t.Fatal("machine could not write its terminal")
		}
		f.requireToolOutput(t, execution, 0, "[\"help\",\"list\"]\ninput\n")
		summary, e := history.GetExecution(actor.ctx, &pb.GetExecutionRequest{WorkspaceId: f.workspaceID, ExecutionId: execution})
		if item := harness.Must(t, summary, e).GetExecution(); item.GetExecutionId() != execution || item.InitiatorId != nil {
			t.Fatal("machine execution exposed a user initiator")
		}
	}
	if f.processCount(t) != 3 {
		t.Fatal("expected one probe and one execution per credential")
	}
	removed, err := f.browser.RemoveTenantMember(f.asOwner(), &iamv1.RemoveTenantMemberRequest{UserId: uid.String()})
	harness.Must(t, removed, err)
	_, err = catalog.GetWorkspace(keyCtx, lookup)
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	_, err = catalog.GetWorkspace(patCtx, lookup)
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeTenantRequired)
	_, err = reader.Environment(login)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
}

func TestWorkspaceRechecksSuspendedMember(t *testing.T) {
	app := harness.StartOSSApp(t, harness.WithNoviceOSSDefaults(), harness.WithPlainHTTP())
	app.Flags.ReplaceSnapshot(nil, []flags.ReleaseRule{{Key: "workspace.enabled", Scope: flags.ScopeTenant, Enabled: true, RolloutBasisPt: flags.MaxRolloutBasisPoints}}, nil)
	admin := app.NewBrowser(t)
	tenant := registerPasswordUser(t, admin, "admin@example.com", selfHostInitialPassword, "Admin", "").GetActiveTenantId()
	browser, uid := inviteWorkspaceMember(t, app, admin, tenant, "operator")
	registry := workspacev1connect.NewWorkspaceServiceClient(rpckit.NewClient(browser.Client, app.Public.URL))
	created, err := registry.RegisterMachine(harness.BrowserTenantContext(t.Context(), browser, tenant), &pb.RegisterMachineRequest{Name: "device"})
	id, err := ws.ParseWorkspaceID(harness.Must(t, created, err).GetWorkspace().GetId())
	if err != nil {
		t.Fatal(err)
	}
	tid, err := iam.ParseTenantID(tenant)
	if err != nil {
		t.Fatal(err)
	}
	host := app.Assembly.IAM.HostAdminAdapter()
	adminRW := app.Stack.DB.OpenRolePools(t).AdminRW
	change := func(suspend bool) {
		t.Helper()
		if e := adminRW.WithinGlobalTx(t.Context(), nil, func(ctx context.Context, tx db.GlobalTx) error {
			if suspend {
				_, _, e := host.SuspendUserTx(ctx, tx, uid, time.Now().UTC())
				return e
			}
			_, e := host.UnsuspendUserTx(ctx, tx, uid, time.Now().UTC())
			return e
		}); e != nil {
			t.Fatal(e)
		}
	}
	ctx := authctxtest.WithCustomer(t.Context(), uid.UUID(), tid.UUID(), ws.PermUse)
	opened, err := app.Assembly.Workspace.API().Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	reader := requireProcessCapability[ws.EnvironmentReader](t, opened)
	change(true)
	_, err = reader.Environment(ctx)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	other := workspacev1connect.NewWorkspaceServiceClient(rpckit.NewClient(admin.Client, app.Public.URL))
	detail, err := other.GetWorkspace(harness.BrowserTenantContext(t.Context(), admin, tenant), &pb.GetWorkspaceRequest{WorkspaceId: id.String()})
	if !proto.Equal(harness.Must(t, detail, err).GetWorkspace(), created.GetWorkspace()) {
		t.Fatal("suspension changed another member's view of the registration")
	}
	change(false)
	if _, err = reader.Environment(ctx); err != nil {
		t.Fatal("reinstated member lost access", err)
	}
}

func TestWorkspaceSurvivesMemberDeparture(t *testing.T) {
	for _, action := range []string{"remove", "erase"} {
		t.Run(action, func(t *testing.T) { sharedMachineLifecycle(t, action) })
	}
}

func sharedMachineLifecycle(t *testing.T, action string) {
	t.Helper()
	app := harness.StartOSSApp(t, harness.WithNoviceOSSDefaults(), harness.WithRedis(), harness.WithPlainHTTP())
	app.Flags.ReplaceSnapshot(nil, []flags.ReleaseRule{{Key: "workspace.enabled", Scope: flags.ScopeTenant, Enabled: true, RolloutBasisPt: flags.MaxRolloutBasisPoints}}, nil)
	a := app.NewBrowser(t)
	admin := registerPasswordUser(t, a, "admin@example.com", selfHostInitialPassword, "Admin", "")
	tenant := admin.GetActiveTenantId()
	b, uid := inviteWorkspaceMember(t, app, a, tenant, "device")
	asAdmin := func() context.Context { return harness.BrowserTenantContext(t.Context(), a, tenant) }
	asMember := func() context.Context { return harness.BrowserTenantContext(t.Context(), b, tenant) }
	ar, br := rpckit.NewClient(a.Client, app.Public.URL), rpckit.NewClient(b.Client, app.Public.URL)
	other, member := workspacev1connect.NewWorkspaceServiceClient(ar), workspacev1connect.NewWorkspaceServiceClient(br)
	adminCredentials := workspacev1connect.NewMachineCredentialServiceClient(ar)
	credentials := workspacev1connect.NewMachineCredentialServiceClient(br)
	created, err := member.RegisterMachine(asMember(), &pb.RegisterMachineRequest{Name: "device"})
	item := harness.Must(t, created, err).GetWorkspace()
	id := item.GetId()
	get := &pb.GetWorkspaceRequest{WorkspaceId: id}
	detail, err := other.GetWorkspace(asAdmin(), get)
	if !proto.Equal(harness.Must(t, detail, err).GetWorkspace(), item) {
		t.Fatal("members saw different registrations")
	}
	issue := &pb.IssueWorkspaceCredentialRequest{WorkspaceId: id}
	issued, err := credentials.IssueWorkspaceCredential(asMember(), issue)
	harness.Must(t, issued, err)
	second, err := other.RegisterMachine(asAdmin(), &pb.RegisterMachineRequest{Name: "other"})
	secondID := harness.Must(t, second, err).GetWorkspace().GetId()
	kept, err := adminCredentials.IssueWorkspaceCredential(asAdmin(), &pb.IssueWorkspaceCredentialRequest{WorkspaceId: secondID})
	harness.Must(t, kept, err)
	page, err := other.ListWorkspaces(asAdmin(), &pb.ListWorkspacesRequest{PageSize: 1})
	if items := harness.Must(t, page, err).GetItems(); len(items) != 1 || items[0].GetId() != secondID || page.GetNextPageToken() == "" {
		t.Fatal("missing registration on the first page")
	}
	next := &pb.ListWorkspacesRequest{PageSize: 1, PageToken: page.GetNextPageToken()}
	_, err = member.ListWorkspaces(asMember(), next)
	harness.AssertCode(t, err, connect.CodeInvalidArgument, pagination.CodeInvalidPageToken)
	root := t.TempDir()
	if err = os.WriteFile(filepath.Join(root, "marker"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &memohdFixture{
		app: app, pg: app.Stack.DB.OpenSuperuser(t), workspaces: member, credentials: credentials,
		processes: workspacev1connect.NewProcessControlServiceClient(br), executions: workspacev1connect.NewExecutionServiceClient(br),
		asOwner: asMember, tenant: tenant,
		workspaceID: id, credential: issued, bin: buildWorkspaceBinary(t, "./daemon/memohd"), stateDir: t.TempDir(),
	}
	daemon := f.startAt(t, app.Public.URL, "--file-root", root, "--workdir", root)
	terminal := f.runToEnd(t, daemon, "echo original")
	requireProcessExit(t, terminal, 0)
	tid, wid := f.workspaceIDs(t)
	aid, err := iam.ParseUserID(admin.GetUser().GetId())
	if err != nil {
		t.Fatal(err)
	}
	api := app.Assembly.Workspace.API()
	otherSession := authctxtest.WithCustomer(t.Context(), aid.UUID(), tid.UUID(), ws.PermUse)
	ctx := authctxtest.WithCustomer(t.Context(), uid.UUID(), tid.UUID(), ws.PermUse)
	opened, err := api.Open(ctx, wid)
	if err != nil {
		t.Fatal(err)
	}
	if data, e := opened.Files().ReadFile(ctx, "marker"); e != nil || string(data) != "ok" {
		t.Fatal("member's read failed", e)
	}
	_, err = opened.Files().ReadFile(otherSession, "marker")
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	executionID := requireExecutionID(t, terminal.GetExecutionId())
	_, err = opened.Attach(otherSession, executionID, 0)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	observer := requireProcessCapability[ws.EnvironmentReader](t, opened)
	prepared := opened.Command("touch unexpected")
	if action == "erase" {
		browserCtx := harness.BrowserContext(t.Context(), b)
		verified, e := b.VerifyStepUp(browserCtx, &iamv1.VerifyStepUpRequest{Password: selfHostMemberPassword})
		harness.Must(t, verified, e)
		deleted, e := b.DeleteMyAccount(browserCtx, &iamv1.DeleteMyAccountRequest{})
		harness.Must(t, deleted, e)
	} else {
		removed, e := a.RemoveTenantMember(asAdmin(), &iamv1.RemoveTenantMemberRequest{UserId: uid.String()})
		harness.Must(t, removed, e)
	}
	_, err = observer.Environment(ctx)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = prepared.Spawn(ctx)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	_, err = api.Open(ctx, wid)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	after, err := other.ListWorkspaces(asAdmin(), next)
	if items := harness.Must(t, after, err).GetItems(); len(items) != 1 || items[0].GetId() != id || after.GetNextPageToken() != "" {
		t.Fatal("departure changed workspace pagination")
	}
	current, err := adminCredentials.GetWorkspaceCredential(asAdmin(), &pb.GetWorkspaceCredentialRequest{WorkspaceId: id})
	if got := harness.Must(t, current, err).GetCredential(); got.GetId() != issued.GetCredential().GetId() || got.GetRevokedAt() != nil {
		t.Fatal("departure revoked the machine credential")
	}
	control := workspacev1connect.NewProcessControlServiceClient(ar)
	previous, err := control.GetProcess(asAdmin(), &pb.GetProcessRequest{WorkspaceId: id, ExecutionId: terminal.GetExecutionId()})
	if !proto.Equal(harness.Must(t, previous, err).GetProcess(), terminal) {
		t.Fatal("departure changed the original result")
	}
	shared, err := api.Open(otherSession, wid)
	if err != nil {
		t.Fatal(err)
	}
	cmd := shared.Command("cat marker")
	out, err := cmd.Output(otherSession)
	adminExecutions := workspacev1connect.NewExecutionServiceClient(ar)
	if err != nil || string(out) != "ok" || executionCount(asAdmin(), t, adminExecutions, id) != 2 {
		t.Fatal("remaining member could not use the original machine", err)
	}
	defer cmd.Process.Detach()
	revoked, err := adminCredentials.RevokeWorkspaceCredential(asAdmin(), &pb.RevokeWorkspaceCredentialRequest{CredentialId: issued.GetCredential().GetId()})
	if harness.Must(t, revoked, err).GetCredential().GetRevokedAt() == nil || daemon.wait(t) != memohdExitNoPerm {
		t.Fatal("explicit revocation did not disconnect the machine")
	}
	replacement, err := adminCredentials.IssueWorkspaceCredential(asAdmin(), issue)
	if harness.Must(t, replacement, err).GetCredential().GetId() == issued.GetCredential().GetId() {
		t.Fatal("reissued credential kept the revoked identity")
	}
	_, _, err = openWorkspaceLink(t, app, issued.GetToken(), id)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, ws.CodeCredentialRevoked)
	_, welcome, err := openWorkspaceLink(t, app, replacement.GetToken(), id)
	if err != nil || welcome.GetWelcome().GetStartSequence() == 0 {
		t.Fatal("new credential failed to reconnect", err)
	}
	remaining, err := adminCredentials.GetWorkspaceCredential(asAdmin(), &pb.GetWorkspaceCredentialRequest{WorkspaceId: secondID})
	if harness.Must(t, remaining, err).GetCredential().GetId() != kept.GetCredential().GetId() {
		t.Fatal("unrelated credential changed")
	}
}
