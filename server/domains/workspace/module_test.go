package workspace_test

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	wsspi "github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type noopNativeSessionVerifier struct{}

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

func TestModuleContract(t *testing.T) {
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
}

func TestWorkspaceRolesShareUseButNotDaemonAccess(t *testing.T) {
	mod := newTestModule(t, workspace.DefaultConfig(), workspace.Dependencies{})
	roles := mod.RolePermissions().TenantRoles
	for _, role := range []string{"OWNER", "ADMIN", "MEMBER"} {
		want := []authctx.Permission{public.PermUse}
		if role != "MEMBER" {
			want = append(want, public.PermManage)
		}
		if !slices.Equal(roles[role], want) {
			t.Fatalf("%s permissions: %v", role, roles[role])
		}
	}
	for role, perms := range roles {
		if slices.Contains(perms, public.PermConnect) {
			t.Fatalf("%s obtained a daemon permission", role)
		}
	}
}

func TestModuleCredentialAuthenticatorMatches(t *testing.T) {
	t.Parallel()
	tenant := uuid.NewV7()
	mod := newTestModule(t, workspace.DefaultConfig(), workspace.Dependencies{})

	auth := mod.NativeLinkCredentialAuthenticator()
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
	if auth.Matches(wsToken) {
		t.Fatal("retired workspace token matched native link authenticator")
	}
	if auth.Matches(tkToken) || auth.Matches("") {
		t.Fatal("expected non-workspace token not to match")
	}

	// Authorized tenant member reaches persistence directly and fails only on missing DB dependency.
	memberCtx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), tenant, public.PermUse)
	_, err = mod.API().Open(memberCtx, public.NewWorkspaceID())
	_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
}

func (noopNativeSessionVerifier) ListNativeSessionAuthSnapshots(context.Context, db.Reader, iampub.TenantID, []iampub.SessionID, time.Time) (map[iampub.SessionID]wsspi.NativeSessionState, error) {
	return map[iampub.SessionID]wsspi.NativeSessionState{}, nil
}

func (noopNativeSessionVerifier) GetNativeSessionTx(context.Context, db.GlobalReader, iampub.SessionID, time.Time) (wsspi.NativeSessionState, error) {
	return wsspi.NativeSessionState{}, nil
}

func (noopNativeSessionVerifier) LockAndBindLinkTenantTx(context.Context, db.GlobalTx, iampub.SessionID, iampub.UserID, iampub.TenantID, time.Time) (wsspi.NativeSessionState, error) {
	return wsspi.NativeSessionState{}, nil
}

func TestModuleNativeBindingBootstrapExports(t *testing.T) {
	t.Parallel()
	combined := newTestModule(t, workspace.DefaultConfig(), workspace.Dependencies{})
	if combined.NativeBindingHandler() == nil {
		t.Fatal("combined host must expose NativeBindingHandler")
	}
	if combined.NativeBindingRevoker() == nil {
		t.Fatal("combined host must expose NativeBindingRevoker")
	}
	combined.SetNativeSessionVerifier(noopNativeSessionVerifier{})

	business := newTestModule(t, workspace.DefaultConfig(), workspace.Dependencies{Role: app.RoleBusinessAPI})
	if business.NativeBindingHandler() == nil || business.NativeBindingRevoker() == nil {
		t.Fatal("business host must expose NativeBindingHandler and NativeBindingRevoker")
	}

	connector := newTestModule(t, workspace.DefaultConfig(), workspace.Dependencies{Role: app.RoleClientConnector})
	if connector.NativeBindingHandler() != nil {
		t.Fatal("connector-only host must not expose NativeBindingHandler")
	}
	if connector.NativeBindingRevoker() == nil {
		t.Fatal("connector host must expose NativeBindingRevoker")
	}
	connector.SetNativeSessionVerifier(noopNativeSessionVerifier{})
}
