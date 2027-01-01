package spi

import (
	"context"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// EnrollmentSessionVerifier checks the exact session, not just the credential class.
type EnrollmentSessionVerifier interface {
	// IsEnrollmentBrowserSession checks the browser source and exact live user/session pair.
	IsEnrollmentBrowserSession(context.Context, db.GlobalReader, iampub.UserID, iampub.SessionID) (bool, error)
	// IsEnrollmentReuseSession checks native ownership, tenant and context generation.
	IsEnrollmentReuseSession(context.Context, db.GlobalReader, iampub.UserID, iampub.TenantID, iampub.SessionID, int64) (bool, error)
}

// PortalApproval is a preflight snapshot. ClaimPortalTx rechecks it under lock.
type PortalApproval struct {
	// TenantID is fixed at issuance.
	TenantID iampub.TenantID
	// UserID identifies the issuing user.
	UserID iampub.UserID
	// BrowserSessionID and ExpectedReuseSessionID determine the ordered session locks.
	BrowserSessionID, ExpectedReuseSessionID iampub.SessionID
	// EnrollmentID, AttemptID and WorkspaceID pin the approved exchange and reservation.
	EnrollmentID, AttemptID, WorkspaceID uuid.UUID
	// ExpectedContextGeneration and Revision fence session switches and approval changes.
	ExpectedContextGeneration, Revision int64
	// OwnerScope and SessionMode determine the permission and session requirements.
	OwnerScope, SessionMode string
	// CodeChallengeSHA256 is the digest of the single-use claim verifier.
	CodeChallengeSHA256 []byte
	// DecidedAt must be later than the last credential invalidation.
	DecidedAt time.Time
	// CredentialID is reserved before inserting a pending confirmation.
	CredentialID uuid.UUID
	// ClaimedAt is shared by both domains to derive the same confirmation deadline.
	ClaimedAt time.Time
}

// PortalBinding contains the persisted binding and database-derived confirmation deadline.
type PortalBinding struct {
	// CredentialID identifies the new Link binding.
	CredentialID uuid.UUID
	// WorkspaceName is the approved display name.
	WorkspaceName string
	// AccessRevision fences future replacements.
	AccessRevision int64
	// ConfirmExpiresAt is the exclusive confirmation deadline.
	ConfirmExpiresAt time.Time
}

// PortalCompletion names the exact binding that must have a live route.
type PortalCompletion struct {
	// TenantID fixes the tenant read and write scopes.
	TenantID iampub.TenantID
	// UserID identifies the authenticated session owner.
	UserID iampub.UserID
	// SessionID identifies the authenticated native session.
	SessionID iampub.SessionID
	// EnrollmentID, WorkspaceID and CredentialID must match the committed claim.
	EnrollmentID, WorkspaceID, CredentialID uuid.UUID
}

// PortalEnrollmentCoordinator participates in the caller's tenant scope. Only
// CheckPortalLink may consult the route registry, outside the write transaction.
type PortalEnrollmentCoordinator interface {
	// GetPortalApproval reads claim facts before acquiring IAM locks.
	GetPortalApproval(context.Context, iampub.TenantID, uuid.UUID, uuid.UUID) (PortalApproval, error)
	// ClaimPortalTx locks and consumes one approval and returns an optional disconnect callback.
	ClaimPortalTx(context.Context, db.Tx, PortalApproval, iampub.SessionID) (PortalBinding, PostCommitFunc, error)
	// CheckPortalLink returns a nonzero completion time for idempotent retries.
	CheckPortalLink(context.Context, PortalCompletion) (time.Time, error)
	// CompletePortalTx checks the locked binding and whether a pending confirmation was removed.
	CompletePortalTx(context.Context, db.Tx, PortalCompletion, bool) (time.Time, error)
}
