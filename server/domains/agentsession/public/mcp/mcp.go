package mcp

import (
	"context"
	"encoding/json/jsontext"
	"time"
	"uuid"
)

// Stable MCP management and runtime error codes.
const (
	// CodeInvalidInput indicates malformed or out-of-range MCP configuration or invocation input.
	CodeInvalidInput = "mcp.invalid_input"
	// CodeServerNotFound indicates no visible MCP server matched the requested target.
	CodeServerNotFound = "mcp.server_not_found"
	// CodeServerNameConflict indicates another server in the same ownership scope already uses the name.
	CodeServerNameConflict = "mcp.server_name_conflict"
	// CodeServerAmbiguous indicates both personal and team servers share the same name and an explicit scope is required.
	CodeServerAmbiguous = "mcp.server_ambiguous"
	// CodeServerDisabled indicates an operation targeted a disabled MCP server.
	CodeServerDisabled = "mcp.server_disabled"
	// CodeForbidden indicates the caller lacks permission to modify the target ownership scope.
	CodeForbidden = "mcp.forbidden"
	// CodeEncryptionUnavailable indicates the domain secret keyring is not configured.
	CodeEncryptionUnavailable = "mcp.encryption_unavailable"
	// CodeUpstreamFailed indicates an MCP transport handshake, discovery, or tool call failed.
	CodeUpstreamFailed = "mcp.upstream_failed"
	// CodeToolNotFound indicates the requested tool does not exist on the MCP server.
	CodeToolNotFound = "mcp.tool_not_found"
	// CodeStoreFailed indicates an unexpected persistence or cryptographic operation error.
	CodeStoreFailed = "mcp.store_failed"
)

const (
	// OwnerScopeUser restricts management and visibility to the owning tenant member.
	OwnerScopeUser OwnerScope = "user"
	// OwnerScopeTenant shares the MCP server with all members of the tenant.
	OwnerScopeTenant OwnerScope = "tenant"
)

const (
	// TransportStreamableHTTP connects to an external HTTP/SSE MCP endpoint.
	TransportStreamableHTTP Transport = "streamable_http"
	// TransportStdio launches a stdio MCP subprocess on a connected workspace daemon.
	TransportStdio Transport = "stdio"
)

const (
	// ServerStatusIdle indicates the server is enabled but has not been probed yet.
	ServerStatusIdle ServerStatus = "idle"
	// ServerStatusHealthy indicates the last handshake and tool discovery succeeded.
	ServerStatusHealthy ServerStatus = "healthy"
	// ServerStatusFailed indicates the last handshake or discovery attempt failed.
	ServerStatusFailed ServerStatus = "failed"
	// ServerStatusDisabled indicates the server is administratively disabled.
	ServerStatusDisabled ServerStatus = "disabled"
)

// OwnerScope distinguishes member-private and team-shared MCP servers.
type OwnerScope string

// Transport identifies how Memoh connects to an MCP server.
type Transport string

// ServerStatus reports the last observed connection health of an MCP server.
type ServerStatus string

// OAuthConfig holds non-secret OAuth client metadata for a Streamable HTTP MCP server.
type OAuthConfig struct {
	// Enabled reports whether OAuth client configuration is active on this server.
	Enabled bool `json:"enabled,omitzero"`
	// ClientID is the optional OAuth client identifier.
	ClientID string `json:"client_id,omitzero"`
	// HasClientSecret reports whether an encrypted OAuth client secret is stored.
	HasClientSecret bool `json:"has_client_secret,omitzero"`
	// RedirectURI is the callback URI registered for browser OAuth authorization.
	RedirectURI string `json:"redirect_uri,omitzero"`
	// AuthorizationEndpoint overrides OAuth authorization endpoint discovery when set.
	AuthorizationEndpoint string `json:"authorization_endpoint,omitzero"`
	// TokenEndpoint overrides OAuth token endpoint discovery when set.
	TokenEndpoint string `json:"token_endpoint,omitzero"`
	// Resource specifies the optional OAuth protected resource indicator.
	Resource string `json:"resource,omitzero"`
	// Scopes lists the requested OAuth scopes.
	Scopes []string `json:"scopes,omitzero"`
}

// OAuthInput carries editable OAuth client metadata including write-only ClientSecret.
type OAuthInput struct {
	// Enabled activates or deactivates OAuth metadata on this server.
	Enabled bool
	// ClientID is the optional OAuth client identifier.
	ClientID string
	// ClientSecret supplies a new write-only OAuth client secret when non-nil.
	ClientSecret *string
	// ClearClientSecret removes any stored OAuth client secret when true.
	ClearClientSecret bool
	// RedirectURI is the callback URI for OAuth authorization.
	RedirectURI string
	// AuthorizationEndpoint overrides OAuth authorization endpoint discovery.
	AuthorizationEndpoint string
	// TokenEndpoint overrides OAuth token endpoint discovery.
	TokenEndpoint string
	// Resource specifies the optional OAuth protected resource indicator.
	Resource string
	// Scopes lists the requested OAuth scopes.
	Scopes []string
}

// StreamableHTTPConfig describes a Streamable HTTP MCP server without exposing secret values.
type StreamableHTTPConfig struct {
	// URL is the target Streamable HTTP MCP endpoint.
	URL string `json:"url"`
	// HeaderNames lists sorted custom header names stored encrypted at rest.
	HeaderNames []string `json:"header_names,omitzero"`
	// HasBearerToken reports whether a static bearer token is stored encrypted at rest.
	HasBearerToken bool `json:"has_bearer_token,omitzero"`
	// OAuth carries optional non-secret OAuth client extension metadata.
	OAuth *OAuthConfig `json:"oauth,omitzero"`
}

// StreamableHTTPInput carries editable Streamable HTTP settings including write-only secrets.
type StreamableHTTPInput struct {
	// URL is the target Streamable HTTP MCP endpoint.
	URL string
	// BearerToken sets or replaces the static Authorization Bearer token when non-nil.
	BearerToken *string
	// ClearBearerToken removes any stored static bearer token when true.
	ClearBearerToken bool
	// Headers sets or replaces custom HTTP headers (stored encrypted at rest).
	Headers map[string]string
	// KeepHeaderNames preserves existing encrypted header values for the listed names on update.
	KeepHeaderNames []string
	// OAuth supplies optional OAuth client configuration.
	OAuth *OAuthInput
}

// StdioConfig describes a workspace-bound stdio MCP server without exposing secret env values.
type StdioConfig struct {
	// WorkspaceID identifies the target Memoh workspace (wks_...) hosting the stdio subprocess.
	WorkspaceID string `json:"workspace_id"`
	// Command is the executable name or path launched directly without shell evaluation.
	Command string `json:"command"`
	// Args lists the ordered arguments passed to Command.
	Args []string `json:"args,omitzero"`
	// WorkingDirectory optionally selects a working directory relative to the workspace root.
	WorkingDirectory string `json:"working_directory,omitzero"`
	// EnvNames lists sorted environment variable names stored encrypted at rest.
	EnvNames []string `json:"env_names,omitzero"`
}

// StdioInput carries editable workspace-bound stdio settings including write-only env secrets.
type StdioInput struct {
	// WorkspaceID identifies the target Memoh workspace (wks_...).
	WorkspaceID string
	// Command is the executable name or path launched directly without shell evaluation.
	Command string
	// Args lists the ordered arguments passed to Command.
	Args []string
	// WorkingDirectory optionally selects a working directory relative to the workspace root.
	WorkingDirectory string
	// Env sets or replaces environment variables injected into the subprocess (stored encrypted at rest).
	Env map[string]string
	// KeepEnvNames preserves existing encrypted env values for the listed names on update.
	KeepEnvNames []string
}

// Tool describes one MCP tool discovered via tools/list.
type Tool struct {
	// Name is the exact MCP tool identifier.
	Name string `json:"name"`
	// Description summarizes what the tool does.
	Description string `json:"description,omitzero"`
	// InputSchema holds the JSON Schema object describing valid tool arguments.
	InputSchema jsontext.Value `json:"input_schema,omitzero"`
	// OutputSchema optionally holds the JSON Schema object describing tool output.
	OutputSchema jsontext.Value `json:"output_schema,omitzero"`
}

// Server is a credential-free projection of a configured MCP server.
type Server struct {
	// ID is the stable TypeID (mcps_...) of the MCP server.
	ID ServerID
	// TenantID is the owning tenant UUID.
	TenantID uuid.UUID
	// OwnerScope indicates whether this server is user-owned or tenant-shared.
	OwnerScope OwnerScope
	// OwnerUserID is the owning member UUID when OwnerScope is OwnerScopeUser.
	OwnerUserID *uuid.UUID
	// ReadOnly reports whether the current caller lacks write authority over this server's scope.
	ReadOnly bool
	// Name is the CLI-addressable server name unique within its ownership scope.
	Name string
	// Description is a concise human/agent summary of the server.
	Description string
	// Transport identifies the server's communication transport.
	Transport Transport
	// StreamableHTTP holds safe HTTP endpoint metadata when Transport is TransportStreamableHTTP.
	StreamableHTTP *StreamableHTTPConfig
	// Stdio holds safe stdio launch metadata when Transport is TransportStdio.
	Stdio *StdioConfig
	// Enabled indicates whether the server may be connected and invoked.
	Enabled bool
	// Status reports the last observed health status.
	Status ServerStatus
	// LastError carries a concise redacted diagnostic when Status is ServerStatusFailed.
	LastError string
	// ServerInstructions holds optional instructions returned by the MCP server during initialize.
	ServerInstructions string
	// ToolCount is the number of cached tools discovered from this server.
	ToolCount int32
	// ToolsSyncedAt records when the cached tool catalog was last refreshed.
	ToolsSyncedAt *time.Time
	// CreatedAt records when the server configuration was created.
	CreatedAt time.Time
	// UpdatedAt records when the server configuration or runtime state was last updated.
	UpdatedAt time.Time
}

// ServerDetail pairs a Server projection with its cached discovered tools.
type ServerDetail struct {
	// Server is the credential-free server state.
	Server Server
	// Tools lists the cached tools discovered via tools/list.
	Tools []Tool
}

// ServerSummary is a compact ContextPrefix/discovery projection of one visible MCP server.
type ServerSummary struct {
	// Name is the server name used with `memoh tool <server>`.
	Name string `json:"name"`
	// Description is a single-line human summary when configured.
	Description string `json:"description,omitzero"`
	// OwnerScope is "user" or "tenant".
	OwnerScope OwnerScope `json:"owner_scope"`
	// Transport is "streamable_http" or "stdio".
	Transport Transport `json:"transport"`
	// Enabled reports whether the server is enabled.
	Enabled bool `json:"enabled"`
	// Status reports the last observed server health.
	Status ServerStatus `json:"status"`
	// ToolCount reports the cached number of published tools.
	ToolCount int32 `json:"tool_count"`
}

// Target identifies one MCP server either by stable ServerID or by Name (with optional OwnerScope).
type Target struct {
	// ServerID targets a server by its exact TypeID when non-zero.
	ServerID ServerID
	// Name targets a server by name when ServerID is zero.
	Name string
	// OwnerScope disambiguates Name when both personal and team servers share a name.
	OwnerScope OwnerScope
}

// Actor identifies the authenticated tenant member and write capability over tenant-shared servers.
type Actor struct {
	// TenantID is the active tenant UUID.
	TenantID uuid.UUID
	// UserID is the authenticated human member UUID (zero for non-user tenant keys).
	UserID uuid.UUID
	// CanWriteTenant reports whether the caller may create, modify, delete, or transfer tenant-scoped servers.
	CanWriteTenant bool
}

// ListParams filters visible MCP servers for one actor.
type ListParams struct {
	// Actor identifies the calling tenant member and scope permissions.
	Actor Actor
	// OwnerScope optionally restricts results to user or tenant servers.
	OwnerScope OwnerScope
	// Enabled optionally filters by enabled state.
	Enabled *bool
}

// CreateInput creates a new personal or team-scoped MCP server.
type CreateInput struct {
	// Actor identifies the calling tenant member and scope permissions.
	Actor Actor
	// Name is the unique CLI-safe server name within the chosen scope.
	Name string
	// Description is an optional concise summary shown in tool listings and ContextPrefix.
	Description string
	// OwnerScope selects personal ("user", default) or shared team ("tenant") ownership.
	OwnerScope OwnerScope
	// Enabled controls initial enabled state (defaults to true when nil).
	Enabled *bool
	// StreamableHTTP configures a Streamable HTTP server when non-nil.
	StreamableHTTP *StreamableHTTPInput
	// Stdio configures a workspace-bound stdio server when non-nil.
	Stdio *StdioInput
}

// UpdateInput modifies an existing MCP server.
type UpdateInput struct {
	// Actor identifies the calling tenant member and scope permissions.
	Actor Actor
	// Target selects the existing MCP server to modify.
	Target Target
	// Name optionally renames the server.
	Name *string
	// Description optionally updates the server description.
	Description *string
	// Enabled optionally updates the enabled state.
	Enabled *bool
	// StreamableHTTP optionally updates Streamable HTTP configuration.
	StreamableHTTP *StreamableHTTPInput
	// Stdio optionally updates workspace stdio configuration.
	Stdio *StdioInput
}

// CallToolInput invokes one MCP tool on an enabled server.
type CallToolInput struct {
	// Actor identifies the calling tenant member.
	Actor Actor
	// Target selects the enabled MCP server.
	Target Target
	// ToolName is the exact MCP tool name to invoke.
	ToolName string
	// ArgumentsJSON is the JSON object payload passed to MCP tools/call (defaults to "{}").
	ArgumentsJSON jsontext.Value
}

// CallToolResult captures the structured MCP tools/call response.
type CallToolResult struct {
	// ServerID is the invoked server's stable TypeID.
	ServerID ServerID `json:"server_id"`
	// ServerName is the invoked server's name.
	ServerName string `json:"server_name"`
	// ToolName is the invoked tool name.
	ToolName string `json:"tool_name"`
	// IsError mirrors the MCP CallToolResult isError flag.
	IsError bool `json:"is_error,omitzero"`
	// Content holds the raw JSON array returned in MCP CallToolResult.content.
	Content jsontext.Value `json:"content"`
	// StructuredContent optionally holds MCP CallToolResult.structuredContent.
	StructuredContent jsontext.Value `json:"structured_content,omitzero"`
}

// Service manages MCP server configurations, tool discovery, and tool execution.
type Service interface {
	// ListServers returns all MCP servers visible to params.Actor.
	ListServers(ctx context.Context, params ListParams) ([]Server, error)
	// GetServer returns one visible MCP server and its cached tools.
	GetServer(ctx context.Context, actor Actor, target Target) (ServerDetail, error)
	// CreateServer validates, encrypts credentials, persists, and attempts initial tool discovery for an enabled server.
	CreateServer(ctx context.Context, in CreateInput) (ServerDetail, error)
	// UpdateServer validates and persists configuration edits to an existing MCP server.
	UpdateServer(ctx context.Context, in UpdateInput) (Server, error)
	// DeleteServer removes an MCP server owned by the caller or team.
	DeleteServer(ctx context.Context, actor Actor, target Target) (Server, error)
	// SetEnabled enables or disables an MCP server.
	SetEnabled(ctx context.Context, actor Actor, target Target, enabled bool) (Server, error)
	// Reconnect performs a live handshake and refreshes the cached tool catalog for an enabled server.
	Reconnect(ctx context.Context, actor Actor, target Target) (ServerDetail, error)
	// TransferScope moves an MCP server between personal (user) and shared team (tenant) ownership.
	TransferScope(ctx context.Context, actor Actor, target Target, targetScope OwnerScope) (Server, error)
	// CallTool executes an MCP tool on demand against an enabled server.
	CallTool(ctx context.Context, in CallToolInput) (CallToolResult, error)
}

// Valid reports whether s is a supported MCP ownership scope.
func (s OwnerScope) Valid() bool {
	return s == OwnerScopeUser || s == OwnerScopeTenant
}

// Valid reports whether t is a supported MCP transport kind.
func (t Transport) Valid() bool {
	return t == TransportStreamableHTTP || t == TransportStdio
}
