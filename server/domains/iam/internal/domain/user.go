package domain

import (
	"slices"
	"strings"
	"time"
	"unicode"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// Supported FactorKind values enrolled on a User.
const (
	FactorPasskey FactorKind = "PASSKEY"
	FactorTOTP    FactorKind = "TOTP"
	FactorOAuth   FactorKind = "OAUTH"

	maxDisplayNameLen  = 255
	minPasskeyOnlyKeys = 2
)

// FactorKind identifies a primary or strong authentication factor enrolled on a User.
type FactorKind string

// FactorRef identifies a specific enrolled factor being evaluated for removal.
type FactorRef struct {
	Kind      FactorKind
	PasskeyID uuid.UUID
	Provider  string
}

// EnrolledFactors summarizes the customer's currently active login methods and MFA state.
type EnrolledFactors struct {
	PasskeyIDs                 []uuid.UUID
	HasVerifiedTOTP            bool
	UnusedRecoveryCodes        int
	OAuthProviders             []string
	PrimaryEmailLoginAvailable bool
	HasLocalPassword           bool
}

// User is the rich aggregate root governing customer identity lifecycle, profile updates,
// anti-lockout factor invariants, and GDPR tombstoning.
type User struct {
	Record  public.User
	Factors EnrolledFactors
}

// NewUser constructs a new active User aggregate root and its UserCreatedV1 domain event.
func NewUser(id public.UserID, email, displayName, canonicalLocale string, now time.Time) (*User, public.UserCreatedV1, error) {
	if id.IsZero() {
		return nil, public.UserCreatedV1{}, FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	normEmail, err := NormalizeIdentityEmail(email)
	if err != nil {
		return nil, public.UserCreatedV1{}, err
	}
	trimmedName := strings.TrimSpace(displayName)
	if trimmedName != "" && (len(trimmedName) > maxDisplayNameLen || strings.ContainsFunc(trimmedName, unicode.IsControl)) {
		return nil, public.UserCreatedV1{}, FieldError("display_name", apperr.ViolationInvalidFormat, "valid display_name is required")
	}
	createdAt := now.UTC()
	record := public.User{
		ID:              id,
		Email:           normEmail,
		EmailNormalized: normEmail,
		DisplayName:     trimmedName,
		Status:          public.UserActive,
		Locale:          canonicalLocale,
		CreatedAt:       createdAt,
		UpdatedAt:       createdAt,
	}
	evt := public.UserCreatedV1{
		UserID:    id.UUID(),
		CreatedAt: createdAt,
	}
	return &User{Record: record}, evt, nil
}

// RehydrateUser reconstructs a User aggregate root from persistence state.
func RehydrateUser(record public.User, factors EnrolledFactors) *User {
	return &User{
		Record:  record,
		Factors: factors,
	}
}

// RequireActive ensures the User is in UserActive status.
func (u *User) RequireActive() error {
	if u.Record.Status != public.UserActive {
		return apperr.New(apperr.KindPermissionDenied, public.CodeUserInactive, "user is not active")
	}
	return nil
}

// UpdateProfile validates and applies profile display name and canonical locale updates.
func (u *User) UpdateProfile(displayName, canonicalLocale *string, now time.Time) error {
	if err := u.RequireActive(); err != nil {
		return err
	}
	if displayName != nil {
		trimmed := strings.TrimSpace(*displayName)
		if trimmed == "" {
			return FieldError("display_name", apperr.ViolationRequired, "display_name is required")
		}
		if len(trimmed) > maxDisplayNameLen || strings.ContainsFunc(trimmed, unicode.IsControl) {
			return FieldError("display_name", apperr.ViolationInvalidFormat, "valid display_name is required")
		}
		u.Record.DisplayName = trimmed
	}
	if canonicalLocale != nil {
		u.Record.Locale = *canonicalLocale
	}
	u.Record.UpdatedAt = now.UTC()
	return nil
}

// ValidateFactorRemoval enforces the single authoritative Anti-Lockout invariant across
// passkey deletion, TOTP disabling, and OAuth identity unlinking.
// TOTP is a second factor and never counts as a standalone primary login method.
//
// Recovery codes are only redeemable after a primary login, so an account whose only primary
// login method is passkeys must keep at least minPasskeyOnlyKeys passkeys: losing a single
// device would otherwise lock the account out even with every recovery code saved.
func (u *User) ValidateFactorRemoval(removing FactorRef) error {
	if err := u.RequireActive(); err != nil {
		return err
	}

	remainingPasskeys, _, remainingOAuth, err := u.remainingFactorsAfter(removing)
	if err != nil {
		return err
	}

	_, validEmailErr := NormalizeIdentityEmail(u.Record.EmailNormalized)
	hasPrimaryEmail := u.Factors.PrimaryEmailLoginAvailable && validEmailErr == nil
	if hasPrimaryEmail || u.Factors.HasLocalPassword || remainingOAuth > 0 {
		return nil
	}
	if remainingPasskeys == 0 {
		return AntiLockout()
	}
	if removing.Kind != FactorTOTP && remainingPasskeys < minPasskeyOnlyKeys {
		return AntiLockout()
	}
	return nil
}

// Suspend transitions an ACTIVE user into SUSPENDED.
func (u *User) Suspend(now time.Time) error {
	if u.Record.Status != public.UserActive {
		return apperr.New(apperr.KindPrecondition, public.CodeUserInvalidState, "only active users can be suspended")
	}
	u.Record.Status = public.UserSuspended
	u.Record.UpdatedAt = now.UTC()
	return nil
}

// Unsuspend restores a SUSPENDED user back to ACTIVE.
func (u *User) Unsuspend(now time.Time) error {
	if u.Record.Status != public.UserSuspended {
		return apperr.New(apperr.KindPrecondition, public.CodeUserInvalidState, "user is not suspended")
	}
	u.Record.Status = public.UserActive
	u.Record.UpdatedAt = now.UTC()
	return nil
}

// Tombstone enforces the sole-owner erasure guard and transitions the User to UserDeletedTombstone.
func (u *User) Tombstone(soleOwnedTenants []public.TenantID, now time.Time) (public.UserDeletedV1, error) {
	if err := u.RequireActive(); err != nil {
		return public.UserDeletedV1{}, err
	}
	if len(soleOwnedTenants) > 0 {
		return public.UserDeletedV1{}, apperr.New(
			apperr.KindPrecondition,
			public.CodeSoleOwnerMustTransferOrDeleteTenant,
			"transfer ownership or delete owned tenants before deleting account",
		).WithField("tenant_id", soleOwnedTenants[0].String())
	}
	ts := now.UTC()
	u.Record.Status = public.UserDeletedTombstone
	u.Record.UpdatedAt = ts
	return public.UserDeletedV1{
		UserID:    u.Record.ID.UUID(),
		DeletedAt: ts,
	}, nil
}

func (u *User) remainingFactorsAfter(removing FactorRef) (int, bool, int, error) {
	remainingPasskeys := len(u.Factors.PasskeyIDs)
	hasVerifiedTOTP := u.Factors.HasVerifiedTOTP
	remainingOAuth := len(u.Factors.OAuthProviders)

	switch removing.Kind {
	case FactorPasskey:
		if removing.PasskeyID != uuid.Nil() && slices.Contains(u.Factors.PasskeyIDs, removing.PasskeyID) {
			remainingPasskeys--
		}
	case FactorTOTP:
		hasVerifiedTOTP = false
	case FactorOAuth:
		if removing.Provider != "" {
			remainingOAuth = countRemainingProviders(u.Factors.OAuthProviders, removing.Provider)
		}
	default:
		return 0, false, 0, FieldError("factor_kind", apperr.ViolationInvalidEnum, "unsupported factor kind")
	}
	return remainingPasskeys, hasVerifiedTOTP, remainingOAuth, nil
}

func countRemainingProviders(providers []string, removing string) int {
	kept := 0
	for _, p := range providers {
		if p != removing {
			kept++
		}
	}
	return kept
}
