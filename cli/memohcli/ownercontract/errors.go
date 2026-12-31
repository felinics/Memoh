package ownercontract

import (
	"errors"
	"fmt"
)

const (
	// CodeDaemonUnavailable indicates the local daemon IPC endpoint is unreachable.
	CodeDaemonUnavailable ErrorCode = "daemon_unavailable"
	// CodeDaemonUpgradeRequired indicates the local daemon does not support the current owner IPC schema and must be upgraded or restarted.
	CodeDaemonUpgradeRequired ErrorCode = "daemon_upgrade_required"
	// CodeSignedOut indicates no active owner session is signed in.
	CodeSignedOut ErrorCode = "signed_out"
	// CodeExpired indicates the active owner session has expired.
	CodeExpired ErrorCode = "expired"
	// CodeRevoked indicates the owner session was revoked.
	CodeRevoked ErrorCode = "revoked"
	// CodeRevisionMismatch indicates the caller's expected revision is stale.
	CodeRevisionMismatch ErrorCode = "revision_mismatch"
	// CodeAudienceForbidden indicates the requested token audience is not allowed over owner IPC.
	CodeAudienceForbidden ErrorCode = "audience_forbidden"
	// CodePeerRejected indicates OS peer credentials or endpoint ownership checks failed.
	CodePeerRejected ErrorCode = "peer_rejected"
	// CodeTeamForbidden indicates the target team cannot be selected by the active session.
	CodeTeamForbidden ErrorCode = "team_forbidden"
	// CodeInvalidRequest indicates a malformed request, unknown field, or invalid parameter.
	CodeInvalidRequest ErrorCode = "invalid_request"
	// CodeBodyTooLarge indicates the request body exceeded the protocol size limit.
	CodeBodyTooLarge ErrorCode = "body_too_large"
	// CodeConflict indicates the operation conflicts with the current daemon auth state.
	CodeConflict ErrorCode = "conflict"
	// CodeInternal indicates an unexpected daemon error without exposing sensitive details.
	CodeInternal ErrorCode = "internal_error"

	internalErrorMessage = "internal daemon error"
)

var (
	// ErrDaemonUnavailable reports that the local daemon IPC endpoint is not running or unreachable.
	ErrDaemonUnavailable = errors.New("owneripc: daemon unavailable")
	// ErrDaemonUpgradeRequired reports that the local daemon must be upgraded or restarted to match the CLI IPC contract.
	ErrDaemonUpgradeRequired = errors.New("owneripc: daemon upgrade or restart required")
	// ErrSignedOut reports that the daemon has no signed-in owner session.
	ErrSignedOut = errors.New("owneripc: signed out")
	// ErrExpired reports that the daemon owner session has expired.
	ErrExpired = errors.New("owneripc: session expired")
	// ErrRevoked reports that the daemon owner session has been revoked.
	ErrRevoked = errors.New("owneripc: session revoked")
	// ErrRevisionMismatch reports that the caller's expected auth revision does not match.
	ErrRevisionMismatch = errors.New("owneripc: revision mismatch")
	// ErrAudienceForbidden reports that the requested access audience is forbidden over owner IPC.
	ErrAudienceForbidden = errors.New("owneripc: audience forbidden")
	// ErrPeerRejected reports that peer credential or endpoint permission verification failed.
	ErrPeerRejected = errors.New("owneripc: peer rejected")
	// ErrTeamForbidden reports that switching to the requested team is forbidden.
	ErrTeamForbidden = errors.New("owneripc: team forbidden")
	// ErrInvalidRequest reports a malformed request payload, method, path, or query parameter.
	ErrInvalidRequest = errors.New("owneripc: invalid request")
	// ErrBodyTooLarge reports that a request payload exceeded the protocol size limit.
	ErrBodyTooLarge = errors.New("owneripc: request body too large")
	// ErrConflict reports a state conflict on the daemon side.
	ErrConflict = errors.New("owneripc: conflict")
	// ErrInternal reports an internal daemon failure.
	ErrInternal = errors.New("owneripc: internal error")
)

// ErrorCode identifies a structured owner IPC protocol error category.
type ErrorCode string

// ProtocolError is the structured wire error returned by owner IPC endpoints.
// Wire messages are always canonical static strings and never echo tokens or secrets.
type ProtocolError struct {
	Code            ErrorCode `json:"code"`
	Message         string    `json:"message"`
	CurrentRevision *uint64   `json:"current_revision,omitzero"`
}

type codeSpec struct {
	code     ErrorCode
	sentinel error
	message  string
}

// NewProtocolError constructs a canonical ProtocolError for code.
func NewProtocolError(code ErrorCode) *ProtocolError {
	spec := specForCode(code)
	return &ProtocolError{
		Code:    spec.code,
		Message: spec.message,
	}
}

// NewRevisionMismatchError constructs a revision_mismatch ProtocolError carrying the current revision.
func NewRevisionMismatchError(currentRevision uint64) *ProtocolError {
	rev := currentRevision
	spec := specForCode(CodeRevisionMismatch)
	return &ProtocolError{
		Code:            spec.code,
		Message:         spec.message,
		CurrentRevision: &rev,
	}
}

// Error formats the structured protocol error without sensitive fields.
func (e *ProtocolError) Error() string {
	if e == nil {
		return ""
	}
	spec := specForCode(e.Code)
	if e.CurrentRevision != nil {
		return fmt.Sprintf("owneripc: %s: %s (current_revision=%d)", spec.code, spec.message, *e.CurrentRevision)
	}
	return fmt.Sprintf("owneripc: %s: %s", spec.code, spec.message)
}

// Unwrap returns the sentinel error corresponding to e.Code so errors.Is works.
func (e *ProtocolError) Unwrap() error {
	if e == nil {
		return nil
	}
	return specForCode(e.Code).sentinel
}

func codeSpecs() []codeSpec {
	return []codeSpec{
		{CodeDaemonUnavailable, ErrDaemonUnavailable, "daemon is unavailable"},
		{CodeDaemonUpgradeRequired, ErrDaemonUpgradeRequired, "local daemon must be upgraded or restarted"},
		{CodeSignedOut, ErrSignedOut, "owner session is signed out"},
		{CodeExpired, ErrExpired, "owner session has expired"},
		{CodeRevoked, ErrRevoked, "owner session has been revoked"},
		{CodeRevisionMismatch, ErrRevisionMismatch, "auth state revision mismatch"},
		{CodeAudienceForbidden, ErrAudienceForbidden, "requested access audience is forbidden"},
		{CodePeerRejected, ErrPeerRejected, "peer identity or endpoint verification failed"},
		{CodeTeamForbidden, ErrTeamForbidden, "target team is forbidden"},
		{CodeInvalidRequest, ErrInvalidRequest, "invalid request"},
		{CodeBodyTooLarge, ErrBodyTooLarge, "request body too large"},
		{CodeConflict, ErrConflict, "operation conflicts with current state"},
		{CodeInternal, ErrInternal, internalErrorMessage},
	}
}

func specForCode(code ErrorCode) codeSpec {
	for _, s := range codeSpecs() {
		if s.code == code {
			return s
		}
	}
	return codeSpec{
		code:     CodeInternal,
		sentinel: ErrInternal,
		message:  internalErrorMessage,
	}
}
