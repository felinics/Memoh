package bootstrap

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/domains/workspace"
	wsspi "github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var _ wsspi.NativeSessionVerifier = nativeSessionVerifierAdapter{}

type portalEnrollmentAdapter struct{ mod *workspace.Module }

// nativeSessionVerifierAdapter bridges IAM's NativeSessionLinkCoordinator SPI to Workspace's
// NativeSessionVerifier SPI without introducing any cross-domain imports or SQL.
type nativeSessionVerifierAdapter struct {
	coordinator iamspi.NativeSessionLinkCoordinator
}

func (a nativeSessionVerifierAdapter) ListNativeSessionAuthSnapshots(ctx context.Context, r db.Reader, tenant iampub.TenantID, ids []iampub.SessionID, now time.Time) (map[iampub.SessionID]wsspi.NativeSessionState, error) {
	if a.coordinator == nil {
		return nil, errors.New("bootstrap: native session coordinator is not configured")
	}
	rows, err := a.coordinator.ListNativeSessionAuthSnapshots(ctx, r, tenant, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[iampub.SessionID]wsspi.NativeSessionState, len(rows))
	for id, row := range rows {
		out[id] = wsspi.NativeSessionState{
			Found: true, SessionID: row.SessionID, UserID: row.UserID, Active: row.IsActiveAt(now),
			LinkTenantID: row.LinkTenantID, ExpiresAt: row.ExpiresAt, CanUse: row.CanUse, CanManage: row.CanManage,
		}
	}
	return out, nil
}

func (a nativeSessionVerifierAdapter) GetNativeSessionTx(
	ctx context.Context,
	r db.GlobalReader,
	sessionID iampub.SessionID,
	now time.Time,
) (wsspi.NativeSessionState, error) {
	if a.coordinator == nil {
		return wsspi.NativeSessionState{}, nil
	}
	snap, err := a.coordinator.GetNativeSessionTx(ctx, r, sessionID)
	if err != nil {
		return wsspi.NativeSessionState{}, err
	}
	return toWorkspaceNativeSessionState(snap, now), nil
}

func (a nativeSessionVerifierAdapter) LockAndBindLinkTenantTx(
	ctx context.Context,
	tx db.GlobalTx,
	sessionID iampub.SessionID,
	expectedUserID iampub.UserID,
	tenantID iampub.TenantID,
	now time.Time,
) (wsspi.NativeSessionState, error) {
	if a.coordinator == nil {
		return wsspi.NativeSessionState{}, nil
	}
	snap, err := a.coordinator.LockAndSetNativeLinkTenantTx(ctx, tx, sessionID, expectedUserID, tenantID, now)
	if err != nil {
		return wsspi.NativeSessionState{}, err
	}
	return toWorkspaceNativeSessionState(snap, now), nil
}

func toWorkspaceNativeSessionState(snap iamspi.NativeSessionSnapshot, now time.Time) wsspi.NativeSessionState {
	return wsspi.NativeSessionState{
		Found:                snap.Found,
		SessionID:            snap.SessionID,
		UserID:               snap.UserID,
		Active:               snap.IsActiveAt(now),
		ActiveTenantID:       snap.ActiveTenantID,
		LinkTenantID:         snap.LinkTenantID,
		PreviousLinkTenantID: snap.PreviousLinkTenantID,
		ContextGeneration:    snap.ContextGeneration,
		ExpiresAt:            snap.ExpiresAt,
	}
}

// buildWorkspaceNativeRevocationHook wraps Workspace's NativeBindingRevoker as an IAM
// NativeSessionRevocationHook so session revocation, logout, account deletion, and admin
// suspension revoke the exact bound workspace credential in the same database transaction and
// close WSS connections strictly after commit.
func buildWorkspaceNativeRevocationHook(revoker wsspi.NativeBindingRevoker) iamspi.NativeSessionRevocationHook {
	if revoker == nil {
		return nil
	}
	return func(ctx context.Context, tx db.GlobalTx, target iamspi.NativeSessionRevocationTarget) (iamspi.PostCommitFunc, error) {
		if target.LinkTenantID.IsZero() || target.SessionID.IsZero() {
			return nil, nil
		}
		var revoked wsspi.RevokedNativeBinding
		err := db.WithTenantScope(ctx, tx, target.LinkTenantID.UUID(), func(tenantCtx context.Context, tenantTx db.Tx) error {
			if target.PendingEnrollmentID != uuid.Nil() {
				pending, ok := revoker.(wsspi.PortalBindingRevoker)
				if !ok {
					return errors.New("bootstrap: missing pending enrollment revoker")
				}
				if err := pending.ExpirePendingBindingTx(tenantCtx, tenantTx, target.LinkTenantID, target.SessionID, target.PendingEnrollmentID); err != nil {
					return err
				}
			}
			var revErr error
			revoked, revErr = revoker.RevokeNativeBindingTx(tenantCtx, tenantTx, target.LinkTenantID, target.SessionID, target.RevokedAt)
			return revErr
		})
		if err != nil {
			return nil, err
		}
		if !revoked.Revoked {
			return nil, nil
		}
		bindingCopy := revoked
		return func(postCtx context.Context) error {
			return revoker.NotifyNativeBindingRevoked(postCtx, bindingCopy)
		}, nil
	}
}

func buildWorkspaceMemberRevocationHook(revoker wsspi.NativeBindingRevoker) iamspi.MemberAccessRevocationHook {
	return func(ctx context.Context, tx db.Tx, tenant iampub.TenantID, user iampub.UserID, sharedOnly bool) (iamspi.PostCommitFunc, error) {
		rows, err := revoker.RevokeMemberBindingsTx(ctx, tx, tenant, user, sharedOnly)
		if err != nil || len(rows) == 0 {
			return nil, err
		}
		return func(postCtx context.Context) error {
			var notifyErr error
			for _, row := range rows {
				notifyErr = errors.Join(notifyErr, revoker.NotifyNativeBindingRevoked(postCtx, row))
			}
			return notifyErr
		}, nil
	}
}

func attachWorkspaceNativeHooks(iamExt *iamspi.Extension, workspaceMod *workspace.Module) {
	if iamExt == nil || workspaceMod == nil {
		return
	}
	iamExt.PortalEnrollment = portalEnrollmentAdapter{workspaceMod}
	if hook := buildWorkspaceNativeRevocationHook(workspaceMod.NativeBindingRevoker()); hook != nil {
		iamExt.MemberAccessRevocationHooks = append([]iamspi.MemberAccessRevocationHook{buildWorkspaceMemberRevocationHook(workspaceMod.NativeBindingRevoker())}, iamExt.MemberAccessRevocationHooks...)
		hooks := make([]iamspi.NativeSessionRevocationHook, 0, len(iamExt.NativeSessionRevocationHooks)+1)
		hooks = append(hooks, hook)
		hooks = append(hooks, iamExt.NativeSessionRevocationHooks...)
		iamExt.NativeSessionRevocationHooks = hooks
	}
	if iamExt.NativeLinkCredentialChecker == nil {
		iamExt.NativeLinkCredentialChecker = workspaceMod.NativeLinkCredentialChecker()
	}
}

func wireNativeSessionModules(iamMod *iam.Module, workspaceMod *workspace.Module) {
	if iamMod == nil || workspaceMod == nil {
		return
	}
	workspaceMod.SetNativeSessionVerifier(nativeSessionVerifierAdapter{coordinator: iamMod.NativeSessionLinkCoordinator()})
	workspaceMod.SetEnrollmentSessionVerifier(iamMod.EnrollmentSessionVerifier())
	workspaceMod.SetNativeLinkTicketResolver(iamMod.NativeLinkTicketResolver())
}

func (a portalEnrollmentAdapter) GetPortalApproval(ctx context.Context, tenant iampub.TenantID, enrollment, attempt uuid.UUID) (iamspi.PortalApproval, error) {
	p, err := a.mod.GetPortalApproval(ctx, tenant, enrollment, attempt)
	return iamspi.PortalApproval(p), err
}

func (a portalEnrollmentAdapter) ClaimPortalTx(ctx context.Context, tx db.Tx, approval iamspi.PortalApproval, session iampub.SessionID) (iamspi.PortalBinding, iamspi.PostCommitFunc, error) {
	binding, notify, err := a.mod.PortalBindingWriter().ClaimPortalTx(ctx, tx, wsspi.PortalApproval(approval), session)
	return iamspi.PortalBinding(binding), notify, err
}

func (a portalEnrollmentAdapter) CheckPortalLink(ctx context.Context, completion iamspi.PortalCompletion) (time.Time, error) {
	return a.mod.CheckPortalLink(ctx, wsspi.PortalCompletion(completion))
}

func (a portalEnrollmentAdapter) CompletePortalTx(ctx context.Context, tx db.Tx, completion iamspi.PortalCompletion, pending bool) (time.Time, error) {
	return a.mod.PortalBindingWriter().CompletePortalTx(ctx, tx, wsspi.PortalCompletion(completion), pending)
}

func applyNativeTicketAudiences(role app.Role, authCfg *iam.PublicAuthConfig) {
	switch role {
	case app.RoleBusinessAPI:
		authCfg.NativeTicketAudiences = []iampub.NativeTicketAudience{iampub.NativeTicketAudienceAPI}
		authCfg.NativeTicketAudienceResolver = nil
	case app.RoleClientConnector:
		authCfg.NativeTicketAudiences = []iampub.NativeTicketAudience{iampub.NativeTicketAudienceConnector}
		authCfg.NativeTicketAudienceResolver = nil
	default:
		authCfg.NativeTicketAudiences = nil
		authCfg.NativeTicketAudienceResolver = resolveCombinedNativeTicketAudience
	}
}

func resolveCombinedNativeTicketAudience(r *http.Request) iampub.NativeTicketAudience {
	if r != nil && isConnectorNativeTicketPath(r.URL.Path) {
		return iampub.NativeTicketAudienceConnector
	}
	return iampub.NativeTicketAudienceAPI
}

func isConnectorNativeTicketPath(path string) bool {
	return strings.HasPrefix(path, "/"+agentsessionv1connect.AgentStreamServiceName+"/") ||
		strings.HasPrefix(path, "/"+agentsessionv1connect.McpServiceName+"/") ||
		strings.HasPrefix(path, "/"+workspacev1connect.ProcessControlServiceName+"/")
}
