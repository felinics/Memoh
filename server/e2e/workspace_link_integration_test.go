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
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

// bearerRoundTripper sets the credential on the WebSocket handshake.
type bearerRoundTripper struct{ token string }

func inviteWorkspaceMember(t *testing.T, app *harness.OSSApp, inviter harness.Browser, tenant, name string) (harness.Browser, iampub.UserID) {
	t.Helper()
	email := name + "@example.com"
	ctx := harness.BrowserTenantContext(t.Context(), inviter, tenant)
	invite, err := inviter.CreateTenantInvitation(ctx, &iamv1.CreateTenantInvitationRequest{Email: email, Role: string(iampub.RoleMember)})
	browser := app.NewBrowser(t)
	joined := registerPasswordUser(t, browser, email, selfHostMemberPassword, name, extractInviteToken(t, harness.Must(t, invite, err).GetManualInvitePath()))
	if joined.GetActiveTenantId() != tenant {
		t.Fatal("member did not join the workspace tenant")
	}
	uid, err := iampub.ParseUserID(joined.GetUser().GetId())
	if err != nil {
		t.Fatal(err)
	}
	return browser, uid
}

func TestWorkspaceRegistrationPagesStayWithinTenant(t *testing.T) {
	app := harness.StartOSSApp(t, harness.WithNoviceOSSDefaults(), harness.WithPlainHTTP(), harness.WithConfigMutator(func(cfg *bootstrap.APIConfig) {
		cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
		cfg.IAM.Admission.OpenSignup = true
	}))
	owner := func(name string) (*connect.Client, context.Context) {
		t.Helper()
		b := app.NewBrowser(t)
		registration := registerPasswordUser(t, b, name+"@example.com", selfHostInitialPassword, name, "")
		return rpckit.NewClient(b.Client, app.Public.URL), harness.BrowserTenantContext(t.Context(), b, registration.GetActiveTenantId())
	}
	localRPC, ctx := owner("workspace-first")
	otherRPC, otherCtx := owner("workspace-second")
	client := workspacev1connect.NewWorkspaceServiceClient(localRPC)
	other := workspacev1connect.NewWorkspaceServiceClient(otherRPC)
	names := []string{"laptop", "builder", "server"}
	ids := make([]string, 0, len(names))
	for _, name := range names {
		created, err := client.RegisterMachine(ctx, &workspacev1.RegisterMachineRequest{Name: name})
		ids = append(ids, harness.Must(t, created, err).GetWorkspace().GetId())
	}
	slices.Sort(ids)
	foreign, err := other.RegisterMachine(otherCtx, &workspacev1.RegisterMachineRequest{Name: "other"})
	foreignID := harness.Must(t, foreign, err).GetWorkspace().GetId()
	_, err = other.GetWorkspace(otherCtx, &workspacev1.GetWorkspaceRequest{WorkspaceId: ids[0]})
	harness.AssertCode(t, err, connect.CodeNotFound, workspacepub.CodeNotFound)
	_, err = client.RenameWorkspace(ctx, &workspacev1.RenameWorkspaceRequest{WorkspaceId: foreignID, Name: "cross-tenant"})
	harness.AssertCode(t, err, connect.CodeNotFound, workspacepub.CodeNotFound)
	credentials := workspacev1connect.NewMachineCredentialServiceClient(localRPC)
	foreignCredentials := workspacev1connect.NewMachineCredentialServiceClient(otherRPC)
	issue := &workspacev1.IssueWorkspaceCredentialRequest{WorkspaceId: foreignID}
	_, err = credentials.IssueWorkspaceCredential(ctx, issue)
	harness.AssertCode(t, err, connect.CodeNotFound, workspacepub.CodeNotFound)
	issued, err := foreignCredentials.IssueWorkspaceCredential(otherCtx, issue)
	credentialID := harness.Must(t, issued, err).GetCredential().GetId()
	_, err = credentials.RevokeWorkspaceCredential(ctx, &workspacev1.RevokeWorkspaceCredentialRequest{CredentialId: credentialID})
	harness.AssertCode(t, err, connect.CodeNotFound, workspacepub.CodeNotFound)
	current, err := foreignCredentials.GetWorkspaceCredential(otherCtx, &workspacev1.GetWorkspaceCredentialRequest{WorkspaceId: foreignID})
	if got := harness.Must(t, current, err).GetCredential(); got.GetId() != credentialID || got.GetRevokedAt() != nil {
		t.Fatal("cross-tenant request affected the machine credential")
	}
	first, err := client.ListWorkspaces(ctx, &workspacev1.ListWorkspacesRequest{PageSize: 2})
	items := harness.Must(t, first, err).GetItems()
	if len(items) != 2 || items[0].GetId() != ids[2] || items[1].GetId() != ids[1] || first.GetNextPageToken() == "" || first.GetPrevPageToken() != "" {
		t.Fatal("wrong first page")
	}
	for _, item := range items {
		if item.GetLifecycle() != workspacev1.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_REGISTERED ||
			item.GetEnvironment().GetAvailability() != workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_OFFLINE {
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
	if got := harness.Must(t, page, err).GetItems(); len(got) != 1 || got[0].GetId() != foreignID || got[0].GetName() != "other" {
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
	app := harness.StartOSSApp(t, harness.WithNoviceOSSDefaults(), harness.WithRedis(), harness.WithPlainHTTP())
	browser := app.NewBrowser(t)
	tenant := registerPasswordUser(t, browser, "workspace-owner@example.com", selfHostInitialPassword, "Workspace Owner", "").GetActiveTenantId()
	ownerRPC := rpckit.NewClient(browser.Client, app.Public.URL)
	owner := workspacev1connect.NewWorkspaceServiceClient(ownerRPC)
	credentials := workspacev1connect.NewMachineCredentialServiceClient(ownerRPC)
	asOwner := func() context.Context { return harness.BrowserTenantContext(t.Context(), browser, tenant) }

	created, err := owner.RegisterMachine(asOwner(), &workspacev1.RegisterMachineRequest{Name: "builder", OwnerScope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT})
	workspaceID := harness.Must(t, created, err).GetWorkspace().GetId()
	member, _ := inviteWorkspaceMember(t, app, browser, tenant, "workspace-member")
	memberClient := workspacev1connect.NewWorkspaceServiceClient(rpckit.NewClient(member.Client, app.Public.URL))
	memberCtx := harness.BrowserTenantContext(t.Context(), member, tenant)
	visible, err := memberClient.ListWorkspaces(memberCtx, &workspacev1.ListWorkspacesRequest{})
	if items := harness.Must(t, visible, err).GetItems(); len(items) != 1 || items[0].GetId() != workspaceID {
		t.Fatal("new member did not see the existing machine")
	}
	detail, err := memberClient.GetWorkspace(memberCtx, &workspacev1.GetWorkspaceRequest{WorkspaceId: workspaceID})
	if harness.Must(t, detail, err).GetWorkspace().GetName() != "builder" {
		t.Fatal("member could not read the existing registration")
	}
	second, err := memberClient.RegisterMachine(memberCtx, &workspacev1.RegisterMachineRequest{Name: "laptop"})
	secondID := harness.Must(t, second, err).GetWorkspace().GetId()

	issueResp, err := credentials.IssueWorkspaceCredential(asOwner(), &workspacev1.IssueWorkspaceCredentialRequest{WorkspaceId: workspaceID})
	issued := harness.Must(t, issueResp, err)

	// The credential opens the link and nothing else.
	machineRPC := rpckit.NewClient(app.Public.Client(), app.Public.URL)
	machine := workspacev1connect.NewWorkspaceServiceClient(machineRPC)
	machineCredentials := workspacev1connect.NewMachineCredentialServiceClient(machineRPC)
	_, err = machine.GetWorkspace(harness.MachineContext(t.Context(), issued.GetToken(), ""), &workspacev1.GetWorkspaceRequest{WorkspaceId: workspaceID})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	_, err = machine.ListWorkspaces(harness.MachineContext(t.Context(), issued.GetToken(), ""), &workspacev1.ListWorkspacesRequest{})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	_, err = harness.NewPublicClients(app.Public.Client(), app.Public.URL).GetMe(harness.MachineContext(t.Context(), issued.GetToken(), ""), &iamv1.GetMeRequest{})
	if err == nil {
		t.Fatal("a Workspace credential read an account")
	}

	_, _, err = openWorkspaceLink(t, app, issued.GetToken(), secondID)
	harness.AssertCode(t, err, connect.CodePermissionDenied, workspacepub.CodeWorkspaceMismatch)
	checkLegacyLinkVersionRejected(t, app, issued.GetToken(), workspaceID)
	link, welcome, err := openWorkspaceLink(t, app, issued.GetToken(), workspaceID)
	if err != nil || welcome.GetWelcome().GetStartSequence() == 0 {
		t.Fatalf("open link = (%+v, %v), want a Welcome", welcome, err)
	}
	memberCredentials := workspacev1connect.NewMachineCredentialServiceClient(rpckit.NewClient(member.Client, app.Public.URL))
	_, err = memberCredentials.RevokeWorkspaceCredential(memberCtx, &workspacev1.RevokeWorkspaceCredentialRequest{CredentialId: issued.GetCredential().GetId()})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	revokeResp, err := credentials.RevokeWorkspaceCredential(asOwner(), &workspacev1.RevokeWorkspaceCredentialRequest{CredentialId: issued.GetCredential().GetId()})
	if harness.Must(t, revokeResp, err).GetCredential().GetRevokedAt() == nil {
		t.Fatal("revoked credential has no revocation time")
	}
	msg, err := link.Receive()
	if err != nil || msg.GetClose().GetReason() != linkv1.CloseReason_CLOSE_REASON_REVOKED {
		t.Fatalf("message after revocation = (%+v, %v), want Close(revoked)", msg, err)
	}
	_, _, err = openWorkspaceLink(t, app, issued.GetToken(), workspaceID)
	harness.AssertCode(t, err, connect.CodeUnauthenticated, workspacepub.CodeCredentialRevoked)

	key, err := browser.CreateTenantAPIKey(asOwner(), &iamv1.CreateTenantAPIKeyRequest{Name: "automation", Scopes: []string{string(workspacepub.PermUse), string(iampub.PermTenantRead)}})
	automation := harness.Must(t, key, err).GetRawKey()
	registerCtx := harness.MachineContext(t.Context(), automation, tenant)
	page, err := machine.ListWorkspaces(registerCtx, &workspacev1.ListWorkspacesRequest{})
	if items := harness.Must(t, page, err).GetItems(); len(items) != 1 || items[0].GetId() != workspaceID {
		t.Fatal("tenant key must see only shared registrations")
	}
	_, err = machine.RegisterMachine(registerCtx, &workspacev1.RegisterMachineRequest{Name: "private"})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	_, err = machine.RegisterMachine(registerCtx, &workspacev1.RegisterMachineRequest{Name: "shared", OwnerScope: workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	sharedID := workspaceID
	_, err = machine.DisableWorkspace(registerCtx, &workspacev1.DisableWorkspaceRequest{WorkspaceId: sharedID})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeCustomerOnly)
	_, err = machineCredentials.IssueWorkspaceCredential(registerCtx, &workspacev1.IssueWorkspaceCredentialRequest{WorkspaceId: sharedID})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeCustomerOnly)
	_, err = machineCredentials.GetWorkspaceCredential(registerCtx, &workspacev1.GetWorkspaceCredentialRequest{WorkspaceId: sharedID})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeCustomerOnly)
	_, err = machineCredentials.RevokeWorkspaceCredential(registerCtx, &workspacev1.RevokeWorkspaceCredentialRequest{CredentialId: issued.GetCredential().GetId()})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeCustomerOnly)

	unscoped, err := browser.CreateTenantAPIKey(asOwner(), &iamv1.CreateTenantAPIKeyRequest{Name: "inventory", Scopes: []string{string(iampub.PermTenantRead)}})
	restricted := harness.MachineContext(t.Context(), harness.Must(t, unscoped, err).GetRawKey(), tenant)
	_, err = machine.ListWorkspaces(restricted, &workspacev1.ListWorkspacesRequest{})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	_, err = machine.RegisterMachine(restricted, &workspacev1.RegisterMachineRequest{Name: "not allowed"})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	processes := workspacev1connect.NewProcessControlServiceClient(machineRPC)
	_, err = processes.SpawnProcess(restricted, &workspacev1.SpawnProcessRequest{WorkspaceId: sharedID, Script: "true"})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)

	// Even a scoped tenant API key cannot open the daemon link.
	_, _, err = openWorkspaceLink(t, app, automation, workspaceID)
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	_, err = browser.CreateTenantAPIKey(asOwner(), &iamv1.CreateTenantAPIKeyRequest{Name: "daemon", Scopes: []string{string(workspacepub.PermConnect)}})
	if err == nil {
		t.Fatal("a tenant API key was granted the link permission")
	}
}

func checkLegacyLinkVersionRejected(t *testing.T, app *harness.OSSApp, token, workspaceID string) {
	t.Helper()
	httpClient := *app.Public.Client()
	httpClient.Transport = bearerRoundTripper{token: token}
	client := linkv1connect.NewLinkServiceClient(rpckit.NewClient(&httpClient, app.Public.URL, connecthttp.WithWebSocket()))
	const legacyVersion = linkv1.ProtocolVersion(7)
	_, err := client.GetIdentity(t.Context(), &linkv1.GetIdentityRequest{
		MinProtocolVersion: uint32(legacyVersion), ProtocolVersion: legacyVersion,
	})
	harness.AssertCode(t, err, connect.CodeFailedPrecondition, workspacepub.CodeProtocolUnsupported)
	stream, err := client.Connect(t.Context())
	if err != nil {
		t.Fatalf("Connect(legacy): %v", err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	_ = stream.Send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Handshake{Handshake: &linkv1.Handshake{
		WorkspaceId: workspaceID, InstanceId: "legacy-instance",
		MinProtocolVersion: uint32(legacyVersion), ProtocolVersion: legacyVersion,
	}}})
	_, err = stream.Receive()
	harness.AssertCode(t, err, connect.CodeFailedPrecondition, workspacepub.CodeProtocolUnsupported)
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
	const version = linkv1.ProtocolVersion_PROTOCOL_VERSION_TERMINAL
	_ = stream.Send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Handshake{Handshake: &linkv1.Handshake{
		WorkspaceId: workspaceID, InstanceId: "instance",
		MinProtocolVersion: uint32(version), ProtocolVersion: version, Capabilities: nil,
	}}})
	msg, err := stream.Receive()
	return stream, msg, err
}

func (b bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+b.token)
	return http.DefaultTransport.RoundTrip(req)
}
