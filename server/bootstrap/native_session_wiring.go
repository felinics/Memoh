package bootstrap

import (
	"context"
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

var (
	_ wsspi.NativeSessionVerifier        = nativeSessionVerifierAdapter{}
	_ iamspi.NativeLinkCredentialChecker = workspaceNativeLinkCredentialChecker{}
)

// nativeSessionVerifierAdapter bridges IAM's NativeSessionLinkCoordinator SPI to Workspace's
// NativeSessionVerifier SPI without introducing any cross-domain imports or SQL.
type nativeSessionVerifierAdapter struct {
	coordinator iamspi.NativeSessionLinkCoordinator
}

// workspaceNativeLinkCredentialChecker verifies read-only workspace credential ownership during
// IAM's IssueNativeTicket(LINK) flow so IAM never mints a LINK ticket for an unowned or revoked binding.
type workspaceNativeLinkCredentialChecker struct {
	mod *workspace.Module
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
		Found:             snap.Found,
		SessionID:         snap.SessionID,
		UserID:            snap.UserID,
		Active:            snap.IsActiveAt(now),
		ActiveTenantID:    snap.ActiveTenantID,
		LinkTenantID:      snap.LinkTenantID,
		ContextGeneration: snap.ContextGeneration,
		ExpiresAt:         snap.ExpiresAt,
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

func (c workspaceNativeLinkCredentialChecker) VerifyNativeLinkCredentialTx(
	ctx context.Context,
	_ db.Reader,
	tenantID iampub.TenantID,
	sessionID iampub.SessionID,
	workspaceCredentialID uuid.UUID,
) (bool, error) {
	if c.mod == nil {
		return false, nil
	}
	return c.mod.VerifyNativeLinkCredential(ctx, tenantID, sessionID, workspaceCredentialID)
}

func attachWorkspaceNativeHooks(iamExt *iamspi.Extension, workspaceMod *workspace.Module) {
	if iamExt == nil || workspaceMod == nil {
		return
	}
	if hook := buildWorkspaceNativeRevocationHook(workspaceMod.NativeBindingRevoker()); hook != nil {
		hooks := make([]iamspi.NativeSessionRevocationHook, 0, len(iamExt.NativeSessionRevocationHooks)+1)
		hooks = append(hooks, hook)
		hooks = append(hooks, iamExt.NativeSessionRevocationHooks...)
		iamExt.NativeSessionRevocationHooks = hooks
	}
	if iamExt.NativeLinkCredentialChecker == nil {
		iamExt.NativeLinkCredentialChecker = workspaceNativeLinkCredentialChecker{mod: workspaceMod}
	}
}

func wireNativeSessionModules(iamMod *iam.Module, workspaceMod *workspace.Module) {
	if iamMod == nil || workspaceMod == nil {
		return
	}
	workspaceMod.SetNativeSessionVerifier(nativeSessionVerifierAdapter{coordinator: iamMod.NativeSessionLinkCoordinator()})
	workspaceMod.SetNativeLinkTicketResolver(iamMod.NativeLinkTicketResolver())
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
