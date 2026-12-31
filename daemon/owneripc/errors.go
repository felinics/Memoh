package owneripc

import (
	"errors"
	"net/http"

	"github.com/felinics/memoh/v2/cli/memohcli/ownercontract"
)

const (
	// CodeDaemonUnavailable indicates the local daemon IPC endpoint is unreachable.
	CodeDaemonUnavailable = ownercontract.CodeDaemonUnavailable
	// CodeDaemonUpgradeRequired indicates the local daemon does not support the current owner IPC schema and must be upgraded or restarted.
	CodeDaemonUpgradeRequired = ownercontract.CodeDaemonUpgradeRequired
	// CodeSignedOut indicates no active owner session is signed in.
	CodeSignedOut = ownercontract.CodeSignedOut
	// CodeExpired indicates the active owner session has expired.
	CodeExpired = ownercontract.CodeExpired
	// CodeRevoked indicates the owner session was revoked.
	CodeRevoked = ownercontract.CodeRevoked
	// CodeRevisionMismatch indicates the caller's expected revision is stale.
	CodeRevisionMismatch = ownercontract.CodeRevisionMismatch
	// CodeAudienceForbidden indicates the requested token audience is not allowed over owner IPC.
	CodeAudienceForbidden = ownercontract.CodeAudienceForbidden
	// CodePeerRejected indicates OS peer credentials or endpoint ownership checks failed.
	CodePeerRejected = ownercontract.CodePeerRejected
	// CodeTeamForbidden indicates the target team cannot be selected by the active session.
	CodeTeamForbidden = ownercontract.CodeTeamForbidden
	// CodeInvalidRequest indicates a malformed request, unknown field, or invalid parameter.
	CodeInvalidRequest = ownercontract.CodeInvalidRequest
	// CodeBodyTooLarge indicates the request body exceeded the protocol size limit.
	CodeBodyTooLarge = ownercontract.CodeBodyTooLarge
	// CodeConflict indicates the operation conflicts with the current daemon auth state.
	CodeConflict = ownercontract.CodeConflict
	// CodeInternal indicates an unexpected daemon error without exposing sensitive details.
	CodeInternal = ownercontract.CodeInternal

	internalErrorMessage = "internal daemon error"
)

var (
	// ErrDaemonUnavailable reports that the local daemon IPC endpoint is not running or unreachable.
	ErrDaemonUnavailable = ownercontract.ErrDaemonUnavailable
	// ErrDaemonUpgradeRequired reports that the local daemon must be upgraded or restarted to match the CLI IPC contract.
	ErrDaemonUpgradeRequired = ownercontract.ErrDaemonUpgradeRequired
	// ErrSignedOut reports that the daemon has no signed-in owner session.
	ErrSignedOut = ownercontract.ErrSignedOut
	// ErrExpired reports that the daemon owner session has expired.
	ErrExpired = ownercontract.ErrExpired
	// ErrRevoked reports that the daemon owner session has been revoked.
	ErrRevoked = ownercontract.ErrRevoked
	// ErrRevisionMismatch reports that the caller's expected auth revision does not match.
	ErrRevisionMismatch = ownercontract.ErrRevisionMismatch
	// ErrAudienceForbidden reports that the requested access audience is forbidden over owner IPC.
	ErrAudienceForbidden = ownercontract.ErrAudienceForbidden
	// ErrPeerRejected reports that peer credential or endpoint permission verification failed.
	ErrPeerRejected = ownercontract.ErrPeerRejected
	// ErrTeamForbidden reports that switching to the requested team is forbidden.
	ErrTeamForbidden = ownercontract.ErrTeamForbidden
	// ErrInvalidRequest reports a malformed request payload, method, path, or query parameter.
	ErrInvalidRequest = ownercontract.ErrInvalidRequest
	// ErrBodyTooLarge reports that a request payload exceeded MaxRequestBodyBytes.
	ErrBodyTooLarge = ownercontract.ErrBodyTooLarge
	// ErrConflict reports a state conflict on the daemon side.
	ErrConflict = ownercontract.ErrConflict
	// ErrInternal reports an internal daemon failure.
	ErrInternal = ownercontract.ErrInternal
)

// ErrorCode identifies a structured owner IPC protocol error category.
type ErrorCode = ownercontract.ErrorCode

// ProtocolError is the structured wire error returned by owner IPC endpoints.
// Wire messages are always canonical static strings and never echo tokens or secrets.
type ProtocolError = ownercontract.ProtocolError

type errorEnvelope struct {
	Error ProtocolError `json:"error"`
}

type errorSpec struct {
	code     ErrorCode
	sentinel error
	status   int
	message  string
}

// NewProtocolError constructs a canonical ProtocolError for code.
func NewProtocolError(code ErrorCode) *ProtocolError {
	return ownercontract.NewProtocolError(code)
}

// NewRevisionMismatchError constructs a revision_mismatch ProtocolError carrying the current revision.
func NewRevisionMismatchError(currentRevision uint64) *ProtocolError {
	return ownercontract.NewRevisionMismatchError(currentRevision)
}

func errorSpecs() []errorSpec {
	return []errorSpec{
		{CodeDaemonUnavailable, ErrDaemonUnavailable, http.StatusServiceUnavailable, "daemon is unavailable"},
		{CodeDaemonUpgradeRequired, ErrDaemonUpgradeRequired, http.StatusUpgradeRequired, "local daemon must be upgraded or restarted"},
		{CodeSignedOut, ErrSignedOut, http.StatusUnauthorized, "owner session is signed out"},
		{CodeExpired, ErrExpired, http.StatusUnauthorized, "owner session has expired"},
		{CodeRevoked, ErrRevoked, http.StatusUnauthorized, "owner session has been revoked"},
		{CodeRevisionMismatch, ErrRevisionMismatch, http.StatusConflict, "auth state revision mismatch"},
		{CodeAudienceForbidden, ErrAudienceForbidden, http.StatusForbidden, "requested access audience is forbidden"},
		{CodePeerRejected, ErrPeerRejected, http.StatusForbidden, "peer identity or endpoint verification failed"},
		{CodeTeamForbidden, ErrTeamForbidden, http.StatusForbidden, "target team is forbidden"},
		{CodeInvalidRequest, ErrInvalidRequest, http.StatusBadRequest, "invalid request"},
		{CodeBodyTooLarge, ErrBodyTooLarge, http.StatusRequestEntityTooLarge, "request body too large"},
		{CodeConflict, ErrConflict, http.StatusConflict, "operation conflicts with current state"},
		{CodeInternal, ErrInternal, http.StatusInternalServerError, internalErrorMessage},
	}
}

func specForCode(code ErrorCode) errorSpec {
	for _, s := range errorSpecs() {
		if s.code == code {
			return s
		}
	}
	return errorSpec{
		code:     CodeInternal,
		sentinel: ErrInternal,
		status:   http.StatusInternalServerError,
		message:  internalErrorMessage,
	}
}

// sanitizeError maps any handler error to a canonical HTTP status and secret-free ProtocolError.
func sanitizeError(err error) (int, ProtocolError) {
	if pe, ok := errors.AsType[*ProtocolError](err); ok && pe != nil {
		spec := specForCode(pe.Code)
		out := ProtocolError{
			Code:    spec.code,
			Message: spec.message,
		}
		if spec.code == CodeRevisionMismatch && pe.CurrentRevision != nil {
			rev := *pe.CurrentRevision
			out.CurrentRevision = &rev
		}
		return spec.status, out
	}
	for _, s := range errorSpecs() {
		if errors.Is(err, s.sentinel) {
			return s.status, ProtocolError{
				Code:    s.code,
				Message: s.message,
			}
		}
	}
	return http.StatusInternalServerError, ProtocolError{
		Code:    CodeInternal,
		Message: internalErrorMessage,
	}
}
