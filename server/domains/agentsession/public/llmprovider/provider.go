package llmprovider

import (
	"context"
	"maps"
	"slices"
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

// Supported model metadata fields that can be explicitly cleared by a ModelOverrideRule.
const (
	// ModelOverrideClearContextWindow clears the model's total context window limit.
	ModelOverrideClearContextWindow ModelOverrideClearField = "context_window"
	// ModelOverrideClearInputTokenLimit clears the model's dedicated input token limit.
	ModelOverrideClearInputTokenLimit ModelOverrideClearField = "input_token_limit"
	// ModelOverrideClearMaxOutputTokens clears the model's maximum output token limit.
	ModelOverrideClearMaxOutputTokens ModelOverrideClearField = "max_output_tokens"
	// ModelOverrideClearEffectiveContextWindowPercent clears the effective context window percentage cap.
	ModelOverrideClearEffectiveContextWindowPercent ModelOverrideClearField = "effective_context_window_percent"
	// ModelOverrideClearAutoCompactionTokenLimit clears the explicit auto-compaction token threshold.
	ModelOverrideClearAutoCompactionTokenLimit ModelOverrideClearField = "auto_compaction_token_limit"
	// ModelOverrideClearDisplayName clears the model's display name override.
	ModelOverrideClearDisplayName ModelOverrideClearField = "display_name"
	// ModelOverrideClearSupportsTools clears the model's tool-calling capability flag.
	ModelOverrideClearSupportsTools ModelOverrideClearField = "supports_tools"
	// ModelOverrideClearSupportsReasoning clears the model's reasoning capability flag.
	ModelOverrideClearSupportsReasoning ModelOverrideClearField = "supports_reasoning"
	// ModelOverrideClearSupportsVision clears the model's vision capability flag.
	ModelOverrideClearSupportsVision ModelOverrideClearField = "supports_vision"
	// ModelOverrideClearEffortLevels clears the model's advertised reasoning effort levels.
	ModelOverrideClearEffortLevels ModelOverrideClearField = "effort_levels"
	// ModelOverrideClearDefaultEffort clears the model's default reasoning effort level.
	ModelOverrideClearDefaultEffort ModelOverrideClearField = "default_effort"
	// ModelOverrideClearServiceTiers clears the model's explicit service tier routing list.
	ModelOverrideClearServiceTiers ModelOverrideClearField = "service_tiers"
)

// Supported catalog membership actions on a ModelOverrideRule.
const (
	// ModelMemberActionNone leaves model catalog membership unchanged.
	ModelMemberActionNone ModelMemberAction = ""
	// ModelMemberActionDisable excludes matching models from active catalog selection and runtime admission.
	ModelMemberActionDisable ModelMemberAction = "disable"
)

// Supported HTTP model catalog admission modes.
const (
	// CatalogAdmissionOpen permits custom model IDs while still applying matching override and disable rules.
	CatalogAdmissionOpen CatalogAdmissionMode = "open"
	// CatalogAdmissionEmpty denies every model ID regardless of configured extra model IDs.
	CatalogAdmissionEmpty CatalogAdmissionMode = "empty"
	// CatalogAdmissionRestricted permits only active models present in the projected catalog.
	CatalogAdmissionRestricted CatalogAdmissionMode = "restricted"
)

// Supported HTTP provider catalog management states.
const (
	// CatalogManagementLegacy preserves pre-migration models_json entries verbatim until taken over.
	CatalogManagementLegacy CatalogManagementState = "legacy"
	// CatalogManagementLayered projects models from separated upstream, reference, extra, and override layers.
	CatalogManagementLayered CatalogManagementState = "layered"
)

// Supported provenance sources for projected model metadata fields.
const (
	// ModelFieldSourceUpstream indicates the value came directly from the provider's upstream model list.
	ModelFieldSourceUpstream ModelFieldSource = "upstream"
	// ModelFieldSourceReference indicates the value came from the external reference catalog.
	ModelFieldSourceReference ModelFieldSource = "reference"
	// ModelFieldSourceBuiltin indicates the value came from built-in protocol defaults.
	ModelFieldSourceBuiltin ModelFieldSource = "builtin"
	// ModelFieldSourceOverride indicates the value was explicitly set by a matching ModelOverrideRule.
	ModelFieldSourceOverride ModelFieldSource = "override"
	// ModelFieldSourceCleared indicates the value was explicitly cleared by a matching ModelOverrideRule.
	ModelFieldSourceCleared ModelFieldSource = "cleared"
)

// Supported catalog refresh operations for RefreshModelCatalog.
const (
	// CatalogRefreshOperationUnspecified selects default discovery or supplementation based on ModelsDevSource.
	CatalogRefreshOperationUnspecified CatalogRefreshOperation = ""
	// CatalogRefreshOperationDiscover fetches upstream models and refreshes layered reference metadata.
	CatalogRefreshOperationDiscover CatalogRefreshOperation = "discover"
	// CatalogRefreshOperationSupplement fills missing reference metadata without contacting the upstream provider.
	CatalogRefreshOperationSupplement CatalogRefreshOperation = "supplement"
	// CatalogRefreshOperationPreviewTakeover computes a non-mutating takeover preview for a legacy catalog.
	CatalogRefreshOperationPreviewTakeover CatalogRefreshOperation = "preview_takeover"
	// CatalogRefreshOperationConfirmTakeover commits a reviewed takeover transition to layered management.
	CatalogRefreshOperationConfirmTakeover CatalogRefreshOperation = "confirm_takeover"
)

// Supported catalog refresh result statuses returned by RefreshModelCatalog.
const (
	// CatalogRefreshStatusUnspecified indicates an unset or legacy refresh status.
	CatalogRefreshStatusUnspecified CatalogRefreshStatus = ""
	// CatalogRefreshStatusApplied indicates the refreshed catalog changes were committed.
	CatalogRefreshStatusApplied CatalogRefreshStatus = "applied"
	// CatalogRefreshStatusTakeoverRequired indicates a legacy catalog requires takeover review before discovery overwrites it.
	CatalogRefreshStatusTakeoverRequired CatalogRefreshStatus = "takeover_required"
	// CatalogRefreshStatusPreviewReady indicates a non-mutating takeover preview was computed and returned.
	CatalogRefreshStatusPreviewReady CatalogRefreshStatus = "preview_ready"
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

// ModelOverrideClearField identifies one model metadata field explicitly cleared by an override rule.
type ModelOverrideClearField string

// ModelMemberAction controls whether a matching override rule alters catalog membership visibility.
type ModelMemberAction string

// CatalogAdmissionMode describes how an HTTP provider admits model IDs for selection and execution.
type CatalogAdmissionMode string

// CatalogManagementState identifies whether an HTTP provider uses legacy or layered catalog management.
type CatalogManagementState string

// ModelFieldSource identifies which layer supplied or cleared a projected model metadata field.
type ModelFieldSource string

// CatalogRefreshOperation selects the catalog refresh workflow executed by RefreshModelCatalog.
type CatalogRefreshOperation string

// CatalogRefreshStatus classifies the outcome of RefreshModelCatalog.
type CatalogRefreshStatus string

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

// ModelOverrideSet specifies explicit field replacements applied by a ModelOverrideRule.
// Pointer fields distinguish omitted (nil) from explicit zero, false, or empty-slice values.
type ModelOverrideSet struct {
	// ContextWindow replaces the model's total context length in tokens.
	ContextWindow *int64 `json:"context_window,omitzero"`
	// InputTokenLimit replaces the model's dedicated input token limit.
	InputTokenLimit *int64 `json:"input_token_limit,omitzero"`
	// MaxOutputTokens replaces the model's maximum output token limit.
	MaxOutputTokens *int64 `json:"max_output_tokens,omitzero"`
	// EffectiveContextWindowPercent sets an optional percentage cap for auto-compaction budgeting.
	EffectiveContextWindowPercent *int32 `json:"effective_context_window_percent,omitzero"`
	// AutoCompactionTokenLimit sets an explicit token threshold for automatic history compaction.
	AutoCompactionTokenLimit *int64 `json:"auto_compaction_token_limit,omitzero"`
	// DisplayName replaces the human-readable model label.
	DisplayName *string `json:"display_name,omitzero"`
	// SupportsTools replaces the model's function tool-calling capability flag.
	SupportsTools *bool `json:"supports_tools,omitzero"`
	// SupportsReasoning replaces the model's native reasoning capability flag.
	SupportsReasoning *bool `json:"supports_reasoning,omitzero"`
	// SupportsVision replaces the model's visual input capability flag.
	SupportsVision *bool `json:"supports_vision,omitzero"`
	// EffortLevels replaces the supported reasoning effort list; a pointer to an empty slice clears levels explicitly.
	EffortLevels *[]ReasoningEffort `json:"effort_levels,omitzero"`
	// DefaultEffort replaces the default reasoning effort level.
	DefaultEffort *ReasoningEffort `json:"default_effort,omitzero"`
	// ServiceTiers replaces explicit OpenAI Responses service tiers; a pointer to an empty slice clears tiers explicitly.
	ServiceTiers *[]ServiceTier `json:"service_tiers,omitzero"`
}

// ModelOverrideRule changes matched model metadata and optional catalog membership visibility.
type ModelOverrideRule struct {
	// Pattern matches a full case-sensitive ID with '*' as the only wildcard unless Literal is true.
	Pattern string `json:"pattern"`
	// ContextWindow replaces the context limit in tokens.
	ContextWindow *int64 `json:"context_window,omitzero"`
	// MaxOutputTokens replaces the response token limit.
	MaxOutputTokens *int64 `json:"max_output_tokens,omitzero"`
	// Effort replaces the supplied reasoning levels or default.
	Effort *ModelEffort `json:"effort,omitzero"`
	// ServiceTiers replaces explicit Responses routing options when nonempty.
	ServiceTiers []ServiceTier `json:"service_tiers,omitzero"`
	// Literal disables '*' wildcard matching so Pattern matches only an exact model ID.
	Literal bool `json:"literal,omitzero"`
	// Set specifies explicit field replacements applied in rule order.
	Set *ModelOverrideSet `json:"set,omitzero"`
	// Clear lists metadata fields explicitly cleared by this rule.
	Clear []ModelOverrideClearField `json:"clear,omitzero"`
	// Member optionally alters catalog membership visibility for matched models.
	Member ModelMemberAction `json:"member,omitzero"`
}

// ModelSpec describes one addressable model in a provider's catalog along with optional declared metadata.
type ModelSpec struct {
	// ID uniquely identifies the model within its owning provider.
	ID string `json:"id"`
	// DisplayName optionally provides a human-readable model label.
	DisplayName string `json:"display_name,omitzero"`
	// ContextWindow optionally declares the model's maximum context length in tokens.
	ContextWindow *int64 `json:"context_window,omitzero"`
	// InputTokenLimit optionally declares the model's dedicated maximum input token budget.
	InputTokenLimit *int64 `json:"input_token_limit,omitzero"`
	// MaxOutputTokens optionally declares the model's maximum output length in tokens.
	MaxOutputTokens *int64 `json:"max_output_tokens,omitzero"`
	// EffectiveContextWindowPercent optionally caps the usable context window percentage for automatic compaction.
	EffectiveContextWindowPercent *int32 `json:"effective_context_window_percent,omitzero"`
	// AutoCompactionTokenLimit optionally caps the input token threshold that triggers automatic compaction.
	AutoCompactionTokenLimit *int64 `json:"auto_compaction_token_limit,omitzero"`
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

// ModelFieldProvenance records the winning layer source for each projected metadata field of one model.
type ModelFieldProvenance struct {
	// ModelID identifies the model whose projected fields are described.
	ModelID string `json:"model_id"`
	// Fields maps field names to the layer source that produced or cleared each field.
	Fields map[string]ModelFieldSource `json:"fields,omitzero"`
}

// CatalogProjectionInfo describes the effective catalog admission policy, management state,
// known model rows, and per-field provenance derived by catalog projection.
type CatalogProjectionInfo struct {
	// Admission reports how runtime model selection and dispatch admit model IDs.
	Admission CatalogAdmissionMode `json:"admission,omitzero"`
	// ManagementState reports whether the provider catalog is legacy or layered.
	ManagementState CatalogManagementState `json:"management_state,omitzero"`
	// KnownModels lists known models including rows disabled by override rules for management visibility.
	KnownModels []ModelSpec `json:"known_models,omitzero"`
	// Provenance records field-level source attribution for projected models.
	Provenance []ModelFieldProvenance `json:"provenance,omitzero"`
}

// CatalogTakeoverPreview summarizes how transitioning a legacy catalog to layered management
// would change model membership and defaults before the administrator confirms.
type CatalogTakeoverPreview struct {
	// PreviewToken binds a subsequent confirmation request to this reviewed preview snapshot.
	PreviewToken string
	// ExpectedUpdatedAt records the provider timestamp that must match on confirmation.
	ExpectedUpdatedAt time.Time
	// RemovedModelIDs lists legacy models absent from the freshly discovered upstream catalog.
	RemovedModelIDs []string
	// AddedModelIDs lists newly discovered upstream models not present in the legacy catalog.
	AddedModelIDs []string
	// ChangedModelIDs lists models whose effective metadata differs between legacy and layered projection.
	ChangedModelIDs []string
	// LegacyManualModelIDs lists legacy models that appear to have been added or customized manually.
	LegacyManualModelIDs []string
	// DefaultModelChanged reports whether the provider's configured default model would be affected.
	DefaultModelChanged bool
}

// CatalogTakeoverConfirmation carries the administrator's reviewed choices to complete
// a legacy-to-layered catalog takeover.
type CatalogTakeoverConfirmation struct {
	// PreviewToken must match the token returned by the preview operation.
	PreviewToken string
	// ExtraModelIDs supplies exact model IDs to preserve alongside upstream discovery.
	ExtraModelIDs []string
	// ModelOverrides supplies ordered metadata and membership override rules to persist.
	ModelOverrides []ModelOverrideRule
	// AdmissionMode optionally sets the resulting catalog admission mode.
	AdmissionMode CatalogAdmissionMode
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
	// Projection carries admission mode, management state, known models, and field provenance when available.
	Projection *CatalogProjectionInfo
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
	// CatalogState reports whether an HTTP provider uses legacy or layered catalog management.
	CatalogState CatalogManagementState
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
	// ExpectedUpdatedAt optionally enforces optimistic concurrency against the provider's UpdatedAt timestamp.
	ExpectedUpdatedAt *time.Time
	// CatalogAdmission optionally updates the provider's HTTP catalog admission mode.
	CatalogAdmission *CatalogAdmissionMode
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
	// Operation selects discovery, supplementation, takeover preview, or takeover confirmation.
	Operation CatalogRefreshOperation
	// ExpectedUpdatedAt optionally enforces optimistic concurrency against the provider's UpdatedAt timestamp.
	ExpectedUpdatedAt *time.Time
	// Confirmation supplies reviewed takeover parameters when Operation is CatalogRefreshOperationConfirmTakeover.
	Confirmation *CatalogTakeoverConfirmation
}

// RefreshModelCatalogResult reports the committed catalog, not an intermediate fetch.
type RefreshModelCatalogResult struct {
	// Provider is the updated management view without credentials.
	Provider Provider
	// FilledContextWindows counts missing limits supplied by the selected source.
	FilledContextWindows int32
	// Status classifies whether the refresh applied changes, requires takeover, or returned a preview.
	Status CatalogRefreshStatus
	// Preview carries the computed takeover diff when Status is preview_ready or takeover_required.
	Preview *CatalogTakeoverPreview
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

// Valid reports whether f is a recognized ModelOverrideClearField value.
func (f ModelOverrideClearField) Valid() bool {
	switch f {
	case ModelOverrideClearContextWindow,
		ModelOverrideClearInputTokenLimit,
		ModelOverrideClearMaxOutputTokens,
		ModelOverrideClearEffectiveContextWindowPercent,
		ModelOverrideClearAutoCompactionTokenLimit,
		ModelOverrideClearDisplayName,
		ModelOverrideClearSupportsTools,
		ModelOverrideClearSupportsReasoning,
		ModelOverrideClearSupportsVision,
		ModelOverrideClearEffortLevels,
		ModelOverrideClearDefaultEffort,
		ModelOverrideClearServiceTiers:
		return true
	default:
		return false
	}
}

// Valid reports whether a is a recognized ModelMemberAction value (empty or "disable").
func (a ModelMemberAction) Valid() bool {
	return a == ModelMemberActionNone || a == ModelMemberActionDisable
}

// Valid reports whether m is a recognized CatalogAdmissionMode value.
func (m CatalogAdmissionMode) Valid() bool {
	switch m {
	case CatalogAdmissionOpen, CatalogAdmissionEmpty, CatalogAdmissionRestricted:
		return true
	default:
		return false
	}
}

// Valid reports whether s is a recognized CatalogManagementState value.
func (s CatalogManagementState) Valid() bool {
	return s == CatalogManagementLegacy || s == CatalogManagementLayered
}

// Valid reports whether s is a recognized ModelFieldSource value.
func (s ModelFieldSource) Valid() bool {
	switch s {
	case ModelFieldSourceUpstream,
		ModelFieldSourceReference,
		ModelFieldSourceBuiltin,
		ModelFieldSourceOverride,
		ModelFieldSourceCleared:
		return true
	default:
		return false
	}
}

// Valid reports whether o is a recognized non-empty CatalogRefreshOperation value.
func (o CatalogRefreshOperation) Valid() bool {
	switch o {
	case CatalogRefreshOperationDiscover,
		CatalogRefreshOperationSupplement,
		CatalogRefreshOperationPreviewTakeover,
		CatalogRefreshOperationConfirmTakeover:
		return true
	default:
		return false
	}
}

// Valid reports whether s is a recognized non-empty CatalogRefreshStatus value.
func (s CatalogRefreshStatus) Valid() bool {
	switch s {
	case CatalogRefreshStatusApplied,
		CatalogRefreshStatusTakeoverRequired,
		CatalogRefreshStatusPreviewReady:
		return true
	default:
		return false
	}
}

// Clone returns a deep copy of e, or nil when e is nil.
func (e *ModelEffort) Clone() *ModelEffort {
	if e == nil {
		return nil
	}
	return &ModelEffort{
		SupportedLevels: slices.Clone(e.SupportedLevels),
		DefaultLevel:    e.DefaultLevel,
	}
}

// Equal reports whether e and other describe identical reasoning effort options.
func (e *ModelEffort) Equal(other *ModelEffort) bool {
	if e == nil || other == nil {
		return e == other
	}
	return e.DefaultLevel == other.DefaultLevel && slices.Equal(e.SupportedLevels, other.SupportedLevels)
}

// Clone returns a deep copy of s, or nil when s is nil.
func (s *ModelOverrideSet) Clone() *ModelOverrideSet {
	if s == nil {
		return nil
	}
	return &ModelOverrideSet{
		ContextWindow:                 clonePtr(s.ContextWindow),
		InputTokenLimit:               clonePtr(s.InputTokenLimit),
		MaxOutputTokens:               clonePtr(s.MaxOutputTokens),
		EffectiveContextWindowPercent: clonePtr(s.EffectiveContextWindowPercent),
		AutoCompactionTokenLimit:      clonePtr(s.AutoCompactionTokenLimit),
		DisplayName:                   clonePtr(s.DisplayName),
		SupportsTools:                 clonePtr(s.SupportsTools),
		SupportsReasoning:             clonePtr(s.SupportsReasoning),
		SupportsVision:                clonePtr(s.SupportsVision),
		EffortLevels:                  cloneSlicePtr(s.EffortLevels),
		DefaultEffort:                 clonePtr(s.DefaultEffort),
		ServiceTiers:                  cloneSlicePtr(s.ServiceTiers),
	}
}

// Equal reports whether s and other specify identical field overrides.
func (s *ModelOverrideSet) Equal(other *ModelOverrideSet) bool {
	if s == nil || other == nil {
		return s == other
	}
	return equalPtr(s.ContextWindow, other.ContextWindow) &&
		equalPtr(s.InputTokenLimit, other.InputTokenLimit) &&
		equalPtr(s.MaxOutputTokens, other.MaxOutputTokens) &&
		equalPtr(s.EffectiveContextWindowPercent, other.EffectiveContextWindowPercent) &&
		equalPtr(s.AutoCompactionTokenLimit, other.AutoCompactionTokenLimit) &&
		equalPtr(s.DisplayName, other.DisplayName) &&
		equalPtr(s.SupportsTools, other.SupportsTools) &&
		equalPtr(s.SupportsReasoning, other.SupportsReasoning) &&
		equalPtr(s.SupportsVision, other.SupportsVision) &&
		equalSlicePtr(s.EffortLevels, other.EffortLevels) &&
		equalPtr(s.DefaultEffort, other.DefaultEffort) &&
		equalSlicePtr(s.ServiceTiers, other.ServiceTiers)
}

// Clone returns a deep copy of r with isolated pointer and slice storage.
func (r ModelOverrideRule) Clone() ModelOverrideRule {
	r.ContextWindow = clonePtr(r.ContextWindow)
	r.MaxOutputTokens = clonePtr(r.MaxOutputTokens)
	r.Effort = r.Effort.Clone()
	r.ServiceTiers = slices.Clone(r.ServiceTiers)
	r.Set = r.Set.Clone()
	r.Clear = slices.Clone(r.Clear)
	return r
}

// Equal reports whether r and other contain identical rule matchers and actions.
func (r ModelOverrideRule) Equal(other ModelOverrideRule) bool {
	return r.Pattern == other.Pattern &&
		equalPtr(r.ContextWindow, other.ContextWindow) &&
		equalPtr(r.MaxOutputTokens, other.MaxOutputTokens) &&
		r.Effort.Equal(other.Effort) &&
		slices.Equal(r.ServiceTiers, other.ServiceTiers) &&
		r.Literal == other.Literal &&
		r.Set.Equal(other.Set) &&
		slices.Equal(r.Clear, other.Clear) &&
		r.Member == other.Member
}

// Clone returns a deep copy of s, or nil when s is nil.
func (s *ModelSettings) Clone() *ModelSettings {
	if s == nil {
		return nil
	}
	out := &ModelSettings{
		ExtraModelIDs: slices.Clone(s.ExtraModelIDs),
	}
	if s.ModelOverrides != nil {
		out.ModelOverrides = make([]ModelOverrideRule, len(s.ModelOverrides))
		for i, rule := range s.ModelOverrides {
			out.ModelOverrides[i] = rule.Clone()
		}
	}
	return out
}

// Equal reports whether s and other describe identical model settings.
func (s *ModelSettings) Equal(other *ModelSettings) bool {
	if s == nil || other == nil {
		return s == other
	}
	if !slices.Equal(s.ExtraModelIDs, other.ExtraModelIDs) || len(s.ModelOverrides) != len(other.ModelOverrides) {
		return false
	}
	for i := range s.ModelOverrides {
		if !s.ModelOverrides[i].Equal(other.ModelOverrides[i]) {
			return false
		}
	}
	return true
}

// Clone returns a deep copy of m with isolated pointer and slice storage.
func (m ModelSpec) Clone() ModelSpec {
	m.ContextWindow = clonePtr(m.ContextWindow)
	m.InputTokenLimit = clonePtr(m.InputTokenLimit)
	m.MaxOutputTokens = clonePtr(m.MaxOutputTokens)
	m.EffectiveContextWindowPercent = clonePtr(m.EffectiveContextWindowPercent)
	m.AutoCompactionTokenLimit = clonePtr(m.AutoCompactionTokenLimit)
	m.SupportsTools = clonePtr(m.SupportsTools)
	m.SupportsReasoning = clonePtr(m.SupportsReasoning)
	m.SupportsVision = clonePtr(m.SupportsVision)
	m.Effort = m.Effort.Clone()
	m.ServiceTiers = slices.Clone(m.ServiceTiers)
	return m
}

// Equal reports whether m and other describe identical model metadata.
func (m ModelSpec) Equal(other ModelSpec) bool {
	return m.ID == other.ID &&
		m.DisplayName == other.DisplayName &&
		equalPtr(m.ContextWindow, other.ContextWindow) &&
		equalPtr(m.InputTokenLimit, other.InputTokenLimit) &&
		equalPtr(m.MaxOutputTokens, other.MaxOutputTokens) &&
		equalPtr(m.EffectiveContextWindowPercent, other.EffectiveContextWindowPercent) &&
		equalPtr(m.AutoCompactionTokenLimit, other.AutoCompactionTokenLimit) &&
		equalPtr(m.SupportsTools, other.SupportsTools) &&
		equalPtr(m.SupportsReasoning, other.SupportsReasoning) &&
		equalPtr(m.SupportsVision, other.SupportsVision) &&
		m.Effort.Equal(other.Effort) &&
		slices.Equal(m.ServiceTiers, other.ServiceTiers)
}

// Clone returns a deep copy of p with an isolated Fields map.
func (p ModelFieldProvenance) Clone() ModelFieldProvenance {
	p.Fields = maps.Clone(p.Fields)
	return p
}

func clonePtr[T any](v *T) *T {
	if v == nil {
		return nil
	}
	return new(*v)
}

func cloneSlicePtr[T any](v *[]T) *[]T {
	if v == nil {
		return nil
	}
	cloned := slices.Clone(*v)
	return &cloned
}

func equalPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func equalSlicePtr[T comparable](a, b *[]T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return slices.Equal(*a, *b)
}
