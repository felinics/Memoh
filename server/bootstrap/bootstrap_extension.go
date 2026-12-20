package bootstrap

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	notifspi "github.com/felinics/memoh/v2/server/domains/notifications/spi"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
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

func (r *liveIAMPort) ListOwnedActiveTenants(ctx context.Context, ownerUserID iampub.UserID) ([]iampub.Tenant, error) {
	if r.mod == nil {
		return nil, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.ListOwnedActiveTenants(ctx, ownerUserID)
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

func (r *liveIAMPort) SearchTenantsAdmin(ctx context.Context, query string, limit int32) ([]iampub.Tenant, error) {
	if r.mod == nil {
		return nil, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.SearchTenantsAdmin(ctx, query, limit)
}

func (r *liveIAMPort) TenantActiveChecker() iamspi.TenantActiveChecker {
	return r
}

func (r *liveIAMPort) IsTenantActiveTx(ctx context.Context, reader db.Reader, tenantID iampub.TenantID) (bool, error) {
	if r.mod == nil {
		return false, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.TenantActiveChecker().IsTenantActiveTx(ctx, reader, tenantID)
}

func (r *liveIAMPort) IsTenantPendingDeletionOrDeletedTx(ctx context.Context, reader db.Reader, tenantID iampub.TenantID) (bool, error) {
	if r.mod == nil {
		return false, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.TenantActiveChecker().IsTenantPendingDeletionOrDeletedTx(ctx, reader, tenantID)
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

func (r *liveIAMPort) AdminChangeUserEmailTx(ctx context.Context, tx db.GlobalTx, userID iampub.UserID, newEmail string, now time.Time) (iampub.AdminEmailChangeResult, error) {
	if r.mod == nil {
		return iampub.AdminEmailChangeResult{}, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.HostAdminAdapter().AdminChangeUserEmailTx(ctx, tx, userID, newEmail, now)
}

func (r *liveIAMPort) SuspendTenantTx(ctx context.Context, tx db.GlobalTx, tenantID iampub.TenantID, now time.Time) (iampub.Tenant, [][]byte, error) {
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

func (r *liveIAMPort) InvalidateTenantAPIKeyDigests(ctx context.Context, digests [][]byte) {
	if r.mod == nil {
		return
	}
	r.mod.HostAdminAdapter().InvalidateTenantAPIKeyDigests(ctx, digests)
}

func (r *liveIAMPort) RecordSecurityEventTx(ctx context.Context, tx db.GlobalTx, in iamspi.HostSecurityEventInput) error {
	if r.mod == nil {
		return errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.HostAdminAdapter().RecordSecurityEventTx(ctx, tx, in)
}

func resolveCoreExtension(ext Extension, rt CoreRuntime) Extension {
	if ext.BuildOverlay == nil {
		return ext
	}
	return mergeExtensions(ext, ext.BuildOverlay(rt))
}

func mergeExtensions(base, overlay Extension) Extension {
	merged := Extension{
		BuildOverlay:             overlay.BuildOverlay,
		IAM:                      iamspi.MergeExtensions(base.IAM, overlay.IAM),
		Notifications:            notifspi.MergeExtensions(base.Notifications, overlay.Notifications),
		Modules:                  mergeModules(base.Modules, overlay.Modules),
		SiteEdition:              base.SiteEdition,
		ConfigureSite:            chainUnaryFunc(base.ConfigureSite, overlay.ConfigureSite),
		CaptchaVerifier:          base.CaptchaVerifier,
		CaptchaProviders:         base.CaptchaProviders,
		RegisterFlags:            chainErrFunc(base.RegisterFlags, overlay.RegisterFlags),
		RegisterCircuitBreakers:  chainErrFunc(base.RegisterCircuitBreakers, overlay.RegisterCircuitBreakers),
		RegisterEventSubscribers: chainUnaryFunc(base.RegisterEventSubscribers, overlay.RegisterEventSubscribers),
		ExtraPublicMount:         chainMountFunc(base.ExtraPublicMount, overlay.ExtraPublicMount),
		ExtraInternalMount:       chainMountFunc(base.ExtraInternalMount, overlay.ExtraInternalMount),
		ExtraWorkers:             chainUnaryFunc(base.ExtraWorkers, overlay.ExtraWorkers),
	}
	if edition := strings.TrimSpace(overlay.SiteEdition); edition != "" {
		merged.SiteEdition = edition
	}
	if overlay.CaptchaVerifier != nil {
		merged.CaptchaVerifier = overlay.CaptchaVerifier
	}
	if overlay.CaptchaProviders != nil {
		merged.CaptchaProviders = overlay.CaptchaProviders
	}
	return merged
}

func mergeModules(base, overlay []any) []any {
	out := make([]any, 0, len(base)+len(overlay))
	for _, mod := range base {
		if mod != nil {
			out = append(out, mod)
		}
	}
	for _, mod := range overlay {
		if mod != nil {
			out = append(out, mod)
		}
	}
	return out
}

func chainUnaryFunc[T any](first, second func(T)) func(T) {
	if first == nil {
		return second
	}
	if second == nil {
		return first
	}
	return func(v T) {
		first(v)
		second(v)
	}
}

func chainErrFunc[T any](first, second func(T) error) func(T) error {
	if first == nil {
		return second
	}
	if second == nil {
		return first
	}
	return func(v T) error {
		return errors.Join(first(v), second(v))
	}
}

func chainMountFunc(
	first, second func(*rpckit.ServiceRegistrar, *httpkit.Router),
) func(*rpckit.ServiceRegistrar, *httpkit.Router) {
	if first == nil {
		return second
	}
	if second == nil {
		return first
	}
	return func(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
		first(reg, router)
		second(reg, router)
	}
}
