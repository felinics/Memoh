package spi

import (
	"context"
	"errors"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// ErrSignupAdmissionChanged signals that the effective signup admission policy or admission grant
// changed between primary challenge verification and atomic user/tenant provisioning, triggering a bounded retry.
var ErrSignupAdmissionChanged = errors.New("iam spi: signup admission changed during provisioning")

// SignupGrantCheckInput carries inputs for a read-only signup admission grant check inside an active write transaction.
type SignupGrantCheckInput struct {
	// EmailNormalized is the canonical normalized email address of the applicant.
	EmailNormalized string
	// SignupInviteCode is the trimmed optional signup invitation code submitted by the caller.
	SignupInviteCode string `json:"-"`
	// Now is the transaction evaluation timestamp in UTC.
	Now time.Time
}

// SignupGrantCheck reports orthogonal restricted-signup grant facts evaluated without mutating admission state.
type SignupGrantCheck struct {
	// InviteCodeValid reports whether a non-empty SignupInviteCode is currently redeemable by EmailNormalized.
	InviteCodeValid bool
	// Preapproved reports whether EmailNormalized currently holds a pre-approved admission record.
	Preapproved bool
}

// RestrictedSignupInput carries prospective user context for evaluating restricted signup admission
// when OpenSignup is false and no allowed tenant invitation matched.
type RestrictedSignupInput struct {
	// EmailNormalized is the canonical normalized email address of the prospective user.
	EmailNormalized string
	// EmailVerified reports whether the caller proved email ownership (for example via email OTP,
	// magic link, or verified external identity provider) prior to admission evaluation.
	EmailVerified bool
	// DisplayName is the optional caller- or provider-supplied display name.
	DisplayName string
	// Locale is the resolved BCP-47 locale tag for the prospective user.
	Locale string
	// SignupInviteCode is the trimmed optional signup invitation code submitted by the caller.
	SignupInviteCode string `json:"-"`
	// AllowWaitlistEnqueue reports whether an unapproved prospective user may be enqueued for waitlist review
	// rather than receiving INVITE_REQUIRED.
	AllowWaitlistEnqueue bool
	// Now is the transaction evaluation timestamp in UTC.
	Now time.Time
}

// RestrictedSignupDecision reports whether a restricted signup may proceed or must return an admission outcome.
type RestrictedSignupDecision struct {
	// Allowed reports whether signup provisioning is authorized to proceed.
	Allowed bool
	// Outcome holds the non-authenticated AuthOutcome (such as WAITLIST_REQUIRED or INVITE_REQUIRED) when Allowed is false.
	Outcome iampub.AuthOutcome
	// GrantID carries an optional admission grant UUID (such as a signup invitation UUID) verified during provisioning.
	GrantID uuid.UUID
	// FallbackDisplayName carries an optional display name loaded from a prior approved admission application.
	FallbackDisplayName string
}

// SignupConsumeInput carries same-transaction inputs for verifying and consuming a signup admission grant
// and converting any pending or approved admission record during atomic user and tenant provisioning.
type SignupConsumeInput struct {
	// EmailNormalized is the canonical normalized email address being provisioned.
	EmailNormalized string
	// GrantRequired reports whether restricted admission requires an active pre-approval or signup invitation grant.
	GrantRequired bool
	// GrantID carries the optional admission grant UUID recorded during primary signup evaluation.
	GrantID uuid.UUID
	// SignupInviteCode carries the optional plaintext signup invitation code submitted by the caller.
	SignupInviteCode string `json:"-"`
	// Now is the transaction timestamp in UTC.
	Now time.Time
}

// SignupAdmissionProfile carries optional fallback profile attributes loaded from a prior admission application.
type SignupAdmissionProfile struct {
	// FallbackDisplayName holds an optional display name captured on a prior admission entry.
	FallbackDisplayName string
	// FallbackLocale holds an optional BCP-47 locale tag captured on a prior admission entry.
	FallbackLocale string
}

// AdmissionTicketInput carries verified prospective user context for minting a short-lived
// post-transaction admission ticket when restricted signup pauses a verified identity.
type AdmissionTicketInput struct {
	// Outcome holds the non-authenticated AuthOutcome returned by DecideRestrictedSignupTx.
	Outcome iampub.AuthOutcome
	// EmailNormalized is the canonical normalized verified email address.
	EmailNormalized string
	// DisplayName is the optional caller- or provider-supplied display name.
	DisplayName string
	// Locale is the resolved BCP-47 locale tag for the prospective user.
	Locale string
}

// IssuedAdmissionTicket carries a newly minted opaque admission ticket and its authoritative lifetime.
type IssuedAdmissionTicket struct {
	// Token is the raw opaque admission ticket returned once for HttpOnly cookie transport, or "" when no ticket applies.
	Token string `json:"-"`
	// TTL is the authoritative lifetime of Token used to bound the browser cookie Max-Age.
	TTL time.Duration
}

// SignupAdmissionProvider allows an external host or admission extension to supply dynamic admission policy overrides,
// waitlist admission, signup invitation redemption, verified admission tickets, and account-erasure cleanup inside
// IAM customer signup and erasure transactions.
type SignupAdmissionProvider interface {
	// EffectivePolicy returns the active customer signup admission policy outside a transaction using fallback as baseline.
	EffectivePolicy(ctx context.Context, fallback iampub.AdmissionPolicy) iampub.AdmissionPolicy
	// EffectivePolicyTx returns the active customer signup admission policy inside an open transaction r using fallback as baseline.
	EffectivePolicyTx(ctx context.Context, r db.GlobalReader, fallback iampub.AdmissionPolicy) (iampub.AdmissionPolicy, error)
	// CheckSignupGrantTx evaluates whether EmailNormalized or SignupInviteCode currently holds a restricted signup grant
	// without mutating admission state.
	CheckSignupGrantTx(ctx context.Context, tx db.WriteTx, in SignupGrantCheckInput) (SignupGrantCheck, error)
	// DecideRestrictedSignupTx evaluates restricted signup admission (pre-approval, signup invitation code, or waitlist enqueue).
	DecideRestrictedSignupTx(ctx context.Context, tx db.WriteTx, in RestrictedSignupInput) (RestrictedSignupDecision, error)
	// ConsumeSignupAdmissionTx locks admission state in tx, verifies and consumes any required grant when GrantRequired is true,
	// marks any eligible pending or approved admission record as converted, and returns optional fallback profile attributes
	// (or ErrSignupAdmissionChanged if the grant is no longer valid).
	ConsumeSignupAdmissionTx(ctx context.Context, tx db.WriteTx, in SignupConsumeInput) (SignupAdmissionProfile, error)
	// IssueAdmissionTicket persists a short-lived ticket outside any database transaction and returns
	// its raw opaque token and authoritative lifetime once for HttpOnly cookie transport, or an empty
	// Token when no ticket applies.
	IssueAdmissionTicket(ctx context.Context, in AdmissionTicketInput) (IssuedAdmissionTicket, error)
	// EraseCustomerAdmissionTx erases any email-keyed admission records for userID and emailNormalized during account erasure.
	// Requires a global transaction so email-erasure RLS policies can execute without tenant scoping.
	EraseCustomerAdmissionTx(ctx context.Context, tx db.GlobalTx, userID iampub.UserID, emailNormalized string) error
}

// HasGrant reports whether either a valid signup invite code or a pre-approved admission record grants signup access.
func (c SignupGrantCheck) HasGrant() bool {
	return c.InviteCodeValid || c.Preapproved
}
