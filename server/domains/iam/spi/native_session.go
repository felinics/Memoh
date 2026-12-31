package spi

import (
	"context"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// NativeSessionSnapshot captures the authoritative read-only state of a parent IAM native session
// for peer-domain verification (such as workspace native binding and Link authentication) without
// exposing credentials, digests, or permission snapshots.
type NativeSessionSnapshot struct {
	// Found reports whether the referenced session exists with session_source = 'native'.
	Found bool
	// SessionID identifies the parent native session.
	SessionID iampub.SessionID
	// UserID identifies the customer user who owns the native session.
	UserID iampub.UserID
	// UserStatus reports the owning user's live lifecycle status (for example ACTIVE or SUSPENDED).
	UserStatus iampub.UserStatus
	// ActiveTenantID is the currently selected team for API and Connector tickets, or zero when unset.
	ActiveTenantID iampub.TenantID
	// LinkTenantID is the tenant currently bound to a workspace native link credential, or zero when unbound.
	LinkTenantID iampub.TenantID
	// ContextGeneration is the monotonically increasing team-context generation counter (>= 1).
	ContextGeneration int64
	// ExpiresAt records the current expiration timestamp of the native session in UTC.
	ExpiresAt time.Time
	// AbsoluteExpiresAt records the immutable hard expiration ceiling of the native session in UTC.
	AbsoluteExpiresAt time.Time
	// RevokedAt records when the native session was revoked, or nil while active.
	RevokedAt *time.Time
}

// NativeSessionTxReader reads authoritative parent native session state inside the caller's active
// read scope without opening a nested database transaction or executing cross-domain SQL.
type NativeSessionTxReader interface {
	// GetNativeSessionTx returns the live snapshot of sessionID on r.
	// When sessionID does not exist or is not a native session, it returns Found=false and a nil error.
	GetNativeSessionTx(ctx context.Context, r db.GlobalReader, sessionID iampub.SessionID) (NativeSessionSnapshot, error)
}

// NativeSessionLinkCoordinator coordinates same-transaction parent native session locking and
// link_tenant_id updates when a peer domain binds or unbinds a workspace native link.
type NativeSessionLinkCoordinator interface {
	NativeSessionTxReader
	// LockAndSetNativeLinkTenantTx locks iam_users -> iam_sessions inside tx, verifies that
	// sessionID belongs to expectedUserID and is active at now, updates link_tenant_id to tenantID
	// (or clears it when tenantID is zero), and returns the authoritative updated snapshot.
	LockAndSetNativeLinkTenantTx(
		ctx context.Context,
		tx db.GlobalTx,
		sessionID iampub.SessionID,
		expectedUserID iampub.UserID,
		tenantID iampub.TenantID,
		now time.Time,
	) (NativeSessionSnapshot, error)
}

// NativeSessionRevocationTarget identifies one revoked parent native session whose bound workspace
// link credential must be revoked in the same database transaction.
type NativeSessionRevocationTarget struct {
	// SessionID identifies the revoked parent native session.
	SessionID iampub.SessionID
	// UserID identifies the owning customer user.
	UserID iampub.UserID
	// LinkTenantID identifies the tenant holding the bound workspace native credential, or zero when unbound.
	LinkTenantID iampub.TenantID
	// RevokedAt records the authoritative UTC revocation timestamp written on the native session.
	RevokedAt time.Time
}

// PostCommitFunc runs best-effort post-commit notifications (such as closing live WSS connections
// and publishing cross-replica revocation notices) strictly after the enclosing database transaction commits.
type PostCommitFunc func(ctx context.Context) error

// NativeSessionRevocationHook runs inside the active IAM global write transaction when a native
// session is revoked (explicit native revocation, session logout, account deletion, user suspension,
// MFA reset, or administrative email change). Hooks must reuse tx without opening a second database
// connection or performing network I/O, and must preserve global lock order (iam_users -> iam_sessions ->
// ws_workspaces -> ws_workspace_credentials). A returned PostCommitFunc is invoked only after tx commits;
// returning an error rolls back the IAM revocation transaction.
type NativeSessionRevocationHook func(ctx context.Context, tx db.GlobalTx, target NativeSessionRevocationTarget) (PostCommitFunc, error)

// NativeLinkCredentialChecker optionally verifies inside IAM's ticket-issuance transaction that
// workspaceCredentialID is an active native-session credential bound to sessionID in tenantID.
type NativeLinkCredentialChecker interface {
	// VerifyNativeLinkCredentialTx checks on tenant-scoped reader r whether workspaceCredentialID
	// is an active, unrevoked workspace credential bound to sessionID within tenantID.
	VerifyNativeLinkCredentialTx(
		ctx context.Context,
		r db.Reader,
		tenantID iampub.TenantID,
		sessionID iampub.SessionID,
		workspaceCredentialID uuid.UUID,
	) (bool, error)
}

type postCommitCollectorKey struct{}

// PostCommitCollector accumulates PostCommitFunc callbacks registered during a caller-owned
// database transaction (such as HostAdminAdapter moderation writes) so the caller can invoke
// them strictly after the transaction commits.
type PostCommitCollector struct {
	callbacks []PostCommitFunc
}

// WithPostCommitCollector attaches collector onto ctx so same-transaction IAM hooks can register
// post-commit notifications without breaking transaction method signatures.
func WithPostCommitCollector(ctx context.Context, collector *PostCommitCollector) context.Context {
	if collector == nil {
		return ctx
	}
	return context.WithValue(ctx, postCommitCollectorKey{}, collector)
}

// RecordPostCommit appends fn to any PostCommitCollector attached to ctx.
func RecordPostCommit(ctx context.Context, fn PostCommitFunc) {
	if ctx == nil || fn == nil {
		return
	}
	if c, ok := ctx.Value(postCommitCollectorKey{}).(*PostCommitCollector); ok && c != nil {
		c.callbacks = append(c.callbacks, fn)
	}
}

// Callbacks returns all collected PostCommitFunc callbacks in registration order and clears the collector.
func (c *PostCommitCollector) Callbacks() []PostCommitFunc {
	if c == nil || len(c.callbacks) == 0 {
		return nil
	}
	out := c.callbacks
	c.callbacks = nil
	return out
}

// IsActiveAt reports whether s represents an existing, unrevoked, unexpired native session owned
// by an active customer user at now.
func (s NativeSessionSnapshot) IsActiveAt(now time.Time) bool {
	ts := now.UTC()
	return s.Found &&
		s.UserStatus == iampub.UserActive &&
		s.RevokedAt == nil &&
		ts.Before(s.ExpiresAt) &&
		ts.Before(s.AbsoluteExpiresAt)
}
