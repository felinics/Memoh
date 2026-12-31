package sessionoperator

import (
	"uuid"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

// Submission identifies one command in the authenticated customer's conversation.
type Submission struct {
	// TenantID must match the authenticated customer's current tenant.
	TenantID uuid.UUID
	// ActorID must match the authenticated customer.
	ActorID uuid.UUID
	// ConversationID is a caller-assigned nonzero UUID scoped to this tenant and actor.
	ConversationID string
	// MessageID is a fresh UUID for this command. Keep it across reconnects.
	MessageID string
	// ExpectedTurnClock is zero when creating a conversation, otherwise the last observed turn clock.
	ExpectedTurnClock int64
	// Action is the input or control to admit at this clock.
	Action Command
}

// Admission identifies the command accepted for execution, not its result.
type Admission struct {
	// Receipt identifies a model control independently of the turn outcome.
	Receipt *ControlReceipt
	// ConversationID identifies the conversation in the original customer scope.
	ConversationID string
	// SessionID is the session selected by the server for an opening input.
	SessionID string
	// MessageID identifies the accepted command for WatchTurn.
	MessageID string
}

// Settlement is the successful result of watching a single command.
type Settlement struct {
	// CompletedTurnClock is positive for a closed turn, which multiple commands
	// can share. Nil means the command was applied without closing a turn.
	CompletedTurnClock *int64
}

// TurnTarget identifies one parked or active turn by history revision and turn clock.
type TurnTarget struct {
	// RevertClock pins the expected history revision.
	RevertClock int64
	// TurnClock identifies the target parked or active turn clock.
	TurnClock int64
}

// Command is a non-nil pointer to one of the supported actions.
type Command interface{ command() }

// Attachment describes a validated image or file attachment on a chat message.
type Attachment struct {
	// Kind classifies the attachment as "image" or "file".
	Kind string `json:"kind"`
	// MIMEType is the validated MIME type of the attachment payload.
	MIMEType string `json:"mime_type,omitzero"`
	// Name is the sanitized display filename for the attachment.
	Name string `json:"name,omitzero"`
	// URL optionally carries an inline data URL when object storage is not used.
	URL string `json:"url,omitzero"`
	// SizeBytes is the byte length of the attachment payload.
	SizeBytes int64 `json:"size_bytes,omitzero"`
	// StorageKey is the tenant-scoped object storage key for persisted attachments.
	StorageKey string `json:"storage_key,omitzero"`
	// Detail optionally records image inspection detail ("high" or "original").
	Detail string `json:"detail,omitzero"`
}

// UploadAttachmentInput carries raw file bytes uploaded by a customer in the active tenant.
type UploadAttachmentInput struct {
	// TenantID identifies the owning tenant for object storage isolation.
	TenantID uuid.UUID
	// ActorID identifies the authenticated customer uploading the attachment.
	ActorID uuid.UUID
	// Filename is the caller-provided original filename before sanitization.
	Filename string
	// ContentType is the optional caller-declared MIME type checked against magic bytes.
	ContentType string
	// Data holds the raw attachment payload bytes.
	Data []byte
}

// AttachmentData carries downloaded attachment bytes and metadata for tenant-authorized preview.
type AttachmentData struct {
	// Data holds the raw attachment bytes returned to the caller.
	Data []byte
	// MIMEType is the validated MIME type of the attachment payload.
	MIMEType string
	// Name is the sanitized download filename for the attachment.
	Name string
}

// InputCommand starts a turn or appends to the active turn. Only the first
// input of a new conversation selects the initial settings.
type InputCommand struct {
	// Text contains the user's nonblank input.
	Text string
	// Attachments optionally carries validated image or file attachments submitted with this message.
	Attachments []Attachment
	// ProviderID is required on creation and must be zero on subsequent turns.
	ProviderID llm.ProviderID
	// RequireACP checks the provider's immutable protocol on creation and
	// replay. Both selectors identify the same opening for an ACP provider.
	RequireACP bool `json:"-"`
	// Model selects an initial catalog entry. Empty uses the provider default.
	Model string
	// ReasoningEffort optionally selects an initial reasoning level.
	ReasoningEffort *llm.ReasoningEffort
	// ServiceTier optionally selects an initial service tier.
	ServiceTier *llm.ServiceTier
	// WorkspaceID binds a workspace on creation only. It grants no access.
	WorkspaceID *string
	// WorkingDirectory requires WorkspaceID and defaults to "." when omitted.
	WorkingDirectory *string
	// ACPConfigOverrides optionally supplies initial ACP peer config overrides on creation.
	ACPConfigOverrides map[string]string
}

// ConfigCommand changes at least one setting for the conversation.
type ConfigCommand struct {
	// ProviderID selects a provider. Zero keeps the current provider.
	ProviderID llm.ProviderID
	// Model selects a model. Empty keeps the current model or uses a new provider's default.
	Model string
	// ReasoningEffort selects a reasoning level. Empty requests no change.
	ReasoningEffort llm.ReasoningEffort
	// ThinkingBudgetTokens sets the reasoning budget. Nil leaves it unspecified.
	ThinkingBudgetTokens *int
	// ServiceTier, when nil, keeps the preference for the same provider, protocol
	// and model, but resets it if any of them changes. Sending "" alone clears
	// the preference: observations show "" and subsequent requests omit service_tier.
	// "default" explicitly requests standard service. Nonempty values require
	// OpenAI Responses; other tiers must also be advertised by the selected model.
	ServiceTier *llm.ServiceTier
	// Resume decides whether inference continues after applying the settings.
	// Nil keeps the current execution intent: work that is ready for inference
	// continues and an idle conversation stays idle. False cancels such work
	// if the settings change.
	Resume *bool
	// WorkspaceID optionally binds or switches the workspace.
	WorkspaceID *string
	// WorkingDirectory optionally updates the working directory within the bound workspace.
	WorkingDirectory *string
	// ClearWorkspace removes the workspace binding when true.
	ClearWorkspace bool
	// ACPConfigOverrides optionally updates ACP peer config overrides (e.g. thought_level, mode).
	ACPConfigOverrides map[string]string
	// ReplaceACPConfigOverrides replaces existing session overrides with ACPConfigOverrides when true.
	ReplaceACPConfigOverrides bool
}

// CompactCommand requests manual compaction of the conversation.
type CompactCommand struct {
	// Resume decides whether inference continues after compaction. Nil keeps
	// the current execution intent: work that is ready for inference continues
	// and an idle conversation stays idle.
	Resume *bool
}

// ResumeCommand resumes inference without adding a user message.
type ResumeCommand struct{}

// ProgressCommand records a note without steering the conversation.
type ProgressCommand struct {
	// Text contains the nonblank progress note.
	Text string
}

// RevertRequest truncates an idle conversation back to TargetCommitIndex.
type RevertRequest struct {
	// CommandID identifies one rewind, including its optional resume.
	CommandID string
	// ConversationID is the caller's conversation UUID scoped to tenant and actor.
	ConversationID string
	// ExpectedRevertClock pins the history revision to prevent stale rewinds.
	ExpectedRevertClock int64
	// TargetCommitIndex is the last commit group to retain (>= 1).
	TargetCommitIndex int64
	// Resume starts a resume turn immediately after reverting when true.
	Resume bool
}

// ForkRequest clones an idle conversation prefix into a new independent conversation.
type ForkRequest struct {
	// ConversationID is the source conversation UUID.
	ConversationID string
	// TargetConversationID is the caller-assigned UUID for the new conversation.
	TargetConversationID string
	// ExpectedRevertClock pins the source history revision.
	ExpectedRevertClock int64
	// TargetCommitIndex optionally bounds the copied prefix. Nil forks at current head.
	TargetCommitIndex *int64
}

// ForkResult identifies the newly created conversation and its initial observation.
type ForkResult struct {
	// ConversationID is the new conversation's UUID.
	ConversationID string
	// State is the initial persisted state of the forked conversation.
	State Observation
}

// SpawnSubagentRequest delegates a task to a new direct child subagent under ParentConversationID.
type SpawnSubagentRequest struct {
	// ParentConversationID identifies the direct parent conversation owned by the caller.
	ParentConversationID string
	// ConversationID optionally sets the caller-assigned UUID for the child subagent.
	ConversationID string
	// MessageID optionally pins the idempotent UUID for the child's opening message.
	MessageID string
	// Name is the required single-line display name of the child subagent.
	Name string
	// Role optionally records a short role label for the child subagent.
	Role string
	// Text is the delegated task prompt sent as the child subagent's opening turn.
	Text string
	// ProviderID optionally overrides the parent's LLM or ACP provider selection.
	ProviderID llm.ProviderID
	// RequireACP enforces that ProviderID resolves to an ACP client provider when true.
	RequireACP bool
	// Model optionally overrides the inherited model identifier.
	Model string
	// ReasoningEffort optionally overrides the inherited reasoning effort.
	ReasoningEffort *llm.ReasoningEffort
	// ServiceTier optionally overrides the inherited service tier.
	ServiceTier *llm.ServiceTier
	// WorkspaceID optionally overrides the inherited workspace binding.
	WorkspaceID *string
	// WorkingDirectory optionally overrides the inherited working directory.
	WorkingDirectory *string
	// ACPConfigOverrides optionally overrides inherited or default ACP peer configuration options.
	ACPConfigOverrides map[string]string
}

// SpawnSubagentResponse identifies the newly created child subagent and its completion event address.
type SpawnSubagentResponse struct {
	// ConversationID is the child subagent's customer-facing conversation UUID.
	ConversationID string
	// SessionID is the child subagent's canonical external session identifier (asess_...).
	SessionID string
	// ParentConversationID is the direct parent's conversation UUID.
	ParentConversationID string
	// RootConversationID is the top-level root conversation UUID for this hierarchy.
	RootConversationID string
	// MessageID is the admitted opening message UUID for the child subagent.
	MessageID string
	// CompletionEventID is the canonical EventBus completion event address (session:<id>:complete).
	CompletionEventID string
}

func (*InputCommand) command()    {}
func (*ConfigCommand) command()   {}
func (*CompactCommand) command()  {}
func (*ResumeCommand) command()   {}
func (*ProgressCommand) command() {}
