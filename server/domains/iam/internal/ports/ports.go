package ports

import (
	"context"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// UserCoreRepository persists the core User aggregate root, admission email locks, and customer erasure operations.
type UserCoreRepository interface {
	LockAdmissionEmail(ctx context.Context, tx db.WriteTx, email string) error
	InsertUser(ctx context.Context, tx db.Tx, user public.User) (public.User, error)
	GetUserByID(ctx context.Context, r db.GlobalReader, id public.UserID) (public.User, error)
	ListUsersByIDs(ctx context.Context, r db.GlobalReader, ids []public.UserID) ([]public.User, error)
	GetUserByNormalizedEmail(ctx context.Context, r db.GlobalReader, normalizedEmail string) (public.User, error)
	ListUsersByNormalizedEmails(ctx context.Context, r db.GlobalReader, normalizedEmails []string) ([]public.User, error)
	HasActiveUserByNormalizedEmail(ctx context.Context, r db.GlobalReader, normalizedEmail string) (bool, error)
	UpdateUserProfile(ctx context.Context, exec db.GlobalExec, id public.UserID, displayName, locale string, updatedAt time.Time) (public.User, error)
	UpdateUserStatus(ctx context.Context, exec db.GlobalExec, id public.UserID, status public.UserStatus, updatedAt time.Time) (public.User, error)
	UpdateUserEmail(ctx context.Context, tx db.GlobalTx, id public.UserID, normalizedEmail string, updatedAt time.Time) error
	BumpUserCredentialsRevokedAt(ctx context.Context, tx db.WriteTx, userID public.UserID, at time.Time) error
	LockCustomer(ctx context.Context, tx db.WriteTx, id public.UserID) (public.User, error)
	LockCustomerForShare(ctx context.Context, tx db.WriteTx, id public.UserID) (public.User, error)
	TombstoneCustomer(ctx context.Context, tx db.GlobalTx, user public.User, at time.Time) error
	EraseCustomerCredentials(ctx context.Context, tx db.GlobalTx, userID public.UserID) (ErasedCredentials, error)
}

// SecurityEventRepository appends immutable IAM authentication security events.
type SecurityEventRepository interface {
	InsertAuthSecurityEvent(ctx context.Context, exec db.GlobalExec, event AuthSecurityEvent) error
}

// LegalAcceptanceRepository persists and queries immutable user legal agreement acceptances.
type LegalAcceptanceRepository interface {
	InsertLegalAcceptance(ctx context.Context, exec db.GlobalExec, acceptance public.LegalAcceptance) (public.LegalAcceptance, error)
	ListUserLegalAcceptances(ctx context.Context, r db.GlobalReader, userID public.UserID, limit int32) ([]public.LegalAcceptance, error)
}

// PasskeyRepository persists WebAuthn passkey credentials for customers.
type PasskeyRepository interface {
	ListPasskeys(ctx context.Context, tx db.GlobalTx, userID public.UserID) ([]Passkey, error)
	InsertPasskey(ctx context.Context, tx db.GlobalTx, key Passkey) (public.Passkey, error)
	FindPasskeyOwner(ctx context.Context, tx db.GlobalTx, credID []byte) (public.UserID, error)
	UsePasskey(ctx context.Context, tx db.GlobalTx, key Passkey, at time.Time) error
	RenamePasskey(ctx context.Context, tx db.GlobalTx, userID public.UserID, id uuid.UUID, nickname string) (public.Passkey, error)
	DeletePasskey(ctx context.Context, tx db.GlobalTx, userID public.UserID, id uuid.UUID) error
	DeleteAllPasskeys(ctx context.Context, tx db.GlobalTx, userID public.UserID) (int32, error)
}

// MFARepository persists TOTP factors, MFA status summaries, and recovery codes.
type MFARepository interface {
	GetMFAStatus(ctx context.Context, tx db.GlobalTx, userID public.UserID) (public.MFAStatus, error)
	GetTOTPFactor(ctx context.Context, tx db.GlobalTx, userID public.UserID) (TOTPFactor, error)
	UpsertPendingTOTP(ctx context.Context, tx db.GlobalTx, factor TOTPFactor) error
	RecordTOTPStep(ctx context.Context, tx db.GlobalTx, userID public.UserID, step int64, at time.Time) error
	DeleteTOTP(ctx context.Context, tx db.GlobalTx, userID public.UserID) (bool, error)
	ListUnusedRecoveryCodes(ctx context.Context, tx db.GlobalTx, userID public.UserID) ([]RecoveryCode, error)
	DeleteRecoveryCodes(ctx context.Context, tx db.GlobalTx, userID public.UserID, unusedOnly bool) error
	DeleteAllRecoveryCodes(ctx context.Context, tx db.GlobalTx, userID public.UserID) (int32, error)
	InsertRecoveryCode(ctx context.Context, tx db.GlobalTx, userID public.UserID, code RecoveryCode, at time.Time) error
	UseRecoveryCode(ctx context.Context, tx db.GlobalTx, id uuid.UUID, at time.Time) error
}

// PasswordRepository persists customer Argon2id password hashes in public.iam_user_passwords.
type PasswordRepository interface {
	GetUserPasswordHash(ctx context.Context, tx db.GlobalTx, userID public.UserID) (UserPassword, bool, error)
	HasUserPassword(ctx context.Context, tx db.GlobalTx, userID public.UserID) (bool, error)
	UpsertUserPassword(ctx context.Context, tx db.WriteTx, userID public.UserID, passwordHash string, updatedAt time.Time) error
	DeleteUserPassword(ctx context.Context, tx db.WriteTx, userID public.UserID) error
}

// InstanceStateRepository persists the single-tenant bootstrap singleton in public.iam_instance_state.
type InstanceStateRepository interface {
	LockInstanceBootstrap(ctx context.Context, tx db.WriteTx) error
	GetInstanceState(ctx context.Context, r db.GlobalReader) (InstanceState, bool, error)
	InsertInstanceState(ctx context.Context, tx db.WriteTx, defaultTeamID public.TeamID, initializedAt time.Time) (InstanceState, error)
}

// TeamCoreRepository persists the Team aggregate root and team-level advisory locks.
type TeamCoreRepository interface {
	InsertTeam(ctx context.Context, tx db.Tx, team public.Team) (public.Team, error)
	GetTeamByID(ctx context.Context, r db.Reader, id public.TeamID) (public.Team, error)
	GetTeamWithMemberRole(ctx context.Context, r db.Reader, teamID public.TeamID, userID public.UserID) (public.Team, public.Role, error)
	GetTeamByIDGlobal(ctx context.Context, r db.GlobalReader, id public.TeamID) (public.Team, error)
	ListTeamsByIDs(ctx context.Context, r db.GlobalReader, ids []public.TeamID) ([]public.Team, error)
	ListTeamsBySlugs(ctx context.Context, r db.GlobalReader, slugs []string) ([]public.Team, error)
	SearchTeamsDirectory(ctx context.Context, r db.GlobalReader, queryLike string, queryID *uuid.UUID, limit int32) ([]public.Team, error)
	GetTeamForUpdate(ctx context.Context, tx db.Tx, teamID public.TeamID) (public.Team, error)
	UpdateTeamStatus(ctx context.Context, tx db.Tx, teamID public.TeamID, status public.TeamStatus, deleteAfter *time.Time, at time.Time) (public.Team, error)
	UpdateTeamSuspension(ctx context.Context, tx db.Tx, teamID public.TeamID, suspendedAt *time.Time, at time.Time) (public.Team, error)
	UpdateTeamProfile(ctx context.Context, tx db.Tx, teamID public.TeamID, displayName, slug string, at time.Time) (public.Team, error)
	LockTeamOwner(ctx context.Context, tx db.WriteTx, ownerID public.UserID) error
	LockTeamLifecycle(ctx context.Context, tx db.WriteTx, teamID public.TeamID) error
}

// TeamMemberRepository persists team memberships and actor-scoped membership queries.
type TeamMemberRepository interface {
	InsertTeamMember(ctx context.Context, tx db.Tx, member public.TeamMember) (public.TeamMember, error)
	GetTeamMember(ctx context.Context, r db.Reader, teamID public.TeamID, userID public.UserID) (public.TeamMember, error)
	ListTeamMembers(ctx context.Context, r db.Reader, teamID public.TeamID) ([]public.TeamMember, error)
	ListTeamMembersPaginated(ctx context.Context, r db.Reader, filter ListTeamMembersFilter) ([]public.TeamMember, error)
	ListTeamMembersGlobal(ctx context.Context, r db.GlobalReader, teamID public.TeamID) ([]public.TeamMember, error)
	CountTeamMembersByRole(ctx context.Context, r db.Reader, teamID public.TeamID, role public.Role) (int64, error)
	UpdateTeamMemberRole(ctx context.Context, tx db.Tx, teamID public.TeamID, userID public.UserID, role public.Role) (public.TeamMember, error)
	DeleteTeamMember(ctx context.Context, tx db.Tx, teamID public.TeamID, userID public.UserID) (public.TeamMember, error)
	ListUserMemberships(ctx context.Context, r db.GlobalReader, filter ListUserMembershipsFilter) ([]public.Membership, error)
	ListOwnedActiveTeamIDsInTx(ctx context.Context, r db.Reader, userID public.UserID, ownerRoles []string) ([]public.TeamID, error)
}

// TeamPurgeRepository scans overdue pending-deletion teams and revokes team credentials on purge.
type TeamPurgeRepository interface {
	ListExpiredPendingDeletionTeams(ctx context.Context, r db.GlobalReader, now time.Time, cursor *TeamPurgeCursor, limit int32) ([]ExpiredPendingDeletionTeam, error)
	RevokeTeamCredentialsForDeletion(ctx context.Context, tx db.Tx, teamID public.TeamID, at time.Time) ([][]byte, error)
}

// InvitationRepository persists the TeamInvitation aggregate root.
type InvitationRepository interface {
	DiscoverTeamInvitationByHash(ctx context.Context, tx db.GlobalTx, digest []byte) (public.TeamInvitation, error)
	HasActivePendingTeamInvitation(ctx context.Context, r db.Reader, teamID public.TeamID, normalizedEmail string, now time.Time) (bool, error)
	InsertTeamInvitation(ctx context.Context, tx db.Tx, invite public.TeamInvitation, digest []byte) (public.TeamInvitation, error)
	GetTeamInvitationForUpdate(ctx context.Context, tx db.Tx, teamID public.TeamID, digest []byte) (public.TeamInvitation, error)
	GetTeamInvitationByIDForUpdate(ctx context.Context, tx db.Tx, teamID public.TeamID, id public.TeamInvitationID) (public.TeamInvitation, error)
	RotatePendingTeamInvitation(ctx context.Context, tx db.Tx, teamID public.TeamID, id public.TeamInvitationID, newDigest []byte, newExpiresAt, at time.Time) (public.TeamInvitation, error)
	RespondTeamInvitation(ctx context.Context, tx db.Tx, teamID public.TeamID, id public.TeamInvitationID, userID public.UserID, at time.Time, accept bool) (public.TeamInvitation, error)
	RevokeTeamInvitation(ctx context.Context, tx db.Tx, teamID public.TeamID, id public.TeamInvitationID) (public.TeamInvitation, error)
	ListTeamInvitations(ctx context.Context, r db.Reader, filter ListTeamInvitationsFilter) ([]public.TeamInvitation, error)
}

// SessionRepository persists customer browser sessions and step-up verification state.
type SessionRepository interface {
	CreateSession(ctx context.Context, exec db.GlobalExec, session public.Session, digest []byte) (public.Session, error)
	ResolveSession(ctx context.Context, r db.GlobalReader, digest []byte) (ResolvedUserCredential, error)
	ResolveSessionWithTeam(ctx context.Context, r db.Reader, teamID public.TeamID, digest []byte) (ResolvedUserCredential, error)
	GetSessionByID(ctx context.Context, r db.GlobalReader, userID public.UserID, id uuid.UUID) (public.Session, error)
	ListSessions(ctx context.Context, r db.GlobalReader, filter ListSessionsFilter) ([]public.Session, error)
	RevokeSession(ctx context.Context, exec db.GlobalExec, userID public.UserID, id uuid.UUID, at time.Time) ([]byte, error)
	RevokeOtherSessions(ctx context.Context, exec db.GlobalExec, userID public.UserID, keepID uuid.UUID, at time.Time) ([][]byte, error)
	TouchSession(ctx context.Context, exec db.GlobalExec, userID public.UserID, id uuid.UUID, at, cutoff time.Time) (bool, error)
	LockCustomerSession(ctx context.Context, tx db.GlobalTx, id uuid.UUID) (public.Session, error)
	VerifySessionStepUp(ctx context.Context, tx db.GlobalTx, id uuid.UUID, aal string, at time.Time) error
	ClearOtherSessionsStepUp(ctx context.Context, tx db.GlobalTx, userID public.UserID, keepID uuid.UUID) error
	RotateSessionDigest(ctx context.Context, tx db.GlobalTx, id uuid.UUID, digest []byte) ([]byte, error)
}

// TeamAPIKeyRepository persists team-owned machine API keys.
type TeamAPIKeyRepository interface {
	GetTeamAPIKeyByHash(ctx context.Context, r db.GlobalReader, digest []byte) (public.TeamAPIKey, error)
	ResolveTeamAPIKey(ctx context.Context, r db.Reader, teamID public.TeamID, digest []byte) (ResolvedTeamAPIKey, error)
	ListTeamAPIKeys(ctx context.Context, r db.Reader, filter ListTeamAPIKeysFilter) ([]public.TeamAPIKey, error)
	CreateTeamAPIKey(ctx context.Context, tx db.Tx, key public.TeamAPIKey, digest []byte) (public.TeamAPIKey, error)
	GetTeamAPIKeyForUpdate(ctx context.Context, tx db.Tx, teamID public.TeamID, id uuid.UUID) (public.TeamAPIKey, error)
	RotateTeamAPIKey(ctx context.Context, tx db.Tx, teamID public.TeamID, id uuid.UUID, actorID public.UserID, rot CredentialRotation) (public.TeamAPIKey, []byte, error)
	RevokeTeamAPIKey(ctx context.Context, tx db.Tx, teamID public.TeamID, id uuid.UUID, at time.Time) ([]byte, error)
	RevokeAllTeamAPIKeys(ctx context.Context, tx db.Tx, teamID public.TeamID, at time.Time) ([][]byte, error)
	TouchTeamAPIKey(ctx context.Context, tx db.Tx, teamID public.TeamID, id uuid.UUID, at, cutoff time.Time) (bool, error)
}

// PATRepository persists user-owned Personal Access Tokens.
type PATRepository interface {
	ResolvePAT(ctx context.Context, r db.GlobalReader, digest []byte) (ResolvedUserCredential, error)
	ResolvePATWithTeam(ctx context.Context, r db.Reader, teamID public.TeamID, digest []byte) (ResolvedUserCredential, error)
	ListPATs(ctx context.Context, r db.GlobalReader, filter ListPATsFilter) ([]public.PersonalAccessToken, error)
	CreatePAT(ctx context.Context, exec db.GlobalExec, pat public.PersonalAccessToken, digest []byte) (public.PersonalAccessToken, error)
	GetPATForUpdate(ctx context.Context, tx db.GlobalTx, userID public.UserID, id uuid.UUID) (public.PersonalAccessToken, error)
	RotatePAT(ctx context.Context, tx db.GlobalTx, userID public.UserID, id uuid.UUID, rot CredentialRotation) (public.PersonalAccessToken, []byte, error)
	RevokePAT(ctx context.Context, exec db.GlobalExec, userID public.UserID, id uuid.UUID, at time.Time) ([]byte, error)
	RevokeAllPATs(ctx context.Context, exec db.GlobalExec, userID public.UserID, at time.Time) ([][]byte, error)
	TouchPAT(ctx context.Context, exec db.GlobalExec, userID public.UserID, id uuid.UUID, at, cutoff time.Time) (bool, error)
}

// OTPRepository persists login and step-up email OTP challenges.
type OTPRepository interface {
	CreateOTPChallenge(ctx context.Context, exec db.GlobalExec, challenge domain.OTPChallengeRecord) error
	GetOTPChallengeEmail(ctx context.Context, r db.GlobalReader, id uuid.UUID) (string, error)
	GetOTPChallengeForUpdate(ctx context.Context, tx db.WriteTx, id uuid.UUID) (domain.OTPChallengeRecord, error)
	AttemptOrConsumeOTPChallenge(ctx context.Context, tx db.WriteTx, id uuid.UUID, at time.Time, consume bool) (bool, error)
	LockStepUpOTP(ctx context.Context, tx db.GlobalTx, id uuid.UUID) (domain.OTPChallengeRecord, error)
	ExpireEmailOTPChallenges(ctx context.Context, tx db.GlobalTx, normalizedEmail string, expiredAt time.Time) error
}

// EmailChangeRepository persists customer mailbox change ceremonies.
type EmailChangeRepository interface {
	InsertEmailChange(ctx context.Context, tx db.GlobalTx, change domain.EmailChangeRecord) error
	GetPendingEmailChangeByUser(ctx context.Context, r db.GlobalReader, userID public.UserID, now time.Time) (public.PendingEmailChange, bool, error)
	LockEmailChange(ctx context.Context, tx db.GlobalTx, userID public.UserID, id uuid.UUID) (domain.EmailChangeRecord, error)
	FindEmailChangeByCancelDigest(ctx context.Context, tx db.GlobalTx, digest []byte) (uuid.UUID, public.UserID, error)
	IncrementEmailChangeAttempts(ctx context.Context, tx db.GlobalTx, id uuid.UUID) error
	CompleteEmailChange(ctx context.Context, tx db.GlobalTx, change domain.EmailChangeRecord, at time.Time) error
	CancelEmailChange(ctx context.Context, tx db.GlobalTx, change domain.EmailChangeRecord, at time.Time) ([][]byte, error)
	AbortPendingEmailChanges(ctx context.Context, tx db.GlobalTx, userID public.UserID) ([]uuid.UUID, error)
}

// OAuthRepository persists linked external customer OAuth/OIDC identities.
type OAuthRepository interface {
	LockOAuthSubject(ctx context.Context, tx db.WriteTx, provider, subject string) error
	FindOAuthIdentity(ctx context.Context, r db.GlobalReader, provider, subject string) (OAuthIdentity, error)
	CreateOAuthIdentity(ctx context.Context, exec db.GlobalExec, identity OAuthIdentity) error
	ListOAuthIdentities(ctx context.Context, tx db.GlobalTx, userID public.UserID) ([]public.OAuthIdentity, error)
	HasOAuthIdentity(ctx context.Context, tx db.GlobalTx, userID public.UserID) (bool, error)
	RecordOAuthUse(ctx context.Context, exec db.GlobalExec, id uuid.UUID, userID public.UserID, now time.Time) error
	DeleteOAuthIdentities(ctx context.Context, tx db.GlobalTx, userID public.UserID, provider string) ([]uuid.UUID, error)
}

// DeviceAuthRepository persists RFC 8628 CLI device authorization grants.
type DeviceAuthRepository interface {
	CreateDeviceAuthorization(ctx context.Context, tx db.GlobalTx, dev domain.DeviceAuthorizationRecord) error
	GetPendingDeviceAuthorization(ctx context.Context, tx db.GlobalTx, userCode string, lock bool, now time.Time) (domain.DeviceAuthorizationRecord, error)
	GetDeviceAuthorizationByHash(ctx context.Context, tx db.GlobalTx, digest []byte) (domain.DeviceAuthorizationRecord, error)
	LockDeviceAuthorization(ctx context.Context, tx db.GlobalTx, digest []byte) (domain.DeviceAuthorizationRecord, error)
	ApproveDeviceAuthorization(ctx context.Context, tx db.GlobalTx, id uuid.UUID, userID public.UserID, teamID *public.TeamID, now time.Time) error
	DenyDeviceAuthorization(ctx context.Context, tx db.GlobalTx, id uuid.UUID) error
	CancelApprovedDeviceAuthorizationsByApprover(ctx context.Context, tx db.GlobalTx, userID public.UserID) (int64, error)
	RecordDevicePoll(ctx context.Context, tx db.GlobalTx, id uuid.UUID, at time.Time, intervalDelta int32) error
	ConsumeDeviceAuthorization(ctx context.Context, tx db.GlobalTx, id uuid.UUID, at time.Time) error
}

// MaintenanceRepository purges expired ephemeral IAM operational artifacts in bounded batches.
type MaintenanceRepository interface {
	PurgeExpiredOperationalStateBatch(ctx context.Context, exec db.GlobalExec, before time.Time, batchLimit int32) (int64, error)
}

// CeremonyStore persists short-lived WebAuthn challenges, plane-namespaced OAuth states,
// and MFA verification tickets (with merged deferred OAuth links) outside PostgreSQL transactions.
type CeremonyStore interface {
	SaveWebAuthnChallenge(ctx context.Context, challenge WebAuthnChallenge, ttl time.Duration) error
	ConsumeWebAuthnChallenge(ctx context.Context, id uuid.UUID, purpose string, expectedUserID, expectedSessionID, expectedMFAChallengeID *uuid.UUID) (WebAuthnChallenge, error)
	SaveOAuthState(ctx context.Context, state OAuthState, ttl time.Duration) error
	ConsumeOAuthState(ctx context.Context, plane, provider string, stateDigest, browserBindingDigest []byte) (OAuthState, error)
	SaveMFAChallenge(ctx context.Context, ticketDigest []byte, challenge domain.MFAChallengeRecord, ttl time.Duration) error
	GetMFAChallenge(ctx context.Context, ticketDigest []byte) (domain.MFAChallengeRecord, error)
	RecordMFAAttempt(ctx context.Context, ticketDigest []byte, maxAttempts int32, ttl time.Duration) (int64, error)
	ConsumeMFAChallenge(ctx context.Context, ticketDigest []byte) (domain.MFAChallengeRecord, error)
	DeleteMFAChallenge(ctx context.Context, ticketDigest []byte) error
	SaveSignupTicket(ctx context.Context, ticketDigest []byte, ticket domain.SignupTicketRecord, ttl time.Duration) error
	GetSignupTicket(ctx context.Context, ticketDigest []byte) (domain.SignupTicketRecord, error)
	ConsumeSignupTicket(ctx context.Context, ticketDigest []byte) (domain.SignupTicketRecord, error)
	DeleteSignupTicket(ctx context.Context, ticketDigest []byte) error
}

// WebAuthnRegistrationResult carries verified attestation output from a passkey registration ceremony.
type WebAuthnRegistrationResult struct {
	CredentialID    []byte
	PublicKey       []byte
	COSEAlgorithm   string
	AttestationType string
	AAGUID          []byte
	SignCount       int64
	Transports      []string
	BackupEligible  bool
	BackupState     bool
}

// WebAuthnAssertionResult carries verified assertion output from a passkey login, MFA, or step-up ceremony.
type WebAuthnAssertionResult struct {
	CredentialID    []byte
	AssertedCounter uint32
	NewSignCount    int64
	BackupState     bool
}

// WebAuthnProvider isolates go-webauthn protocol handling behind a narrow port (Rule E).
type WebAuthnProvider interface {
	BeginRegistration(user public.User, keys []Passkey, browserSessionID *uuid.UUID) (optionsJSON string, stateJSON []byte, err error)
	FinishRegistration(user public.User, keys []Passkey, stateJSON []byte, expectedBrowserSessionID *uuid.UUID, rawResponseJSON string) (WebAuthnRegistrationResult, error)
	BeginDiscoverableLogin() (optionsJSON string, stateJSON []byte, err error)
	ParseAssertionRawID(rawResponseJSON string) ([]byte, error)
	FinishDiscoverableLogin(user public.User, keys []Passkey, stateJSON []byte, rawResponseJSON string) (WebAuthnAssertionResult, error)
	BeginUserLogin(user public.User, keys []Passkey, browserSessionID *uuid.UUID) (optionsJSON string, stateJSON []byte, err error)
	FinishUserLogin(user public.User, keys []Passkey, stateJSON []byte, expectedBrowserSessionID *uuid.UUID, rawResponseJSON string) (WebAuthnAssertionResult, error)
}

// Repositories bundles the narrow persistence ports implemented by internal/store.
type Repositories struct {
	Users            UserCoreRepository
	SecurityEvents   SecurityEventRepository
	LegalAcceptances LegalAcceptanceRepository
	Passkeys         PasskeyRepository
	MFA              MFARepository
	Passwords        PasswordRepository
	InstanceState    InstanceStateRepository
	Teams            TeamCoreRepository
	TeamMembers      TeamMemberRepository
	TeamPurge        TeamPurgeRepository
	Invitations      InvitationRepository
	Sessions         SessionRepository
	TeamAPIKeys      TeamAPIKeyRepository
	PATs             PATRepository
	OTP              OTPRepository
	EmailChanges     EmailChangeRepository
	OAuth            OAuthRepository
	DeviceAuth       DeviceAuthRepository
	Maintenance      MaintenanceRepository
}
