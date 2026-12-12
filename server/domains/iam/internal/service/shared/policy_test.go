package shared_test

import (
	"slices"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

func TestNewPolicyMergesTeamAccountAndLifelinePermissions(t *testing.T) {
	t.Parallel()

	c := iamspi.FromRolePermissionSet(app.RolePermissionSet{
		TenantRoles: map[string][]authctx.Permission{
			"owner":  {"demo:write"},
			"member": {"demo:read"},
		},
		AccountPerms:      []authctx.Permission{"demo:self"},
		SuspendedLifeline: []authctx.Permission{"demo:read"},
	})
	p := shared.NewPolicy([]iamspi.PermissionContributor{c}, public.EnvTest)

	if !slices.Contains(p.RolePermissions(public.RoleOwner), "demo:write") {
		t.Fatalf("expected RoleOwner to receive demo:write, got %v", p.RolePermissions(public.RoleOwner))
	}
	if !slices.Contains(p.AccountPerms(), "demo:self") {
		t.Fatalf("expected AccountPerms to receive demo:self, got %v", p.AccountPerms())
	}
	filtered := p.FilterSuspendedLifeline([]authctx.Permission{"demo:read", "demo:write", public.PermTeamRead})
	if !slices.Equal(filtered, []authctx.Permission{"demo:read", public.PermTeamRead}) {
		t.Fatalf("FilterSuspendedLifeline = %v", filtered)
	}
	if got := p.ActiveCredentialEnvironment(); got != public.EnvTest {
		t.Fatalf("ActiveCredentialEnvironment = %q, want %q", got, public.EnvTest)
	}
}
