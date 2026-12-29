package integration_test

import (
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestWorkspaceMutationVisibleToOtherMembers(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tenant := uuid.NewV7()
	creator, member := tenantMember(t.Context(), tenant), tenantMember(t.Context(), tenant)
	w, err := f.svc.RegisterMachine(creator, registry.RegisterMachineInput{OwnerScope: "tenant", TenantID: tenant, Name: "original"})
	if err != nil {
		t.Fatal(err)
	}
	get := registry.GetWorkspaceInput{TenantID: tenant, WorkspaceID: w.ID}
	if got, e := f.svc.GetWorkspace(member, get); e != nil || got != w {
		t.Fatal("registration is not shared", e)
	}
	for _, step := range []struct {
		change    domain.Change
		lifecycle domain.Lifecycle
		revision  int64
	}{
		{domain.Rename, domain.Registered, 0},
		{domain.Disable, domain.Disabled, 1},
		{domain.Disable, domain.Disabled, 1},
		{domain.Enable, domain.Registered, 1},
		{domain.Enable, domain.Registered, 1},
	} {
		changed, e := f.svc.ChangeWorkspace(member, w.ID, step.change, "renamed")
		if e != nil || changed.Name != "renamed" || changed.AccessRevision != step.revision || changed.Lifecycle != step.lifecycle {
			t.Fatalf("%s: unexpected registration %+v: %v", step.change, changed, e)
		}
		if got, e := f.svc.GetWorkspace(creator, get); e != nil || got != changed {
			t.Fatalf("%s: inconsistent detail: %v", step.change, e)
		}
	}
}

func requireSharedWorkspaces(t *testing.T, edge *rpckittest.EdgeServer, principal string, registrations ...workspaceFixture) {
	t.Helper()
	client := workspacev1connect.NewWorkspaceServiceClient(terminalTestClient(edge, principal))
	page, err := client.ListWorkspaces(t.Context(), &pb.ListWorkspacesRequest{})
	if err != nil || page.GetNextPageToken() != "" || page.GetPrevPageToken() != "" || len(page.GetItems()) != len(registrations) {
		t.Fatalf("%s: expected %d registrations, got %d: %v", principal, len(registrations), len(page.GetItems()), err)
	}
	expected := make(map[string]string, len(registrations))
	for _, w := range registrations {
		expected[w.ID.String()] = w.Name
	}
	for _, item := range page.GetItems() {
		name, ok := expected[item.GetId()]
		if !ok || name != item.GetName() {
			t.Fatalf("%s: unexpected workspace %s", principal, item.GetId())
		}
		delete(expected, item.GetId())
		detail, e := client.GetWorkspace(t.Context(), &pb.GetWorkspaceRequest{WorkspaceId: item.GetId()})
		if e != nil || !proto.Equal(detail.GetWorkspace(), item) {
			t.Fatalf("%s: inconsistent detail for %s: %v", principal, item.GetId(), e)
		}
	}
}

func TestWorkspaceAccessRequiresCurrentMemberAndCredentialScope(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	tenant, user, issuer := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	a, b := f.registerWorkspace(t, tenant), f.registerWorkspace(t, tenant)
	f.registerWorkspace(t, uuid.NewV7())
	pat := authctxtest.Machine(user, tenant, authctx.CredentialPAT, public.PermUse)
	pat.CredentialID = iampub.NewPersonalAccessTokenID().String()
	keyID := iampub.NewTenantAPIKeyID()
	key := authctxtest.Machine(keyID.UUID(), tenant, authctx.CredentialTenantAPIKey, public.PermUse)
	key.CredentialID, key.CredentialIssuerID = keyID.String(), issuer
	limitedPAT, limitedKey := pat, key
	limitedPAT.Permissions, limitedKey.Permissions = nil, nil
	missingIssuer := key
	missingIssuer.CredentialIssuerID = uuid.Nil()
	outside := uuid.NewV7()
	f.tenants.removeMember(tenant, outside)
	edge := catalogEdge(t, f, withTerminalAuth(map[string]authctx.AuthContext{
		"Bearer member":         authctxtest.Customer(user, tenant, public.PermUse),
		"Bearer other":          authctxtest.Customer(issuer, tenant, public.PermUse),
		"Bearer outside":        authctxtest.Customer(outside, tenant, public.PermUse),
		"Bearer pat":            pat,
		"Bearer key":            key,
		"Bearer limited-pat":    limitedPAT,
		"Bearer limited-key":    limitedKey,
		"Bearer missing-issuer": missingIssuer,
	}))
	for _, who := range []string{"member", "other", "pat", "key"} {
		requireSharedWorkspaces(t, edge, who, a, b)
	}
	denied := func(who string) {
		t.Helper()
		client := workspacev1connect.NewWorkspaceServiceClient(terminalTestClient(edge, who))
		_, e := client.ListWorkspaces(t.Context(), &pb.ListWorkspacesRequest{})
		rpckittest.RequireCode(t, e, connect.CodePermissionDenied, "")
		_, e = client.GetWorkspace(t.Context(), &pb.GetWorkspaceRequest{WorkspaceId: a.ID.String()})
		rpckittest.RequireCode(t, e, connect.CodePermissionDenied, "")
		_, e = client.RegisterMachine(t.Context(), &pb.RegisterMachineRequest{Name: "denied"})
		rpckittest.RequireCode(t, e, connect.CodePermissionDenied, "")
	}
	for _, who := range []string{"outside", "limited-pat", "limited-key", "missing-issuer"} {
		denied(who)
	}
	for _, tc := range []struct {
		principal authctx.AuthContext
		name      string
		memberID  uuid.UUID
	}{{pat, "pat", user}, {key, "key", issuer}} {
		ctx := authctx.WithContext(t.Context(), tc.principal)
		_, err := f.svc.GetCredential(ctx, credential.GetCredentialInput{TenantID: tenant, WorkspaceID: a.ID})
		_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
		_, err = f.svc.ChangeWorkspace(ctx, a.ID, domain.Rename, "forbidden")
		_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
		f.tenants.removeMember(tenant, tc.memberID)
		denied(tc.name)
		f.tenants.restoreMember(tenant, tc.memberID)
		requireSharedWorkspaces(t, edge, tc.name, a, b)
	}
	for _, who := range []string{"member", "pat", "key"} {
		client := workspacev1connect.NewWorkspaceServiceClient(terminalTestClient(edge, who))
		created, err := client.RegisterMachine(t.Context(), &pb.RegisterMachineRequest{Name: who})
		if who == "key" {
			rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
			continue
		}
		if err != nil || created.GetWorkspace().GetId() == "" || created.GetWorkspace().GetName() != who {
			t.Fatalf("%s: registration failed: %v, %v", who, created, err)
		}
	}
}
