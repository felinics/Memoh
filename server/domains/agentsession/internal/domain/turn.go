package domain

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

// DeltaHandler pairs a provisional model event with the history head at dispatch.
// A retry after committing a rejection can have a different head.
type DeltaHandler func(baseCommitIndex int64, event llm.StreamEvent) error

// LlmTurn holds the protocol operations granted for one owned turn.
// Successful calls return the durable commit group, not an upstream receipt.
type LlmTurn interface {
	// RequestLLM performs one inference step. Only provisional deltas reach onDelta.
	RequestLLM(ctx context.Context, onDelta DeltaHandler) (int64, error)
	// Compact replaces the replay window and commits Resume or Completed.Success.
	Compact(ctx context.Context, resume bool) (int64, error)
	// CompleteToolCall settles an exact persisted invocation and records its result.
	CompleteToolCall(ctx context.Context, expected PendingToolCall, result ToolResult) (int64, error)
	// ClearPending cancels all remaining invocations, including asynchronous waits.
	ClearPending(ctx context.Context) (int64, error)
}

// ProviderTurn supplies the turn owner's identity and transient context. The
// provider, model, protocol and resume policy come from committed history.
type ProviderTurn struct {
	// TenantID scopes both session history and provider resolution.
	TenantID uuid.UUID
	// SessionID identifies the active session.
	SessionID public.SessionID
	// Fence is the ownership proof returned by BeginTurn.
	Fence SessionFence
	// Tools are the functions available during this turn.
	Tools []llm.ToolDefinition
	// LoadPrefix assembles the complete instructions, AGENTS.md, skill and
	// workspace catalogs and cwd once on first use. Nothing is persisted.
	LoadPrefix func(context.Context, *WorkspaceCwd) (string, error)
	// ResolveMedia resolves storage keys in one tenant-scoped batch to data or public URLs.
	ResolveMedia func(context.Context, uuid.UUID, []string) (map[string]string, error)
}
