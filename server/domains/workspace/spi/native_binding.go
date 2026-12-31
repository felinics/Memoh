package spi

import (
	"context"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	wspub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// RevokedNativeBinding identifies an exact workspace native-session credential row revoked
// inside an IAM lifecycle transaction so the caller can close live WSS connections and
// broadcast cross-replica revocation notices strictly after commit.
type RevokedNativeBinding struct {
	// Revoked reports whether an active native binding existed and transitioned to revoked.
	Revoked bool
	// TenantID identifies the owning tenant of the revoked workspace binding.
	TenantID iampub.TenantID
	// WorkspaceID identifies the workspace whose native credential binding was revoked.
	WorkspaceID wspub.WorkspaceID
	// CredentialID identifies the exact revoked ws_workspace_credentials row UUID.
	CredentialID uuid.UUID
	// NativeSessionID identifies the revoked parent IAM native session.
	NativeSessionID iampub.SessionID
	// RevokedAt records the authoritative UTC revocation timestamp written in PostgreSQL.
	RevokedAt time.Time
}

// NativeLinkCredentialChecker authorizes ticket issuance on the caller's scoped reader.
type NativeLinkCredentialChecker interface {
	// VerifyNativeLinkCredentialTx checks the exact binding without acquiring a second connection.
	VerifyNativeLinkCredentialTx(context.Context, db.Reader, iampub.TenantID, iampub.SessionID, uuid.UUID) (bool, error)
}

// NativeBindingRevoker revokes the exact active workspace native-session credential bound to a
// parent IAM native session inside the caller's active database transaction, and triggers local
// CloseCredential plus cross-replica NotifyRevocation only after the transaction commits.
type NativeBindingRevoker interface {
	// RevokeMemberBindingsTx revokes the departing member's bindings, or only shared
	// bindings when the member lost management rights.
	RevokeMemberBindingsTx(ctx context.Context, tx db.Tx, tenantID iampub.TenantID, userID iampub.UserID, sharedOnly bool) ([]RevokedNativeBinding, error)
	// RevokeNativeBindingTx revokes the active ws_workspace_credentials row bound to sessionID
	// within tenantID inside tx without opening a second database connection or performing network I/O,
	// preserving global lock order (iam_users -> iam_sessions -> ws_workspaces -> ws_workspace_credentials).
	// When no active native binding exists for sessionID in tenantID, it returns Revoked=false and a nil error.
	RevokeNativeBindingTx(
		ctx context.Context,
		tx db.Tx,
		tenantID iampub.TenantID,
		sessionID iampub.SessionID,
		revokedAt time.Time,
	) (RevokedNativeBinding, error)
	// NotifyNativeBindingRevoked closes local WSS connections authenticated with binding.CredentialID
	// (CloseCredential) and broadcasts cross-replica revocation notices (NotifyRevocation).
	// Callers must invoke this strictly after the transaction containing RevokeNativeBindingTx commits.
	NotifyNativeBindingRevoked(ctx context.Context, binding RevokedNativeBinding) error
}

// NativeSessionState captures the read-only parent IAM native session state consumed by Workspace
// during explicit native binding, Link v8 ticket authentication, and liveness revalidation.
type NativeSessionState struct {
	// PreviousLinkTenantID is captured under the session lock before changing link ownership.
	PreviousLinkTenantID iampub.TenantID
	// CanUse and CanManage reflect the current member role in the requested tenant.
	CanUse, CanManage bool
	// Found reports whether the referenced session exists with session_source = 'native'.
	Found bool
	// SessionID identifies the parent native session.
	SessionID iampub.SessionID
	// UserID identifies the customer user who owns the native session.
	UserID iampub.UserID
	// Active reports whether the owning user is active and the native session is unrevoked and unexpired.
	Active bool
	// ActiveTenantID is the currently selected team on the native session, or zero when unset.
	ActiveTenantID iampub.TenantID
	// LinkTenantID is the tenant currently bound to a workspace native credential, or zero when unbound.
	LinkTenantID iampub.TenantID
	// ContextGeneration is the monotonically increasing team-context generation counter (>= 1).
	ContextGeneration int64
	// ExpiresAt records the parent native session expiration timestamp in UTC.
	ExpiresAt time.Time
}

// NativeSessionVerifier reads and coordinates parent IAM native session state on behalf of
// Workspace without cross-domain SQL or nested database transactions.
type NativeSessionVerifier interface {
	// ListNativeSessionAuthSnapshots checks all parents and memberships on the supplied reader.
	ListNativeSessionAuthSnapshots(ctx context.Context, r db.Reader, tenantID iampub.TenantID, sessionIDs []iampub.SessionID, now time.Time) (map[iampub.SessionID]NativeSessionState, error)
	// GetNativeSessionTx reads the authoritative parent native session state on r at now.
	// When sessionID does not exist or is not a native session, it returns Found=false and a nil error.
	GetNativeSessionTx(
		ctx context.Context,
		r db.GlobalReader,
		sessionID iampub.SessionID,
		now time.Time,
	) (NativeSessionState, error)
	// LockAndBindLinkTenantTx locks iam_users -> iam_sessions inside tx, verifies that sessionID
	// belongs to expectedUserID and is active at now, updates iam_sessions.link_tenant_id to
	// tenantID (or clears it when tenantID is zero), and returns the authoritative updated state.
	LockAndBindLinkTenantTx(
		ctx context.Context,
		tx db.GlobalTx,
		sessionID iampub.SessionID,
		expectedUserID iampub.UserID,
		tenantID iampub.TenantID,
		now time.Time,
	) (NativeSessionState, error)
}
