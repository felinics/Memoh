package public

import "github.com/felinics/memoh/v2/server/kernel/apperr"

// Stable machine-readable error codes owned by the workspace domain.
const (
	// CodeInvalidInput indicates workspace request validation failure.
	CodeInvalidInput = "workspace.invalid_input"
	// CodeNotFound indicates a missing workspace domain resource.
	CodeNotFound = "workspace.not_found"
	// CodeConflict indicates a workspace resource uniqueness conflict.
	CodeConflict = "workspace.conflict"
	// CodeFeatureBlocked indicates that workspace.enabled is off.
	CodeFeatureBlocked = "workspace.feature_disabled"
	// CodeStoreFailed indicates a workspace persistence failure.
	CodeStoreFailed = "workspace.store_failed"
	// CodeOutputLost means a requested output range is no longer available.
	CodeOutputLost = "workspace.output_lost"
	// CodeDaemonFailed indicates a daemon dispatch or output-read failure.
	CodeDaemonFailed = "workspace.daemon_failed"
	// CodeWorkspaceRestarted indicates a different execution environment.
	CodeWorkspaceRestarted = "workspace.restarted"
	// CodeWorkspaceDisabled means a manager suspended the registration.
	CodeWorkspaceDisabled = "workspace.disabled"
	// CodeWorkspaceOffline identifies a startup attempt that could not be sent.
	CodeWorkspaceOffline = "workspace.offline"
	// CodeStartFailed reports an explicit failure to start the requested process.
	CodeStartFailed = "workspace.start_failed"
	// CodeOutcomeUnknown reports an unconfirmed attempt. Inspect the record without starting another command.
	CodeOutcomeUnknown = "workspace.outcome_unknown"
	// CodeAccessRevoked means the process is no longer observable after revocation.
	CodeAccessRevoked = "workspace.access_revoked"
	// CodeCredentialRevoked tells a daemon that its Workspace credential was revoked and reconnecting cannot succeed.
	CodeCredentialRevoked = "workspace.credential_revoked" // #nosec G101 -- public error code, not secret material.
	// CodeCredentialRequired indicates that the Workspace has no active credential.
	CodeCredentialRequired = "workspace.credential_required" // #nosec G101 -- public error code, not secret material.
	// CodeWorkspaceMismatch indicates that a credential was used for a Workspace it is not bound to.
	CodeWorkspaceMismatch = "workspace.mismatch"
	// CodeSuperseded tells a daemon instance that a newer instance of the same Workspace has replaced it for good.
	CodeSuperseded = "workspace.superseded"
	// CodeProtocolUnsupported indicates that a daemon and the server do not share a link protocol version.
	CodeProtocolUnsupported = "workspace.protocol_unsupported"
)

// ErrNotFound constructs a safe terminal resource not-found error.
func ErrNotFound() *apperr.Error {
	return apperr.New(apperr.KindNotFound, CodeNotFound, "workspace resource not found")
}

// ErrCredentialRevoked constructs the error returned to the holder of a revoked Workspace credential.
func ErrCredentialRevoked() *apperr.Error {
	return apperr.New(apperr.KindUnauthenticated, CodeCredentialRevoked, "workspace credential has been revoked")
}

// ErrSuperseded constructs the error returned to a daemon instance that a newer instance has replaced.
func ErrSuperseded() *apperr.Error {
	return apperr.New(apperr.KindPrecondition, CodeSuperseded, "a newer daemon instance serves this Workspace")
}
