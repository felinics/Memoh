package domain

import (
	"context"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

// AgentStateMachine advances one fenced turn. The caller schedules each step
// from the persisted state; control operations never start inference.
type AgentStateMachine interface {
	LlmTurn

	// State projects the current history, including outstanding tool calls.
	State(ctx context.Context) (AgentState, error)
	// Resume merges continuation intent and interrupts ordinary tools only.
	// Unchanged intent or a wait-only batch returns the head without appending.
	Resume(ctx context.Context, reason ResumeReason) (int64, error)
	// Configure merges changes into the latest snapshot before selecting a replay strategy.
	// A nil resume keeps the execution intent of that same snapshot.
	Configure(ctx context.Context, changes SettingsChanges, resume *bool) (int64, error)
}

// SettingsChanges preserves omitted options on the same target. Switching
// targets resets model-specific options unless explicitly selected again.
type SettingsChanges struct {
	// Provider selects a provider and its fixed protocol together.
	Provider *ProviderSelection
	// Model selects a model or clears the optional ACP profile.
	Model *string
	// ReasoningEffort replaces a previous thinking budget.
	ReasoningEffort *llm.ReasoningEffort
	// ServiceTier changes routing without changing reasoning depth.
	ServiceTier *llm.ServiceTier
	// ThinkingBudgetTokens replaces a previous reasoning level.
	ThinkingBudgetTokens *int
	// Cwd replaces the workspace binding. An explicit zero value clears it.
	Cwd *WorkspaceCwd
	// ACPConfigOverrides replaces all overrides. An empty map clears them.
	ACPConfigOverrides map[string]string
}

// ProviderSelection identifies the target to verify before committing a switch.
type ProviderSelection struct {
	// ID identifies the tenant or host provider.
	ID llm.ProviderID
	// Protocol distinguishes a device binding from a built-in model.
	Protocol llm.Protocol
}

// StopRequest keeps the internal failure detail separate from either audience.
type StopRequest struct {
	// Failure records the cause and optional stop command identifier.
	Failure CompletedFailurePayload
	// UserMessage, when set, is displayed but never replayed.
	UserMessage string
	// ModelMessage, when set, explains the interruption on subsequent replay.
	ModelMessage string
}
