package workspace_test

import (
	"reflect"
	"slices"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/flags"
)

func TestModuleContractAndDefaultDisabledFlag(t *testing.T) {
	mod := workspace.New(workspace.DefaultConfig(), workspace.Dependencies{})
	if mod.API() == nil {
		t.Fatal("expected non-nil API")
	}
	// A caller can type-assert the concrete value even if API returns a narrow
	// interface. Do not expose daemon, registry or credential operations here.
	api := reflect.TypeOf(mod.API())
	contract := reflect.TypeFor[public.API]()
	for method := range api.Methods() {
		if _, ok := contract.MethodByName(method.Name); !ok {
			t.Errorf("execution API also exposes %s", method.Name)
		}
	}
	registry := flags.NewRegistry()
	if err := mod.RegisterFlags(registry); err != nil {
		t.Fatalf("RegisterFlags: %v", err)
	}
	definition, ok := registry.LookupRelease("workspace.enabled")
	if !ok || definition.DefaultEnabled {
		t.Fatalf("workspace.enabled definition = (%+v, %v), want registered and disabled", definition, ok)
	}
}

func TestWorkspacePermissionsDoNotAutomaticallyShareUserMachines(t *testing.T) {
	roles := workspace.New(workspace.DefaultConfig(), workspace.Dependencies{}).RolePermissions().TenantRoles
	for _, role := range []string{"OWNER", "ADMIN"} {
		if !slices.Equal(roles[role], []authctx.Permission{public.PermRead, public.PermWrite, public.PermExecute, public.PermManage, public.PermTeam}) {
			t.Fatalf("%s permissions: %v", role, roles[role])
		}
	}
	if !slices.Equal(roles["MEMBER"], []authctx.Permission{public.PermRead, public.PermWrite, public.PermExecute, public.PermManage}) || slices.Contains(roles["MEMBER"], public.PermTeam) {
		t.Fatal("tenant membership granted machine access")
	}
	for role, perms := range roles {
		if slices.Contains(perms, public.PermConnect) {
			t.Fatalf("%s obtained a daemon permission", role)
		}
	}
}
