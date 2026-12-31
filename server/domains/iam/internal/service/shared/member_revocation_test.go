package shared_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func TestWorkspacePermissionsUseExactRoleGrants(t *testing.T) {
	t.Parallel()

	policy := shared.NewPolicy(nil, public.EnvLive)
	if err := policy.TenantRoles.GrantPermissions(public.RoleMember, "workspace:manage", "workspace:use:other"); err != nil {
		t.Fatal(err)
	}
	if err := policy.TenantRoles.GrantPermissions(public.RoleAdmin, "workspace:use", "workspace:manage:other"); err != nil {
		t.Fatal(err)
	}
	if use, manage := shared.WorkspacePermissions(policy, public.RoleMember); use || !manage {
		t.Fatalf("member: use=%t manage=%t", use, manage)
	}
	if use, manage := shared.WorkspacePermissions(policy, public.RoleAdmin); !use || manage {
		t.Fatalf("admin: use=%t manage=%t", use, manage)
	}
	if use, manage := shared.WorkspacePermissions(policy, public.RoleOwner); use || manage {
		t.Fatal("role name alone must not grant access")
	}
}

func TestMemberRevocationScopeAndNotifications(t *testing.T) {
	t.Parallel()

	policy := shared.NewPolicy(nil, public.EnvLive)
	for role, perms := range map[public.Role][]authctx.Permission{
		public.RoleOwner:  {"workspace:use", "workspace:manage"},
		public.RoleAdmin:  {"workspace:use", "workspace:manage"},
		public.RoleMember: {"workspace:use"},
	} {
		if err := policy.TenantRoles.GrantPermissions(role, perms...); err != nil {
			t.Fatal(err)
		}
	}
	tx := dbtest.FakeTx()
	tenantID, userID := public.NewTenantID(), public.NewUserID()
	var calls []string
	hook := func(name string) iamspi.MemberAccessRevocationHook {
		return func(_ context.Context, gotTx db.Tx, tenant public.TenantID, user public.UserID, sharedOnly bool) (iamspi.PostCommitFunc, error) {
			if gotTx != tx || tenant != tenantID || user != userID {
				t.Fatal("revocation must target the changed membership in the original transaction")
			}
			scope := "all"
			if sharedOnly {
				scope = "shared"
			}
			calls = append(calls, name+":"+scope)
			return func(context.Context) error {
				calls = append(calls, name+":notify")
				return nil
			}, nil
		}
	}
	ext := iamspi.MergeExtensions(
		iamspi.Extension{MemberAccessRevocationHooks: []iamspi.MemberAccessRevocationHook{nil, hook("a")}},
		iamspi.Extension{MemberAccessRevocationHooks: []iamspi.MemberAccessRevocationHook{hook("b"), nil}},
	)
	if len(ext.MemberAccessRevocationHooks) != 2 {
		t.Fatal("expected two non-nil hooks")
	}
	v := shared.MemberAccessRevoker{Policy: policy, Hooks: ext.MemberAccessRevocationHooks}
	var collector iamspi.PostCommitCollector
	ctx := iamspi.WithPostCommitCollector(t.Context(), &collector)
	member := public.TenantMember{TenantID: tenantID, UserID: userID, Role: public.RoleAdmin}
	for _, from := range []public.Role{public.RoleOwner, public.RoleMember} {
		if err := v.RoleChangedTx(ctx, tx, from, member); err != nil {
			t.Fatal(err)
		}
	}
	if len(calls) != 0 {
		t.Fatalf("retained or gained management must not revoke access: %v", calls)
	}
	member.Role = public.RoleMember
	if err := v.RoleChangedTx(ctx, tx, public.RoleAdmin, member); err != nil {
		t.Fatal(err)
	}
	if err := v.RemovedTx(ctx, tx, tenantID, userID); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []string{"a:shared", "b:shared", "a:all", "b:all"}) {
		t.Fatalf("before commit: %v", calls)
	}
	calls = nil
	shared.ExecutePostCommits(t.Context(), nil, collector.Callbacks())
	if !slices.Equal(calls, []string{"a:notify", "b:notify", "a:notify", "b:notify"}) {
		t.Fatalf("after commit: %v", calls)
	}
}

func TestMemberRevocationHookErrorAbortsTransaction(t *testing.T) {
	t.Parallel()

	failure := errors.New("revocation unavailable")
	v := shared.MemberAccessRevoker{Hooks: []iamspi.MemberAccessRevocationHook{
		func(context.Context, db.Tx, public.TenantID, public.UserID, bool) (iamspi.PostCommitFunc, error) {
			return nil, failure
		},
		func(context.Context, db.Tx, public.TenantID, public.UserID, bool) (iamspi.PostCommitFunc, error) {
			t.Fatal("later hooks must not run after an error")
			return nil, failure
		},
	}}
	if err := v.RemovedTx(t.Context(), dbtest.FakeTx(), public.NewTenantID(), public.NewUserID()); !errors.Is(err, failure) {
		t.Fatalf("unexpected hook error: %v", err)
	}
}
