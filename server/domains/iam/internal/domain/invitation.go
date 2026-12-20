package domain

import (
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// Invitation is the aggregate root governing tenant invitation issuance, eligibility, acceptance, decline, and revocation.
type Invitation struct {
	Record public.TenantInvitation
}

// NewInvitation creates a pending email-bound tenant invitation for an ordinary role.
func NewInvitation(
	id public.TenantInvitationID,
	tenantID public.TenantID,
	rawEmail string,
	role public.Role,
	invitedBy public.UserID,
	ttl time.Duration,
	now time.Time,
) (*Invitation, error) {
	v := apperr.NewValidator(public.CodeInvalidInput, "invitation id, tenant_id, and invited_by are required")
	if id.IsZero() {
		v.Add("invitation_id", apperr.ViolationRequired, "invitation_id is required")
	}
	if tenantID.IsZero() {
		v.Add("tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	if invitedBy.IsZero() {
		v.Add("invited_by_user_id", apperr.ViolationRequired, "invited_by_user_id is required")
	}
	if err := v.Err(); err != nil {
		return nil, err
	}
	email, err := NormalizeIdentityEmail(rawEmail)
	if err != nil {
		return nil, err
	}
	if !OrdinaryRole(role) {
		return nil, FieldError("role", apperr.ViolationInvalidEnum, "role must be ADMIN or MEMBER")
	}
	if ttl <= 0 {
		return nil, FieldError("ttl", apperr.ViolationMinValue, "positive invitation ttl is required")
	}
	ts := now.UTC()
	return &Invitation{
		Record: public.TenantInvitation{
			ID:              id,
			TenantID:        tenantID,
			EmailNormalized: email,
			Role:            role,
			InvitedByUserID: invitedBy,
			Status:          public.TenantInvitationPending,
			ExpiresAt:       ts.Add(ttl),
			CreatedAt:       ts,
		},
	}, nil
}

// RehydrateInvitation reconstructs an Invitation aggregate from persistence.
func RehydrateInvitation(record public.TenantInvitation) *Invitation {
	return &Invitation{Record: record}
}

// IsEligible reports whether the invitation can be redeemed by the normalized email at now.
func (inv *Invitation) IsEligible(normalizedEmail string, now time.Time) bool {
	return normalizedEmail != "" &&
		inv.Record.EmailNormalized == normalizedEmail &&
		inv.Record.Status == public.TenantInvitationPending &&
		inv.Record.ExpiresAt.After(now.UTC()) &&
		OrdinaryRole(inv.Record.Role)
}

// EffectiveStatus returns EXPIRED when a PENDING invitation has reached or passed its expiration deadline.
func (inv *Invitation) EffectiveStatus(now time.Time) public.TenantInvitationStatus {
	if inv.Record.Status == public.TenantInvitationPending && !inv.Record.ExpiresAt.After(now.UTC()) {
		return public.TenantInvitationExpired
	}
	return inv.Record.Status
}

// Accept transitions a pending invitation to ACCEPTED if eligible for actor and email at now.
func (inv *Invitation) Accept(actor public.UserID, normalizedEmail string, now time.Time) error {
	if actor.IsZero() || !inv.IsEligible(normalizedEmail, now) {
		return InvitationUnavailable()
	}
	ts := now.UTC()
	inv.Record.Status = public.TenantInvitationAccepted
	inv.Record.AcceptedByUserID = &actor
	inv.Record.AcceptedAt = &ts
	return nil
}

// Decline declines a pending invitation without granting tenant membership.
func (inv *Invitation) Decline(actor public.UserID, normalizedEmail string, now time.Time) error {
	if actor.IsZero() || !inv.IsEligible(normalizedEmail, now) {
		return InvitationUnavailable()
	}
	inv.Record.Status = public.TenantInvitationRevoked
	return nil
}
