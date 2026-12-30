package domain

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	mcppub "github.com/felinics/memoh/v2/server/domains/agentsession/public/mcp"
)

var (
	// ErrDispatchYielded returns control to the turn loop before sending a request.
	ErrDispatchYielded = errors.New("agentcore: model dispatch yielded to pending controls")
	// ErrDispatchCheckFailed marks a transient coordination failure during pre-dispatch
	// verification so the runner hands off instead of recording a synthetic failure.
	ErrDispatchCheckFailed = errors.New("agentcore: pre-dispatch coordination check failed")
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
	// A nil resume keeps the execution intent of the state being compacted.
	Compact(ctx context.Context, resume *bool) (int64, error)
	// CompleteToolCall settles an exact persisted invocation and records its result.
	CompleteToolCall(ctx context.Context, expected PendingToolCall, result ToolResult) (int64, error)
	// ClearPending cancels all remaining invocations, including asynchronous waits.
	ClearPending(ctx context.Context) (int64, error)
}

// SubagentContext describes parent-child identity injected into a subagent's system prompt.
type SubagentContext struct {
	IsSubagent           bool
	ConversationID       string
	ParentConversationID string
	RootConversationID   string
	ChildName            string
}

// AgentContextPrefix is a request view, not a history payload. The workspace
// catalog consists of the single binding selected by this session.
type AgentContextPrefix struct {
	Cwd         WorkspaceCwd
	Workspace   public.WorkspaceCapabilities
	SessionName string
	MCPServers  []mcppub.ServerSummary
	Subagent    SubagentContext
}

// ProviderTurn supplies the turn owner's identity and transient context. The
// provider, model, protocol and resume policy come from committed history.
type ProviderTurn struct {
	// Restore429 authorizes checking prior backoff on the first retryable 429
	// before logging another backoff.
	Restore429 bool
	// TenantID scopes both session history and provider resolution.
	TenantID uuid.UUID
	// SessionID identifies the active session.
	SessionID public.SessionID
	// Fence is the ownership proof returned by BeginTurn.
	Fence SessionFence
	// WorkerFence carries the active worker lease digest for split-deployment ACP authorization.
	WorkerFence string
	// Tools are the functions independent of the workspace binding.
	Tools []llm.ToolDefinition
	// AwaitTool supplies the default event/timer await_event definition when workspace
	// execution wait support is not offered on the request.
	AwaitTool *llm.ToolDefinition
	// SystemPrompt is also used for summaries, which never need a workspace scan.
	SystemPrompt string
	// Now optionally supplies the clock used for prefix date/timezone rendering and Retry-After evaluation.
	Now func() time.Time
	// LoadPrefix projects the turn's cached documents onto a fresh binding probe.
	LoadPrefix func(context.Context, *WorkspaceCwd) (AgentContextPrefix, error)
	// WorkspaceTools selects definitions from the same observation as the prefix.
	WorkspaceTools func(public.WorkspaceCapabilities) []llm.ToolDefinition
	// ResolveMedia resolves storage keys in one tenant-scoped batch to data or public URLs.
	ResolveMedia func(context.Context, uuid.UUID, []string) (map[string]string, error)
	// AcceptNewDynamicWaits optionally reports whether newly issued dynamic await_event calls
	// should be admitted into PendingCallKindAwaitEvent at commit time. Nil defaults to true.
	AcceptNewDynamicWaits func() bool
	// ACPBridge optionally opens tenant-authorized external ACP subprocesses over a workspace daemon.
	ACPBridge public.ACPBridge
	// BeforeModelDispatch checks ownership, cancellation and pending controls
	// before each inference attempt, including retries and replay.
	BeforeModelDispatch func(context.Context) error
	// WaitForSteer optionally blocks until a new control arrives during a long-running
	// external provider step (such as ACP session/prompt) and returns ErrDispatchYielded.
	WaitForSteer func(context.Context) error
	// RetryDelay optionally overrides sleep during transient retry backoff (used by tests).
	RetryDelay func(context.Context, time.Duration) error
	// BeforeTerminalCommit optionally seals Redis coordination before committing a terminal
	// Completed.Success output. When it returns closeTurn=true, the commit transaction closes
	// turn_open atomically in the same PostgreSQL write.
	BeforeTerminalCommit func(context.Context) (closeTurn bool, err error)
	// OnTurnClosed reports that the terminal commit atomically closed turn_open in PostgreSQL.
	OnTurnClosed func()
	// EnableTurnCache enables per-turn in-memory snapshot and commit history reuse across
	// inference and tool steps owned by this lease. Every PostgreSQL write remains fenced.
	EnableTurnCache bool
	// InitialSession and InitialCommits optionally seed a newly opened turn's cache with the
	// commit_index=1 group created atomically by CreateSessionAndOpenTurn.
	InitialSession *Session
	InitialCommits []CommitRecord
}
