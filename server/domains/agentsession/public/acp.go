package public

import (
	"context"
	"uuid"

	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// ACPOpenRequest identifies the tenant-authorized workspace and external ACP subprocess to launch.
type ACPOpenRequest struct {
	// TenantID scopes workspace authorization and daemon routing.
	TenantID uuid.UUID
	// ActorID identifies the active tenant member authorizing workspace execution.
	ActorID uuid.UUID
	// SessionID optionally binds the ACP subprocess to an active agent session for managed memoh CLI access.
	SessionID SessionID
	// WorkspaceID selects the connected workspace daemon hosting the ACP agent.
	WorkspaceID workspace.WorkspaceID
	// Directory optionally selects a working directory relative to the workspace root.
	Directory string
	// Command is the executable path or name spawned directly without a shell.
	Command string
	// Args supplies the ordered command-line arguments passed to Command.
	Args []string
	// Env optionally passes additional KEY=value environment variables.
	Env []string
	// WorkerFence carries the active worker lease digest for split-deployment authorization.
	// Empty for in-process callers such as probes and MCP stdio launches.
	WorkerFence string
	// ExpectedProviderID identifies the committed ACP provider expected by a worker turn.
	// Empty for in-process callers such as probes and MCP stdio launches.
	ExpectedProviderID string
	// ExpectedTurnClock identifies the session turn_clock expected by a worker turn.
	// Zero for in-process callers such as probes and MCP stdio launches.
	ExpectedTurnClock int64
	// ExpectedRevertClock identifies the session revert_clock expected by a worker turn.
	// Zero for in-process callers such as probes and MCP stdio launches.
	ExpectedRevertClock int64
}

// ACPSession represents one live newline-delimited JSON-RPC stdio bridge to a remote ACP subprocess.
type ACPSession interface {
	// SendLine writes one JSON-RPC line (without trailing newline) to the ACP child stdin.
	SendLine(ctx context.Context, line string) error
	// RecvLine reads the next JSON-RPC line emitted by the ACP child stdout.
	// Returns io.EOF or a transport error when the child exits or the link closes.
	RecvLine(ctx context.Context) (string, error)
	// Close terminates the ACP child process and releases bridge resources.
	Close(ctx context.Context) error
}

// ACPBridge opens tenant-authorized ACP stdio bridges on connected workspace daemons.
type ACPBridge interface {
	// OpenACP verifies workspace membership and spawns the requested ACP agent subprocess.
	OpenACP(ctx context.Context, req ACPOpenRequest) (ACPSession, error)
}

// ACPEnvironmentSummary describes one tenant workspace eligible to host external ACP clients.
type ACPEnvironmentSummary struct {
	// WorkspaceID uniquely identifies the registered workspace.
	WorkspaceID workspace.WorkspaceID
	// Name is the human-readable workspace label.
	Name string
	// Online reports whether the workspace daemon is currently connected.
	Online bool
	// SupportsACP reports whether the connected daemon advertises ACP bridge capability.
	SupportsACP bool
}

// ACPEnvironmentDirectory lists workspaces visible to the authenticated caller for ACP client binding.
type ACPEnvironmentDirectory interface {
	// ListACPEnvironments returns registered workspaces visible to the authenticated caller.
	ListACPEnvironments(ctx context.Context) ([]ACPEnvironmentSummary, error)
}

// MemberACPEnvironmentDirectory lists workspaces visible to an explicit verified tenant member
// for managed execution contexts whose authctx holds a machine tool credential.
type MemberACPEnvironmentDirectory interface {
	// ListMemberACPEnvironments returns registered workspaces visible to memberID in tenantID.
	ListMemberACPEnvironments(ctx context.Context, tenantID, memberID uuid.UUID) ([]ACPEnvironmentSummary, error)
}
