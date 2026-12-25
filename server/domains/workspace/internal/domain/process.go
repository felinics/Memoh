package domain

import (
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// MaxBootSequence is the largest daemon boot sequence representable by PostgreSQL BIGINT.
const MaxBootSequence = uint64(1<<63 - 1)

// MaxPTYDimension bounds a PTY dimension on all supported platforms.
const MaxPTYDimension = 32767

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

const (
	// ChannelStdout identifies standard output.
	ChannelStdout Channel = "stdout"
	// ChannelStderr identifies standard error.
	ChannelStderr Channel = "stderr"
)

// PTYSize is the initial size in cells. A zero value selects ordinary pipes.
type PTYSize struct {
	// Rows is the initial height.
	Rows int32
	// Cols is the initial width.
	Cols int32
}

// Result is the first outcome recorded for a terminal.
type Result string

// WriteOutcome tells whether a write reached the terminal's input.
type WriteOutcome string

// Channel identifies one terminal output stream.
type Channel string

// TerminalResult is the immutable outcome and final output metadata.
type TerminalResult struct {
	// Result is the process outcome.
	Result Result
	// ExitCode is present when the exit code is known.
	ExitCode *int32
	// Signal is the terminating signal name, when known.
	Signal string
	// FailureReason explains start_failed and may describe other outcomes.
	FailureReason string
	// StdoutOffset is the final standard-output offset when available.
	StdoutOffset *int64
	// StderrOffset is the final standard-error offset when available.
	StderrOffset *int64
	// OutputMayBeIncomplete reports possible output loss after a daemon crash.
	OutputMayBeIncomplete bool
	// FinishedAt is the UTC result time.
	FinishedAt time.Time
}

// Terminal records process dispatch state and an optional latched result.
type Terminal struct {
	// AccessRevokedAt ends observation without implying exit or a successful kill.
	AccessRevokedAt *time.Time
	// ID identifies this internal dispatch record.
	ID TerminalID
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// WorkspaceID identifies the bound Workspace.
	WorkspaceID public.WorkspaceID
	// Ref is the exact opaque reference given to the caller and the result notification.
	Ref public.ProcessRef
	// PTY is the initial interactive size, or zero for a pipe-based command.
	PTY PTYSize
	// Stdin is an input capability carried by the original execution and its sealed reference.
	// Reading the terminal record alone does not confer this capability.
	Stdin bool
	// CredentialID pins inbound evidence and outbound calls even when a
	// replacement presents the same boot identity. It is not a bearer token.
	CredentialID CredentialID
	// BootSequence binds spawn to one daemon boot.
	BootSequence uint64
	// SpawnMayHaveBeenSent conservatively records that spawn dispatch began.
	SpawnMayHaveBeenSent bool
	// KillRequested records that a kill was requested. The terminal stays unfinished until its result arrives.
	KillRequested bool
	// CreatedAt is the UTC creation time.
	CreatedAt time.Time
	// Result is nil until the first final result is stored.
	Result *TerminalResult
	// FinalEventID identifies the daemon event the result came from. It is empty when the server produced the result.
	FinalEventID string
	// UnresolvedReported records that the daemon holds a result of this terminal that could not be stored.
	// Such a terminal must not be declared lost.
	UnresolvedReported bool
}

// LaunchInput carries terminal creation and spawn parameters.
type LaunchInput struct {
	// Run binds live operations on an opened workspace.
	Run *Run
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// TerminalID is generated inside the user machine adapter.
	TerminalID TerminalID
	// WorkspaceID identifies the bound Workspace.
	WorkspaceID public.WorkspaceID
	// PTY is the initial interactive size, or zero for a pipe-based command.
	PTY PTYSize
	// Timeout bounds the lifetime after release. Zero disables the limit.
	Timeout time.Duration
	// Stdin opens a writable input pipe for a non-interactive command.
	Stdin bool
	// Argv is the executable and argument vector without shell interpretation.
	Argv []string
	// Directories lists the working directory bindings, in order, for the target to resolve.
	Directories []string
	// Dir selects a directory relative to those bindings, or an absolute path.
	Dir string
	// Env adds to or overrides the inherited environment for this command only.
	// MEMOHD_* names are reserved. An empty value sets an empty variable.
	// Windows resolves the program using the daemon's original PATH.
	Env map[string]string
}

// GetTerminalInput identifies a terminal within a tenant.
type GetTerminalInput struct {
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// TerminalID identifies the terminal.
	TerminalID TerminalID
}

// OutputChunk contains bytes read from a daemon output channel.
type OutputChunk struct {
	// Data contains output bytes beginning at the requested offset.
	Data []byte
	// NextOffset is the offset immediately after Data.
	NextOffset int64
}

// RecordExitInput carries one exit event received from a daemon.
type RecordExitInput struct {
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// CredentialID identifies the credential the daemon authenticated with. It must be active,
	// and the terminal must belong to the Workspace it is bound to.
	CredentialID CredentialID
	// TerminalID identifies the terminal.
	TerminalID TerminalID
	// EventID identifies the daemon event that carries the result. It is stored with the result.
	EventID string
	// Result is the candidate final result; only the first stored result wins.
	Result TerminalResult
}

// Enabled reports whether an interactive terminal was requested.
func (s PTYSize) Enabled() bool { return s != (PTYSize{}) }

// Valid reports whether a pair is usable for an interactive terminal.
func (s PTYSize) Valid() bool {
	return s.Rows > 0 && s.Rows <= MaxPTYDimension && s.Cols > 0 && s.Cols <= MaxPTYDimension
}
