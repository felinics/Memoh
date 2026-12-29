package llmprovider

import (
	"context"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

// Protocols supported by provider management.
const (
	// ProtocolResponses uses stateless OpenAI Responses with encrypted reasoning.
	ProtocolResponses Protocol = "responses"
	// ProtocolDeepSeekResponses uses stateless Responses with plaintext reasoning.
	ProtocolDeepSeekResponses Protocol = "deepseek_responses"
	// ProtocolChatCompletions uses an explicitly configured compatible endpoint.
	ProtocolChatCompletions Protocol = "chat_completions"
	// ProtocolMessages uses the Anthropic Messages API.
	ProtocolMessages Protocol = "messages"
	// ProtocolGeminiInteractions uses the Gemini Interactions API.
	ProtocolGeminiInteractions Protocol = "gemini_interactions"
	// ProtocolACP addresses an external agent through a bound device.
	ProtocolACP Protocol = "acp"
)

// DeepSeekBaseURL is the root of the DeepSeek Responses and models endpoints.
const DeepSeekBaseURL = "https://api.deepseek.com"

// Supported provider authentication policies.
const (
	// AuthModeAPIKey authenticates HTTP requests with an encrypted API key.
	AuthModeAPIKey AuthMode = "api_key"
	// AuthModeNone sends no HTTP authentication header (allowed for custom keyless endpoints and ACP).
	AuthModeNone AuthMode = "none"
	// AuthModeOAuth reserves delegated OAuth credential management (rejected until implemented).
	AuthModeOAuth AuthMode = "oauth"
)

// Supported provider execution transport boundaries.
const (
	// TransportHTTP executes inference over outbound HTTP/SSE wire adapters.
	TransportHTTP ProviderTransport = "http"
	// TransportDeviceACP executes inference through a device-bound external ACP session.
	TransportDeviceACP ProviderTransport = "device_acp"
)

// Supported provider ownership scopes.
const (
	// OwnerScopeTenant shares the provider across the tenant subject to tenant permissions.
	OwnerScopeTenant OwnerScope = "tenant"
	// OwnerScopeUser restricts visibility and mutations of the provider to one member.
	OwnerScopeUser OwnerScope = "user"
)

// Supported ACP probe health classifications.
const (
	ACPProbeHealthUnknown ACPProbeHealth = "unknown"
	ACPProbeHealthHealthy ACPProbeHealth = "healthy"
	ACPProbeHealthFailed  ACPProbeHealth = "failed"
	ACPProbeHealthOffline ACPProbeHealth = "offline"
)

// Supported ACP client usage snapshot statuses.
const (
	ACPUsageStatusIdle        ACPUsageStatus = "idle"
	ACPUsageStatusAvailable   ACPUsageStatus = "available"
	ACPUsageStatusUnavailable ACPUsageStatus = "unavailable"
	ACPUsageStatusFailed      ACPUsageStatus = "failed"
)

// SecretUpdateKind discriminates the three mutually exclusive API key update operations.
const (
	// SecretUpdateKeep preserves the currently stored API key untouched (zero value).
	SecretUpdateKeep SecretUpdateKind = iota
	// SecretUpdateReplace replaces the stored API key with a new non-empty credential.
	SecretUpdateReplace
	// SecretUpdateClear permanently clears the stored API key.
	SecretUpdateClear
)

// CompactionStrategyMode identifies the default history compaction strategy for an HTTP provider.
const (
	// CompactionStrategyAuto enables automatic local history compaction.
	CompactionStrategyAuto CompactionStrategyMode = "auto"
	// CompactionStrategyDisabled disables automatic history compaction while keeping manual compaction available.
	CompactionStrategyDisabled CompactionStrategyMode = "disabled"
)

// Protocol identifies the request and replay format independently of who hosts it.
type Protocol string

// AuthMode identifies the credential policy enforced for a provider.
type AuthMode string

// ProviderTransport identifies the execution boundary for a provider.
type ProviderTransport string

// OwnerScope identifies whether a provider is owned by the tenant or by a single member.
type OwnerScope string

// ACPProbeHealth reports the health status of the most recent ACP probe.
type ACPProbeHealth string

// ACPUsageStatus classifies the current state of an ACP client usage snapshot.
type ACPUsageStatus string

// ProviderCapabilities describes execution capabilities derived from ProtocolConfig.
type ProviderCapabilities struct {
	// Transport identifies whether the provider executes over HTTP or a bound ACP device.
	Transport ProviderTransport
	// SupportsContinuation reports whether the provider supports reusable upstream continuation tokens.
	SupportsContinuation bool
	// SupportsStore reports whether explicit server-side response storage control (Store) is supported.
	SupportsStore bool
	// SupportsEncryptedReasoning allows requesting and replaying encrypted reasoning blocks.
	SupportsEncryptedReasoning bool
	// SupportsDeveloperRole allows sending developer messages without a role conversion.
	SupportsDeveloperRole bool
}

// SecretUpdateKind classifies a SecretUpdate operation.
type SecretUpdateKind uint8

// CompactionStrategyMode classifies a provider's default compaction policy.
type CompactionStrategyMode string

// CompactionStrategy configures provider-level default history compaction behavior.
type CompactionStrategy struct {
	// Mode controls automatic compaction. Manual requests remain available in both modes.
	Mode CompactionStrategyMode `json:"mode"`
	// SummaryModel preserves legacy configuration. Local compaction ignores it.
	SummaryModel string `json:"summary_model,omitzero"`
}

// ProtocolConfig selects the provider protocol and holds its non-secret settings.
type ProtocolConfig interface {
	// Protocol identifies the format selected by this configuration.
	Protocol() Protocol
	sealedProtocolConfig()
}

// ResponsesConfig configures OpenAI Responses. Session state stays local.
type ResponsesConfig struct {
	// BaseURL optionally overrides the official OpenAI API base URL.
	BaseURL string `json:"base_url,omitzero"`
	// DefaultModel specifies the default model identifier used when a request omits Model.
	DefaultModel string `json:"default_model,omitzero"`
	// Organization optionally sets the OpenAI-Organization request header.
	Organization string `json:"organization,omitzero"`
	// CompactionStrategy optionally declares the default history compaction policy for this provider.
	CompactionStrategy *CompactionStrategy `json:"compaction_strategy,omitzero"`
}

// DeepSeekResponsesConfig selects DeepSeek's Responses dialect, including on a gateway.
type DeepSeekResponsesConfig struct {
	// BaseURL optionally overrides DeepSeekBaseURL.
	BaseURL string `json:"base_url,omitzero"`
	// DefaultModel is used when a request omits Model.
	DefaultModel string `json:"default_model,omitzero"`
	// CompactionStrategy controls automatic local history compaction.
	CompactionStrategy *CompactionStrategy `json:"compaction_strategy,omitzero"`
}

// ChatCompletionsConfig configures a custom Chat Completions endpoint.
type ChatCompletionsConfig struct {
	// BaseURL is required; there is no implicit upstream.
	BaseURL string `json:"base_url,omitzero"`
	// DefaultModel is used when a request omits Model.
	DefaultModel string `json:"default_model,omitzero"`
	// Organization sets the optional OpenAI-Organization header.
	Organization string `json:"organization,omitzero"`
	// SystemForDeveloper translates developer messages for endpoints without a developer role.
	SystemForDeveloper bool `json:"system_for_developer,omitzero"`
	// CompactionStrategy controls automatic local history compaction.
	CompactionStrategy *CompactionStrategy `json:"compaction_strategy,omitzero"`
}

// MessagesConfig configures an Anthropic Messages endpoint.
type MessagesConfig struct {
	// BaseURL optionally overrides the official Anthropic API base URL.
	BaseURL string `json:"base_url,omitzero"`
	// DefaultModel specifies the default model identifier used when a request omits Model.
	DefaultModel string `json:"default_model,omitzero"`
	// APIVersion optionally overrides the `anthropic-version` header (defaults to 2023-06-01).
	APIVersion string `json:"api_version,omitzero"`
	// BetaHeaders optionally supplies `anthropic-beta` feature header tokens.
	BetaHeaders []string `json:"beta_headers,omitzero"`
	// CompactionStrategy optionally declares the default history compaction policy for this provider.
	CompactionStrategy *CompactionStrategy `json:"compaction_strategy,omitzero"`
}

// GeminiInteractionsConfig configures a Gemini Interactions endpoint.
type GeminiInteractionsConfig struct {
	// BaseURL optionally overrides the official Gemini API base URL.
	BaseURL string `json:"base_url,omitzero"`
	// DefaultModel specifies the default model identifier used when a request omits Model.
	DefaultModel string `json:"default_model,omitzero"`
	// Store optionally sets the default server-side interaction storage flag for Interactions API calls.
	Store *bool `json:"store,omitzero"`
	// CompactionStrategy optionally declares the default history compaction policy for this provider.
	CompactionStrategy *CompactionStrategy `json:"compaction_strategy,omitzero"`
}

// ACPConfigChoice describes one selectable option value cached from a remote ACP peer probe.
type ACPConfigChoice struct {
	// Value is the machine-readable option value transmitted back to the ACP peer.
	Value string `json:"value"`
	// Name is the human-readable choice label.
	Name string `json:"name,omitzero"`
	// Description optionally explains the choice behavior.
	Description string `json:"description,omitzero"`
}

// ACPConfigOption describes one cached peer configuration option discovered by probing an ACP agent.
type ACPConfigOption struct {
	// ID uniquely identifies the configuration option on the ACP peer.
	ID string `json:"id"`
	// Name is the human-readable option name.
	Name string `json:"name,omitzero"`
	// Category optionally groups options (for example "model" or "reasoning").
	Category string `json:"category,omitzero"`
	// Type records the option input type reported by the ACP peer (for example "select").
	Type string `json:"type,omitzero"`
	// CurrentValue records the peer's default or currently selected value at probe time.
	CurrentValue string `json:"current_value,omitzero"`
	// Choices lists the available selectable values reported by the ACP peer.
	Choices []ACPConfigChoice `json:"choices,omitzero"`
}

// ACPProbedCapabilities records ACP handshake capabilities discovered during probing.
type ACPProbedCapabilities struct {
	// ProtocolVersion is the ACP protocol version negotiated during initialize.
	ProtocolVersion int32 `json:"protocol_version,omitzero"`
	// SupportsLoadSession reports whether the peer supports session/load.
	SupportsLoadSession bool `json:"supports_load_session,omitzero"`
	// SupportsResumeSession reports whether the peer supports session/resume.
	SupportsResumeSession bool `json:"supports_resume_session,omitzero"`
	// SupportsSystemPromptAppend reports whether the peer accepts append-mode system prompts.
	SupportsSystemPromptAppend bool `json:"supports_system_prompt_append,omitzero"`
	// SupportsCompact reports whether the peer advertises manual /compact support.
	SupportsCompact bool `json:"supports_compact,omitzero"`
	// AvailableCommands lists slash commands advertised by the peer during probing.
	AvailableCommands []string `json:"available_commands,omitzero"`
}

// ACPProbeStatus records the outcome and latency of the most recent ACP probe attempt.
type ACPProbeStatus struct {
	// Status classifies the most recent probe outcome.
	Status ACPProbeHealth `json:"status,omitzero"`
	// ProbedAt records the UTC timestamp of the last probe attempt.
	ProbedAt *time.Time `json:"probed_at,omitzero"`
	// LatencyMS records the elapsed duration of the probe in milliseconds.
	LatencyMS int64 `json:"latency_ms,omitzero"`
	// Message holds a sanitized diagnostic summary when the probe failed.
	Message string `json:"message,omitzero"`
	// WorkingDirectory records the workspace-relative directory used during the probe.
	WorkingDirectory string `json:"working_directory,omitzero"`
}

// ACPConfig holds non-secret configuration for a device-bound external ACP agent provider.
type ACPConfig struct {
	// EnvironmentID identifies the opaque device environment hosting the ACP agent (immutable after creation).
	EnvironmentID string `json:"environment_id"`
	// Command identifies the executable to spawn (never interpreted as a shell expression).
	Command string `json:"command"`
	// Args supplies the ordered argument vector passed to Command.
	Args []string `json:"args,omitzero"`
	// DefaultConfigOverrides supplies non-secret default peer configuration overrides.
	DefaultConfigOverrides map[string]string `json:"default_config_overrides,omitzero"`
	// CachedConfigOptions optionally stores peer configuration options discovered for this launch identity
	// (EnvironmentID, trimmed Command, and ordered Args). Changing Command or Args on update clears it.
	CachedConfigOptions []ACPConfigOption `json:"cached_config_options,omitzero"`
	// ProbedCapabilities stores ACP handshake capabilities discovered during the last successful probe.
	ProbedCapabilities *ACPProbedCapabilities `json:"probed_capabilities,omitzero"`
	// LastProbe stores the outcome and diagnostic summary of the most recent probe attempt.
	LastProbe *ACPProbeStatus `json:"last_probe,omitzero"`
	// EnvironmentName is a runtime-enriched workspace display name (never persisted in config_json).
	EnvironmentName string `json:"-"`
	// EnvironmentOnline is a runtime-enriched workspace online status (never persisted in config_json).
	EnvironmentOnline *bool `json:"-"`
}

// ACPEnvironment describes one tenant workspace eligible to host ACP clients.
type ACPEnvironment struct {
	// WorkspaceID is the canonical workspace identifier (wks_...).
	WorkspaceID string
	// Name is the human-readable workspace name.
	Name string
	// Online reports whether the workspace daemon is currently connected.
	Online bool
	// SupportsACP reports whether the workspace daemon advertises ACP support.
	SupportsACP bool
}

// ACPQuotaBucket reports remaining quota for one model or window reported by an ACP client.
type ACPQuotaBucket struct {
	// ID uniquely identifies this quota bucket.
	ID string `json:"id"`
	// Name is the human-readable quota bucket label.
	Name string `json:"name"`
	// Window optionally describes the rolling quota window.
	Window string `json:"window,omitzero"`
	// RemainingFraction optionally reports remaining quota as a fraction in [0, 1].
	RemainingFraction *float64 `json:"remaining_fraction,omitzero"`
	// RemainingAmount optionally reports remaining discrete quota units.
	RemainingAmount *int64 `json:"remaining_amount,omitzero"`
	// ResetsAt optionally reports when this quota bucket next resets.
	ResetsAt *time.Time `json:"resets_at,omitzero"`
}

// ACPQuotaGroup groups related quota buckets for display.
type ACPQuotaGroup struct {
	// Name is the human-readable quota group label.
	Name string `json:"name"`
	// Description optionally explains the quota group.
	Description string `json:"description,omitzero"`
	// Buckets lists the individual quota buckets within this group.
	Buckets []ACPQuotaBucket `json:"buckets,omitzero"`
}

// ACPClientUsage reports aggregated session usage and cached quota metadata for an ACP provider.
type ACPClientUsage struct {
	// ProviderID identifies the ACP provider.
	ProviderID ProviderID
	// Status classifies the current usage snapshot state.
	Status ACPUsageStatus
	// FromCache reports whether this result was served from cache.
	FromCache bool
	// FetchedAt records when the usage snapshot was computed.
	FetchedAt *time.Time
	// UnavailableReason optionally identifies why usage could not be fetched.
	UnavailableReason string
	// Message optionally holds a sanitized status or diagnostic message.
	Message string
	// Description optionally describes the returned usage view.
	Description string
	// RequestCount is the total number of recorded ACP turns for this provider.
	RequestCount int64
	// InputTokens is the cumulative input token count across recorded turns.
	InputTokens int64
	// OutputTokens is the cumulative output token count across recorded turns.
	OutputTokens int64
	// CachedTokens is the cumulative cached input token count across recorded turns.
	CachedTokens int64
	// CacheCreationTokens is the cumulative cache-creation token count across recorded turns.
	CacheCreationTokens int64
	// ReasoningTokens is the cumulative reasoning token count across recorded turns.
	ReasoningTokens int64
	// TotalTokens is the cumulative total token count across recorded turns.
	TotalTokens int64
	// LastUsedAt records the most recent UTC timestamp a turn logged usage for this provider.
	LastUsedAt *time.Time
	// QuotaGroups holds optional peer-reported quota buckets grouped for display.
	QuotaGroups []ACPQuotaGroup
}

// ModelEffort describes the reasoning choices advertised for one exact model.
type ModelEffort struct {
	// SupportedLevels preserves the order in the upstream catalog.
	SupportedLevels []ReasoningEffort `json:"supported_levels"`
	// DefaultLevel is empty when the model has no usable default.
	DefaultLevel ReasoningEffort `json:"default_level,omitzero"`
}

// ModelSettings augments a provider's HTTP catalog independently of discovery.
type ModelSettings struct {
	// ExtraModelIDs adds exact IDs not already listed upstream.
	ExtraModelIDs []string `json:"extra_model_ids,omitzero"`
	// ModelOverrides applies matching rules in order, last value per field wins.
	ModelOverrides []ModelOverrideRule `json:"model_overrides,omitzero"`
}

// ModelOverrideRule changes metadata but does not admit new models.
type ModelOverrideRule struct {
	// Pattern matches a full case-sensitive ID with '*' as the only wildcard.
	Pattern string `json:"pattern"`
	// ContextWindow replaces the context limit in tokens.
	ContextWindow *int64 `json:"context_window,omitzero"`
	// MaxOutputTokens replaces the response token limit.
	MaxOutputTokens *int64 `json:"max_output_tokens,omitzero"`
	// Effort replaces the supplied reasoning levels or default.
	Effort *ModelEffort `json:"effort,omitzero"`
	// ServiceTiers replaces explicit Responses routing options when nonempty.
	ServiceTiers []ServiceTier `json:"service_tiers,omitzero"`
}

// ModelSpec describes one addressable model in a provider's catalog along with optional declared metadata.
type ModelSpec struct {
	// ID uniquely identifies the model within its owning provider.
	ID string `json:"id"`
	// DisplayName optionally provides a human-readable model label.
	DisplayName string `json:"display_name,omitzero"`
	// ContextWindow optionally declares the model's maximum context length in tokens.
	ContextWindow *int64 `json:"context_window,omitzero"`
	// MaxOutputTokens optionally declares the model's maximum output length in tokens.
	MaxOutputTokens *int64 `json:"max_output_tokens,omitzero"`
	// SupportsTools optionally declares whether the model supports function tool calling.
	SupportsTools *bool `json:"supports_tools,omitzero"`
	// SupportsReasoning optionally declares whether the model supports native reasoning/thinking output.
	SupportsReasoning *bool `json:"supports_reasoning,omitzero"`
	// SupportsVision optionally declares whether the model accepts visual inputs.
	SupportsVision *bool `json:"supports_vision,omitzero"`
	// Effort is absent when the catalog does not describe reasoning levels.
	Effort *ModelEffort `json:"effort,omitzero"`
	// ServiceTiers lists non-default routing options for this exact model.
	ServiceTiers []ServiceTier `json:"service_tiers,omitzero"`
}

// ModelCatalog contains selection facts for one connection. It grants no execution rights.
type ModelCatalog interface {
	sealedModelCatalog()
}

// HTTPModelCatalog keeps the configured default separate from known candidates.
type HTTPModelCatalog struct {
	// ModelSettings contains the rules already applied to Models.
	ModelSettings *ModelSettings
	// DefaultModel is the configured model ID used when a request omits the model.
	DefaultModel string
	// Models is nil when custom IDs are allowed. A non-nil list is authoritative.
	Models []ModelSpec
}

// ACPModelCatalog preserves the peer's observed value separately from the configured override.
type ACPModelCatalog struct {
	// DefaultModel is the configured model override, not the peer's current selection.
	DefaultModel string
	// ModelOption is nil if the peer has not advertised a model option.
	ModelOption *ACPConfigOption
}

// SecretUpdate models the three mutually exclusive API key update transitions on UpdateProvider:
// keep existing (zero value), replace with a non-empty secret, or clear the stored secret.
type SecretUpdate struct {
	kind   SecretUpdateKind
	secret crypto.Bearer
}

// Provider is the safe read projection of a tenant-scoped LLM provider configuration.
// It omits both plaintext and encrypted API keys.
type Provider struct {
	// ModelSettings contains the rules already applied to Models.
	ModelSettings *ModelSettings
	// ID uniquely identifies the provider within its tenant.
	ID ProviderID
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// OwnerScope identifies whether the provider belongs to the tenant or to one member.
	OwnerScope OwnerScope
	// OwnerUserID holds the owning member UUID when OwnerScope is OwnerScopeUser.
	OwnerUserID uuid.UUID
	// ReadOnly reports whether the current caller can view/use this provider but not modify it.
	ReadOnly bool
	// DisplayName is the human-readable label for the provider.
	DisplayName string
	// Config determines the protocol and its options.
	Config ProtocolConfig
	// Models holds the ordered model catalog for HTTP providers.
	Models []ModelSpec
	// AuthMode identifies the credential policy enforced for this provider.
	AuthMode AuthMode
	// HasSecret reports whether an encrypted API key is currently stored for this provider.
	HasSecret bool
	// SecretHint is a non-reversible redacted suffix hint (e.g. "...abcd") or empty when HasSecret is false.
	SecretHint string
	// Enabled reports whether the provider may serve live inference requests.
	Enabled bool
	// CreatedAt records when the provider was created in UTC.
	CreatedAt time.Time
	// UpdatedAt records when the provider was last modified in UTC.
	UpdatedAt time.Time
}

// CreateProviderInput supplies validated parameters to create a tenant-scoped LLM provider.
type CreateProviderInput struct {
	// ModelSettings optionally supplements HTTP catalog discovery.
	ModelSettings *ModelSettings
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// OwnerScope optionally selects ownership ("tenant" or "user"). Defaults to "tenant".
	OwnerScope OwnerScope
	// OwnerUserID optionally identifies the owning human member when invoked via a machine credential.
	OwnerUserID uuid.UUID
	// DisplayName is the human-readable provider label.
	DisplayName string
	// Config selects the protocol and its options.
	Config ProtocolConfig
	// Models optionally declares the provider's model catalog (must be empty for ACP).
	Models []ModelSpec
	// AuthMode optionally selects the authentication policy (defaults to AuthModeAPIKey for HTTP, AuthModeNone for ACP).
	AuthMode AuthMode
	// Secret optionally supplies the initial API key to encrypt at rest (only valid with AuthModeAPIKey).
	Secret crypto.Bearer
	// Enabled optionally overrides the default enabled state (defaults to true when nil).
	Enabled *bool
}

// UpdateProviderInput supplies partial mutations to an existing tenant-scoped LLM provider.
type UpdateProviderInput struct {
	// ModelSettings replaces both lists when present. An empty value clears them.
	ModelSettings *ModelSettings
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// ProviderID identifies the provider to update.
	ProviderID ProviderID
	// DisplayName optionally updates the provider display name when non-nil.
	DisplayName *string
	// Config replaces options when non-nil without changing the provider's protocol.
	// For ACP, EnvironmentID is immutable, changing normalized Command or ordered Args clears
	// CachedConfigOptions, and keeping the launch identity unchanged replaces the config as a whole.
	Config ProtocolConfig
	// Models replaces the catalog when supplied. An empty list admits no models.
	Models *[]ModelSpec
	// AuthMode optionally updates the authentication policy when non-nil.
	AuthMode *AuthMode
	// SecretUpdate specifies whether to keep, replace, or clear the stored API key.
	SecretUpdate SecretUpdate
	// Enabled optionally updates the enabled flag when non-nil.
	Enabled *bool
}

// ListProvidersParams filters and paginates tenant-scoped LLM providers.
type ListProvidersParams struct {
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// Protocol optionally restricts the list to providers using one protocol.
	Protocol Protocol
	// OwnerScope optionally restricts the list to tenant-scoped or user-scoped providers.
	OwnerScope OwnerScope
	// Enabled optionally filters providers by enabled state.
	Enabled *bool
	// PageSize requests the maximum number of providers returned per page.
	PageSize int32
	// PageToken is an opaque AEAD keyset pagination cursor.
	PageToken string
}

// ProviderPage holds one keyset-paginated page of safe Provider read views.
type ProviderPage struct {
	// Items holds the ordered providers in this page.
	Items []Provider
	// NextPageToken advances forward to older providers when non-empty.
	NextPageToken string
	// PrevPageToken navigates backward to newer providers when non-empty.
	PrevPageToken string
}

// RefreshModelCatalogInput scopes one discovery request to a stored connection.
type RefreshModelCatalogInput struct {
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// ProviderID identifies the saved HTTP provider.
	ProviderID ProviderID
	// ModelsDevSource fills missing limits in the saved catalog instead of fetching a new one.
	ModelsDevSource string
}

// RefreshModelCatalogResult reports the committed catalog, not an intermediate fetch.
type RefreshModelCatalogResult struct {
	// Provider is the updated management view without credentials.
	Provider Provider
	// FilledContextWindows counts missing limits supplied by the selected source.
	FilledContextWindows int32
}

// ProbeProviderInput configures a live connectivity and credential probe for a provider.
type ProbeProviderInput struct {
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// ProviderID identifies the provider to probe.
	ProviderID ProviderID
	// Model optionally overrides the provider's configured DefaultModel for this probe.
	Model string
}

// ProbeResult reports the outcome and latency of a live provider connectivity probe.
type ProbeResult struct {
	// OK reports whether the upstream provider accepted the credential and responded cleanly.
	OK bool
	// Model is the resolved model identifier used for the probe.
	Model string
	// TTFT is the observed time to first response event or header from upstream.
	TTFT time.Duration
	// Elapsed is the total probe duration.
	Elapsed time.Duration
	// Message provides a short sanitized status or failure description.
	Message string
}

// ProbeACPProviderInput probes a saved ACP provider on its bound workspace to discover options.
type ProbeACPProviderInput struct {
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// ActorID identifies the caller whose workspace membership is verified.
	ActorID uuid.UUID
	// ProviderID identifies the saved ACP provider to probe.
	ProviderID ProviderID
	// WorkingDirectory optionally overrides the relative working directory (defaults to ".").
	WorkingDirectory string
}

// TransferProviderScopeInput migrates a provider between personal user scope and team tenant scope.
type TransferProviderScopeInput struct {
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// ActorID identifies the member initiating the scope transfer.
	ActorID uuid.UUID
	// ProviderID identifies the provider to transfer.
	ProviderID ProviderID
	// TargetScope selects the destination ownership scope ("tenant" or "user").
	TargetScope OwnerScope
}

// TransferProviderScopeResult returns the updated provider and whether its scope changed.
type TransferProviderScopeResult struct {
	// Provider is the safe read projection after the transfer operation.
	Provider Provider
	// Changed reports whether ownership actually changed.
	Changed bool
}

// GetACPClientUsageInput queries cached or refreshed usage statistics for an ACP provider.
type GetACPClientUsageInput struct {
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// ProviderID identifies the ACP provider to inspect.
	ProviderID ProviderID
	// Cached requests only the currently cached snapshot without refreshing.
	Cached bool
	// MaxAgeSeconds optionally reuses a cached snapshot younger than this many seconds.
	MaxAgeSeconds *int64
}

// Service exposes tenant-scoped LLM provider management operations.
type Service interface {
	// CreateProvider creates and persists a new tenant-scoped LLM provider.
	CreateProvider(ctx context.Context, in CreateProviderInput) (Provider, error)
	// GetProvider fetches one safe Provider view by tenant and provider ID.
	GetProvider(ctx context.Context, tenantID uuid.UUID, providerID ProviderID) (Provider, error)
	// ListModels reads saved model choices without opening a turn or contacting the provider.
	ListModels(ctx context.Context, tenantID uuid.UUID, providerID ProviderID) (ModelCatalog, error)
	// RefreshModelCatalog discovers models or fills missing limits in the saved catalog.
	RefreshModelCatalog(ctx context.Context, in RefreshModelCatalogInput) (RefreshModelCatalogResult, error)
	// ListProviders returns a keyset-paginated page of safe Provider views.
	ListProviders(ctx context.Context, params ListProvidersParams) (ProviderPage, error)
	// UpdateProvider saves changes and returns the updated provider. The boolean
	// reports whether the caller should refresh the saved HTTP model catalog.
	UpdateProvider(ctx context.Context, in UpdateProviderInput) (Provider, bool, error)
	// DeleteProvider permanently removes a tenant-scoped LLM provider.
	DeleteProvider(ctx context.Context, tenantID uuid.UUID, providerID ProviderID) error
	// ProbeProvider executes a minimal live request to validate provider credentials and latency.
	ProbeProvider(ctx context.Context, in ProbeProviderInput) (ProbeResult, error)
	// ProbeACPProvider probes a saved ACP provider through its workspace daemon and caches config options.
	ProbeACPProvider(ctx context.Context, in ProbeACPProviderInput) (Provider, error)
	// ListACPEnvironments lists workspaces visible to the caller that can host ACP clients.
	ListACPEnvironments(ctx context.Context, tenantID uuid.UUID) ([]ACPEnvironment, error)
	// TransferProviderScope migrates a provider between user and tenant ownership.
	TransferProviderScope(ctx context.Context, in TransferProviderScopeInput) (TransferProviderScopeResult, error)
	// GetACPClientUsage returns cached or refreshed usage statistics for an ACP provider.
	GetACPClientUsage(ctx context.Context, in GetACPClientUsageInput) (ACPClientUsage, error)
}

// KeepSecret returns a SecretUpdate that preserves the existing stored API key.
func KeepSecret() SecretUpdate { return SecretUpdate{kind: SecretUpdateKeep} }

// ReplaceSecret returns a SecretUpdate replacing the stored API key when secret is non-empty,
// or KeepSecret when secret is empty or whitespace-only.
func ReplaceSecret(secret crypto.Bearer) SecretUpdate {
	if strings.TrimSpace(secret.Reveal()) == "" {
		return KeepSecret()
	}
	return SecretUpdate{kind: SecretUpdateReplace, secret: secret}
}

// ClearSecret returns a SecretUpdate that permanently clears the stored API key.
func ClearSecret() SecretUpdate { return SecretUpdate{kind: SecretUpdateClear} }

// Kind reports the discriminated SecretUpdate operation.
func (u SecretUpdate) Kind() SecretUpdateKind { return u.kind }

// Secret returns the replacement bearer credential when Kind is SecretUpdateReplace.
func (u SecretUpdate) Secret() crypto.Bearer { return u.secret }

// Protocol returns the configured protocol, or "" for a missing configuration.
func (p Provider) Protocol() Protocol {
	val, ok := CanonicalProtocolConfig(p.Config)
	if !ok {
		return ""
	}
	return val.Protocol()
}

// Capabilities returns the protocol execution capabilities derived from p.Config.
func (p Provider) Capabilities() ProviderCapabilities {
	return CapabilitiesFor(p.Config)
}

func (HTTPModelCatalog) sealedModelCatalog() {}
func (ACPModelCatalog) sealedModelCatalog()  {}

// DeepSeekResponses selects the DeepSeek Responses protocol for model.
func DeepSeekResponses(model string) DeepSeekResponsesConfig {
	return DeepSeekResponsesConfig{DefaultModel: model}
}

// CapabilitiesFor derives capabilities from the protocol and configured endpoint features.
func CapabilitiesFor(cfg ProtocolConfig) ProviderCapabilities {
	val, _ := CanonicalProtocolConfig(cfg)
	switch c := val.(type) {
	case ResponsesConfig:
		return ProviderCapabilities{
			Transport:                  TransportHTTP,
			SupportsEncryptedReasoning: true,
			SupportsDeveloperRole:      true,
		}
	case DeepSeekResponsesConfig:
		return ProviderCapabilities{Transport: TransportHTTP, SupportsDeveloperRole: true}
	case ChatCompletionsConfig:
		return ProviderCapabilities{Transport: TransportHTTP, SupportsDeveloperRole: !c.SystemForDeveloper}
	case MessagesConfig:
		return ProviderCapabilities{Transport: TransportHTTP}
	case GeminiInteractionsConfig:
		return ProviderCapabilities{Transport: TransportHTTP, SupportsContinuation: true, SupportsStore: true}
	case ACPConfig:
		return ProviderCapabilities{
			Transport:            TransportDeviceACP,
			SupportsContinuation: true,
		}
	default:
		return ProviderCapabilities{}
	}
}

// CanonicalProtocolConfig accepts concrete values and non-nil pointers, rejecting embedded wrappers.
func CanonicalProtocolConfig(cfg ProtocolConfig) (ProtocolConfig, bool) {
	switch c := cfg.(type) {
	case ResponsesConfig, DeepSeekResponsesConfig, ChatCompletionsConfig, MessagesConfig, GeminiInteractionsConfig, ACPConfig:
		return c, true
	case *ResponsesConfig:
		return configValue(c)
	case *DeepSeekResponsesConfig:
		return configValue(c)
	case *ChatCompletionsConfig:
		return configValue(c)
	case *MessagesConfig:
		return configValue(c)
	case *GeminiInteractionsConfig:
		return configValue(c)
	case *ACPConfig:
		return configValue(c)
	}
	return nil, false
}

func configValue[T ProtocolConfig](cfg *T) (ProtocolConfig, bool) {
	if cfg == nil {
		return nil, false
	}
	return *cfg, true
}

// Protocol identifies the Responses format.
func (ResponsesConfig) Protocol() Protocol { return ProtocolResponses }

func (ResponsesConfig) sealedProtocolConfig() {}

// Protocol identifies the DeepSeek Responses format.
func (DeepSeekResponsesConfig) Protocol() Protocol { return ProtocolDeepSeekResponses }

func (DeepSeekResponsesConfig) sealedProtocolConfig() {}

// Protocol identifies the Chat Completions format.
func (ChatCompletionsConfig) Protocol() Protocol { return ProtocolChatCompletions }

func (ChatCompletionsConfig) sealedProtocolConfig() {}

// Protocol identifies the Messages format.
func (MessagesConfig) Protocol() Protocol { return ProtocolMessages }

func (MessagesConfig) sealedProtocolConfig() {}

// Protocol identifies the Gemini Interactions format.
func (GeminiInteractionsConfig) Protocol() Protocol { return ProtocolGeminiInteractions }

func (GeminiInteractionsConfig) sealedProtocolConfig() {}

// Protocol identifies the device-bound ACP protocol.
func (ACPConfig) Protocol() Protocol { return ProtocolACP }

func (ACPConfig) sealedProtocolConfig() {}

// IsResponses reports whether p shares the Responses item and stream format.
// Reasoning and request fields are specific to the selected protocol.
func (p Protocol) IsResponses() bool {
	return p == ProtocolResponses || p == ProtocolDeepSeekResponses
}

// Valid reports whether p is a supported protocol.
func (p Protocol) Valid() bool {
	switch p {
	case ProtocolResponses, ProtocolDeepSeekResponses, ProtocolChatCompletions, ProtocolMessages, ProtocolGeminiInteractions, ProtocolACP:
		return true
	default:
		return false
	}
}

// Valid reports whether m is a recognized AuthMode value.
func (m AuthMode) Valid() bool {
	switch m {
	case AuthModeAPIKey, AuthModeNone, AuthModeOAuth:
		return true
	default:
		return false
	}
}

// Valid reports whether m is a recognized CompactionStrategyMode value.
func (m CompactionStrategyMode) Valid() bool {
	switch m {
	case CompactionStrategyAuto, CompactionStrategyDisabled:
		return true
	default:
		return false
	}
}

// Valid reports whether s is a recognized OwnerScope value.
func (s OwnerScope) Valid() bool {
	return s == OwnerScopeTenant || s == OwnerScopeUser
}

// Valid reports whether h is a recognized ACPProbeHealth value.
func (h ACPProbeHealth) Valid() bool {
	switch h {
	case ACPProbeHealthUnknown, ACPProbeHealthHealthy, ACPProbeHealthFailed, ACPProbeHealthOffline:
		return true
	default:
		return false
	}
}
