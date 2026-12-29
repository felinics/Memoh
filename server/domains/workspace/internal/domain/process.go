package domain

import (
	"crypto/sha256"
	"crypto/subtle"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// MaxBootSequence is the largest daemon boot sequence representable by PostgreSQL BIGINT.
const MaxBootSequence = uint64(1<<63 - 1)

// MaxWriteBytes is the largest input of one write.
const MaxWriteBytes = 64 << 10

// Outcomes of a write.
const (
	// WriteOK indicates that the input was applied exactly once.
	WriteOK WriteOutcome = "ok"
	// WriteFailed indicates that the input was not and will not be applied.
	WriteFailed WriteOutcome = "failed"
	// WriteUnknown indicates that the input may have been applied, or may still be applied after later writes.
	WriteUnknown WriteOutcome = "unknown"
)

const (
	// ResultExit indicates that the process exited on its own.
	ResultExit Result = "exit"
	// ResultStartFailed indicates that the user command never started.
	ResultStartFailed Result = "start_failed"
	// ResultKill indicates termination requested by the system.
	ResultKill Result = "kill"
	// ResultTimeout reports termination at the requested execution limit.
	ResultTimeout Result = "timeout"
	// ResultDied indicates a process found stopped after a daemon restart.
	ResultDied Result = "died"
	// ResultLost means that the outcome is unavailable. The command may
	// still be running or may already have had effects. Do not resubmit it
	// automatically or infer a successful or failed process exit.
	ResultLost Result = "lost"
	// ResultCanceled indicates cancellation before process start.
	ResultCanceled Result = "canceled"
)

// Result classifies what is known about an execution's outcome.
type Result string

// WriteOutcome tells whether a write reached the process input.
type WriteOutcome string

// ExecutionResult records a confirmed outcome or a loss determined by reconciliation.
type ExecutionResult struct {
	// Result is the outcome kind. A loss does not establish a start or exit.
	Result Result
	// ExitCode is present when the exit code is known.
	ExitCode *int32
	// Signal is the terminating signal name, when known.
	Signal string
	// FailureReason explains start_failed and may describe other outcomes.
	FailureReason string
	// StdoutOffset is the final merged terminal output offset when available.
	StdoutOffset *int64
	// OutputMayBeIncomplete reports possible output loss after a daemon crash.
	OutputMayBeIncomplete bool
	// FinishedAt records confirmation of termination or non-start, never loss.
	FinishedAt time.Time
	// LostAt records when the outcome became unavailable, not a process exit.
	LostAt time.Time
}

// ToolOrigin binds a process proof digest to its original caller and access revision.
// A direct start records a public credential ID; an agent start records only
// the agent session ID. The zero value grants no tool access.
type ToolOrigin struct {
	ProofHash      [sha256.Size]byte
	MemberID       uuid.UUID
	Revision       int64
	Kind           string
	CredentialID   string
	AgentSessionID string
	WorkingDir     string
}

// Execution tracks one terminal execution attempt, even if no process starts.
type Execution struct {
	// AccessRevokedAt ends observation without implying exit or a successful kill.
	AccessRevokedAt *time.Time
	// ID identifies this attempt before and after dispatch.
	ID ExecutionID
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// WorkspaceID identifies the bound Workspace.
	WorkspaceID public.WorkspaceID
	// Initiator identifies the original caller, not the current observer.
	Initiator uuid.UUID
	// InitiatorType distinguishes customer and machine audit identities.
	InitiatorType string
	// ToolOrigin is private launch evidence, never part of a shared summary.
	ToolOrigin ToolOrigin `json:"-"`
	// ToolRevoked survives erasure of the credential digest on stop or completion.
	ToolRevoked bool `json:"-"`
	// DisplayName is the optional public label supplied by the caller.
	DisplayName string
	// CredentialID pins the original user machine credential.
	CredentialID CredentialID
	// BootSequence binds spawn to one daemon boot.
	BootSequence uint64
	// SpawnMayHaveBeenSent conservatively records that spawn dispatch began.
	SpawnMayHaveBeenSent bool
	// CreatedAt is the UTC creation time.
	CreatedAt time.Time
	// Result is nil while pending. Only a server-recorded loss can be corrected.
	Result *ExecutionResult
	// FinalEventID identifies the daemon event the result came from. It is empty when the server produced the result.
	FinalEventID string
}

// OutputChunk contains one slice of merged terminal output.
// An Offset greater than the requested offset explicitly reports a gap.
type OutputChunk struct {
	// Data contains output bytes beginning at Offset.
	Data []byte
	// Offset is the actual starting byte offset of Data.
	Offset int64
	// NextOffset is the offset immediately after Data.
	NextOffset int64
	// EOF reports whether the slice reached the end of the finished terminal output.
	EOF bool
}

// RecordExitInput carries one exit event received from a daemon.
type RecordExitInput struct {
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// CredentialID identifies the active user machine credential.
	CredentialID CredentialID
	// ExecutionID identifies the attempt reported by the daemon.
	ExecutionID ExecutionID
	// BootSequence is the server-assigned run of the reporting connection.
	BootSequence uint64
	// EventID identifies the daemon event that carries the result.
	EventID string
	// Result is the candidate outcome; the first confirmed result wins.
	Result ExecutionResult
}

// Matches checks only the tool credential proof digest. The caller must recheck access.
func (o ToolOrigin) Matches(proof []byte) bool {
	var zero [sha256.Size]byte
	if len(proof) != sha256.Size || o.ProofHash == zero || subtle.ConstantTimeCompare(proof, zero[:]) == 1 {
		return false
	}
	digest := sha256.Sum256(proof)
	return subtle.ConstantTimeCompare(digest[:], o.ProofHash[:]) == 1
}

// SameAttempt compares the original launch binding at storage precision.
// Dispatch, revocation and result evidence can change without replacing the attempt.
func (e Execution) SameAttempt(other Execution) bool {
	return !e.ID.IsZero() && !e.CredentialID.IsZero() && e.BootSequence != 0 &&
		e.ID == other.ID && e.TenantID == other.TenantID && e.WorkspaceID == other.WorkspaceID &&
		e.CreatedAt.UnixMicro() == other.CreatedAt.UnixMicro() &&
		e.CredentialID == other.CredentialID && e.BootSequence == other.BootSequence &&
		e.Initiator == other.Initiator && e.InitiatorType == other.InitiatorType &&
		e.sameToolSource(other)
}

func (e Execution) sameToolSource(other Execution) bool {
	// Erasure changes authorization, not which attempt owns the output. Never
	// accept a different live proof or a different source credential.
	if e.ToolRevoked && e.ToolOrigin.ProofHash == ([sha256.Size]byte{}) {
		clear(other.ToolOrigin.ProofHash[:])
	} else if other.ToolRevoked && other.ToolOrigin.ProofHash == ([sha256.Size]byte{}) {
		clear(e.ToolOrigin.ProofHash[:])
	}
	return e.ToolOrigin == other.ToolOrigin
}

// RecordedAt is the start of retention and the time of the result notification.
func (r ExecutionResult) RecordedAt() time.Time {
	if r.Result == ResultLost {
		return r.LostAt
	}
	return r.FinishedAt
}
