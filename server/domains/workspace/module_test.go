package workspace_test

import (
	"reflect"
	"slices"
	"testing"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/flags"
)

func newTestModule(t *testing.T, cfg workspace.Config, deps workspace.Dependencies) *workspace.Module {
	t.Helper()
	mod, err := workspace.New(cfg, deps)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := mod.Close(); err != nil {
			t.Error(err)
		}
	})
	return mod
}

func TestModuleContractAndDefaultDisabledFlag(t *testing.T) {
	mod := newTestModule(t, workspace.DefaultConfig(), workspace.Dependencies{})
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

func TestWorkspaceRolesShareUseButNotDaemonAccess(t *testing.T) {
	mod := newTestModule(t, workspace.DefaultConfig(), workspace.Dependencies{})
	roles := mod.RolePermissions().TenantRoles
	for _, role := range []string{"OWNER", "ADMIN", "MEMBER"} {
		if !slices.Equal(roles[role], []authctx.Permission{public.PermUse}) {
			t.Fatalf("%s permissions: %v", role, roles[role])
		}
	}
	for role, perms := range roles {
		if slices.Contains(perms, public.PermConnect) {
			t.Fatalf("%s obtained a daemon permission", role)
		}
	}
}

func TestModuleCredentialAuthenticatorMatchesAndConfigFallbackFlags(t *testing.T) {
	t.Parallel()
	enabledTenant := uuid.NewV7()
	blockedTenant := uuid.NewV7()
	mod := newTestModule(t, workspace.Config{
		EnabledTenantIDs: []string{iampub.FormatTenantID(enabledTenant)},
	}, workspace.Dependencies{})

	auth := mod.CredentialAuthenticator()
	if auth == nil {
		t.Fatal("expected non-nil CredentialAuthenticator")
	}
	wsToken, _, _, err := crypto.GenerateStructuredToken("mc_wk_live", 0)
	if err != nil {
		t.Fatalf("GenerateStructuredToken(workspace): %v", err)
	}
	tkToken, _, _, err := crypto.GenerateStructuredToken("mc_tk_live", 0)
	if err != nil {
		t.Fatalf("GenerateStructuredToken(tenant_key): %v", err)
	}
	if !auth.Matches(wsToken) {
		t.Fatal("expected workspace structured token to match")
	}
	if auth.Matches(tkToken) || auth.Matches("") {
		t.Fatal("expected non-workspace token not to match")
	}

	// Blocked tenant fails closed on the feature flag before touching the store.
	blockedCtx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), blockedTenant, public.PermUse)
	_, err = mod.API().Open(blockedCtx, public.NewWorkspaceID())
	_ = apperrtest.RequireCode(t, err, public.CodeFeatureBlocked)

	// Enabled tenant passes the Config fallback flag check and fails only on missing DB dependency.
	enabledCtx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), enabledTenant, public.PermUse)
	_, err = mod.API().Open(enabledCtx, public.NewWorkspaceID())
	_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
}
