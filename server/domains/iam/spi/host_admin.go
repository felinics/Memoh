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
	// ContextTeamID optionally identifies the affected tenant team UUID.
	ContextTeamID *uuid.UUID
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
// session, team, and security-event tables so an external admin control plane can execute audited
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
	// ForceTransferTeamOwnershipTx transfers team ownership to an active existing team member inside tx,
	// demoting any prior owner to ADMIN, emitting TeamOwnershipTransferredV1, recording an audit event,
	// and publishing security alerts to outgoing and incoming owners.
	ForceTransferTeamOwnershipTx(ctx context.Context, tx db.GlobalTx, teamID iampub.TeamID, newOwnerUserID iampub.UserID, now time.Time) (iampub.TeamOwnershipTransferResult, error)
	// AdminChangeUserEmailTx replaces an active customer's primary email inside tx, aborts pending email
	// changes, expires outstanding OTP challenges for both mailboxes, advances credentials_revoked_at,
	// revokes live browser sessions, records an audit event, and emits dual-mailbox security alerts.
	AdminChangeUserEmailTx(ctx context.Context, tx db.GlobalTx, userID iampub.UserID, newEmail string, now time.Time) (iampub.AdminEmailChangeResult, error)
	// SuspendTeamTx places a non-deleted team under orthogonal suspension and revokes all active team API keys inside tx,
	// returning the updated team and revoked API key SHA-256 digests for post-commit negative-cache invalidation.
	SuspendTeamTx(ctx context.Context, tx db.GlobalTx, teamID iampub.TeamID, now time.Time) (iampub.Team, [][]byte, error)
	// UnsuspendTeamTx lifts orthogonal suspension from teamID after verifying an active owner remains inside tx.
	UnsuspendTeamTx(ctx context.Context, tx db.GlobalTx, teamID iampub.TeamID, now time.Time) (iampub.Team, error)
	// InvalidateTeamAPIKeyDigests populates short-lived negative-cache sentinels for revoked team API key digests after commit.
	InvalidateTeamAPIKeyDigests(ctx context.Context, digests [][]byte)
	// RecordSecurityEventTx appends an immutable entry to public.iam_auth_security_events inside tx.
	RecordSecurityEventTx(ctx context.Context, tx db.GlobalTx, in HostSecurityEventInput) error
}
