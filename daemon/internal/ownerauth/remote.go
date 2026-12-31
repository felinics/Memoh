package ownerauth

import (
	"context"
	"errors"
	"time"
)

const (
	// TicketAudienceAPI requests a short-lived customer API ticket.
	TicketAudienceAPI TicketAudience = "api"
	// TicketAudienceConnector requests a short-lived connector plane ticket.
	TicketAudienceConnector TicketAudience = "connector"
	// TicketAudienceLink requests an internal daemon-only workspace link ticket.
	// This audience is never exposed over owneripc.
	TicketAudienceLink TicketAudience = "link"

	// PollStatusPending indicates the user has not yet approved or denied login.
	PollStatusPending PollStatus = "pending"
	// PollStatusSlowDown asks the client to increase its polling interval.
	PollStatusSlowDown PollStatus = "slow_down"
	// PollStatusDenied indicates the user explicitly rejected the login request.
	PollStatusDenied PollStatus = "denied"
	// PollStatusExpired indicates the pending login request expired.
	PollStatusExpired PollStatus = "expired"
	// PollStatusApproved indicates login succeeded and returned a root grant.
	PollStatusApproved PollStatus = "approved"
)

var (
	// ErrRemoteSessionExpired reports that upstream IAM confirmed the root session expired.
	ErrRemoteSessionExpired = errors.New("ownerauth: remote session expired")
	// ErrRemoteSessionRevoked reports that upstream IAM confirmed the root session was revoked.
	ErrRemoteSessionRevoked = errors.New("ownerauth: remote session revoked")
	// ErrRemoteTeamForbidden reports that upstream IAM rejected access to the target team.
	ErrRemoteTeamForbidden = errors.New("ownerauth: remote team forbidden")
	// ErrRemoteRevisionConflict reports that upstream IAM rejected a stale context generation.
	ErrRemoteRevisionConflict = errors.New("ownerauth: remote revision conflict")
	// ErrRemoteLinkCredentialInvalid reports that upstream IAM confirmed the
	// requested single workspace link credential is no longer bound to this session.
	ErrRemoteLinkCredentialInvalid = errors.New("ownerauth: remote link credential invalid")

	// ErrLockHeld reports that another daemon instance holds the owner instance lock.
	ErrLockHeld = errors.New("ownerauth: owner instance lock is held by another daemon")
	// ErrLinkNotBound reports that no explicit workspace link binding is recorded.
	ErrLinkNotBound = errors.New("ownerauth: link binding is not configured")
	// ErrLinkBindingMismatch reports that requested link targets drift from the recorded binding.
	ErrLinkBindingMismatch = errors.New("ownerauth: link binding target mismatch")
	// ErrLinkCredentialInvalid reports that the recorded single workspace link
	// binding was revoked or invalidated while the parent native session remained valid.
	ErrLinkCredentialInvalid = errors.New("ownerauth: workspace link binding is no longer valid")
	// ErrInvalidState reports a corrupted or schema-incompatible persisted owner state file.
	ErrInvalidState = errors.New("ownerauth: invalid persisted owner state")
	// ErrPrivatePath reports that the owner directory or state file lacks private permissions.
	ErrPrivatePath = errors.New("ownerauth: owner path is not private to user")
)

// TicketAudience identifies the target plane for a short-lived native ticket.
type TicketAudience string

// PollStatus classifies the result of polling an in-flight device login ceremony.
type PollStatus string

// StartLoginResult carries the public verification parameters returned by StartNativeLogin.
type StartLoginResult struct {
	DeviceCode              string
	UserCode                string
	VerificationURI         string
	VerificationURIComplete string
	IntervalSeconds         int
	ExpiresAt               time.Time
	ExpiresIn               time.Duration
}

// PollLoginResult carries the poll status and, once approved, the root grant and session metadata.
type PollLoginResult struct {
	Status            PollStatus
	GrantToken        string
	SessionID         string
	UserID            string
	TeamID            string
	ContextGeneration uint64
	ExpiresAt         time.Time
	ConnectorBaseURL  string
}

// IssueTicketParams configures a remote short-lived ticket exchange request.
type IssueTicketParams struct {
	ServerBaseURL             string
	GrantToken                string
	SessionID                 string
	Audience                  TicketAudience
	ExpectedContextGeneration uint64
	TeamID                    string
	WorkspaceCredentialID     string
}

// IssuedTicket carries a freshly minted short-lived bearer ticket and its scope metadata.
type IssuedTicket struct {
	AccessToken       string
	TicketID          string
	TeamID            string
	ContextGeneration uint64
	ExpiresAt         time.Time
}

// SwitchTeamParams configures a remote active team switch request.
type SwitchTeamParams struct {
	ServerBaseURL             string
	GrantToken                string
	SessionID                 string
	TargetTeamID              string
	ExpectedContextGeneration uint64
}

// SwitchedTeam reports the newly active team and updated context generation from upstream IAM.
type SwitchedTeam struct {
	TeamID            string
	ContextGeneration uint64
}

// RemoteClient is the narrow IAM adapter interface injected into Service.
type RemoteClient interface {
	StartNativeLogin(ctx context.Context, serverBaseURL, clientName, verifierChallengeSHA256 string) (StartLoginResult, error)
	PollNativeLogin(ctx context.Context, serverBaseURL, deviceCode, verifier string) (PollLoginResult, error)
	IssueNativeTicket(ctx context.Context, req IssueTicketParams) (IssuedTicket, error)
	SwitchNativeTeam(ctx context.Context, req SwitchTeamParams) (SwitchedTeam, error)
	RevokeNativeSession(ctx context.Context, serverBaseURL, grantToken, sessionID string) error
}
