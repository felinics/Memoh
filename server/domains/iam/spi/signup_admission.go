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

// RestrictedSignupInput carries prospective user context for evaluating restricted signup admission
// when OpenSignup is false and no allowed tenant invitation matched.
type RestrictedSignupInput struct {
	// Policy is the effective admission policy resolved inside the active transaction.
	Policy iampub.AdmissionPolicy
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
	// TenantInvitationTokenProvided reports whether the caller submitted a non-empty tenant invitation token.
	TenantInvitationTokenProvided bool
	// TenantInvitationMatched reports whether the submitted tenant invitation token matched a valid pending invitation.
	TenantInvitationMatched bool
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

// TenantSignupPrepareInput carries same-transaction inputs for verifying and consuming a signup admission grant
// inside the initial tenant provisioning transaction before inserting the customer user record.
type TenantSignupPrepareInput struct {
	// EmailNormalized is the canonical normalized email address being provisioned.
	EmailNormalized string
	// GrantRequired reports whether restricted admission requires an active waitlist approval or signup invitation grant.
	GrantRequired bool
	// GrantID carries the optional admission grant UUID recorded during primary signup evaluation.
	GrantID uuid.UUID
	// SignupInviteCode carries the optional plaintext signup invitation code submitted by the caller.
	SignupInviteCode string `json:"-"`
	// Now is the transaction timestamp in UTC.
	Now time.Time
}

// TenantSignupPrepared carries optional fallback profile attributes loaded from a prior admission application.
type TenantSignupPrepared struct {
	// FallbackDisplayName holds an optional display name captured on a prior admission entry.
	FallbackDisplayName string
	// FallbackLocale holds an optional BCP-47 locale tag captured on a prior admission entry.
	FallbackLocale string
}

// SignupAdmissionHook allows an external edition (such as Cloud IAM) to supply dynamic admission policy overrides,
// waitlist admission, and signup invitation code redemption inside OSS IAM's customer signup and erasure transactions.
type SignupAdmissionHook interface {
	// EffectivePolicy returns the active customer signup admission policy outside a transaction using fallback as baseline.
	EffectivePolicy(ctx context.Context, fallback iampub.AdmissionPolicy) iampub.AdmissionPolicy
	// RestrictedSignupRedirectPath returns the frontend relative path used when OAuth sign-in is gated by restricted admission.
	RestrictedSignupRedirectPath(defaultPath string) string
	// EffectivePolicyTx returns the active customer signup admission policy inside an open transaction r using fallback as baseline.
	EffectivePolicyTx(ctx context.Context, r db.GlobalReader, fallback iampub.AdmissionPolicy) (iampub.AdmissionPolicy, error)
	// HasRestrictedSignupGrantTx reports whether normalizedEmail or signupInviteCode holds a valid restricted signup grant
	// so anonymous OTP challenges are not suppressed for pre-approved or invited applicants.
	HasRestrictedSignupGrantTx(ctx context.Context, tx db.GlobalTx, normalizedEmail, signupInviteCode string, now time.Time) (bool, error)
	// ValidateSignupInviteForKnownEmailTx reports whether a non-empty signupInviteCode is valid for an already-registered email.
	ValidateSignupInviteForKnownEmailTx(ctx context.Context, tx db.GlobalTx, normalizedEmail, signupInviteCode string, now time.Time) (bool, error)
	// DecideRestrictedSignupTx evaluates restricted signup admission (waitlist approval, signup invitation code, or waitlist enqueue).
	DecideRestrictedSignupTx(ctx context.Context, tx db.GlobalTx, in RestrictedSignupInput) (RestrictedSignupDecision, error)
	// PrepareSignupInTenantTx locks any admission state in tx, consumes a required signup invitation grant when GrantRequired is true,
	// and returns optional fallback profile attributes (or ErrSignupAdmissionChanged if the grant is no longer valid).
	PrepareSignupInTenantTx(ctx context.Context, tx db.Tx, in TenantSignupPrepareInput) (TenantSignupPrepared, error)
	// FinalizeSignupInTenantTx marks any pending or approved admission record for emailNormalized as converted inside tx.
	FinalizeSignupInTenantTx(ctx context.Context, tx db.Tx, emailNormalized string, now time.Time) error
	// EraseCustomerAdmissionTx erases any email-keyed admission records for userID and emailNormalized during account erasure.
	EraseCustomerAdmissionTx(ctx context.Context, tx db.GlobalTx, userID iampub.UserID, emailNormalized string) error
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

// AdmissionTicketIssuer is an optional SPI capability wired via Extension.AdmissionTicketIssuer
// to issue a short-lived opaque ticket outside PostgreSQL transactions when restricted signup
// pauses a verified email identity.
type AdmissionTicketIssuer interface {
	// IssueAdmissionTicket persists a short-lived ticket outside any database transaction and returns
	// its raw opaque token and authoritative lifetime once for HttpOnly cookie transport, or an empty
	// Token when no ticket applies.
	IssueAdmissionTicket(ctx context.Context, in AdmissionTicketInput) (IssuedAdmissionTicket, error)
}
