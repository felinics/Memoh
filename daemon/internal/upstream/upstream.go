// Package upstream defines the daemon's view of the server: the commands the
// daemon receives on a connection and the Hello, replies, and single-shot
// final events it sends back.
//
// The wire protocol and the transport are not part of this package; a link
// implementation maps them onto Dialer and Conn.
package upstream

import (
	"context"
	"crypto/subtle"
	"errors"
	"runtime"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/daemon/internal/filesystem"
)

// SupportsCLI requires both peer credentials and process session checks.
const SupportsCLI = runtime.GOOS == "linux" || runtime.GOOS == "darwin"

// ToolCredentialSize is the length of an execution's in-memory tool credential.
const ToolCredentialSize = 32

const (
	// ACPOpen starts a new external ACP subprocess.
	ACPOpen ACPAction = iota + 1
	// ACPSend writes one JSON-RPC line to an active ACP subprocess stdin.
	ACPSend
	// ACPClose stops and removes an active ACP subprocess.
	ACPClose
)

// MaxLiveExecutions caps concurrent live terminals and live_execution_ids per
// Hello or Heartbeat without truncation.
const MaxLiveExecutions = 512

// Output sources.
const (
	// StreamStdout is standard output from its own pipe.
	StreamStdout OutputStream = iota + 1
	// StreamStderr is standard error from its own pipe.
	StreamStderr
	// StreamTerminal is merged PTY output.
	StreamTerminal
)

// Command kinds.
const (
	// CommandSpawn starts a single command.
	CommandSpawn CommandKind = iota + 1
	// CommandKill requests a stop for an execution.
	CommandKill
	// CommandReadOutput reads a slice of output by absolute offset.
	CommandReadOutput
	// CommandWriteStdin writes raw bytes to an execution's input, closes it, or both.
	CommandWriteStdin
)

// Reply statuses.
const (
	// ReplyOK means the command was carried out. For a spawn, the terminal has
	// started, now or earlier in this daemon run.
	ReplyOK ReplyStatus = iota + 1
	// ReplyStaleBoot means the request targets a different daemon run.
	ReplyStaleBoot
	// ReplyFinal means an execution cannot be started again.
	ReplyFinal
	// ReplyStartFailed means the command did not run.
	ReplyStartFailed
	// ReplyNotFound means the requested output is unavailable or evicted.
	ReplyNotFound
	// ReplyNotApplied means that a write was not and will not be applied.
	ReplyNotApplied
	// ReplyUnknown means that a write may have been applied, or may still be.
	ReplyUnknown
	// ReplyError means the daemon could not process the command.
	ReplyError
)

// Result kinds reported by the daemon. Only the server can declare a
// result lost. Revoking access does not establish how a process ended.
const (
	// ResultExit means the process ended by itself. ExitCode is set, and
	// Signal too when an external signal terminated it.
	ResultExit ResultKind = "exit"
	// ResultStartFailed means the command did not run.
	ResultStartFailed ResultKind = "start_failed"
	// ResultKill means this system terminated the process on a kill request.
	ResultKill ResultKind = "kill"
	// ResultTimeout means the lifetime limit terminated this terminal.
	ResultTimeout ResultKind = "timeout"
	// ResultDied means the terminal ended abnormally before launch confirmation.
	ResultDied ResultKind = "died"
	// ResultCanceled means a stop request prevented the process from starting.
	ResultCanceled ResultKind = "canceled"
)

// Start failure reasons.
const (
	FailureProgramNotFound  FailureReason = "program_not_found"
	FailurePermissionDenied FailureReason = "permission_denied"
	FailureWorkDirNotFound  FailureReason = "work_dir_not_found"
	FailureOther            FailureReason = "other"
)

var (
	// ErrClosed reports that a connection is closed.
	ErrClosed = errors.New("upstream: connection closed")
	// ErrRevoked reports that the server refused or closed a connection
	// because the Workspace's credential was revoked.
	ErrRevoked = errors.New("upstream: Workspace credential revoked")
	// ErrSuperseded reports that a newer daemon instance serves the Workspace.
	ErrSuperseded = errors.New("upstream: superseded by a newer daemon for the same Workspace")
	// ErrUnauthorized reports that the server does not know the credential.
	ErrUnauthorized = errors.New("upstream: credential not accepted")
	// ErrIncompatible reports that the server speaks another version of the
	// link protocol.
	ErrIncompatible = errors.New("upstream: incompatible link protocol version")
)

// Identity names what a state directory belongs to, as confirmed by the
// server. Replacing the credential does not change it.
type Identity struct {
	InstallationID string
	TenantID       string
	WorkspaceID    string
}

// Dialer opens connections to the server.
type Dialer interface {
	// Identify returns the identity the credential stands for. It assigns
	// nothing.
	Identify(ctx context.Context) (Identity, error)
	// Dial opens a connection for the daemon instance instanceID.
	Dial(ctx context.Context, instanceID string) (Conn, error)
}

// Conn is one connection to the server. Recv has a single caller; the other
// methods may be called concurrently.
type Conn interface {
	// Context ends with this link, even if Recv still has buffered commands.
	Context() context.Context
	// StartSeq returns the start sequence the server assigned to this daemon
	// instance.
	StartSeq() int64
	// Identity returns the identity the server gave for this connection.
	Identity() Identity
	// SetLiveSource supplies the function polled for live_execution_ids on
	// each heartbeat. Call it before SendHello.
	SetLiveSource(fn func() []string)
	// SendHello sends the Hello before the server routes commands.
	SendHello(ctx context.Context, h Hello) error
	// Recv returns the next command, in the order the server sent them.
	Recv(ctx context.Context) (Command, error)
	// Reply answers the command named by r.CommandID.
	Reply(ctx context.Context, r Reply) error
	// SendEvent sends a FinalEvent once without waiting for an acknowledgement.
	SendEvent(ctx context.Context, e Event) error
	// Close closes the connection.
	Close() error
}

// Hello reports live executions on the current boot when adopting a connection.
type Hello struct {
	StartSeq int64
	// Live lists executions confirmed running on this daemon boot (at most 512).
	Live []string
}

// OutputStream identifies the source of output bytes.
type OutputStream int

// CommandKind identifies a command.
type CommandKind int

// ACPAction identifies one server-to-daemon ACP bridge control operation.
type ACPAction int

// ACPCommand is one ACP bridge request from the server to the daemon.
type ACPCommand struct {
	BridgeID       string
	Action         ACPAction
	Command        string
	Args           []string
	Dir            string
	Directories    []string
	Env            []string
	ToolCredential []byte
	ExecutionID    string
	Line           string
}

// ACPAck is the daemon's immediate response to an ACPCommand.
type ACPAck struct {
	BridgeID string
	OK       bool
	Error    string
}

// ACPEvent is an asynchronous stdout line or exit notification from an ACP subprocess.
type ACPEvent struct {
	BridgeID string
	Line     string
	Exited   bool
	ExitCode *int32
	Message  string
}

// ACPSender is an optional Conn extension for emitting asynchronous ACP bridge events.
type ACPSender interface {
	SendACPEvent(ctx context.Context, ev ACPEvent) error
}

// Command is a request from the server to the daemon.
type Command struct {
	// File uses the same link without an execution ID.
	File *filesystem.Request
	// ACP drives an ACP stdio subprocess bridge without a PTY execution ID.
	ACP *ACPCommand
	// ID correlates the command with its reply.
	ID          string
	Kind        CommandKind
	ExecutionID string
	// StartSeq is the start sequence bound to this command.
	StartSeq int64
	// Spawn describes the execution to start.
	Spawn SpawnSpec
	// Read selects the output slice to read.
	Read ReadRequest
	// Write is the input to write.
	Write WriteRequest
}

// SpawnSpec describes a single script to run.
type SpawnSpec struct {
	// ToolCredential is held in daemon memory only and never enters the child
	// environment, logs, or disk.
	ToolCredential []byte
	// Timeout applies to the released process, including while disconnected.
	Timeout time.Duration
	// Script is passed verbatim to the interpreter.
	Script string
	// TTY runs the command inside a fixed 24x80 PTY instead of separate pipes.
	TTY bool
	// Interpreter optionally selects an auto-detected interpreter (e.g. bash, zsh, sh, python, node).
	Interpreter string
	// Env contains KEY=value overrides for the inherited environment.
	Env []string
	// Directories are the successive working directory bindings.
	Directories []string
	// Dir is the command-specific override relative to those bindings.
	Dir string
}

// ReadRequest selects output to read.
type ReadRequest struct {
	Offset int64
	// Limit caps the number of bytes returned; zero uses the daemon default.
	Limit int
}

// WriteRequest carries input. The daemon applies an ID once per boot.
type WriteRequest struct {
	ID   uuid.UUID
	Data []byte
	// CloseStdin closes the input pipe after Data. A PTY rejects the request.
	CloseStdin bool
}

// OutputSegment is a run of consecutive bytes from one source.
type OutputSegment struct {
	Stream OutputStream
	Length int
}

// OutputRange carries one slice of output. All streams share one offset, in
// arrival order. Offset greater than the requested offset explicitly reports a gap.
type OutputRange struct {
	Data   []byte
	Offset int64
	EOF    bool
	// Segments split Data by source; their lengths sum to len(Data).
	Segments []OutputSegment
}

// ReplyStatus is the outcome of a command.
type ReplyStatus int

// Reply answers a command.
type Reply struct {
	File        *filesystem.Result
	FileError   error
	ACPAck      *ACPAck
	CommandID   string
	Status      ReplyStatus
	OutputRange *OutputRange
	Message     string
}

// ResultKind classifies the outcome of an execution.
type ResultKind string

// FailureReason classifies a start failure.
type FailureReason string

// Event reports the final result of one execution.
type Event struct {
	ID          string
	ExecutionID string
	Result      Result
}

// Result describes how an execution ended, even if no process started.
type Result struct {
	Kind         ResultKind
	ExitCode     int
	Signal       string
	StartFailure *StartFailure
	Output       *OutputEnd
}

// StartFailure says why the script did not start.
type StartFailure struct {
	Reason  FailureReason
	Message string
}

// OutputEnd gives the optional final length of the whole output across streams.
type OutputEnd struct {
	Stdout     int64
	Incomplete bool
}

// ValidToolCredential rejects malformed and all-zero credentials.
func ValidToolCredential(cred []byte) bool {
	var zero [ToolCredentialSize]byte
	return len(cred) == ToolCredentialSize && subtle.ConstantTimeCompare(cred, zero[:]) != 1
}

// String names the status.
func (s ReplyStatus) String() string {
	switch s {
	case ReplyOK:
		return "ok"
	case ReplyStaleBoot:
		return "staleboot"
	case ReplyFinal:
		return "final"
	case ReplyStartFailed:
		return "start_failed"
	case ReplyNotFound:
		return "not_found"
	case ReplyNotApplied:
		return "not_applied"
	case ReplyUnknown:
		return "unknown_outcome"
	case ReplyError:
		return "error"
	default:
		return "unknown"
	}
}
