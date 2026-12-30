package shared

import (
	"uuid"

	agentsessionpublic "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
)

// SpawnCommand is kept in memory only during a live call.
type SpawnCommand struct {
	Initiator      uuid.UUID
	InitiatorType  string
	Scope          domain.Caller
	AccessRevision int64
	// ToolProof holds the 32-byte restricted tool credential in memory only
	// during the sealed handoff and daemon spawn request.
	ToolProof    []byte `json:"-"`
	TimeoutNanos int64
	Script       string
	Interpreter  string
	TTY          bool
	Dir          string
	Directories  []string
	Env          map[string]string
}

// ForwardedSpawn is the in-process handoff to and from the authenticated link.
// Only the transport seals it for the selected holder.
type ForwardedSpawn struct {
	// ClientStart stays inside the sealed handoff, never in the daemon command.
	ClientStart *agentsessionpublic.ExecutionRequest
	ExpiresAt   int64
	TenantID    uuid.UUID
	ExecutionID domain.ExecutionID
	Command     SpawnCommand
}
