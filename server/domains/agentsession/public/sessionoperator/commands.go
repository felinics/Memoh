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
	// ConversationID identifies the conversation in the original customer scope.
	ConversationID string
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

// InputCommand starts a turn or appends to the active turn. Only the first
// input of a new conversation selects the initial settings.
type InputCommand struct {
	// Text contains the user's nonblank input.
	Text string
	// ProviderID is required on creation and must be zero on subsequent turns.
	ProviderID llm.ProviderID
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
	// Resume requests inference after applying the settings.
	Resume bool
	// WorkspaceID optionally binds or switches the workspace.
	WorkspaceID *string
	// WorkingDirectory optionally updates the working directory within the bound workspace.
	WorkingDirectory *string
	// ClearWorkspace removes the workspace binding when true.
	ClearWorkspace bool
}

// CompactCommand requests manual compaction of the conversation.
type CompactCommand struct {
	// Resume requests inference after compaction.
	Resume bool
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

func (*InputCommand) command()    {}
func (*ConfigCommand) command()   {}
func (*CompactCommand) command()  {}
func (*ResumeCommand) command()   {}
func (*ProgressCommand) command() {}
