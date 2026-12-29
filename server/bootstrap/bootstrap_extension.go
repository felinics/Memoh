package bootstrap

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var (
	_ IAMPort                 = (*liveIAMPort)(nil)
	_ IAMPort                 = (*iam.Module)(nil)
	_ iamspi.HostAdminAdapter = (*liveIAMPort)(nil)
)

type liveIAMPort struct {
	mod *iam.Module
}

func (r *liveIAMPort) GetTenantSummary(ctx context.Context, tenantID iampub.TenantID) (iampub.TenantSummary, error) {
	if r.mod == nil {
		return iampub.TenantSummary{}, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.GetTenantSummary(ctx, tenantID)
}

func (r *liveIAMPort) GetTenantByIDGlobal(ctx context.Context, tenantID iampub.TenantID) (iampub.Tenant, error) {
	if r.mod == nil {
		return iampub.Tenant{}, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.GetTenantByIDGlobal(ctx, tenantID)
}

func (r *liveIAMPort) ListTenantsByIDsGlobal(ctx context.Context, tenantIDs []iampub.TenantID) (map[iampub.TenantID]iampub.Tenant, error) {
	if r.mod == nil {
		return nil, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.ListTenantsByIDsGlobal(ctx, tenantIDs)
}

func (r *liveIAMPort) GetTenantPrimaryOwner(ctx context.Context, tenantID iampub.TenantID) (iampub.UserID, error) {
	if r.mod == nil {
		return iampub.UserID{}, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.GetTenantPrimaryOwner(ctx, tenantID)
}

func (r *liveIAMPort) FilterActiveTenantMembers(ctx context.Context, tenantID iampub.TenantID, userIDs []iampub.UserID) (map[iampub.UserID]struct{}, error) {
	if r.mod == nil {
		return nil, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.FilterActiveTenantMembers(ctx, tenantID, userIDs)
}

func (r *liveIAMPort) ListOwnedActiveTenants(ctx context.Context, ownerUserID iampub.UserID) ([]iampub.Tenant, error) {
	if r.mod == nil {
		return nil, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.ListOwnedActiveTenants(ctx, ownerUserID)
}

func (r *liveIAMPort) HasMemberPermissionTx(ctx context.Context, reader db.Reader, actor iampub.TenantActor, required authctx.Permission) (bool, error) {
	if r.mod == nil {
		return false, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.MembershipGuard().HasMemberPermissionTx(ctx, reader, actor, required)
}

func (r *liveIAMPort) CheckToolCredential(ctx context.Context, tenant, member, principal uuid.UUID, kind, credentialID string) error {
	if r == nil || r.mod == nil {
		return errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.CheckMemberCredential(ctx, tenant, member, principal, authctx.CredentialKind(kind), credentialID, workspacepub.PermUse)
}

func (r *liveIAMPort) LockMemberForPermissionTx(ctx context.Context, tx db.Tx, actor iampub.TenantActor, required authctx.Permission) (bool, error) {
	if r.mod == nil {
		return false, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.MembershipGuard().LockMemberForPermissionTx(ctx, tx, actor, required)
}

func (r *liveIAMPort) IsTenantMember(ctx context.Context, tenantID iampub.TenantID, userID iampub.UserID) (bool, error) {
	if r.mod == nil {
		return false, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.IsTenantMember(ctx, tenantID, userID)
}

func (r *liveIAMPort) GetUserByIDGlobal(ctx context.Context, userID iampub.UserID) (iampub.User, error) {
	if r.mod == nil {
		return iampub.User{}, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.GetUserByIDGlobal(ctx, userID)
}

func (r *liveIAMPort) ListUsersByIDsGlobal(ctx context.Context, userIDs []iampub.UserID) (map[iampub.UserID]iampub.User, error) {
	if r.mod == nil {
		return nil, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.ListUsersByIDsGlobal(ctx, userIDs)
}

func (r *liveIAMPort) GetUserByEmailGlobal(ctx context.Context, email string) (iampub.User, error) {
	if r.mod == nil {
		return iampub.User{}, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.GetUserByEmailGlobal(ctx, email)
}

func (r *liveIAMPort) ListUsersByEmailsGlobal(ctx context.Context, emails []string) (map[string]iampub.User, error) {
	if r.mod == nil {
		return nil, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.ListUsersByEmailsGlobal(ctx, emails)
}

func (r *liveIAMPort) ListTenantsBySlugsGlobal(ctx context.Context, slugs []string) ([]iampub.Tenant, error) {
	if r.mod == nil {
		return nil, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.ListTenantsBySlugsGlobal(ctx, slugs)
}

func (r *liveIAMPort) TenantLifecycleTxReader() iamspi.TenantLifecycleTxReader {
	return r
}

func (r *liveIAMPort) GetTenantLifecycleStateTx(ctx context.Context, reader db.Reader, tenantID iampub.TenantID) (iampub.TenantLifecycleState, error) {
	if r.mod == nil {
		return iampub.TenantLifecycleState{}, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.TenantLifecycleTxReader().GetTenantLifecycleStateTx(ctx, reader, tenantID)
}

func (r *liveIAMPort) HostAdminAdapter() iamspi.HostAdminAdapter {
	return r
}

func (r *liveIAMPort) SuspendUserTx(ctx context.Context, tx db.GlobalTx, userID iampub.UserID, now time.Time) (iampub.User, int32, error) {
	if r.mod == nil {
		return iampub.User{}, 0, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.HostAdminAdapter().SuspendUserTx(ctx, tx, userID, now)
}

func (r *liveIAMPort) UnsuspendUserTx(ctx context.Context, tx db.GlobalTx, userID iampub.UserID, now time.Time) (iampub.User, error) {
	if r.mod == nil {
		return iampub.User{}, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.HostAdminAdapter().UnsuspendUserTx(ctx, tx, userID, now)
}

func (r *liveIAMPort) RevokeUserSessionsTx(ctx context.Context, tx db.GlobalTx, userID iampub.UserID, now time.Time) (int32, error) {
	if r.mod == nil {
		return 0, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.HostAdminAdapter().RevokeUserSessionsTx(ctx, tx, userID, now)
}

func (r *liveIAMPort) ResetUserMFATx(ctx context.Context, tx db.GlobalTx, userID iampub.UserID, now time.Time) (iampub.MFAResetResult, error) {
	if r.mod == nil {
		return iampub.MFAResetResult{}, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.HostAdminAdapter().ResetUserMFATx(ctx, tx, userID, now)
}

func (r *liveIAMPort) ForceTransferTenantOwnershipTx(ctx context.Context, tx db.GlobalTx, tenantID iampub.TenantID, newOwnerUserID iampub.UserID, now time.Time) (iampub.TenantOwnershipTransferResult, error) {
	if r.mod == nil {
		return iampub.TenantOwnershipTransferResult{}, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.HostAdminAdapter().ForceTransferTenantOwnershipTx(ctx, tx, tenantID, newOwnerUserID, now)
}

func (r *liveIAMPort) ChangeUserEmailTx(ctx context.Context, tx db.GlobalTx, userID iampub.UserID, newEmail string, now time.Time) (iampub.EmailChangeResult, error) {
	if r.mod == nil {
		return iampub.EmailChangeResult{}, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.HostAdminAdapter().ChangeUserEmailTx(ctx, tx, userID, newEmail, now)
}

func (r *liveIAMPort) SuspendTenantTx(ctx context.Context, tx db.GlobalTx, tenantID iampub.TenantID, now time.Time) (iampub.Tenant, func(context.Context), error) {
	if r.mod == nil {
		return iampub.Tenant{}, nil, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.HostAdminAdapter().SuspendTenantTx(ctx, tx, tenantID, now)
}

func (r *liveIAMPort) UnsuspendTenantTx(ctx context.Context, tx db.GlobalTx, tenantID iampub.TenantID, at time.Time) (iampub.Tenant, error) {
	if r.mod == nil {
		return iampub.Tenant{}, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.HostAdminAdapter().UnsuspendTenantTx(ctx, tx, tenantID, at)
}

func (r *liveIAMPort) RecordSecurityEventTx(ctx context.Context, tx db.GlobalTx, in iamspi.HostSecurityEventInput) error {
	if r.mod == nil {
		return errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.HostAdminAdapter().RecordSecurityEventTx(ctx, tx, in)
}

func resolveCoreExtension(ext Extension, rt CoreRuntime) Overlay {
	if ext.BuildOverlay == nil {
		return Overlay{}
	}
	return ext.BuildOverlay(rt)
}
