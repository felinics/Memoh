// Package upstream defines the daemon's view of the server: the commands the
// daemon receives on a connection and the Hello, replies, final events, and
// output chunks it sends back.
//
// The wire protocol and the transport are not part of this package; a link
// implementation maps them onto Dialer and Conn.
package upstream

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/filesystem"
)

// Command kinds.
const (
	// CommandSpawn starts a terminal.
	CommandSpawn CommandKind = iota + 1
	// CommandKill terminates a terminal. The server also sends it to tell
	// the daemon that a terminal is already final.
	CommandKill
	// CommandReadOutput reads a terminal's output from an offset.
	CommandReadOutput
	// CommandWriteStdin writes to a terminal's input.
	CommandWriteStdin
	// CommandSpawnPTY starts an interactive process with an explicit size.
	CommandSpawnPTY
	// CommandUpdateViewer attaches, resizes, renews or detaches one viewer.
	CommandUpdateViewer
	// CommandReadViewer asks for a single record without blocking other commands.
	CommandReadViewer
	// CommandCloseStdin ends only the input pipe of a non-interactive process.
	CommandCloseStdin
)

// Reply statuses.
const (
	// ReplyOK means the command was carried out. For a spawn, the command has
	// started, now or earlier in this daemon run.
	ReplyOK ReplyStatus = iota + 1
	// ReplyStaleBoot means the request targets a different daemon run.
	ReplyStaleBoot
	// ReplyFinal means a terminal cannot be started again or its viewer
	// feed is drained.
	ReplyFinal
	// ReplyStartFailed means the shell or program did not start; the user
	// command did not run. Reply.StartFailure says why.
	ReplyStartFailed
	// ReplyNotFound means the requested output or viewer feed is unavailable.
	ReplyNotFound
	// ReplyNotApplied means that a write was not and will not be applied:
	// the terminal is not running or has no input.
	ReplyNotApplied
	// ReplyUnknown means that a write may have been applied, or may still be.
	ReplyUnknown
	// ReplyError means the daemon could not process the command, for example
	// because its local store failed; nothing was started.
	ReplyError
	// ReplySnapshotRequired reports a gap in the retained PTY records.
	ReplySnapshotRequired
	// ReplyInvalidCursor reports a cursor ahead of the latest PTY record.
	ReplyInvalidCursor
)

// Result kinds reported by the daemon. Only the server can declare a
// result lost. Revoking access does not establish how a process ended.
const (
	// ResultExit means the process ended by itself. ExitCode is set, and
	// Signal too when an external signal terminated it.
	ResultExit ResultKind = "exit"
	// ResultStartFailed means the shell or program did not start and the
	// user command did not run.
	ResultStartFailed ResultKind = "start_failed"
	// ResultKill means this system terminated the process: on a kill
	// request, or when a restarted daemon found it still running.
	ResultKill ResultKind = "kill"
	// ResultTimeout means the lifetime limit terminated this command.
	ResultTimeout ResultKind = "timeout"
	// ResultDied means a restarted daemon found the process already gone;
	// its exit code is unknown.
	ResultDied ResultKind = "died"
	// ResultCanceled means the terminal was killed before it was spawned;
	// the process never started.
	ResultCanceled ResultKind = "canceled"
)

// Start failure reasons.
const (
	FailureProgramNotFound  FailureReason = "program_not_found"
	FailurePermissionDenied FailureReason = "permission_denied"
	FailureWorkDirNotFound  FailureReason = "work_dir_not_found"
	FailureOther            FailureReason = "other"
)

// Output channels.
const (
	ChannelStdout Channel = iota + 1
	ChannelStderr
)

// Reasons the server rejects an event or a chunk for good.
const (
	// RejectUnavailable means the terminal does not exist or belongs to
	// another Workspace; the server does not tell which.
	RejectUnavailable RejectReason = "terminal_unavailable"
	// RejectInvalid means the message can never be accepted as sent.
	RejectInvalid RejectReason = "invalid"
	// RejectConflict means the terminal has a result from another source.
	RejectConflict RejectReason = "result_conflict"
	// RejectOther is a reason this daemon does not know.
	RejectOther RejectReason = "other"
)

var (
	// ErrClosed reports that a connection is closed.
	ErrClosed = errors.New("upstream: connection closed")
	// ErrRevoked reports that the server refused or closed a connection
	// because the Workspace's credential was revoked. Dialing again cannot
	// succeed.
	ErrRevoked = errors.New("upstream: Workspace credential revoked")
	// ErrSuperseded reports that a newer daemon instance serves the Workspace.
	// This instance can never connect again.
	ErrSuperseded = errors.New("upstream: superseded by a newer daemon for the same Workspace")
	// ErrUnauthorized reports that the server does not know the credential.
	ErrUnauthorized = errors.New("upstream: credential not accepted")
	// ErrIncompatible reports that the server speaks another version of the
	// link protocol.
	ErrIncompatible = errors.New("upstream: incompatible link protocol version")
	// ErrRetry reports that the server did not take an event or a chunk for
	// a reason that may pass; the connection still works.
	ErrRetry = errors.New("upstream: server asks to send again later")
)

// RejectReason says why the server rejected a message.
type RejectReason string

// RejectedError reports that the server did not take an event or a chunk and
// never will; the connection still works.
type RejectedError struct {
	Reason RejectReason
}

// Identity names what a state directory belongs to, as confirmed by the
// server. Replacing the credential does not change it.
type Identity struct {
	// InstallationID identifies the server's database.
	InstallationID string
	TenantID       string
	WorkspaceID    string
}

// Dialer opens connections to the server.
type Dialer interface {
	// Identify returns the identity the credential stands for. It assigns
	// nothing. The error wraps ErrRevoked, ErrUnauthorized, or
	// ErrIncompatible when asking again cannot succeed.
	Identify(ctx context.Context) (Identity, error)
	// Dial opens a connection for the daemon instance instanceID. The server
	// assigns the start sequence of an instance the first time it sees the
	// instance and returns the same sequence on its later connections. The
	// error wraps ErrRevoked when the credential was revoked and ErrSuperseded
	// when another instance has replaced this one.
	Dial(ctx context.Context, instanceID string) (Conn, error)
}

// Conn is one connection to the server. Recv has a single caller; the other
// methods may be called concurrently.
type Conn interface {
	// StartSeq returns the start sequence the server assigned to this daemon
	// instance.
	StartSeq() int64
	// Identity returns the identity the server gave for this connection.
	Identity() Identity
	// SendHello sends the Hello. The daemon sends it before anything else on
	// the connection, and the server routes commands to the connection only
	// after it.
	SendHello(ctx context.Context, h Hello) error
	// Recv returns the next command, in the order the server sent them. It
	// returns an error once the connection is closed, which wraps ErrRevoked
	// when the server closed it because the credential was revoked, and
	// ErrSuperseded when another instance has replaced this one.
	Recv(ctx context.Context) (Command, error)
	// Reply answers the command named by r.CommandID.
	Reply(ctx context.Context, r Reply) error
	// PushEvent sends a final event and returns nil only once the server has
	// stored this event with this content. It returns a *RejectedError when
	// the server never will, and ErrRetry when it may later. On any other
	// error the connection failed and the event may or may not be stored.
	PushEvent(ctx context.Context, e Event) error
	// PushOutput offers a chunk of a terminal's output. The server appends it
	// only when c.Offset equals the length it already holds for the channel;
	// otherwise it does not accept the chunk and returns that length. A
	// *RejectedError or ErrRetry says that the chunk was not considered.
	PushOutput(ctx context.Context, c Chunk) (OutputAck, error)
	// Close closes the connection.
	Close() error
}

// Hello describes the daemon's terminals when it adopts a connection.
type Hello struct {
	StartSeq int64
	// Live lists the terminals whose process this daemon run created and
	// that have no result yet.
	Live []string
	// Pending lists the final events not yet acknowledged by the server.
	Pending []PendingEvent
	// Quarantined lists the final events kept locally that are not sent
	// again. Their terminals have a result the server does not hold.
	Quarantined []PendingEvent
	// Overflow names terminals with other undelivered events. Send these in
	// bounded reports after an incomplete Hello, without disclosing payloads.
	Overflow []string
	// Complete reports that nothing was left out of the lists. The server
	// takes a terminal of an earlier run that is missing from a complete Hello
	// for lost.
	Complete bool
}

// PendingEvent names a final event that the server has not acknowledged.
type PendingEvent struct {
	EventID    string
	TerminalID string
}

// CommandKind identifies a command.
type CommandKind int

// Command is a request from the server to the daemon.
type Command struct {
	// File uses the same link without a terminal identity.
	File *filesystem.Request
	// ID correlates the command with its reply.
	ID         string
	Kind       CommandKind
	TerminalID string
	// StartSeq is the start sequence the terminal is bound to for spawn,
	// kill, write and viewer commands.
	StartSeq int64
	// Spawn describes the command to run (spawn).
	Spawn SpawnSpec
	// Read selects the output to read (read output).
	Read ReadRequest
	// Write is the input to write (write stdin).
	Write WriteRequest
	// Size is the initial PTY size (spawn PTY only).
	Size PTYSize
	// Viewer is the latest state of a single viewer (update viewer).
	Viewer ViewerUpdate
	// AfterSeq is the last applied output or resize record (read viewer).
	AfterSeq uint64
}

// PTYSize preserves the full wire dimensions until the daemon validates them.
type PTYSize struct {
	Rows, Cols uint32
}

// ViewerUpdate orders a viewer's changes first by session and then by sequence.
type ViewerUpdate struct {
	ViewerID     string
	Session, Seq int64
	Detach       bool
	Size         PTYSize
}

// ViewerDelta carries either raw output or an effective terminal size.
type ViewerDelta struct {
	Seq    uint64
	Output []byte
	Size   PTYSize
}

// SpawnSpec describes the command line of a process.
type SpawnSpec struct {
	// Timeout applies to the released process, including while disconnected.
	Timeout time.Duration
	// Stdin requests a separately closable input pipe.
	Stdin bool
	// Args is the command line. Windows uses the daemon's PATH for lookup.
	Args []string
	// Env contains KEY=value overrides for the inherited environment.
	Env []string
	// Directories are the successive working directory bindings.
	Directories []string
	// Dir is the command-specific override relative to those bindings.
	Dir string
}

// ReadRequest selects output to read.
type ReadRequest struct {
	Channel Channel
	Offset  int64
	// Limit caps the number of bytes returned; zero uses the daemon default.
	Limit int
}

// WriteRequest is input for a terminal. The daemon applies an ID once per
// run.
type WriteRequest struct {
	ID   uuid.UUID
	Data []byte
}

// ReplyStatus is the outcome of a command.
type ReplyStatus int

// Reply answers a command.
type Reply struct {
	File      *filesystem.Result
	FileError error
	CommandID string
	Status    ReplyStatus
	// StartFailure says why the command did not start (ReplyStartFailed).
	StartFailure *StartFailure
	// Output carries the output read (ReplyOK to a read).
	Output *OutputData
	// ViewerDelta is absent when a viewer is caught up.
	ViewerDelta *ViewerDelta
	// Message describes the failure (ReplyError).
	Message string
}

// OutputData is output read from a terminal.
type OutputData struct {
	Data []byte
	// Sealed reports that the terminal has a result and its output no longer
	// grows.
	Sealed bool
}

// ResultKind classifies how a terminal ended.
type ResultKind string

// FailureReason classifies a start failure.
type FailureReason string

// Event is a final event: the result of one terminal.
type Event struct {
	// ID identifies the event; the daemon keeps it across resends.
	ID         string `json:"id"`
	TerminalID string `json:"terminal_id"`
	Result     Result `json:"result"`
}

// Result is how a terminal ended.
type Result struct {
	Kind ResultKind `json:"kind"`
	// ExitCode is the exit code (exit). A process terminated by signal n has
	// exit code 128+n.
	ExitCode int `json:"exit_code"`
	// Signal names the signal that terminated the process, such as
	// "SIGTERM" (exit); empty when the process exited.
	Signal string `json:"signal,omitzero"`
	// StartFailure says why the command did not start (start_failed).
	StartFailure *StartFailure `json:"start_failure,omitzero"`
	// Output gives the final output offsets (exit, kill, timeout, died).
	Output *OutputEnd `json:"output,omitzero"`
}

// StartFailure says why a command did not start.
type StartFailure struct {
	Reason  FailureReason `json:"reason"`
	Message string        `json:"message"`
}

// OutputEnd gives the final length of each output channel.
type OutputEnd struct {
	Stdout int64 `json:"stdout"`
	Stderr int64 `json:"stderr"`
	// Incomplete indicates lost output, including quota exhaustion or a
	// command that ran while the daemon was down.
	Incomplete bool `json:"incomplete"`
}

// Channel is an output channel.
type Channel int

// Chunk is a piece of a terminal's output at an offset.
type Chunk struct {
	TerminalID string
	Channel    Channel
	Offset     int64
	Data       []byte
}

// OutputAck answers PushOutput.
type OutputAck struct {
	// Accepted reports that the chunk was appended.
	Accepted bool
	// Length is the length the server holds for the channel after the call.
	Length int64
}

// Error implements error.
func (e *RejectedError) Error() string {
	return "upstream: rejected by the server: " + string(e.Reason)
}

// String names the channel.
func (c Channel) String() string {
	switch c {
	case ChannelStdout:
		return "stdout"
	case ChannelStderr:
		return "stderr"
	default:
		return "unknown"
	}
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
	case ReplySnapshotRequired:
		return "snapshot_required"
	case ReplyInvalidCursor:
		return "invalid_cursor"
	default:
		return "unknown"
	}
}
