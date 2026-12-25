package e2e_test

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

// bearerRoundTripper sets the credential on the WebSocket handshake.
type bearerRoundTripper struct{ token string }

func TestWorkspaceRegistrationPagesStayWithinTenant(t *testing.T) {
	app := harness.StartOSSApp(t, harness.WithNoviceOSSDefaults(), harness.WithPlainHTTP(), harness.WithConfigMutator(func(cfg *bootstrap.APIConfig) {
		cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
		cfg.IAM.Admission.OpenSignup = true
	}))
	app.Flags.ReplaceSnapshot(nil, []flags.ReleaseRule{{
		Key: "workspace.enabled", Scope: flags.ScopeTenant, Enabled: true, RolloutBasisPt: flags.MaxRolloutBasisPoints,
	}}, nil)
	owner := func(name string) (workspacev1connect.WorkspaceServiceClient, context.Context, string) {
		t.Helper()
		b := app.NewBrowser(t)
		registration := registerPasswordUser(t, b, name+"@example.com", selfHostInitialPassword, name, "")
		return workspacev1connect.NewWorkspaceServiceClient(rpckit.NewClient(b.Client, app.Public.URL)), harness.BrowserTenantContext(t.Context(), b, registration.GetActiveTenantId()), registration.GetUser().GetId()
	}
	client, ctx, _ := owner("workspace-first")
	other, otherCtx, foreignUser := owner("workspace-second")
	names := []string{"laptop", "builder", "server"}
	ids := make([]string, 0, len(names))
	for _, name := range names {
		created, err := client.CreateWorkspace(ctx, &workspacev1.CreateWorkspaceRequest{Ownership: workspacev1.WorkspaceOwnership_WORKSPACE_OWNERSHIP_TENANT, Name: name})
		ids = append(ids, harness.Must(t, created, err).GetWorkspace().GetId())
	}
	slices.Sort(ids)
	foreign, err := other.CreateWorkspace(otherCtx, &workspacev1.CreateWorkspaceRequest{Ownership: workspacev1.WorkspaceOwnership_WORKSPACE_OWNERSHIP_TENANT, Name: "other"})
	foreignID := harness.Must(t, foreign, err).GetWorkspace().GetId()
	_, err = client.SetWorkspaceAccess(ctx, &workspacev1.SetWorkspaceAccessRequest{WorkspaceId: ids[0], UserId: foreignUser, Access: workspacev1.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_WRITE})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	_, err = client.SetWorkspaceAccess(ctx, &workspacev1.SetWorkspaceAccessRequest{WorkspaceId: foreignID, UserId: foreignUser, Access: workspacev1.WorkspaceAccessLevel_WORKSPACE_ACCESS_LEVEL_READ})
	harness.AssertCode(t, err, connect.CodeNotFound, workspacepub.CodeNotFound)
	first, err := client.ListWorkspaces(ctx, &workspacev1.ListWorkspacesRequest{PageSize: 2})
	items := harness.Must(t, first, err).GetItems()
	if len(items) != 2 || items[0].GetId() != ids[2] || items[1].GetId() != ids[1] || first.GetNextPageToken() == "" || first.GetPrevPageToken() != "" {
		t.Fatal("wrong first page")
	}
	for _, item := range items {
		if item.GetLifecycle() != workspacev1.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_REGISTERED || item.GetEnvironment().GetAvailability() != workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_OFFLINE {
			t.Fatal("registration was confused with connectivity")
		}
	}
	next := &workspacev1.ListWorkspacesRequest{PageToken: first.GetNextPageToken(), PageSize: 2}
	last, err := client.ListWorkspaces(ctx, next)
	items = harness.Must(t, last, err).GetItems()
	if len(items) != 1 || items[0].GetId() != ids[0] || last.GetNextPageToken() != "" || last.GetPrevPageToken() == "" {
		t.Fatal("wrong final page")
	}
	back, err := client.ListWorkspaces(ctx, &workspacev1.ListWorkspacesRequest{PageSize: 2, PageToken: last.GetPrevPageToken()})
	items = harness.Must(t, back, err).GetItems()
	if len(items) != 2 || items[0].GetId() != ids[2] || items[1].GetId() != ids[1] || back.GetPrevPageToken() != "" {
		t.Fatal("backwards traversal changed the order")
	}
	page, err := other.ListWorkspaces(otherCtx, &workspacev1.ListWorkspacesRequest{})
	if got := harness.Must(t, page, err).GetItems(); len(got) != 1 || got[0].GetId() != foreignID {
		t.Fatal("unexpected registrations in the second tenant")
	}
	_, err = other.ListWorkspaces(otherCtx, next)
	harness.AssertCode(t, err, connect.CodeInvalidArgument, pagination.CodeInvalidPageToken)
	_, err = client.ListWorkspaces(ctx, &workspacev1.ListWorkspacesRequest{PageSize: -1})
	harness.AssertCode(t, err, connect.CodeInvalidArgument, pagination.CodeInvalidPageSize)
}

// TestWorkspaceCredentialThroughThePublicListener issues, uses, and revokes a
// Workspace credential against the assembled server.
func TestWorkspaceCredentialThroughThePublicListener(t *testing.T) {
	app := harness.StartOSSApp(t, harness.WithNoviceOSSDefaults(), harness.WithPlainHTTP())
	app.Flags.ReplaceSnapshot(nil, []flags.ReleaseRule{{
		Key: "workspace.enabled", Scope: flags.ScopeTenant, Enabled: true, RolloutBasisPt: flags.MaxRolloutBasisPoints,
	}}, nil)
	browser := app.NewBrowser(t)
	tenant := registerPasswordUser(t, browser, "workspace-owner@example.com", selfHostInitialPassword, "Workspace Owner", "").GetActiveTenantId()
	owner := workspacev1connect.NewWorkspaceServiceClient(rpckit.NewClient(browser.Client, app.Public.URL))
	asOwner := func() context.Context { return harness.BrowserTenantContext(t.Context(), browser, tenant) }

	created, err := owner.CreateWorkspace(asOwner(), &workspacev1.CreateWorkspaceRequest{Ownership: workspacev1.WorkspaceOwnership_WORKSPACE_OWNERSHIP_TENANT, Name: "builder"})
	workspaceID := harness.Must(t, created, err).GetWorkspace().GetId()
	const teammate = "workspace-member@example.com"
	invite, err := browser.CreateTenantInvitation(asOwner(), &iamv1.CreateTenantInvitationRequest{Email: teammate, Role: string(iampub.RoleMember)})
	member := app.NewBrowser(t)
	joined := registerPasswordUser(t, member, teammate, selfHostMemberPassword, "Workspace Member", extractInviteToken(t, harness.Must(t, invite, err).GetManualInvitePath()))
	if joined.GetActiveTenantId() != tenant {
		t.Fatal("member did not join the workspace tenant")
	}
	memberClient := workspacev1connect.NewWorkspaceServiceClient(rpckit.NewClient(member.Client, app.Public.URL))
	memberCtx := harness.BrowserTenantContext(t.Context(), member, tenant)
	hidden, err := memberClient.ListWorkspaces(memberCtx, &workspacev1.ListWorkspacesRequest{})
	if len(harness.Must(t, hidden, err).GetItems()) != 0 {
		t.Fatal("team registration visible to member")
	}
	_, err = memberClient.GetWorkspace(memberCtx, &workspacev1.GetWorkspaceRequest{WorkspaceId: workspaceID})
	harness.AssertCode(t, err, connect.CodeNotFound, workspacepub.CodeNotFound)
	_, err = memberClient.CreateWorkspace(memberCtx, &workspacev1.CreateWorkspaceRequest{Ownership: workspacev1.WorkspaceOwnership_WORKSPACE_OWNERSHIP_TENANT, Name: "not allowed"})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)

	issueResp, err := owner.IssueWorkspaceCredential(asOwner(), &workspacev1.IssueWorkspaceCredentialRequest{WorkspaceId: workspaceID})
	issued := harness.Must(t, issueResp, err)

	// The credential opens the link and nothing else.
	machine := workspacev1connect.NewWorkspaceServiceClient(rpckit.NewClient(app.Public.Client(), app.Public.URL))
	_, err = machine.GetWorkspace(harness.MachineContext(t.Context(), issued.GetToken(), ""), &workspacev1.GetWorkspaceRequest{WorkspaceId: workspaceID})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	_, err = machine.ListWorkspaces(harness.MachineContext(t.Context(), issued.GetToken(), ""), &workspacev1.ListWorkspacesRequest{})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	_, err = harness.NewPublicClients(app.Public.Client(), app.Public.URL).GetMe(harness.MachineContext(t.Context(), issued.GetToken(), ""), &iamv1.GetMeRequest{})
	if err == nil {
		t.Fatal("a Workspace credential read an account")
	}

	link, welcome, err := openWorkspaceLink(t, app, issued.GetToken(), workspaceID)
	if err != nil || welcome.GetWelcome().GetStartSequence() == 0 {
		t.Fatalf("open link = (%+v, %v), want a Welcome", welcome, err)
	}
	revokeResp, err := owner.RevokeWorkspaceCredential(asOwner(), &workspacev1.RevokeWorkspaceCredentialRequest{CredentialId: issued.GetCredential().GetId()})
	if harness.Must(t, revokeResp, err).GetCredential().GetRevokedAt() == nil {
		t.Fatal("revoked credential has no revocation time")
	}
	msg, err := link.Receive()
	if err != nil || msg.GetClose().GetReason() != linkv1.CloseReason_CLOSE_REASON_REVOKED {
		t.Fatalf("message after revocation = (%+v, %v), want Close(revoked)", msg, err)
	}
	_, _, err = openWorkspaceLink(t, app, issued.GetToken(), workspaceID)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, workspacepub.CodeCredentialRevoked)

	readKey, err := browser.CreateTenantAPIKey(asOwner(), &iamv1.CreateTenantAPIKeyRequest{Name: "inventory", Scopes: []string{string(workspacepub.PermRead), string(workspacepub.PermTeam)}})
	readCtx := harness.MachineContext(t.Context(), harness.Must(t, readKey, err).GetRawKey(), tenant)
	page, err := machine.ListWorkspaces(readCtx, &workspacev1.ListWorkspacesRequest{})
	if items := harness.Must(t, page, err).GetItems(); len(items) != 1 || items[0].GetId() != workspaceID {
		t.Fatal("read-only client could not discover the registration")
	}
	_, err = machine.CreateWorkspace(readCtx, &workspacev1.CreateWorkspaceRequest{Ownership: workspacev1.WorkspaceOwnership_WORKSPACE_OWNERSHIP_TENANT, Name: "not allowed"})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)

	registerKey, err := browser.CreateTenantAPIKey(asOwner(), &iamv1.CreateTenantAPIKeyRequest{Name: "registration", Scopes: []string{string(workspacepub.PermTeam), string(workspacepub.PermManage)}})
	registerCtx := harness.MachineContext(t.Context(), harness.Must(t, registerKey, err).GetRawKey(), tenant)
	_, err = machine.CreateWorkspace(registerCtx, &workspacev1.CreateWorkspaceRequest{Name: "must not be personal"})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	team, err := machine.CreateWorkspace(registerCtx, &workspacev1.CreateWorkspaceRequest{Name: "shared", Ownership: workspacev1.WorkspaceOwnership_WORKSPACE_OWNERSHIP_TENANT})
	teamID := harness.Must(t, team, err).GetWorkspace().GetId()
	_, err = machine.IssueWorkspaceCredential(registerCtx, &workspacev1.IssueWorkspaceCredentialRequest{WorkspaceId: teamID})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeCustomerOnly)

	// A tenant API key cannot open the daemon link.
	scopes := make([]string, 0, 2)
	for _, permission := range []authctx.Permission{iampub.PermTenantRead, workspacepub.PermWrite} {
		scopes = append(scopes, string(permission))
	}
	key, err := browser.CreateTenantAPIKey(asOwner(), &iamv1.CreateTenantAPIKeyRequest{Name: "automation", Scopes: scopes})
	// An existing mixed-scope key remains valid for its independent IAM scopes.
	// A workspace action alone never implies access to the tenant's machines.
	automation := harness.Must(t, key, err).GetRawKey()
	processes := workspacev1connect.NewProcessServiceClient(rpckit.NewClient(app.Public.Client(), app.Public.URL))
	_, err = processes.SpawnProcess(harness.MachineContext(t.Context(), automation, tenant), &workspacev1.SpawnProcessRequest{WorkspaceId: teamID, Argv: []string{"true"}})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	_, _, err = openWorkspaceLink(t, app, automation, workspaceID)
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	_, err = browser.CreateTenantAPIKey(asOwner(), &iamv1.CreateTenantAPIKeyRequest{Name: "daemon", Scopes: []string{string(workspacepub.PermConnect)}})
	if err == nil {
		t.Fatal("a tenant API key was granted the link permission")
	}
}

func openWorkspaceLink(t *testing.T, app *harness.OSSApp, token, workspaceID string) (linkv1connect.LinkServiceConnectClientStream, *linkv1.ConnectResponse, error) {
	t.Helper()
	httpClient := *app.Public.Client()
	httpClient.Transport = bearerRoundTripper{token: token}
	stream, err := linkv1connect.NewLinkServiceClient(rpckit.NewClient(&httpClient, app.Public.URL, connecthttp.WithWebSocket())).Connect(t.Context())
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	_ = stream.Send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Handshake{Handshake: &linkv1.Handshake{WorkspaceId: workspaceID, InstanceId: "instance", ProtocolVersion: linkv1.ProtocolVersion_PROTOCOL_VERSION_EXECUTION_TIMEOUT}}})
	msg, err := stream.Receive()
	return stream, msg, err
}

func (b bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+b.token)
	return http.DefaultTransport.RoundTrip(req)
}
