package llmprovider

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"math"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// Supported conversational roles for MessageItem.
const (
	// RoleUser identifies a user message.
	RoleUser Role = "user"
	// RoleAssistant identifies an assistant message.
	RoleAssistant Role = "assistant"
	// RoleDeveloper identifies an ordered developer instruction message preserved in conversation sequence.
	RoleDeveloper Role = "developer"
)

// Supported multimodal content part kinds for MessageItem.Parts and ToolResultItem.Parts.
const (
	// ContentPartTypeText identifies a text fragment.
	ContentPartTypeText ContentPartType = "text"
	// ContentPartTypeImageURL identifies an image referenced by HTTP/HTTPS or data URL.
	ContentPartTypeImageURL ContentPartType = "image_url"
	// ContentPartTypeImageBase64 identifies an inline base64-encoded image payload with MIMEType.
	ContentPartTypeImageBase64 ContentPartType = "image_base64"
	// ContentPartTypeFile identifies a file or document attachment referenced by URL or inline base64 Data.
	ContentPartTypeFile ContentPartType = "file"
)

// Supported assistant message phase discriminators (used by OpenAI Responses API).
const (
	// MessagePhaseCommentary marks intermediate assistant narration before tool calls or completion.
	MessagePhaseCommentary MessagePhase = "commentary"
	// MessagePhaseFinal marks final assistant output.
	MessagePhaseFinal MessagePhase = "final"
)

// Reasoning effort hints supported by the protocol adapters.
const (
	// ReasoningEffortNone disables explicit reasoning effort where supported.
	ReasoningEffortNone ReasoningEffort = "none"
	// ReasoningEffortMinimal requests minimal reasoning expenditure.
	ReasoningEffortMinimal ReasoningEffort = "minimal"
	// ReasoningEffortLow requests low reasoning expenditure.
	ReasoningEffortLow ReasoningEffort = "low"
	// ReasoningEffortMedium requests balanced reasoning expenditure.
	ReasoningEffortMedium ReasoningEffort = "medium"
	// ReasoningEffortHigh requests deep reasoning expenditure.
	ReasoningEffortHigh ReasoningEffort = "high"
	// ReasoningEffortXHigh requests extra-high reasoning expenditure where supported.
	ReasoningEffortXHigh ReasoningEffort = "xhigh"
	// ReasoningEffortMax requests maximum reasoning expenditure where supported.
	ReasoningEffortMax ReasoningEffort = "max"
	// ReasoningEffortAuto delegates reasoning depth selection to the model default.
	ReasoningEffortAuto ReasoningEffort = "auto"
)

// Service tiers are request preferences, not guarantees of account access.
const (
	// ServiceTierDefault restores standard routing after an explicit selection.
	ServiceTierDefault ServiceTier = "default"
	// ServiceTierPriority requests the Fast option on supporting models.
	ServiceTierPriority ServiceTier = "priority"
	// ServiceTierFlex requests flexible processing.
	ServiceTierFlex ServiceTier = "flex"
	// ServiceTierUltrafast requests the separately advertised Ultrafast option.
	ServiceTierUltrafast ServiceTier = "ultrafast"
)

// Canonical normalized terminal finish reasons across the wire adapters.
const (
	// FinishReasonStop indicates natural assistant completion.
	FinishReasonStop FinishReason = "stop"
	// FinishReasonToolCalls indicates the assistant yielded one or more tool calls.
	FinishReasonToolCalls FinishReason = "tool_calls"
	// FinishReasonMaxTokens indicates generation stopped at the output token budget.
	FinishReasonMaxTokens FinishReason = "max_tokens"
	// FinishReasonContentFilter indicates generation stopped due to upstream safety filtering.
	FinishReasonContentFilter FinishReason = "content_filter"
)

const (
	defaultMessagesMaxOutputTokens = 4096
	minMessagesThinkingBudget      = 1024
	dataURLPrefix                  = "data:"
	imageMediaTypePrefix           = "image/"
	fieldMaxOutputTokens           = "max_output_tokens"
	fieldProtocol                  = "protocol"
	fieldReasoningEffort           = "reasoning_effort"
	fieldThinkingBudgetTokens      = "thinking_budget_tokens"
)

// Role identifies the speaker of a MessageItem.
type Role string

// ContentPartType classifies one multimodal content part inside a MessageItem or ToolResultItem.
type ContentPartType string

// MessagePhase classifies assistant output narration vs final answer when supported by the wire protocol.
type MessagePhase string

// ReasoningEffort requests provider-supported reasoning depth.
type ReasoningEffort string

// ServiceTier selects request routing independently of reasoning depth.
type ServiceTier string

// FinishReason classifies why a streaming LLM inference turn terminated.
type FinishReason string

// InputItem is the sealed sum type of lossless canonical conversation items exchanged
// in LLM requests and emitted as completed output items across all wire adapters.
type InputItem interface {
	sealedInputItem()
}

// ContentPart represents one multimodal content block (text, image URL, base64 image, or file).
type ContentPart struct {
	// Type classifies the content part kind.
	Type ContentPartType `json:"type"`
	// Text carries text content when Type is ContentPartTypeText.
	Text string `json:"text,omitzero"`
	// URL carries an image or file reference URL when Type is ContentPartTypeImageURL or ContentPartTypeFile.
	URL string `json:"url,omitzero"`
	// MIMEType carries the MIME type for inline base64 images or file attachments (e.g. "image/png", "application/pdf").
	MIMEType string `json:"mime_type,omitzero"`
	// MediaType preserves an explicit audio or video file kind even without a MIME type.
	MediaType string `json:"media_type,omitzero"`
	// Data carries base64-encoded binary content when Type is ContentPartTypeImageBase64 or inline ContentPartTypeFile.
	Data string `json:"data,omitzero"`
	// Filename optionally carries the attachment display filename for ContentPartTypeFile.
	Filename string `json:"filename,omitzero"`
	// Detail optionally carries image inspection detail ("high" or "original") for image parts.
	Detail string `json:"detail,omitzero"`
}

// MessageItem carries text or multimodal content attributed to a user, developer, or assistant role.
// Callers may use Text as a plain-text shorthand or Parts for multimodal content, but not both simultaneously.
type MessageItem struct {
	// ID optionally carries the upstream item identifier (e.g. OpenAI Responses item id).
	ID string `json:"id,omitzero"`
	// Role identifies the speaker (RoleUser, RoleAssistant, or RoleDeveloper).
	Role Role `json:"role"`
	// Phase optionally classifies assistant output when supported by the wire protocol.
	Phase MessagePhase `json:"phase,omitzero"`
	// Text carries plain-text message content when Parts is empty.
	Text string `json:"text,omitzero"`
	// Parts carries ordered multimodal content parts (text, images, files) when non-empty.
	Parts []ContentPart `json:"parts,omitzero"`
	// Signature preserves the provider's opaque message signature for replay.
	Signature string `json:"signature,omitzero"`
}

// ReasoningItem carries visible reasoning text and/or opaque provider-specific reasoning state.
type ReasoningItem struct {
	// ID optionally carries the upstream item identifier (e.g. OpenAI Responses reasoning id).
	ID string `json:"id,omitzero"`
	// Text carries visible reasoning or summary text.
	Text string `json:"text,omitzero"`
	// EncryptedContent carries opaque encrypted reasoning state for OpenAI Responses replay.
	EncryptedContent string `json:"encrypted_content,omitzero"`
	// Signature carries the signature of a Messages thinking block or a Gemini Interactions thought step.
	Signature string `json:"signature,omitzero"`
	// RedactedData carries opaque redacted thinking payloads returned by Anthropic.
	RedactedData string `json:"redacted_data,omitzero"`
}

// ToolCallItem carries an assistant-invoked tool call with JSON object arguments.
type ToolCallItem struct {
	// ID optionally carries the upstream item identifier.
	ID string `json:"id,omitzero"`
	// CallID correlates this tool call with its corresponding ToolResultItem.
	CallID string `json:"call_id"`
	// Name identifies the invoked tool.
	Name string `json:"name"`
	// Arguments holds the JSON arguments object for the tool call.
	Arguments jsontext.Value `json:"arguments,omitzero"`
	// Signature preserves the provider's opaque tool-call signature for replay.
	Signature string `json:"signature,omitzero"`
}

// ToolResultItem carries the output of a previously invoked tool call.
// Callers may use Output as a plain-text shorthand or Parts for multimodal tool results, but not both simultaneously.
type ToolResultItem struct {
	// CallID correlates this result with its originating ToolCallItem.
	CallID string `json:"call_id"`
	// Name optionally carries the tool name (required by Gemini).
	Name string `json:"name,omitzero"`
	// Output holds the serialized plain-text tool result body when Parts is empty.
	Output string `json:"output,omitzero"`
	// Parts holds multimodal tool result parts (text, images, files) when non-empty.
	Parts []ContentPart `json:"parts,omitzero"`
	// IsError indicates whether the tool execution returned an error result.
	IsError bool `json:"is_error,omitzero"`
}

// UnknownItem preserves an unrecognized upstream item for replay on the same protocol.
type UnknownItem struct {
	// Protocol identifies the item's original encoding.
	Protocol Protocol `json:"protocol"`
	// Raw carries the verbatim upstream JSON object.
	Raw jsontext.Value `json:"raw"`
	// Text optionally carries readable model text already present in Raw without replacing Raw replay.
	Text string `json:"text,omitzero"`
	// Parts preserves the order of text and media for replay outside the original upstream.
	Parts []ContentPart `json:"parts,omitzero"`
}

// CompactionItem carries an OpenAI Responses native remote_v2 compaction artifact for same-origin replay.
type CompactionItem struct {
	// ID optionally carries the upstream compaction item identifier.
	ID string `json:"id,omitzero"`
	// EncryptedContent carries the opaque encrypted compaction state returned by remote_v2.
	EncryptedContent string `json:"encrypted_content"`
}

// CustomToolFormat describes a freeform grammar-constrained tool format used by
// protocols that support native custom tools (such as OpenAI Responses).
type CustomToolFormat struct {
	// Type identifies the format kind (e.g. "grammar").
	Type string `json:"type"`
	// Syntax identifies the grammar syntax (e.g. "lark").
	Syntax string `json:"syntax,omitzero"`
	// Definition holds the grammar definition text.
	Definition string `json:"definition,omitzero"`
}

// ToolDefinition declares one callable function tool exposed to the model.
type ToolDefinition struct {
	// Name uniquely identifies the tool within a request.
	Name string `json:"name"`
	// Description explains when and how the model should invoke the tool.
	Description string `json:"description,omitzero"`
	// Parameters holds the JSON Schema object describing accepted tool arguments.
	Parameters jsontext.Value `json:"parameters,omitzero"`
	// Custom optionally declares a native freeform custom tool format for protocols
	// that support it (OpenAI Responses). Other protocols use Parameters as a JSON function tool.
	Custom *CustomToolFormat `json:"custom,omitzero"`
	// CustomDescription optionally overrides Description when emitted as a freeform custom tool.
	CustomDescription string `json:"custom_description,omitzero"`
}

// Usage captures normalized token accounting across protocols.
// Nil fields indicate counts not reported by the upstream response rather than zero.
type Usage struct {
	// InputTokens is the total prompt/input tokens processed (including cached tokens when reported).
	InputTokens *int64 `json:"input_tokens,omitzero"`
	// OutputTokens is the total completion/output tokens generated.
	OutputTokens *int64 `json:"output_tokens,omitzero"`
	// CachedTokens is the number of input tokens served from prompt cache.
	CachedTokens *int64 `json:"cached_tokens,omitzero"`
	// CacheCreationTokens is the number of input tokens written into prompt cache (Anthropic).
	CacheCreationTokens *int64 `json:"cache_creation_tokens,omitzero"`
	// ReasoningTokens is the subset of output tokens spent on reasoning/thinking when reported.
	ReasoningTokens *int64 `json:"reasoning_tokens,omitzero"`
	// TotalTokens is the upstream total, or nil when no valid total was reported.
	TotalTokens *int64 `json:"total_tokens,omitzero"`
}

// StreamEvent is the sealed sum type of incremental and terminal events yielded during Client.Stream.
type StreamEvent interface {
	sealedStreamEvent()
}

// TextDeltaEvent delivers an incremental assistant text fragment.
type TextDeltaEvent struct {
	// OutputIndex identifies the stable preview item within this request, not the chunk.
	// Adapters assign distinct indexes when providers omit them.
	OutputIndex int
	// Text is the incremental assistant text delta.
	Text string
}

// ReasoningDeltaEvent delivers an incremental reasoning/thinking text fragment.
type ReasoningDeltaEvent struct {
	// OutputIndex identifies the stable preview item within this request, not the chunk.
	// Adapters assign distinct indexes when providers omit them.
	OutputIndex int
	// Text is the incremental reasoning or thinking text delta.
	Text string
}

// ToolCallDeltaEvent delivers an incremental tool call identifier/name/arguments fragment.
type ToolCallDeltaEvent struct {
	// CallID identifies the tool call receiving this delta.
	CallID string
	// ToolName is the callable tool name when announced by the upstream stream.
	ToolName string
	// ArgumentsDelta is the incremental JSON arguments fragment.
	ArgumentsDelta string
}

// OutputItemEvent delivers one completed canonical output item ready for persistence or replay.
type OutputItemEvent struct {
	// Item is the completed canonical output item.
	Item InputItem
}

// ContinuationEvent delivers an upstream continuation handle (response_id or interaction_id).
type ContinuationEvent struct {
	// ContinuationID is the opaque upstream handle for subsequent turn continuation.
	ContinuationID string
}

// UsageEvent delivers normalized token accounting observed from the upstream response.
type UsageEvent struct {
	// Usage carries the normalized token counts reported by the provider.
	Usage Usage
}

// CompletedEvent signals clean stream completion with a normalized terminal finish reason.
type CompletedEvent struct {
	// FinishReason is the normalized terminal completion reason for the stream.
	FinishReason FinishReason
}

// StreamRequest describes one stateless streaming LLM inference turn against a tenant-scoped provider.
type StreamRequest struct {
	// TenantID scopes provider lookup and metering to the owning tenant.
	TenantID uuid.UUID
	// ProviderID selects the configured LLM provider.
	ProviderID ProviderID
	// Model optionally overrides the provider's configured DefaultModel.
	Model string
	// SystemPrompt supplies top-level system instructions for the turn.
	SystemPrompt string
	// Input supplies the ordered canonical conversation and tool items for the turn.
	Input []InputItem
	// Tools declares callable function tools available to the model.
	Tools []ToolDefinition
	// ContinuationID optionally references a previous Gemini interaction.
	ContinuationID string
	// PromptCacheKey optionally supplies a stable cache-routing key for OpenAI Responses.
	PromptCacheKey string
	// ResponsesSessionKey optionally scopes persistent Responses WebSocket v2 connection reuse within a turn.
	ResponsesSessionKey string
	// Store optionally overrides storage for Gemini Interactions.
	Store *bool
	// ReasoningEffort optionally configures reasoning depth where supported.
	ReasoningEffort ReasoningEffort
	// ServiceTier requests a routing option advertised by the selected model.
	ServiceTier ServiceTier
	// IncludeEncryptedReasoning requests opaque encrypted reasoning blobs (e.g. OpenAI include=["reasoning.encrypted_content"])
	// so stateless (store=false) turns can replay reasoning losslessly.
	IncludeEncryptedReasoning bool
	// ReasoningSummary optionally requests provider reasoning summary verbosity (e.g. "auto", "concise", "detailed").
	ReasoningSummary string
	// ThinkingBudgetTokens optionally sets the thinking token budget for Anthropic Messages.
	ThinkingBudgetTokens int
	// MaxOutputTokens optionally bounds generated output tokens.
	MaxOutputTokens int
	// Temperature optionally overrides sampling temperature.
	Temperature *float64
}

// StreamResult summarizes the final state of a completed Client.Stream call.
type StreamResult struct {
	// Model is the resolved model identifier sent upstream.
	Model string
	// ContinuationID holds the latest upstream continuation handle emitted during the stream, if any.
	ContinuationID string
	// FinishReason holds the normalized completion status/reason.
	FinishReason FinishReason
	// Usage holds the final accumulated token usage.
	Usage Usage
	// TTFT is the elapsed duration from request start until the first substantive upstream SSE event arrived.
	TTFT time.Duration
	// Elapsed is the total wall-clock duration of the stream call.
	Elapsed time.Duration
}

// RemoteCompactionResult holds the artifact returned by OpenAI Responses remote_v2 compaction.
type RemoteCompactionResult struct {
	// ID optionally carries the upstream compaction item identifier.
	ID string
	// EncryptedContent carries the opaque encrypted compaction payload.
	EncryptedContent string
	// Model is the resolved model identifier used for compaction.
	Model string
	// Usage holds the reported token accounting when present.
	Usage Usage
	// Elapsed is the total wall-clock duration of the compaction call.
	Elapsed time.Duration
}

// RemoteCompactor is optionally implemented by a BoundModel whose protocol supports
// native OpenAI Responses remote_v2 compaction.
type RemoteCompactor interface {
	// CompactRemoteV2 executes one stateless Responses remote_v2 compaction request.
	CompactRemoteV2(ctx context.Context, req StreamRequest) (RemoteCompactionResult, error)
}

// ModelProfile describes the non-secret execution profile of a bound provider and effective model.
type ModelProfile struct {
	// Protocol identifies the format of the bound request.
	Protocol Protocol
	// EndpointDigest scopes upstream state to the effective route, organization
	// and authentication identity. It is not a provider configuration revision.
	EndpointDigest string
	// Model carries the effective model ID along with any declared catalog metadata.
	Model ModelSpec
	// Stateful reports whether server-side continuation is enabled by default for this binding.
	Stateful bool
	// Capabilities reports the derived transport and protocol capabilities of the provider.
	Capabilities ProviderCapabilities
	// Compaction reports the effective provider compaction strategy (defaults to CompactionStrategyAuto).
	Compaction CompactionStrategy
}

// BoundModel locks a single resolved tenant, provider, credential, and effective model for one operation.
// Callers inspect Profile and execute at most one Stream call against the same resolution;
// request TenantID, ProviderID, and Model may be omitted to inherit from the binding, while any
// non-empty conflicting value is rejected.
type BoundModel interface {
	// Profile returns the immutable non-secret execution profile captured at BindModel time.
	Profile() ModelProfile
	// Stream executes one streaming inference request against the bound target and model.
	Stream(ctx context.Context, req StreamRequest, onEvent func(StreamEvent) error) (StreamResult, error)
}

// ModelResolver resolves an active tenant-scoped HTTP provider and effective model once into a BoundModel.
type ModelResolver interface {
	// BindModel resolves an active HTTP provider target and effective model once without exposing credentials.
	BindModel(ctx context.Context, tenantID uuid.UUID, providerID ProviderID, model string) (BoundModel, error)
}

// Client executes stateless HTTP/SSE streaming LLM inference, connectivity probes,
// and single-resolution model binding.
// Providers whose derived capabilities report TransportDeviceACP are rejected with CodeTransportUnsupported;
// continuation and store options are gated by derived ProviderCapabilities.
type Client interface {
	ModelResolver
	// Stream executes a streaming inference request and invokes onEvent for each incremental and terminal event.
	Stream(ctx context.Context, req StreamRequest, onEvent func(StreamEvent) error) (StreamResult, error)
	// Probe executes a minimal live request to check credentials, protocol and latency.
	Probe(ctx context.Context, in ProbeProviderInput) (ProbeResult, error)
}

// IsExplicit reports whether t is a selectable non-default catalog tier.
func (t ServiceTier) IsExplicit() bool {
	return t == ServiceTierPriority || t == ServiceTierFlex || t == ServiceTierUltrafast
}

// ValidFor checks protocol support without consulting the mutable catalog.
func (t ServiceTier) ValidFor(protocol Protocol) bool {
	return t == "" || protocol == ProtocolResponses && (t == ServiceTierDefault || t.IsExplicit())
}

// IsValid reports whether e is a recognized non-empty ReasoningEffort.
func (e ReasoningEffort) IsValid() bool {
	switch e {
	case ReasoningEffortNone,
		ReasoningEffortMinimal,
		ReasoningEffortLow,
		ReasoningEffortMedium,
		ReasoningEffortHigh,
		ReasoningEffortXHigh,
		ReasoningEffortMax,
		ReasoningEffortAuto:
		return true
	default:
		return false
	}
}

// IsValid reports whether t is a recognized ContentPartType.
func (t ContentPartType) IsValid() bool {
	switch t {
	case ContentPartTypeText, ContentPartTypeImageURL, ContentPartTypeImageBase64, ContentPartTypeFile:
		return true
	default:
		return false
	}
}

// IsImage reports whether p is an image part or a file attachment carrying an image media type or image data URL.
func (p ContentPart) IsImage() bool {
	switch p.Type {
	case ContentPartTypeImageURL, ContentPartTypeImageBase64:
		return true
	case ContentPartTypeFile:
		return isImageMediaType(p.MIMEType) || isImageDataURL(p.Data) || isImageDataURL(p.URL)
	default:
		return false
	}
}

// IsExternalFile reports whether p is a file attachment referencing an external URL rather than inline data or a file ID.
func (p ContentPart) IsExternalFile() bool {
	if p.Type != ContentPartTypeFile || strings.TrimSpace(p.Data) != "" {
		return false
	}
	rawURL := strings.TrimSpace(p.URL)
	return rawURL != "" && !hasDataURLPrefix(rawURL) && strings.Contains(rawURL, "://")
}

// EffectiveMaxOutputTokens returns the resolved output token budget for protocol,
// enforcing optional catalogLimit and Messages thinking budget constraints.
// Non-Messages protocols return 0 when MaxOutputTokens is unset.
func (r StreamRequest) EffectiveMaxOutputTokens(protocol Protocol, catalogLimit *int64) (int, error) {
	if r.MaxOutputTokens < 0 {
		return 0, apperr.FieldError(CodeProviderInvalidInput, "max_output_tokens must not be negative", fieldMaxOutputTokens, apperr.ViolationMinValue, "must be >= 0")
	}
	if r.ThinkingBudgetTokens < 0 {
		return 0, apperr.FieldError(CodeProviderInvalidInput, "thinking_budget_tokens must not be negative", fieldThinkingBudgetTokens, apperr.ViolationMinValue, "must be >= 0")
	}
	if r.MaxOutputTokens > 0 {
		return validateExplicitMaxOutputTokens(r, protocol, catalogLimit)
	}
	if protocol != ProtocolMessages {
		return 0, nil
	}
	return defaultMessagesOutputBudget(r.ThinkingBudgetTokens, catalogLimit)
}

func validateExplicitMaxOutputTokens(r StreamRequest, protocol Protocol, catalogLimit *int64) (int, error) {
	if catalogLimit != nil && int64(r.MaxOutputTokens) > *catalogLimit {
		return 0, apperr.FieldError(CodeProviderInvalidInput, "max_output_tokens exceeds model catalog limit", fieldMaxOutputTokens, apperr.ViolationMaxValue, "must not exceed model max_output_tokens")
	}
	if protocol == ProtocolMessages && r.ThinkingBudgetTokens > 0 {
		if err := validateMessagesThinkingBudget(r.ThinkingBudgetTokens); err != nil {
			return 0, err
		}
		if r.MaxOutputTokens <= r.ThinkingBudgetTokens {
			return 0, apperr.FieldError(
				CodeProviderInvalidInput,
				"max_output_tokens must exceed thinking_budget_tokens for Anthropic enabled thinking",
				fieldMaxOutputTokens,
				apperr.ViolationMinValue,
				"max_output_tokens must be strictly greater than thinking_budget_tokens",
			)
		}
	}
	return r.MaxOutputTokens, nil
}

func defaultMessagesOutputBudget(thinkingBudget int, catalogLimit *int64) (int, error) {
	if thinkingBudget == 0 {
		return clampCatalogMaxOutput(defaultMessagesMaxOutputTokens, catalogLimit)
	}
	if err := validateMessagesThinkingBudget(thinkingBudget); err != nil {
		return 0, err
	}
	if catalogLimit != nil && *catalogLimit <= int64(thinkingBudget) {
		return 0, apperr.FieldError(CodeProviderInvalidInput, "model max_output_tokens cannot accommodate thinking_budget_tokens", fieldThinkingBudgetTokens, apperr.ViolationMaxValue, "model max_output_tokens must exceed thinking_budget_tokens")
	}
	if thinkingBudget > math.MaxInt-defaultMessagesMaxOutputTokens {
		return 0, apperr.FieldError(CodeProviderInvalidInput, "thinking_budget_tokens is too large", fieldThinkingBudgetTokens, apperr.ViolationMaxValue, "exceeds supported token range")
	}
	return clampCatalogMaxOutput(thinkingBudget+defaultMessagesMaxOutputTokens, catalogLimit)
}

func clampCatalogMaxOutput(budget int, catalogLimit *int64) (int, error) {
	if catalogLimit == nil {
		return budget, nil
	}
	if *catalogLimit <= 0 {
		return 0, apperr.FieldError(CodeProviderInvalidInput, "model max_output_tokens must be positive", fieldMaxOutputTokens, apperr.ViolationMinValue, "model max_output_tokens must be > 0")
	}
	if *catalogLimit < int64(budget) {
		return int(*catalogLimit), nil
	}
	return budget, nil
}

// ValidateReasoning checks protocol-level reasoning effort and thinking budget
// constraints while treating ReasoningEffortAuto as the default omitted value.
func ValidateReasoning(protocol Protocol, effort ReasoningEffort, budget int) error {
	if !protocol.Valid() {
		return apperr.FieldError(CodeProviderInvalidInput, "unsupported LLM protocol", fieldProtocol, apperr.ViolationInvalidEnum, "unsupported LLM protocol")
	}
	if budget < 0 {
		return apperr.FieldError(CodeProviderInvalidInput, "thinking_budget_tokens must not be negative", fieldThinkingBudgetTokens, apperr.ViolationMinValue, "must be >= 0")
	}
	if effort != "" && !effort.IsValid() {
		return apperr.FieldError(CodeProviderInvalidInput, "invalid reasoning_effort", fieldReasoningEffort, apperr.ViolationInvalidEnum, "unsupported reasoning_effort value")
	}
	if effort == ReasoningEffortAuto {
		effort = ""
	}
	if effort != "" && budget > 0 {
		return apperr.FieldError(
			CodeProviderInvalidInput,
			"reasoning_effort and thinking_budget_tokens cannot be combined",
			fieldThinkingBudgetTokens,
			apperr.ViolationNotAllowed,
			"set either reasoning_effort or thinking_budget_tokens, not both",
		)
	}
	if budget > 0 {
		return validateProtocolBudget(protocol, budget)
	}
	if effort == "" {
		return nil
	}
	return validateProtocolEffort(protocol, effort)
}

func validateProtocolBudget(protocol Protocol, budget int) error {
	switch protocol {
	case ProtocolResponses, ProtocolDeepSeekResponses:
		return rejectThinkingBudget("responses protocol does not support thinking_budget_tokens", "omit thinking_budget_tokens or use reasoning_effort for Responses endpoints")
	case ProtocolChatCompletions:
		return rejectThinkingBudget("chat completions does not support thinking_budget_tokens", "use reasoning_effort instead of thinking_budget_tokens on chat completions")
	case ProtocolMessages:
		return validateMessagesThinkingBudget(budget)
	case ProtocolGeminiInteractions:
		return rejectThinkingBudget("thinking_budget_tokens is not supported on Gemini Interactions", "omit thinking_budget_tokens or use reasoning_effort on Gemini Interactions")
	case ProtocolACP:
		return rejectThinkingBudget("ACP providers do not accept thinking_budget_tokens", "omit thinking_budget_tokens for ACP providers")
	}
	return apperr.FieldError(CodeProviderInvalidInput, "unsupported LLM protocol", fieldProtocol, apperr.ViolationInvalidEnum, "unsupported LLM protocol")
}

// ResolveDeepSeekEffort never substitutes another model's levels or default.
func (m ModelSpec) ResolveDeepSeekEffort(requested ReasoningEffort) (ReasoningEffort, error) {
	if m.Effort == nil || (m.SupportsReasoning != nil && !*m.SupportsReasoning) {
		return "", rejectReasoningEffort(apperr.ViolationNotAllowed, "model has no usable reasoning levels", "refresh the provider catalog or select another model")
	}
	if requested == "" || requested == ReasoningEffortAuto {
		requested = m.Effort.DefaultLevel
	}
	if !requested.IsDeepSeekLevel() || !slices.Contains(m.Effort.SupportedLevels, requested) {
		return "", rejectReasoningEffort(apperr.ViolationNotAllowed, "no matching reasoning level for this model", "choose a supported reasoning level")
	}
	return requested, nil
}

// IsDeepSeekLevel excludes local selection policies and the no-reasoning mode.
func (e ReasoningEffort) IsDeepSeekLevel() bool {
	return e.IsValid() && e != ReasoningEffortNone && e != ReasoningEffortAuto
}

func validateProtocolEffort(protocol Protocol, effort ReasoningEffort) error {
	switch protocol {
	case ProtocolResponses, ProtocolChatCompletions:
		return nil
	case ProtocolDeepSeekResponses:
		if !effort.IsDeepSeekLevel() {
			return rejectReasoningEffort(apperr.ViolationInvalidEnum, "unsupported DeepSeek reasoning_effort", "select a level advertised by the model")
		}
	case ProtocolMessages:
		return rejectReasoningEffort(apperr.ViolationNotAllowed, "Anthropic Messages does not support reasoning_effort "+string(effort), "use thinking_budget_tokens for Anthropic extended thinking")
	case ProtocolGeminiInteractions:
		if effort == ReasoningEffortNone {
			return rejectReasoningEffort(apperr.ViolationNotAllowed, "reasoning_effort "+string(effort)+" cannot be mapped to Gemini Interactions thinking_level", "omit reasoning_effort or use auto, minimal, low, medium, high, xhigh, or max")
		}
	case ProtocolACP:
		return rejectReasoningEffort(apperr.ViolationNotAllowed, "ACP providers do not accept reasoning_effort", "omit reasoning_effort for ACP providers")
	}
	return nil
}

func rejectReasoningEffort(violation, msg, detail string) error {
	return apperr.FieldError(CodeProviderInvalidInput, msg, fieldReasoningEffort, violation, detail)
}

func rejectThinkingBudget(msg, detail string) error {
	return apperr.FieldError(CodeProviderInvalidInput, msg, fieldThinkingBudgetTokens, apperr.ViolationNotAllowed, detail)
}

func validateMessagesThinkingBudget(thinkingBudget int) error {
	if thinkingBudget == 0 {
		return nil
	}
	if thinkingBudget < minMessagesThinkingBudget {
		return apperr.FieldError(
			CodeProviderInvalidInput,
			"thinking_budget_tokens must be at least 1024 for Anthropic enabled thinking",
			fieldThinkingBudgetTokens,
			apperr.ViolationMinValue,
			"must be at least 1024",
		)
	}
	return nil
}

func isImageDataURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if !hasDataURLPrefix(s) {
		return false
	}
	meta, _, ok := strings.Cut(s[len(dataURLPrefix):], ",")
	if !ok {
		return false
	}
	return isImageMediaType(meta)
}

func hasDataURLPrefix(raw string) bool {
	return len(raw) >= len(dataURLPrefix) && strings.EqualFold(raw[:len(dataURLPrefix)], dataURLPrefix)
}

func mediaBase(raw string) string {
	base, _, _ := strings.Cut(raw, ";")
	return strings.ToLower(strings.TrimSpace(base))
}

func isImageMediaType(raw string) bool {
	base := mediaBase(raw)
	return strings.HasPrefix(base, imageMediaTypePrefix) && len(base) > len(imageMediaTypePrefix)
}

// FileMediaType returns audio, video, or an empty kind for an ordinary file.
// The boolean rejects misplaced or contradictory explicit media kinds.
func (p ContentPart) FileMediaType() (string, bool) {
	if p.Type != ContentPartTypeFile {
		return "", p.MediaType == ""
	}
	if p.MediaType != "" && p.MediaType != "audio" && p.MediaType != "video" {
		return "", false
	}
	base := p.fileMediaBase()
	kind, subtype, _ := strings.Cut(base, "/")
	if subtype != "" && (kind == "audio" || kind == "video") {
		return kind, p.MediaType == "" || p.MediaType == kind
	}
	if p.MediaType != "" && (base == "application/pdf" || subtype != "" && (kind == "image" || kind == "text")) {
		return "", false
	}
	return p.MediaType, true
}

func (p ContentPart) fileMediaBase() string {
	for _, source := range []string{p.Data, p.URL} {
		source = strings.TrimSpace(source)
		if !hasDataURLPrefix(source) {
			continue
		}
		meta, data, ok := strings.Cut(source[len(dataURLPrefix):], ";base64,")
		if ok && strings.TrimSpace(meta) != "" && strings.TrimSpace(data) != "" {
			return mediaBase(meta)
		}
	}
	return mediaBase(p.MIMEType)
}

// CanReplayOn admits only typed items for DeepSeek. The caller checks the
// source protocol before considering opaque OpenAI items for local replay.
func (u UnknownItem) CanReplayOn(caps ProviderCapabilities) bool {
	if u.Protocol == ProtocolDeepSeekResponses {
		return false
	}
	if u.Protocol != ProtocolResponses {
		return true
	}
	var header struct {
		Type      string         `json:"type"`
		Encrypted jsontext.Value `json:"encrypted_content"`
	}
	if json.Unmarshal(u.Raw, &header) != nil {
		return false
	}
	if header.Type == "compaction" {
		return false
	}
	return len(header.Encrypted) == 0 || header.Encrypted.Kind() == 'n' || caps.SupportsEncryptedReasoning
}

func (MessageItem) sealedInputItem()    {}
func (ReasoningItem) sealedInputItem()  {}
func (ToolCallItem) sealedInputItem()   {}
func (ToolResultItem) sealedInputItem() {}
func (UnknownItem) sealedInputItem()    {}
func (CompactionItem) sealedInputItem() {}

func (TextDeltaEvent) sealedStreamEvent()      {}
func (ReasoningDeltaEvent) sealedStreamEvent() {}
func (ToolCallDeltaEvent) sealedStreamEvent()  {}
func (OutputItemEvent) sealedStreamEvent()     {}
func (ContinuationEvent) sealedStreamEvent()   {}
func (UsageEvent) sealedStreamEvent()          {}
func (CompletedEvent) sealedStreamEvent()      {}
