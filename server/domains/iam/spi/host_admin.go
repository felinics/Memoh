package spi

import (
	"context"
	"encoding/json/jsontext"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// HostSecurityEventInput carries structured fields for appending an entry to public.iam_auth_security_events
// inside an active global write transaction.
type HostSecurityEventInput struct {
	// ID uniquely identifies the security event (defaults to a fresh UUIDv7 when Nil).
	ID uuid.UUID
	// OccurredAt records when the event took place in UTC.
	OccurredAt time.Time
	// ActorType classifies the acting principal (for example CUSTOMER, STAFF, or SYSTEM).
	ActorType string
	// ActorID optionally identifies the acting principal UUID.
	ActorID *uuid.UUID
	// ContextTenantID optionally identifies the affected tenant UUID.
	ContextTenantID *uuid.UUID
	// Action is the canonical dotted security action identifier.
	Action string
	// TargetType classifies the target resource category.
	TargetType string
	// TargetID identifies the target resource.
	TargetID string
	// Outcome classifies the result (for example SUCCESS or FAILURE).
	Outcome string
	// IPMasked holds the privacy-masked caller IP address.
	IPMasked string
	// UserAgentSummary holds the normalized User-Agent summary.
	UserAgentSummary string
	// Reason holds any recorded administrative or emergency justification.
	Reason string
	// Metadata carries optional structured non-secret JSON metadata.
	Metadata jsontext.Value
}

// HostAdminAdapter exposes authoritative same-transaction lifecycle mutations on OSS IAM customer,
// session, tenant, and security-event tables so an external admin control plane can execute audited
// moderation writes on role_admin_rw without performing cross-schema DML outside OSS IAM.
type HostAdminAdapter interface {
	// SuspendUserTx transitions an active customer user to SUSPENDED, advances credentials_revoked_at,
	// and revokes all active customer browser sessions inside tx, returning the updated user and revoked session count.
	SuspendUserTx(ctx context.Context, tx db.GlobalTx, userID iampub.UserID, now time.Time) (iampub.User, int32, error)
	// UnsuspendUserTx transitions a suspended customer user back to ACTIVE inside tx.
	UnsuspendUserTx(ctx context.Context, tx db.GlobalTx, userID iampub.UserID, now time.Time) (iampub.User, error)
	// RevokeUserSessionsTx advances credentials_revoked_at and revokes all live browser sessions for userID inside tx.
	RevokeUserSessionsTx(ctx context.Context, tx db.GlobalTx, userID iampub.UserID, now time.Time) (int32, error)
	// ResetUserMFATx removes every TOTP factor, passkey, and recovery code of an active customer, advances
	// credentials_revoked_at, revokes all live browser sessions, records an audit event, and emits a
	// security alert inside tx so an operator can recover an account after strong-factor loss.
	ResetUserMFATx(ctx context.Context, tx db.GlobalTx, userID iampub.UserID, now time.Time) (iampub.MFAResetResult, error)
	// ForceTransferTenantOwnershipTx transfers tenant ownership to an active existing tenant member inside tx,
	// demoting any prior owner to ADMIN, emitting TenantOwnershipTransferredV1, recording an audit event,
	// and publishing security alerts to outgoing and incoming owners.
	ForceTransferTenantOwnershipTx(ctx context.Context, tx db.GlobalTx, tenantID iampub.TenantID, newOwnerUserID iampub.UserID, now time.Time) (iampub.TenantOwnershipTransferResult, error)
	// AdminChangeUserEmailTx replaces an active customer's primary email inside tx, aborts pending email
	// changes, expires outstanding OTP challenges for both mailboxes, advances credentials_revoked_at,
	// revokes live browser sessions, records an audit event, and emits dual-mailbox security alerts.
	AdminChangeUserEmailTx(ctx context.Context, tx db.GlobalTx, userID iampub.UserID, newEmail string, now time.Time) (iampub.AdminEmailChangeResult, error)
	// SuspendTenantTx places a non-deleted tenant under orthogonal suspension and revokes all active tenant API keys inside tx,
	// returning the updated tenant and revoked API key SHA-256 digests for post-commit negative-cache invalidation.
	SuspendTenantTx(ctx context.Context, tx db.GlobalTx, tenantID iampub.TenantID, now time.Time) (iampub.Tenant, [][]byte, error)
	// UnsuspendTenantTx lifts orthogonal suspension from tenantID after verifying an active owner remains inside tx.
	UnsuspendTenantTx(ctx context.Context, tx db.GlobalTx, tenantID iampub.TenantID, now time.Time) (iampub.Tenant, error)
	// InvalidateTenantAPIKeyDigests populates short-lived negative-cache sentinels for revoked tenant API key digests after commit.
	InvalidateTenantAPIKeyDigests(ctx context.Context, digests [][]byte)
	// RecordSecurityEventTx appends an immutable entry to public.iam_auth_security_events inside tx.
	RecordSecurityEventTx(ctx context.Context, tx db.GlobalTx, in HostSecurityEventInput) error
}
