package process

import (
	"context"
	"errors"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

var (
	// ErrNotSent is positive evidence that the attempt did not reach a daemon.
	ErrNotSent = errors.New("workspace: spawn not sent")
	// ErrNotConnected reports that the Workspace has no daemon connection, or lost it before the daemon replied.
	ErrNotConnected = errors.New("workspace: daemon is not connected")
	// ErrBootChanged reports that the daemon run the command is bound to is no longer the connected one.
	ErrBootChanged = errors.New("workspace: daemon run changed before dispatch")
)

// Forwarder is used only when no local route exists at the start of a call.
type Forwarder interface {
	Resolve(context.Context, uuid.UUID, public.WorkspaceID) (shared.Route, error)
	// The bool is true once the selected holder may have claimed the attempt.
	ForwardSpawn(context.Context, shared.Route, public.WorkspaceID, shared.ForwardedSpawn) (bool, error)
}

// SpawnRequest is the daemon spawn command bound to one daemon boot.
type SpawnRequest struct {
	Epoch        uint64
	CredentialID domain.CredentialID
	TenantID     uuid.UUID
	WorkspaceID  public.WorkspaceID
	TerminalID   domain.TerminalID
	BootSequence uint64
	shared.SpawnCommand
	PTY domain.PTYSize
}

// KillRequest asks the daemon to terminate a terminal and never to start it. BootSequence is the boot the terminal is
// bound to, which may be an earlier one than that of the connected daemon.
type KillRequest struct {
	TenantID     uuid.UUID
	WorkspaceID  public.WorkspaceID
	TerminalID   domain.TerminalID
	BootSequence uint64
}

// WriteRequest is one attempt to write to a terminal's input.
type WriteRequest struct {
	CredentialID domain.CredentialID
	// Close requests EOF instead of sending bytes. It needs a confirmed reply.
	Close        bool
	TenantID     uuid.UUID
	WorkspaceID  public.WorkspaceID
	TerminalID   domain.TerminalID
	BootSequence uint64
	WriteID      uuid.UUID
	Data         []byte
}

// ReadOutputRequest addresses bytes in one channel by zero-based offset.
type ReadOutputRequest struct {
	TenantID     uuid.UUID
	WorkspaceID  public.WorkspaceID
	TerminalID   domain.TerminalID
	CredentialID domain.CredentialID
	Channel      domain.Channel
	Offset       int64
	Limit        int32
}

// Boot identifies the daemon run behind the current route and the credential
// its connection was authenticated with.
type Boot struct {
	Holder       uuid.UUID
	Epoch        uint64
	SupportsPTY  bool
	Sequence     uint64
	CredentialID domain.CredentialID
}

// Daemon resolves the current daemon boot, dispatches commands, and reads
// daemon-held output over the daemon link. Spawn returns nil on success and ErrStartFailed on explicit
// startup failure. The result arrives separately as a final event. Its errors never
// contain the command's arguments.
//
// WriteStdin returns an error only if this attempt did not apply the input: it was not sent, or the terminal is bound
// to another boot (ErrBootChanged). An attempt that was sent without a conclusive reply is domain.WriteUnknown.
type Daemon interface {
	CurrentBoot(context.Context, uuid.UUID, public.WorkspaceID) (Boot, error)
	Spawn(context.Context, SpawnRequest) error
	Kill(context.Context, KillRequest) error
	WriteStdin(context.Context, WriteRequest) (domain.WriteOutcome, error)
	ReadOutput(context.Context, ReadOutputRequest) (domain.OutputChunk, error)
}
