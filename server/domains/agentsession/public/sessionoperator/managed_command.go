package sessionoperator

import "context"

// ManagedRequest describes one parsed execution tool command. The target
// selects a conversation, never the identity or authority of the caller.
type ManagedRequest struct {
	// CommandID, CompactCommand and RevertCommand select one historical decision.
	CommandID, CompactCommand, RevertCommand string
	// UntilExclusive bounds the prefix retained during a rewind.
	UntilExclusive int64
	// Path is the space-separated command path without the executable name.
	Path string
	// Schema requests session SQL discovery.
	Schema bool
	// Query holds inline SQL or the verified local file contents.
	Query string
	// Target is the optional conversation UUID, required for a new session.
	Target string
	// MessageID identifies the original write or the message to stop.
	MessageID string
	// Provider identifies the selected model provider.
	Provider string
	// Model selects a model on the provider.
	Model string
	// Message holds input text, a progress note or scheduled content.
	Message string
	// File carries a workspace-relative or absolute file path for session/agent submit --file/--media.
	File string
	// FileName holds the display filename resolved for FileData.
	FileName string
	// FileData carries raw file bytes read from the caller's workspace by the server.
	FileData []byte
	// Detail optionally selects image inspection detail ("high" or "original").
	Detail string
	// Description labels a schedule.
	Description string
	// ScheduleID selects a schedule to modify.
	ScheduleID string
	// At specifies an absolute schedule time.
	At string
	// Cron specifies a recurring schedule.
	Cron string
	// PageToken continues a list.
	PageToken string
	// CheckMessageID is set for a single receipt check.
	CheckMessageID string
	// Clock pins the expected turn when supplied.
	Clock *int64
	// From and To select a history interval.
	From, To *int64
	// FromPart and ToPart optionally specify inclusive zero-based part bounds within From and To.
	FromPart, ToPart *int32
	// DelaySeconds schedules a relative delay.
	DelaySeconds *int64
	// Resume explicitly requests or forbids continuation. Nil keeps the current execution intent.
	Resume *bool
	// Enabled selects a schedule's enabled state.
	Enabled *bool
	// Limit bounds a result page.
	Limit int32
	// First and Last select one end of a history interval.
	First, Last int32
	// Count requests a count rather than records.
	Count bool
	// Types filters history by commit kind.
	Types []string
	// ReasoningEffort and ServiceTier select model options.
	ReasoningEffort, ServiceTier *string
	// ThinkingBudget selects the model's thinking token budget.
	ThinkingBudget *int32
	// Protocol filters providers.
	Protocol string
	// Before is an exclusive commit and part position.
	Before string
	// Body selects visible text by commit index or revision-bound cursor.
	Body string
	// RevertClock pins the history revision when supplied.
	RevertClock *int64
	// CheckMessageIDs lists all requested receipt checks.
	CheckMessageIDs []string
	// Label sets a human-readable display name for ACP client creation.
	Label string
	// Env binds an ACP client to a workspace ID.
	Env string
	// Command sets the external ACP executable command.
	Command string
	// Args sets the external ACP executable arguments.
	Args []string
	// Cwd sets the optional working directory for an ACP probe.
	Cwd string
	// Probe requests an immediate ACP capability probe after adding an ACP client.
	Probe bool
	// Scope optionally selects ownership scope ("user" or "tenant") for ACP list/add.
	Scope string
	// TargetScope selects the destination ownership scope for transfer-scope.
	TargetScope string
	// Cached requests cached ACP usage without triggering a refresh.
	Cached bool
	// MaxAgeSeconds sets an optional freshness threshold for ACP usage queries.
	MaxAgeSeconds *int64
	// ACPConfigOverrides carries KEY=VALUE peer config overrides for ACP sessions.
	ACPConfigOverrides map[string]string
	// ReplaceACPConfigOverrides replaces existing session ACP config overrides instead of merging.
	ReplaceACPConfigOverrides bool
	// Timeout specifies the positive wait duration in whole seconds for event await.
	Timeout *int64
	// Events lists optional canonical dynamic event IDs for event await.
	Events []string
	// MCPServer identifies the target MCP server name or ID for managed MCP commands.
	MCPServer string
	// MCPTool identifies the target MCP tool name for managed dynamic tool inspection or invocation.
	MCPTool string
	// MCPScope optionally selects personal ("user") or shared team ("tenant") ownership scope.
	MCPScope string
	// MCPTargetScope specifies the destination ownership scope for `mcp transfer-scope`.
	MCPTargetScope string
	// MCPURL specifies the Streamable HTTP endpoint URL for `mcp add`.
	MCPURL string
	// MCPBearer specifies an optional static bearer token for Streamable HTTP `mcp add`.
	MCPBearer string
	// MCPHeaders carries optional KEY=VALUE custom HTTP headers for Streamable HTTP `mcp add`.
	MCPHeaders []string
	// MCPEnvVars carries optional KEY=VALUE environment variables for stdio `mcp add`.
	MCPEnvVars []string
	// MCPDisabled registers an MCP server initially disabled when true.
	MCPDisabled bool
	// CanWriteTenant is populated exclusively by ToolService from live member provider-write grants.
	CanWriteTenant bool
	// Parent selects direct children by conversation UUID or session ID.
	// Session list also accepts "self" for the authenticated origin.
	Parent string
	// Root selects independent root session creation on `agent spawn --root`.
	Root bool
	// Name sets the child subagent display name, the optional title of a root spawn, or a session rename.
	Name string
	// Role optionally records a short role label on `agent spawn`.
	Role string
	// ACPClient optionally selects a new session's provider and requires it to be an ACP client.
	ACPClient string
	// WorkspaceID optionally overrides the workspace binding on `agent spawn --workspace`.
	WorkspaceID string
	// WorkingDirectory optionally overrides the working directory on `agent spawn --workdir`.
	WorkingDirectory string
	// IncludeArchived optionally includes archived sessions in `agent list`.
	IncludeArchived bool
}

// ManagedCommands is the in-process command capability for verified agent executions.
type ManagedCommands interface {
	// ManagedCommand returns only terminal-safe JSON without a trailing newline.
	ManagedCommand(context.Context, ManagedAskCaller, ManagedRequest) ([]byte, error)
}

// ManagedMCPDirectory optionally enumerates mountable enabled MCP server names for `memoh tool list`.
type ManagedMCPDirectory interface {
	// ListManagedMCPNames returns sorted mountable enabled MCP server names visible to the verified caller.
	ListManagedMCPNames(context.Context, ManagedAskCaller) ([]string, error)
}
