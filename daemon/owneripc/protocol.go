package owneripc

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/cli/memohcli/ownercontract"
)

const (
	// PathLogin is the bounded device-login lifecycle endpoint.
	PathLogin = "/v1/login"
	// PathAccess is the bounded short-lived access token lease endpoint.
	PathAccess = "/v1/access"
	// PathTeam is the bounded active team switch endpoint.
	PathTeam = "/v1/team"
	// PathStatus is the bounded auth status and revision wait endpoint.
	PathStatus = "/v1/status"
	// PathWorkspaceStatus is the bounded read-only local workspace and link status endpoint.
	PathWorkspaceStatus = ownercontract.PathWorkspaceStatus
	// PathLogout is the bounded logout and local cleanup endpoint.
	PathLogout = "/v1/logout"
	// PathLinkBinding is the bounded local workspace link-binding endpoint.
	PathLinkBinding = ownercontract.PathLinkBinding
	// PathHandoff is the bounded owner-only daemon handoff endpoint invoked when
	// a newly enrolled workspace daemon is ready to take over owner.lock.
	PathHandoff = "/v1/handoff"

	// MaxRequestBodyBytes bounds every incoming JSON request payload.
	MaxRequestBodyBytes = 16 << 10
	// MaxResponseBodyBytes bounds every incoming JSON response payload on the client.
	MaxResponseBodyBytes = 64 << 10
	// MaxHeaderBytes bounds HTTP headers on the local IPC server.
	MaxHeaderBytes = 8 << 10

	// DefaultRequestTimeout is the default timeout for non-blocking control requests.
	DefaultRequestTimeout = 10 * time.Second
	// DefaultDialTimeout is the default timeout for dialing the local IPC endpoint.
	DefaultDialTimeout = 3 * time.Second
	// DefaultStatusWaitTimeout is used when wait_after_revision is specified without timeout_ms.
	DefaultStatusWaitTimeout = ownercontract.DefaultStatusWaitTimeout
	// MaxStatusWaitTimeout caps long-poll waits on GET /v1/status.
	MaxStatusWaitTimeout = ownercontract.MaxStatusWaitTimeout

	// LoginActionBegin starts a new login transaction.
	LoginActionBegin = ownercontract.LoginActionBegin
	// LoginActionPoll polls an in-flight login transaction.
	LoginActionPoll = ownercontract.LoginActionPoll
	// LoginActionCancel cancels an in-flight login transaction.
	LoginActionCancel = ownercontract.LoginActionCancel

	// AudienceAPI requests a short-lived API access lease.
	AudienceAPI = ownercontract.AudienceAPI
	// AudienceConnector requests a short-lived connector access lease.
	AudienceConnector = ownercontract.AudienceConnector

	// ModeSignedOut reports no active owner session.
	ModeSignedOut = ownercontract.ModeSignedOut
	// ModeAuthorizing reports an in-flight interactive login transaction.
	ModeAuthorizing = ownercontract.ModeAuthorizing
	// ModeActive reports an active signed-in owner session.
	ModeActive = ownercontract.ModeActive
	// ModeRevoking reports an in-progress logout or revocation transition.
	ModeRevoking = ownercontract.ModeRevoking
	// ModeExpired reports that the active session expired and requires re-login.
	ModeExpired = ownercontract.ModeExpired
	// ModeRevoked reports that the session was revoked remotely or locally.
	ModeRevoked = ownercontract.ModeRevoked

	// RemoteRevocationConfirmed reports that upstream session revocation succeeded.
	RemoteRevocationConfirmed = ownercontract.RemoteRevocationConfirmed
	// RemoteRevocationUnconfirmed reports that upstream revocation could not be confirmed.
	RemoteRevocationUnconfirmed = ownercontract.RemoteRevocationUnconfirmed
	// RemoteRevocationNotApplicable reports that no remote session required revocation.
	RemoteRevocationNotApplicable = ownercontract.RemoteRevocationNotApplicable

	// RegistrationStateNone reports no local workspace registration or pending enrollment.
	RegistrationStateNone = ownercontract.RegistrationStateNone
	// RegistrationStateRegistered reports a valid local workspace registration.
	RegistrationStateRegistered = ownercontract.RegistrationStateRegistered
	// RegistrationStatePendingEnrollment reports an unconfirmed enrollment or replacement attempt.
	RegistrationStatePendingEnrollment = ownercontract.RegistrationStatePendingEnrollment
	// RegistrationStateLegacyNoFiles reports an unsupported legacy no-files registration.
	RegistrationStateLegacyNoFiles = ownercontract.RegistrationStateLegacyNoFiles

	// LinkStateStandby reports that the daemon is running locally without an active link connection.
	LinkStateStandby = ownercontract.LinkStateStandby
	// LinkStateConnecting reports that the daemon is establishing a native link connection.
	LinkStateConnecting = ownercontract.LinkStateConnecting
	// LinkStateConnected reports that the link transport is connected and awaiting initial readiness ACK.
	LinkStateConnected = ownercontract.LinkStateConnected
	// LinkStateReady reports that the active link generation has received its initial heartbeat ACK.
	LinkStateReady = ownercontract.LinkStateReady
	// LinkStateReconnecting reports that the daemon is reconnecting the link after a disconnect.
	LinkStateReconnecting = ownercontract.LinkStateReconnecting
	// LinkStateStopped reports that the link runner is stopped.
	LinkStateStopped = ownercontract.LinkStateStopped

	maxFieldBytes = 512
)

// LoginAction selects the login lifecycle operation for POST /v1/login.
type LoginAction = ownercontract.LoginAction

// Audience identifies the allowed access token audience for POST /v1/access.
// Only api and connector are permitted; internal link audiences are strictly forbidden.
type Audience = ownercontract.Audience

// Mode represents the owner authentication state machine mode reported by GET /v1/status.
type Mode = ownercontract.Mode

// RemoteRevocation reports whether upstream session revocation was confirmed during logout.
type RemoteRevocation = ownercontract.RemoteRevocation

// Peer describes the OS-verified identity of the connected local IPC peer.
type Peer struct {
	UID int
	PID int
	SID string
}

type peerContextKey struct{}

// Handler implements the bounded owner IPC control endpoints inside the daemon.
type Handler interface {
	Login(ctx context.Context, req LoginRequest) (LoginResponse, error)
	Access(ctx context.Context, req AccessRequest) (AccessResponse, error)
	Team(ctx context.Context, req TeamRequest) (TeamResponse, error)
	Status(ctx context.Context, req StatusRequest) (StatusResponse, error)
	WorkspaceStatus(ctx context.Context) (WorkspaceStatusResponse, error)
	Logout(ctx context.Context, req LogoutRequest) (LogoutResponse, error)
	BindLink(ctx context.Context, req LinkBindingRequest) (LinkBindingResponse, error)
}

// LoginRequest is the request DTO for POST /v1/login.
type LoginRequest = ownercontract.LoginRequest

// AuthContext holds non-secret session context returned after login confirmation.
type AuthContext = ownercontract.AuthContext

// LoginResponse is the response DTO for POST /v1/login.
// It contains only sanitized login metadata and never returns long-lived grants.
type LoginResponse = ownercontract.LoginResponse

// AccessRequest is the request DTO for POST /v1/access.
type AccessRequest = ownercontract.AccessRequest

// AccessResponse is the response DTO for POST /v1/access.
type AccessResponse = ownercontract.AccessResponse

// TeamRequest is the request DTO for POST /v1/team.
type TeamRequest = ownercontract.TeamRequest

// TeamResponse is the response DTO for POST /v1/team.
type TeamResponse = ownercontract.TeamResponse

// StatusRequest holds optional revision long-poll parameters for GET /v1/status.
type StatusRequest = ownercontract.StatusRequest

// StatusResponse is the response DTO for GET /v1/status.
type StatusResponse = ownercontract.StatusResponse

// WorkspaceStatusResponse is the read-only response DTO for GET /v1/workspace-status.
type WorkspaceStatusResponse = ownercontract.WorkspaceStatusResponse

// LocalWorkspaceInfo holds non-secret metadata describing the daemon's locally registered workspace.
type LocalWorkspaceInfo = ownercontract.LocalWorkspaceInfo

// LinkBindingRequest is the request DTO for POST /v1/link-binding.
type LinkBindingRequest = ownercontract.LinkBindingRequest

// LinkBindingResponse is the response DTO for POST /v1/link-binding.
type LinkBindingResponse = ownercontract.LinkBindingResponse

// LogoutRequest is the request DTO for POST /v1/logout.
type LogoutRequest = ownercontract.LogoutRequest

// LogoutResponse is the response DTO for POST /v1/logout.
type LogoutResponse = ownercontract.LogoutResponse

// HandoffRequest is the request DTO for POST /v1/handoff.
type HandoffRequest struct{}

// HandoffResponse is the response DTO for POST /v1/handoff.
type HandoffResponse struct {
	Accepted bool `json:"accepted"`
}

// HandoffHandler is an optional extension implemented by owner-only daemon
// hosts that can release owner.lock cleanly when a formal workspace registration
// takes over.
type HandoffHandler interface {
	Handoff(ctx context.Context) error
}

// PeerFromContext extracts the OS-verified IPC peer attached to a server handler context.
func PeerFromContext(ctx context.Context) (Peer, bool) {
	if ctx == nil {
		return Peer{}, false
	}
	p, ok := ctx.Value(peerContextKey{}).(Peer)
	return p, ok
}

func withPeer(ctx context.Context, peer Peer) context.Context {
	return context.WithValue(ctx, peerContextKey{}, peer)
}

func validateLoginRequest(req LoginRequest) error {
	if !validOptionalString(req.Server) || !validOptionalString(req.ClientName) || !validOptionalString(req.TransactionID) {
		return ErrInvalidRequest
	}
	switch req.Action {
	case LoginActionBegin:
		return nil
	case LoginActionPoll, LoginActionCancel:
		if strings.TrimSpace(req.TransactionID) == "" {
			return ErrInvalidRequest
		}
		return nil
	default:
		return ErrInvalidRequest
	}
}

func validateAccessRequest(req AccessRequest) error {
	if !validOptionalString(req.RejectedLeaseID) || !validOptionalString(req.TeamID) {
		return ErrInvalidRequest
	}
	switch req.Audience {
	case "":
		return ErrInvalidRequest
	case AudienceAPI, AudienceConnector:
		return nil
	default:
		return ErrAudienceForbidden
	}
}

func validateTeamRequest(req TeamRequest) error {
	if strings.TrimSpace(req.TargetTeamID) == "" || !validOptionalString(req.TargetTeamID) {
		return ErrInvalidRequest
	}
	return nil
}

func validateLogoutRequest(_ LogoutRequest) error {
	return nil
}

func validateLinkBindingRequest(req LinkBindingRequest) error {
	if strings.TrimSpace(req.WorkspaceID) == "" || !validOptionalString(req.WorkspaceID) ||
		strings.TrimSpace(req.CredentialID) == "" || !validOptionalString(req.CredentialID) ||
		strings.TrimSpace(req.APIBase) == "" || !validOptionalString(req.APIBase) ||
		strings.TrimSpace(req.ConnectorBase) == "" || !validOptionalString(req.ConnectorBase) ||
		!validOptionalString(req.LinkTenantID) ||
		(req.LinkTenantID != "" && strings.TrimSpace(req.LinkTenantID) == "") {
		return ErrInvalidRequest
	}
	return nil
}

func parseStatusQuery(rawQuery string) (StatusRequest, error) {
	if rawQuery == "" {
		return StatusRequest{}, nil
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return StatusRequest{}, ErrInvalidRequest
	}
	var out StatusRequest
	for k, vals := range values {
		if len(vals) != 1 {
			return StatusRequest{}, ErrInvalidRequest
		}
		switch k {
		case "wait_after_revision":
			rev, parseErr := strconv.ParseUint(vals[0], 10, 64)
			if parseErr != nil {
				return StatusRequest{}, ErrInvalidRequest
			}
			out.WaitAfterRevision = &rev
		case "timeout_ms":
			ms, parseErr := strconv.ParseInt(vals[0], 10, 64)
			if parseErr != nil || ms < 0 {
				return StatusRequest{}, ErrInvalidRequest
			}
			out.Timeout = min(time.Duration(ms)*time.Millisecond, MaxStatusWaitTimeout)
		default:
			return StatusRequest{}, ErrInvalidRequest
		}
	}
	if out.WaitAfterRevision != nil && out.Timeout == 0 && !values.Has("timeout_ms") {
		out.Timeout = DefaultStatusWaitTimeout
	}
	return out, nil
}

func validOptionalString(s string) bool {
	if len(s) > maxFieldBytes {
		return false
	}
	for i := range len(s) {
		b := s[i]
		if b < 0x20 || b == 0x7f {
			return false
		}
	}
	return true
}
