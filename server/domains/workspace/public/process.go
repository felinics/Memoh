package public

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"time"
)

const (
	// StreamStdout carries ordinary program output.
	StreamStdout Stream = "stdout"
	// StreamStderr carries diagnostics from a separate error pipe.
	StreamStderr Stream = "stderr"
	// StreamTerminal combines interactive output in terminal order.
	StreamTerminal Stream = "terminal"
)

var (
	// ErrWorkspaceOffline means a connection is required but unavailable.
	ErrWorkspaceOffline = errors.New("workspace: offline")
	// ErrWorkspaceRestarted prevents an old handle from controlling a different run.
	ErrWorkspaceRestarted = errors.New("workspace: execution changed")
	// ErrProcessNotFound also covers expired or foreign process references.
	ErrProcessNotFound = errors.New("workspace: process not found")
	// ErrOutcomeUnknown means an effect may have occurred. Never retry blindly.
	ErrOutcomeUnknown = errors.New("workspace: outcome unknown")
	// ErrAccessRevoked ends access to an execution whose outcome remains unknown.
	ErrAccessRevoked = fmt.Errorf("workspace: process access revoked: %w", ErrOutcomeUnknown)
	// ErrUnsupported is returned before attempting an unsupported operation.
	ErrUnsupported = errors.New("workspace: unsupported operation")
	// ErrOutputLost means the reader cannot reconstruct a complete stream.
	ErrOutputLost = errors.New("workspace: output incomplete")
	// ErrDetached indicates that this handle was released.
	ErrDetached = errors.New("workspace: detached")
	// ErrAlreadyReading prevents concurrent iteration of the same handle.
	ErrAlreadyReading = errors.New("workspace: output already in use")
	// ErrStartFailed reports that the command could not start.
	ErrStartFailed = errors.New("workspace: failed to start")
)

// ProcessRef refers to an existing execution. It conveys no authority,
// provides no idempotency, and may expire. An absent reference does not
// imply that a command was never run. Never respawn after a failed Attach.
type ProcessRef string

// Stream identifies one independent output channel.
type Stream string

// Offsets is a resume cursor per stream. Save a copy returned by Process.Offsets
// and pass it back unchanged. Interactive records may include resizes.
type Offsets map[Stream]int64

// Output is one part of the output in delivery order.
type Output struct {
	// Stream identifies the channel.
	Stream Stream
	// Data holds bytes from that channel.
	Data []byte
	// Offset identifies this record within its stream.
	Offset int64
	// Lost counts missing bytes before this chunk when known.
	Lost int64
	// EOF confirms that a successful ReadOutput reached the final byte.
	// The live iterator signals completion by ending instead.
	EOF bool
}

// TerminalSize requests a PTY. A zero value selects ordinary pipes.
type TerminalSize struct {
	// Rows gives the height in cells.
	Rows int
	// Columns gives the width in cells.
	Columns int
}

// ProcessState is a known outcome. Missing results are reported as errors.
type ProcessState struct {
	// ExitCode is the program's exit status, or -1 if unavailable.
	ExitCode int
	// Signal is the terminating signal when known.
	Signal string
	// TerminationReason describes how execution ended.
	TerminationReason string
	// OutputIncomplete marks possible loss even if the exit status is known.
	OutputIncomplete bool
}

// ProcessReader observes a process. Canceling a read or wait never sends a kill.
type ProcessReader interface {
	// Ref identifies this execution for later attachment.
	Ref() ProcessRef
	// Output permits one active iterator on this handle.
	Output(context.Context) iter.Seq2[Output, error]
	// Wait may drain unconsumed output. A nonzero exit is a state, not an error.
	Wait(context.Context) (*ProcessState, error)
	// Offsets returns a copy of the positions consumed by this handle.
	Offsets() Offsets
	// Detach releases the handle without killing the process.
	Detach()
}

// Process combines observation and control. Optional operations return ErrUnsupported.
type Process interface {
	ProcessReader
	// SendInput accepts input without asserting what the receiving program did.
	SendInput(context.Context, []byte) error
	// CloseStdin closes a pipe. A terminal control character is not equivalent.
	CloseStdin(context.Context) error
	// Kill requests termination. Wait for evidence of the outcome separately.
	Kill(context.Context) error
	// Resize sets the desired size of an interactive terminal.
	Resize(context.Context, TerminalSize) error
}

// CommandSpec is the captured configuration for one attempt.
type CommandSpec struct {
	// Args includes the executable and does not imply a shell.
	Args []string
	// Dir selects a working directory in the target environment.
	Dir string
	// Env adds environment variables.
	Env map[string]string
	// Timeout limits execution from release, independent of the connection and Wait.
	// A timed-out process returns a state with TerminationReason "timeout".
	Timeout time.Duration
	// Terminal selects an interactive process when nonzero.
	Terminal TerminalSize
	// Stdin requests a writable input pipe for Spawn or a configured reader.
	Stdin bool
}

// Executor starts a process once. Only the backend assigns execution identity.
type Executor interface {
	// Spawn tries once. Offline calls are never queued. A lost reply may carry
	// a ProcessRef, but neither its presence nor absence proves execution.
	Spawn(context.Context, CommandSpec) (Process, error)
}

// StartUncertainError identifies an attempt whose startup is unconfirmed.
// Attach to Ref to inspect the attempt. Never start a second copy automatically.
type StartUncertainError struct {
	// Ref identifies the stored execution, without conferring permissions.
	Ref ProcessRef
}

// Success reports a known normal exit with status zero.
func (s *ProcessState) Success() bool {
	return s != nil && s.ExitCode == 0 && s.Signal == "" && s.TerminationReason == "exited"
}

// Error does not expose the reference or arguments.
func (*StartUncertainError) Error() string { return "workspace: startup unconfirmed" }

// Unwrap classifies an unconfirmed start as an uncertain outcome.
func (*StartUncertainError) Unwrap() error { return ErrOutcomeUnknown }
