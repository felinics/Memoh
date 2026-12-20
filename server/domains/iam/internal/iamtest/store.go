package iamtest

import (
	"math"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
)

const (
	errMsgNotFound    = "not found"
	defaultTestLocale = "en-US"
)

// MemStore aggregates thread-safe in-memory implementations of every narrow IAM repository port.
type MemStore struct {
	Users            *UserRepo
	SecurityEvents   *SecurityEventRepo
	LegalAcceptances *LegalAcceptanceRepo
	Passkeys         *PasskeyRepo
	MFA              *MFARepo
	Passwords        *PasswordRepo
	InstanceState    *InstanceStateRepo
	Tenants          *TenantRepo
	Invitations      *InvitationRepo
	Sessions         *SessionRepo
	TenantAPIKeys    *TenantAPIKeyRepo
	PATs             *PATRepo
	OTP              *OTPRepo
	Ceremonies       *CeremonyRepo
	EmailChanges     *EmailChangeRepo
	OAuth            *OAuthRepo
	DeviceAuth       *DeviceAuthRepo
	Maintenance      *MaintenanceRepo
}

// NewMemStore initializes a complete MemStore with zero nil-interface fields.
func NewMemStore() *MemStore {
	passkeys := NewPasskeyRepo()
	passwords := NewPasswordRepo()
	mfa := NewMFARepo(passkeys)
	mfa.SetPasswordRepo(passwords)
	return &MemStore{
		Users:            NewUserRepo(),
		SecurityEvents:   NewSecurityEventRepo(),
		LegalAcceptances: NewLegalAcceptanceRepo(),
		Passkeys:         passkeys,
		MFA:              mfa,
		Passwords:        passwords,
		InstanceState:    NewInstanceStateRepo(),
		Tenants:          NewTenantRepo(),
		Invitations:      NewInvitationRepo(),
		Sessions:         NewSessionRepo(),
		TenantAPIKeys:    NewTenantAPIKeyRepo(),
		PATs:             NewPATRepo(),
		OTP:              NewOTPRepo(),
		Ceremonies:       NewCeremonyRepo(nil),
		EmailChanges:     NewEmailChangeRepo(),
		OAuth:            NewOAuthRepo(),
		DeviceAuth:       NewDeviceAuthRepo(),
		Maintenance:      NewMaintenanceRepo(),
	}
}

// Repositories returns a ports.Repositories bundle backed by this MemStore.
func (s *MemStore) Repositories() ports.Repositories {
	return ports.Repositories{
		Users:            s.Users,
		SecurityEvents:   s.SecurityEvents,
		LegalAcceptances: s.LegalAcceptances,
		Passkeys:         s.Passkeys,
		MFA:              s.MFA,
		Passwords:        s.Passwords,
		InstanceState:    s.InstanceState,
		Tenants:          s.Tenants,
		TenantMembers:    s.Tenants,
		TenantPurge:      s.Tenants,
		Invitations:      s.Invitations,
		Sessions:         s.Sessions,
		TenantAPIKeys:    s.TenantAPIKeys,
		PATs:             s.PATs,
		OTP:              s.OTP,
		EmailChanges:     s.EmailChanges,
		OAuth:            s.OAuth,
		DeviceAuth:       s.DeviceAuth,
		Maintenance:      s.Maintenance,
	}
}

func int32Len(n int) int32 {
	if n <= 0 {
		return 0
	}
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	// #nosec G115 -- n is explicitly bounded to [1, math.MaxInt32].
	return int32(n)
}
