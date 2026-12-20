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

func (r *liveIAMPort) GetTeamSummary(ctx context.Context, teamID iampub.TeamID) (iampub.TeamSummary, error) {
	if r.mod == nil {
		return iampub.TeamSummary{}, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.GetTeamSummary(ctx, teamID)
}

func (r *liveIAMPort) GetTeamByIDGlobal(ctx context.Context, teamID iampub.TeamID) (iampub.Team, error) {
	if r.mod == nil {
		return iampub.Team{}, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.GetTeamByIDGlobal(ctx, teamID)
}

func (r *liveIAMPort) ListTeamsByIDsGlobal(ctx context.Context, teamIDs []iampub.TeamID) (map[iampub.TeamID]iampub.Team, error) {
	if r.mod == nil {
		return nil, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.ListTeamsByIDsGlobal(ctx, teamIDs)
}

func (r *liveIAMPort) GetTeamPrimaryOwner(ctx context.Context, teamID iampub.TeamID) (iampub.UserID, error) {
	if r.mod == nil {
		return iampub.UserID{}, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.GetTeamPrimaryOwner(ctx, teamID)
}

func (r *liveIAMPort) ListOwnedActiveTeams(ctx context.Context, ownerUserID iampub.UserID) ([]iampub.Team, error) {
	if r.mod == nil {
		return nil, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.ListOwnedActiveTeams(ctx, ownerUserID)
}

func (r *liveIAMPort) IsTeamMember(ctx context.Context, teamID iampub.TeamID, userID iampub.UserID) (bool, error) {
	if r.mod == nil {
		return false, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.IsTeamMember(ctx, teamID, userID)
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

func (r *liveIAMPort) ListTeamsBySlugsGlobal(ctx context.Context, slugs []string) ([]iampub.Team, error) {
	if r.mod == nil {
		return nil, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.ListTeamsBySlugsGlobal(ctx, slugs)
}

func (r *liveIAMPort) SearchTeamsAdmin(ctx context.Context, query string, limit int32) ([]iampub.Team, error) {
	if r.mod == nil {
		return nil, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.SearchTeamsAdmin(ctx, query, limit)
}

func (r *liveIAMPort) TeamActiveChecker() iamspi.TeamActiveChecker {
	return r
}

func (r *liveIAMPort) IsTeamActiveTx(ctx context.Context, reader db.Reader, teamID iampub.TeamID) (bool, error) {
	if r.mod == nil {
		return false, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.TeamActiveChecker().IsTeamActiveTx(ctx, reader, teamID)
}

func (r *liveIAMPort) IsTeamPendingDeletionOrDeletedTx(ctx context.Context, reader db.Reader, teamID iampub.TeamID) (bool, error) {
	if r.mod == nil {
		return false, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.TeamActiveChecker().IsTeamPendingDeletionOrDeletedTx(ctx, reader, teamID)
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

func (r *liveIAMPort) ForceTransferTeamOwnershipTx(ctx context.Context, tx db.GlobalTx, teamID iampub.TeamID, newOwnerUserID iampub.UserID, now time.Time) (iampub.TeamOwnershipTransferResult, error) {
	if r.mod == nil {
		return iampub.TeamOwnershipTransferResult{}, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.HostAdminAdapter().ForceTransferTeamOwnershipTx(ctx, tx, teamID, newOwnerUserID, now)
}

func (r *liveIAMPort) AdminChangeUserEmailTx(ctx context.Context, tx db.GlobalTx, userID iampub.UserID, newEmail string, now time.Time) (iampub.AdminEmailChangeResult, error) {
	if r.mod == nil {
		return iampub.AdminEmailChangeResult{}, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.HostAdminAdapter().AdminChangeUserEmailTx(ctx, tx, userID, newEmail, now)
}

func (r *liveIAMPort) SuspendTeamTx(ctx context.Context, tx db.GlobalTx, teamID iampub.TeamID, now time.Time) (iampub.Team, [][]byte, error) {
	if r.mod == nil {
		return iampub.Team{}, nil, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.HostAdminAdapter().SuspendTeamTx(ctx, tx, teamID, now)
}

func (r *liveIAMPort) UnsuspendTeamTx(ctx context.Context, tx db.GlobalTx, teamID iampub.TeamID, at time.Time) (iampub.Team, error) {
	if r.mod == nil {
		return iampub.Team{}, errors.New("bootstrap: IAM port called before bootstrap completed")
	}
	return r.mod.HostAdminAdapter().UnsuspendTeamTx(ctx, tx, teamID, at)
}

func (r *liveIAMPort) InvalidateTeamAPIKeyDigests(ctx context.Context, digests [][]byte) {
	if r.mod == nil {
		return
	}
	r.mod.HostAdminAdapter().InvalidateTeamAPIKeyDigests(ctx, digests)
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
