// Package ownercontract defines the shared pure-Go request, response, state,
// path, and error contract between the customer CLI and the local daemon owner
// authentication control surface.
package ownercontract

import (
	"path/filepath"
	"time"
)

const (
	// DefaultStatusWaitTimeout is used when wait_after_revision is specified without timeout_ms.
	DefaultStatusWaitTimeout = 30 * time.Second
	// MaxStatusWaitTimeout caps long-poll waits on status revision queries.
	MaxStatusWaitTimeout = 60 * time.Second

	// PathLinkBinding is the bounded local workspace link-binding endpoint.
	PathLinkBinding = "/v1/link-binding"

	// RuntimeDirName is the private runtime subdirectory under the daemon service directory.
	RuntimeDirName = "runtime"
	// EndpointFileName is the non-secret discovery record filename inside RuntimeDirName.
	EndpointFileName = "owner-endpoint.json"
	// EndpointRecordRelPath is the slash-separated relative path to the owner endpoint record.
	EndpointRecordRelPath = RuntimeDirName + "/" + EndpointFileName

	// LoginActionBegin starts a new login transaction.
	LoginActionBegin LoginAction = "begin"
	// LoginActionPoll polls an in-flight login transaction.
	LoginActionPoll LoginAction = "poll"
	// LoginActionCancel cancels an in-flight login transaction.
	LoginActionCancel LoginAction = "cancel"

	// AudienceAPI requests a short-lived API access lease.
	AudienceAPI Audience = "api"
	// AudienceConnector requests a short-lived connector access lease.
	AudienceConnector Audience = "connector"

	// ModeSignedOut reports no active owner session.
	ModeSignedOut Mode = "signed_out"
	// ModeAuthorizing reports an in-flight interactive login transaction.
	ModeAuthorizing Mode = "authorizing"
	// ModeActive reports an active signed-in owner session.
	ModeActive Mode = "active"
	// ModeRevoking reports an in-progress logout or revocation transition.
	ModeRevoking Mode = "revoking"
	// ModeExpired reports that the active session expired and requires re-login.
	ModeExpired Mode = "expired"
	// ModeRevoked reports that the session was revoked remotely or locally.
	ModeRevoked Mode = "revoked"

	// RemoteRevocationConfirmed reports that upstream session revocation succeeded.
	RemoteRevocationConfirmed RemoteRevocation = "confirmed"
	// RemoteRevocationUnconfirmed reports that upstream revocation could not be confirmed.
	RemoteRevocationUnconfirmed RemoteRevocation = "unconfirmed"
	// RemoteRevocationNotApplicable reports that no remote session required revocation.
	RemoteRevocationNotApplicable RemoteRevocation = "not_applicable"
)

// LoginAction selects the login lifecycle operation.
type LoginAction string

// Audience identifies the allowed access token audience.
// Only api and connector are permitted; internal link audiences are strictly forbidden.
type Audience string

// Mode represents the owner authentication state machine mode.
type Mode string

// RemoteRevocation reports whether upstream session revocation was confirmed during logout.
type RemoteRevocation string

// LoginRequest is the request DTO for owner login operations.
type LoginRequest struct {
	Action        LoginAction `json:"action"`
	Server        string      `json:"server,omitzero"`
	ClientName    string      `json:"client_name,omitzero"`
	TransactionID string      `json:"transaction_id,omitzero"`
}

// AuthContext holds non-secret session context returned after login confirmation.
type AuthContext struct {
	Server            string `json:"server,omitzero"`
	Connector         string `json:"connector,omitzero"`
	UserID            string `json:"user_id,omitzero"`
	TeamID            string `json:"team_id,omitzero"`
	SessionID         string `json:"session_id,omitzero"`
	Revision          uint64 `json:"revision,omitzero"`
	ContextGeneration uint64 `json:"context_generation,omitzero"`
}

// LoginResponse is the response DTO for owner login operations.
// It contains only sanitized login metadata and never returns long-lived grants.
type LoginResponse struct {
	Status                  string       `json:"status"`
	TransactionID           string       `json:"transaction_id"`
	UserCode                string       `json:"user_code,omitzero"`
	VerificationURI         string       `json:"verification_uri,omitzero"`
	VerificationURIComplete string       `json:"verification_uri_complete,omitzero"`
	IntervalSeconds         int          `json:"interval_seconds,omitzero"`
	ExpiresAt               *time.Time   `json:"expires_at,omitzero"`
	Context                 *AuthContext `json:"context,omitzero"`
}

// AccessRequest is the request DTO for short-lived access token leases.
type AccessRequest struct {
	Audience         Audience `json:"audience"`
	ExpectedRevision *uint64  `json:"expected_revision,omitzero"`
	RejectedLeaseID  string   `json:"rejected_lease_id,omitzero"`
	TeamID           string   `json:"team_id,omitzero"`
}

// AccessResponse is the response DTO for short-lived access token leases.
type AccessResponse struct {
	BaseURL          string    `json:"base_url"`
	ConnectorBaseURL string    `json:"connector_base_url,omitzero"`
	UserID           string    `json:"user_id"`
	TeamID           string    `json:"team_id"`
	SessionID        string    `json:"session_id"`
	Revision         uint64    `json:"revision"`
	LeaseID          string    `json:"lease_id"`
	AccessToken      string    `json:"access_token"`
	ExpiresAt        time.Time `json:"expires_at"`
}

// TeamRequest is the request DTO for switching the active team context.
type TeamRequest struct {
	TargetTeamID     string `json:"target_team_id"`
	ExpectedRevision uint64 `json:"expected_revision"`
}

// TeamResponse is the response DTO for switching the active team context.
type TeamResponse struct {
	UserID            string `json:"user_id"`
	TeamID            string `json:"team_id"`
	SessionID         string `json:"session_id"`
	Revision          uint64 `json:"revision"`
	ContextGeneration uint64 `json:"context_generation"`
}

// StatusRequest holds optional revision long-poll parameters for status queries.
type StatusRequest struct {
	WaitAfterRevision *uint64
	Timeout           time.Duration
}

// LocalWorkspaceInfo holds non-secret metadata describing the daemon's locally
// registered workspace and whether it is bound to the active native session.
// It never carries tokens or secrets.
type LocalWorkspaceInfo struct {
	WorkspaceID   string `json:"workspace_id"`
	APIBase       string `json:"api_base"`
	ConnectorBase string `json:"connector_base"`
	Bound         bool   `json:"bound"`
	CredentialID  string `json:"credential_id,omitempty"`
}

// StatusResponse is the response DTO for owner auth status queries.
type StatusResponse struct {
	Mode              Mode                `json:"mode"`
	Server            string              `json:"server,omitzero"`
	Connector         string              `json:"connector,omitzero"`
	SessionID         string              `json:"session_id,omitzero"`
	UserID            string              `json:"user_id,omitzero"`
	TeamID            string              `json:"team_id,omitzero"`
	Revision          uint64              `json:"revision"`
	ContextGeneration uint64              `json:"context_generation"`
	ExpiresAt         *time.Time          `json:"expires_at,omitzero"`
	LinkBound         bool                `json:"link_bound"`
	LocalWorkspace    *LocalWorkspaceInfo `json:"local_workspace,omitempty"`
}

// LinkBindingRequest is the request DTO for binding the daemon's local workspace link.
type LinkBindingRequest struct {
	WorkspaceID      string `json:"workspace_id"`
	CredentialID     string `json:"credential_id"`
	APIBase          string `json:"api_base"`
	ConnectorBase    string `json:"connector_base"`
	ExpectedRevision uint64 `json:"expected_revision"`
}

// LinkBindingResponse is the response DTO for binding the daemon's local workspace link.
type LinkBindingResponse struct {
	Bound        bool   `json:"bound"`
	WorkspaceID  string `json:"workspace_id"`
	CredentialID string `json:"credential_id"`
	Revision     uint64 `json:"revision"`
}

// LogoutRequest is the request DTO for owner logout operations.
type LogoutRequest struct {
	ExpectedRevision uint64 `json:"expected_revision"`
}

// LogoutResponse is the response DTO for owner logout operations.
type LogoutResponse struct {
	LocalCleared     bool             `json:"local_cleared"`
	RemoteRevocation RemoteRevocation `json:"remote_revocation"`
	LinkClosed       bool             `json:"link_closed"`
	SessionID        string           `json:"session_id,omitzero"`
}

// EndpointRecordPath returns the expected path to owner-endpoint.json under serviceDir.
func EndpointRecordPath(serviceDir string) string {
	return filepath.Join(serviceDir, RuntimeDirName, EndpointFileName)
}
