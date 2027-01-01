package public

import (
	"context"
	"time"
	"uuid"
)

// Supported native ticket audiences and login polling states.
const (
	// NativeTicketAudienceAPI targets ordinary customer-plane business API RPCs.
	NativeTicketAudienceAPI NativeTicketAudience = "API"
	// NativeTicketAudienceConnector targets customer-plane connector and streaming RPCs.
	NativeTicketAudienceConnector NativeTicketAudience = "CONNECTOR"
	// NativeTicketAudienceLink targets daemon-internal Workspace Link v8 upgrade handshakes.
	NativeTicketAudienceLink NativeTicketAudience = "LINK"

	// NativeLoginPollPending indicates the customer has not yet approved or denied the native login request.
	NativeLoginPollPending NativeLoginPollStatus = "PENDING"
	// NativeLoginPollSlowDown instructs the polling daemon to back off its polling interval.
	NativeLoginPollSlowDown NativeLoginPollStatus = "SLOW_DOWN"
	// NativeLoginPollDenied indicates the customer explicitly denied the native login request.
	NativeLoginPollDenied NativeLoginPollStatus = "DENIED"
	// NativeLoginPollExpired indicates the native login request expired or is no longer valid.
	NativeLoginPollExpired NativeLoginPollStatus = "EXPIRED"
	// NativeLoginPollApproved indicates approval succeeded and the root grant credential was issued once.
	NativeLoginPollApproved NativeLoginPollStatus = "APPROVED"
)

// EnrollmentClaim contains a single-use proof, never a poll secret or device description.
type EnrollmentClaim struct {
	// TenantID fixes the tenant selected at issuance.
	TenantID TenantID
	// EnrollmentID identifies the original enrollment.
	EnrollmentID uuid.UUID
	// AttemptID identifies the approved redemption attempt.
	AttemptID uuid.UUID
	// CodeVerifier is the single-use PKCE proof and must not be logged.
	CodeVerifier string
	// ClientIP is used only for request throttling.
	ClientIP string
}

// EnrollmentReceipt identifies the committed workspace binding without grant material.
type EnrollmentReceipt struct {
	// SessionID identifies the new or reused native session.
	SessionID SessionID
	// UserID is the original approver and native session owner.
	UserID UserID
	// TenantID identifies the approved tenant.
	TenantID TenantID
	// ContextGeneration fences subsequent ticket requests.
	ContextGeneration int64
	// WorkspaceID identifies the registered workspace.
	WorkspaceID uuid.UUID
	// CredentialID identifies the exact Link binding required for confirmation.
	CredentialID uuid.UUID
	// WorkspaceName is the approved display name.
	WorkspaceName string
	// OwnerScope records whether the workspace is personal or shared.
	OwnerScope string
	// AccessRevision fences subsequent binding replacements.
	AccessRevision int64
	// ConfirmExpiresAt is the exclusive database confirmation deadline.
	ConfirmExpiresAt time.Time
}

// NewEnrollmentReceipt returns the new root once, after the binding transaction commits.
type NewEnrollmentReceipt struct {
	// EnrollmentReceipt contains the registration and binding facts.
	EnrollmentReceipt
	// RootGrant is restricted until the exact binding is confirmed.
	RootGrant string
	// ExpiresAt is the native session expiry, not the confirmation deadline.
	ExpiresAt time.Time
}

// NativeTicketAudience identifies the strict target service plane for a short-lived native session ticket.
type NativeTicketAudience string

// NativeLoginPollStatus classifies the non-error polling state of a native device login ceremony.
type NativeLoginPollStatus string

// StartNativeLoginInput carries the public parameters for initiating a PKCE-bound native daemon login ceremony.
type StartNativeLoginInput struct {
	// ClientName is the human-readable native client label displayed on the browser approval screen.
	ClientName string
	// VerifierChallenge is the canonical base64url (unpadded) 32-byte SHA-256 PKCE challenge.
	VerifierChallenge string
	// ClientIP is the sanitized remote IP address of the initiating daemon.
	ClientIP string
	// UserAgent is the bounded User-Agent header of the initiating daemon.
	UserAgent string
}

// StartNativeLoginResult carries the one-time device code, user verification code, and polling contract.
type StartNativeLoginResult struct {
	// DeviceCode is the high-entropy code polled by the native daemon.
	DeviceCode string `json:"-"`
	// UserCode is the formatted short verification code entered by the user in a browser.
	UserCode string
	// ExpiresInSeconds specifies how many seconds remain before the ceremony expires.
	ExpiresInSeconds int32
	// IntervalSeconds specifies the minimum polling interval in seconds.
	IntervalSeconds int32
}

// NativeLoginDetails describes a pending native login request for an authenticated browser confirmation screen.
type NativeLoginDetails struct {
	// ClientName is the human-readable label of the requesting native client.
	ClientName string
	// ExpiresAt records when the pending login request expires in UTC.
	ExpiresAt time.Time
	// AvailableTeams lists the customer's selectable tenant memberships.
	AvailableTeams []Membership
	// CurrentTeam identifies the suggested initial team membership when at least one eligible team exists.
	CurrentTeam *Membership
	// ClientIPMasked holds the privacy-masked IP address recorded when the login started.
	ClientIPMasked string
	// UserAgentSummary holds the normalized User-Agent summary recorded when the login started.
	UserAgentSummary string
}

// PollNativeLoginResult reports the 5-state polling outcome and, once approved, the root grant and session metadata.
type PollNativeLoginResult struct {
	// Status reports the current polling state (PENDING, SLOW_DOWN, DENIED, EXPIRED, or APPROVED).
	Status NativeLoginPollStatus
	// GrantToken is the opaque native root grant returned once when Status is NativeLoginPollApproved.
	GrantToken string `json:"-"`
	// SessionID identifies the newly minted parent native session when approved.
	SessionID SessionID
	// UserID identifies the approving customer user when approved.
	UserID UserID
	// TenantID identifies the initial active team selected for the native session, or zero when unset.
	TenantID TenantID
	// ContextGeneration records the initial team-context generation counter (1) when approved.
	ContextGeneration int64
	// ExpiresAt records the parent native session expiration timestamp in UTC when approved.
	ExpiresAt time.Time
}

// IssueNativeTicketInput configures a short-lived audience-bound ticket minting request from a native root grant.
type IssueNativeTicketInput struct {
	// UserID identifies the authenticated customer user from the native root grant.
	UserID UserID
	// SessionID identifies the authenticated parent native session from the native root grant.
	SessionID SessionID
	// Audience selects the target plane (API, CONNECTOR, or LINK).
	Audience NativeTicketAudience
	// ExpectedContextGeneration is the optimistic concurrency guard matched against the parent native session.
	ExpectedContextGeneration int64
	// TenantID optionally overrides the target tenant; when nil, defaults to the session's active (or link) tenant.
	TenantID *TenantID
	// WorkspaceCredentialID is the required target workspace credential UUID when Audience is LINK.
	WorkspaceCredentialID *uuid.UUID
}

// IssuedNativeTicket returns a freshly minted short-lived bearer ticket and its authoritative binding metadata.
type IssuedNativeTicket struct {
	// AccessToken is the raw short-lived bearer ticket returned once upon issuance.
	AccessToken string `json:"-"`
	// TicketID uniquely identifies the persisted native ticket record.
	TicketID NativeTicketID
	// TenantID identifies the tenant bound to the ticket, or zero for an account-only API ticket.
	TenantID TenantID
	// ContextGeneration records the authoritative parent session context_generation bound into the ticket.
	ContextGeneration int64
	// ExpiresAt records when the short-lived ticket expires in UTC.
	ExpiresAt time.Time
}

// SwitchNativeTeamInput configures an optimistic team context switch on an active native session.
type SwitchNativeTeamInput struct {
	// UserID identifies the authenticated customer user from the native root grant.
	UserID UserID
	// SessionID identifies the authenticated parent native session from the native root grant.
	SessionID SessionID
	// TargetTenantID identifies the active team to switch to.
	TargetTenantID TenantID
	// ExpectedContextGeneration is the optimistic concurrency guard matched against the parent native session.
	ExpectedContextGeneration int64
}

// SwitchedNativeTeam reports the newly active team and incremented generation counter.
type SwitchedNativeTeam struct {
	// TenantID identifies the newly active team on the parent native session.
	TenantID TenantID
	// ContextGeneration records the monotonically incremented generation counter.
	ContextGeneration int64
}

// ResolvedNativeLinkTicket carries the verified claims of a live LINK-audience short-lived native ticket.
type ResolvedNativeLinkTicket struct {
	// TicketID identifies the verified short-lived native ticket.
	TicketID NativeTicketID
	// SessionID identifies the active parent native session.
	SessionID SessionID
	// UserID identifies the active customer user who owns the parent native session.
	UserID UserID
	// TenantID identifies the verified active tenant bound to both the ticket and the parent session link_tenant_id.
	TenantID TenantID
	// WorkspaceCredentialID identifies the exact workspace credential UUID bound into the LINK ticket.
	WorkspaceCredentialID uuid.UUID
	// ContextGeneration records the ticket's context generation counter.
	ContextGeneration int64
	// ExpiresAt records when the LINK ticket expires in UTC.
	ExpiresAt time.Time
}

// NativeLinkTicketResolver verifies short-lived LINK-audience native tickets for Workspace Link v8 handshakes.
type NativeLinkTicketResolver interface {
	// MatchesNativeLinkTicket reports whether rawToken has the structured LINK native ticket prefix and valid CRC32 checksum.
	MatchesNativeLinkTicket(rawToken string) bool
	// ResolveNativeLinkTicket validates rawToken as a live LINK-audience native ticket against its parent
	// native session, owning active user, bound link tenant, and live tenant membership.
	// When expectedCredentialID is non-nil, it also enforces an exact match with the ticket's workspace_credential_id.
	ResolveNativeLinkTicket(ctx context.Context, rawToken string, expectedCredentialID uuid.UUID) (ResolvedNativeLinkTicket, error)
}

// Valid reports whether a is a supported native ticket audience.
func (a NativeTicketAudience) Valid() bool {
	return a == NativeTicketAudienceAPI || a == NativeTicketAudienceConnector || a == NativeTicketAudienceLink
}

// IsUserBusinessAudience reports whether a is an API or CONNECTOR user-facing audience (strictly excluding LINK).
func (a NativeTicketAudience) IsUserBusinessAudience() bool {
	return a == NativeTicketAudienceAPI || a == NativeTicketAudienceConnector
}
