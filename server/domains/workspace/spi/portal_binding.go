package spi

import (
	"context"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// PortalApproval contains the immutable claim snapshot plus a credential ID
// and timestamp reserved by the session owner before tenant writes.
type PortalApproval struct {
	// TenantID is fixed at issuance.
	TenantID iampub.TenantID
	// UserID identifies the issuing user.
	UserID iampub.UserID
	// BrowserSessionID and ExpectedReuseSessionID identify the locked IAM sessions.
	BrowserSessionID, ExpectedReuseSessionID iampub.SessionID
	// EnrollmentID, AttemptID and WorkspaceID identify the approved reservation.
	EnrollmentID, AttemptID, WorkspaceID uuid.UUID
	// ExpectedContextGeneration and Revision fence switches and approval changes.
	ExpectedContextGeneration, Revision int64
	// OwnerScope and SessionMode must match the locked approval.
	OwnerScope, SessionMode string
	// CodeChallengeSHA256 is the digest verified by IAM.
	CodeChallengeSHA256 []byte
	// DecidedAt is the database approval time.
	DecidedAt time.Time
	// CredentialID is reserved by the parent transaction.
	CredentialID uuid.UUID
	// ClaimedAt anchors both confirmation deadlines.
	ClaimedAt time.Time
}

// PortalBinding reports a single committed claim.
type PortalBinding struct {
	// CredentialID identifies the new native binding.
	CredentialID uuid.UUID
	// WorkspaceName is the approved display name.
	WorkspaceName string
	// AccessRevision fences subsequent moves.
	AccessRevision int64
	// ConfirmExpiresAt is the exclusive deadline.
	ConfirmExpiresAt time.Time
}

// PortalCompletion identifies a single claimed binding.
type PortalCompletion struct {
	// TenantID fixes the tenant scope.
	TenantID iampub.TenantID
	// UserID is the owner of the native session.
	UserID iampub.UserID
	// SessionID identifies the authenticated native session.
	SessionID iampub.SessionID
	// EnrollmentID, WorkspaceID and CredentialID must match the exact claim.
	EnrollmentID, WorkspaceID, CredentialID uuid.UUID
}

// PortalBindingWriter participates in the IAM-owned tenant scope.
type PortalBindingWriter interface {
	// ClaimPortalTx consumes the approval and returns an optional post-commit notifier.
	ClaimPortalTx(context.Context, db.Tx, PortalApproval, iampub.SessionID) (PortalBinding, func(context.Context) error, error)
	// CompletePortalTx rechecks the claimed binding against the active session.
	CompletePortalTx(context.Context, db.Tx, PortalCompletion, bool) (time.Time, error)
}

// PortalBindingRevoker participates in the native session revocation transaction.
type PortalBindingRevoker interface {
	// ExpirePendingBindingTx scrubs the approval and retires an unchanged registration.
	ExpirePendingBindingTx(context.Context, db.Tx, iampub.TenantID, iampub.SessionID, uuid.UUID) error
}
