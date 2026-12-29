package integration_test

import (
	"context"
	"testing"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

func TestPrivateRegistrationAndScopeTransfer(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	reg := registry.New(registry.Dependencies{Base: f.svc.registryService.Base, CursorSealer: catalogSealer(t, f)})
	tenant, a, b := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	owner := authctxtest.WithCustomer(t.Context(), a, tenant, public.PermUse, public.PermManage)
	admin := authctxtest.WithCustomer(t.Context(), b, tenant, public.PermUse, public.PermManage)
	member := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), tenant, public.PermUse)
	pat := authctxtest.Machine(a, tenant, authctx.CredentialPAT, public.PermUse)
	pat.CredentialID = iampub.NewPersonalAccessTokenID().String()
	keyID := iampub.NewTenantAPIKeyID()
	key := authctxtest.Machine(keyID.UUID(), tenant, authctx.CredentialTenantAPIKey, public.PermUse, public.PermManage)
	key.CredentialID, key.CredentialIssuerID = keyID.String(), a
	w, err := reg.RegisterMachine(owner, registry.RegisterMachineInput{TenantID: tenant, Name: "personal"})
	if err != nil || w.OwnerScope != domain.OwnerScopeUser || w.OwnerUserID != a {
		t.Fatal(w, err)
	}
	get := registry.GetWorkspaceInput{TenantID: tenant, WorkspaceID: w.ID}
	if _, err = reg.GetWorkspace(authctx.WithContext(t.Context(), pat), get); err != nil {
		t.Fatal(err)
	}
	change := registry.TransferWorkspaceScopeInput{WorkspaceID: w.ID, TargetScope: domain.OwnerScopeTenant}
	for _, ctx := range []context.Context{member, admin, authctx.WithContext(t.Context(), key)} {
		page, e := reg.ListWorkspaces(ctx, 1, "")
		if e != nil || len(page.Items) != 0 || page.NextPageToken != "" {
			t.Fatalf("private list: %+v %v", page, e)
		}
		_, e = reg.GetWorkspace(ctx, get)
		_ = apperrtest.RequireCode(t, e, public.CodeNotFound)
		_ = apperrtest.RequireCode(t, reg.CheckWorkspaceBinding(ctx, w.ID), public.CodeNotFound)
		_, e = f.svc.Open(ctx, w.ID)
		_ = apperrtest.RequireCode(t, e, public.CodeNotFound)
		_, e = reg.ListWorkspaceScripts(ctx, tenant, w.ID)
		_ = apperrtest.RequireCode(t, e, public.CodeNotFound)
		if _, e = reg.TransferWorkspaceScope(ctx, change); e == nil {
			t.Fatal("transferred a different member's private workspace")
		}
	}
	_, err = f.svc.IssueCredential(admin, credential.IssueCredentialInput{TenantID: tenant, WorkspaceID: w.ID})
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	_, err = reg.RegisterMachine(member, registry.RegisterMachineInput{TenantID: tenant, Name: "shared", OwnerScope: domain.OwnerScopeTenant})
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	shared, err := reg.TransferWorkspaceScope(owner, change)
	if err != nil || shared.AccessRevision != 1 || shared.OwnerUserID != uuid.Nil() {
		t.Fatal(shared, err)
	}
	if err = reg.CheckWorkspaceBinding(member, w.ID); err != nil {
		t.Fatal(err)
	}
	old, err := f.svc.Open(member, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = reg.ChangeWorkspace(member, w.ID, domain.Disable, "")
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	change.TargetScope = domain.OwnerScopeUser
	_, err = reg.TransferWorkspaceScope(member, change)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	private, err := reg.TransferWorkspaceScope(admin, change)
	if err != nil || private.AccessRevision != 2 || private.OwnerUserID != b {
		t.Fatal(private, err)
	}
	_, err = old.WithDir(member, ".")
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	_, err = reg.GetWorkspace(owner, get)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
}
