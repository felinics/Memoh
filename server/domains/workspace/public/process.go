package public

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"time"

	"github.com/felinics/memoh/v2/server/domains/workspace/public/fileops"
)

// Sources of output bytes.
const (
	// StreamStdout is the separate standard output of a command without a PTY.
	StreamStdout OutputStream = iota + 1
	// StreamStderr is the separate standard error of a command without a PTY.
	StreamStderr
	// StreamTerminal is merged PTY output.
	StreamTerminal
)

// MaxOutputSegments bounds the segments of one Output. A slice that reaches it
// may end before the available output does.
const MaxOutputSegments = 1024

var (
	// ErrWorkspaceOffline means a connection is required but unavailable.
	ErrWorkspaceOffline = errors.New("workspace: offline")
	// ErrWorkspaceRestarted prevents an old handle from controlling a different run.
	ErrWorkspaceRestarted = errors.New("workspace: execution changed")
	// ErrProcessNotFound also covers expired executions and other workspaces.
	ErrProcessNotFound = errors.New("workspace: process not found")
	// ErrOutcomeUnknown means an effect may have occurred. Never retry blindly.
	ErrOutcomeUnknown = fileops.ErrOutcomeUnknown
	// ErrAccessRevoked ends access to an execution whose outcome remains unknown.
	ErrAccessRevoked = fmt.Errorf("workspace: process access revoked: %w", ErrOutcomeUnknown)
	// ErrUnsupported is returned before attempting an unsupported operation.
	ErrUnsupported = fileops.ErrUnsupported
	// ErrOutputLost means the reader cannot reconstruct a complete stream.
	ErrOutputLost = errors.New("workspace: output incomplete")
	// ErrDetached indicates that this handle was released.
	ErrDetached = errors.New("workspace: detached")
	// ErrAlreadyReading prevents concurrent iteration of the same handle.
	ErrAlreadyReading = errors.New("workspace: output already in use")
	// ErrStartFailed reports that the command could not start.
	ErrStartFailed = errors.New("workspace: failed to start")
)

// OutputStream identifies the source of output bytes.
type OutputStream int32

// OutputSegment is a run of consecutive bytes from one source.
type OutputSegment struct {
	// Stream is the source of the bytes.
	Stream OutputStream
	// Length is a positive byte count.
	Length int
}

// Output is one slice of output in arrival order. All streams share one offset.
type Output struct {
	// Data holds output bytes from every stream.
	Data []byte
	// Segments split Data by source. Their lengths sum to len(Data).
	Segments []OutputSegment
	// Offset identifies the actual starting byte offset of Data.
	Offset int64
	// Lost counts missing bytes before this slice when known.
	Lost int64
	// EOF confirms that a successful ReadOutput reached the final byte.
	EOF bool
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
	// ExecutionID identifies the original attempt for later attachment.
	ExecutionID() ExecutionID
	// Output permits one active iterator on this handle.
	Output(context.Context) iter.Seq2[Output, error]
	// Wait may drain unconsumed output. A nonzero exit is a state, not an error.
	Wait(context.Context) (*ProcessState, error)
	// Offset returns the next byte position consumed by this handle.
	Offset() int64
	// Detach releases the handle without killing the process.
	Detach()
}

// Process combines observation and control. Optional operations return ErrUnsupported.
type Process interface {
	ProcessReader
	ProcessControl
}

// ProcessControl operates on one existing execution without acquiring a reader.
type ProcessControl interface {
	// SendInput sends bytes once without asserting what the receiving program did.
	SendInput(context.Context, []byte) error
	// CloseInput closes standard input once, so the program reads end of file.
	// A PTY keeps its input open and returns io.ErrClosedPipe.
	CloseInput(context.Context) error
	// Kill requests termination. Wait for evidence of the outcome separately.
	Kill(context.Context) error
}

// CommandSpec is the captured configuration for one command execution.
type CommandSpec struct {
	// DisplayName is public to history readers. See Command.DisplayName.
	DisplayName string
	// Script is the script text passed to the executor.
	Script string
	// TTY runs the command inside a PTY, which merges its output streams. The
	// default keeps separate standard streams. Neither mode replaces the other.
	TTY bool
	// Interpreter optionally selects a builtin executor or registered workspace custom script.
	Interpreter string
	// Dir selects a working directory in the target environment.
	Dir string
	// Env adds environment variables.
	Env map[string]string
	// Timeout limits execution from release, independent of the connection and Wait.
	// A timed-out process returns a state with TerminationReason "timeout".
	Timeout time.Duration
}

// Executor starts a process once. Only the server assigns execution identity.
type Executor interface {
	// Spawn tries once. Offline calls are never queued. A lost reply may carry
	// an ExecutionID, but neither its presence nor absence proves execution.
	Spawn(context.Context, CommandSpec) (Process, error)
}

// StartUncertainError identifies an attempt whose startup is unconfirmed.
// Use ExecutionID to inspect the attempt. Never start a second copy automatically.
type StartUncertainError struct {
	// ExecutionID identifies the registered attempt, without conferring permissions.
	ExecutionID ExecutionID
}

// ValidSegments reports whether segments split n output bytes completely, with
// known sources that never mix PTY output with separate streams.
func ValidSegments(segments []OutputSegment, n int) bool {
	if len(segments) > MaxOutputSegments {
		return false
	}
	for _, s := range segments {
		if s.Stream < StreamStdout || s.Stream > StreamTerminal || s.Length <= 0 || s.Length > n ||
			(s.Stream == StreamTerminal) != (segments[0].Stream == StreamTerminal) {
			return false
		}
		n -= s.Length
	}
	return n == 0
}

// Success reports a known normal exit with status zero.
func (s *ProcessState) Success() bool {
	return s != nil && s.ExitCode == 0 && s.Signal == "" && s.TerminationReason == "exited"
}

// Error does not expose the execution ID or script.
func (*StartUncertainError) Error() string { return "workspace: startup unconfirmed" }

// Unwrap classifies an unconfirmed start as an uncertain outcome.
func (*StartUncertainError) Unwrap() error { return ErrOutcomeUnknown }
