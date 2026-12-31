package shared

import (
	"context"
	"slices"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// MemberAccessRevoker runs under the tenant lock and leaves notifications to the transaction owner.
type MemberAccessRevoker struct {
	Policy *Policy
	Hooks  []iamspi.MemberAccessRevocationHook
}

// WorkspacePermissions resolves use and manage independently from IAM's registered role permissions.
func WorkspacePermissions(policy *Policy, role public.Role) (bool, bool) {
	perms := policy.RolePermissions(role)
	return slices.Contains(perms, workspacepub.PermUse), slices.Contains(perms, workspacepub.PermManage)
}

// RoleChangedTx revokes only shared bindings when the member loses management access.
func (v MemberAccessRevoker) RoleChangedTx(ctx context.Context, tx db.Tx, before public.Role, after public.TenantMember) error {
	_, hadManage := WorkspacePermissions(v.Policy, before)
	_, hasManage := WorkspacePermissions(v.Policy, after.Role)
	if !hadManage || hasManage {
		return nil
	}
	return v.revokeTx(ctx, tx, after.TenantID, after.UserID, true)
}

// RemovedTx implements MemberRemovalHook for explicit removal, departure and account erasure.
func (v MemberAccessRevoker) RemovedTx(ctx context.Context, tx db.Tx, tenantID public.TenantID, userID public.UserID) error {
	return v.revokeTx(ctx, tx, tenantID, userID, false)
}

func (v MemberAccessRevoker) revokeTx(ctx context.Context, tx db.Tx, tenantID public.TenantID, userID public.UserID, sharedOnly bool) error {
	for _, hook := range v.Hooks {
		if hook == nil {
			continue
		}
		cb, err := hook(ctx, tx, tenantID, userID, sharedOnly)
		if err != nil {
			return err
		}
		iamspi.RecordPostCommit(ctx, cb)
	}
	return nil
}
