// Package sessionoperator defines customer commands and observations for agent sessions.
package sessionoperator

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
)

// Service accepts work for a customer. The tenant and actor must match the
// authenticated customer on every call. Disconnecting never stops a turn.
type Service interface {
	// SubmitControl admits one input or control. A receipt does not prove execution.
	// A nonempty admission with an error means dispatch failed after admission.
	// If the result is uncertain, watch the original message rather than submitting again.
	SubmitControl(ctx context.Context, req Submission) (Admission, error)
	// WatchTurn reads output after an exclusive offset and waits for the named
	// command's result. It never submits work. Only a nil error confirms success.
	// A failed command identifies the watched ID in the settled_message_id error
	// field. An observation error without that receipt does not settle the command.
	WatchTurn(ctx context.Context, tenant, actor uuid.UUID, conversation, message, after string, emit func(Event) error) (Settlement, error)
	// StopTurn cancels the named turn, or fails it with a caller-supplied message.
	StopTurn(ctx context.Context, tenant, actor uuid.UUID, conversation, message string, failure *string) error
	// StopTurnTarget cancels or explicitly fails one parked or active turn identified by revision and turn clock.
	StopTurnTarget(ctx context.Context, tenant, actor uuid.UUID, conversation string, target TurnTarget, failure *string) error
	// GetConversation reads a history window, checked input receipts and current state.
	GetConversation(ctx context.Context, tenant, actor uuid.UUID, req ConversationRequest) (Conversation, error)
	// GetChatWork expands a bounded span referenced by a visible history item.
	GetChatWork(ctx context.Context, tenant, actor uuid.UUID, req WorkRequest) (WorkPage, error)
	// RevertConversation truncates an idle conversation back to a previous commit group.
	RevertConversation(ctx context.Context, tenant, actor uuid.UUID, req RevertRequest) (Observation, error)
	// ForkConversation clones an idle conversation prefix into a new conversation.
	ForkConversation(ctx context.Context, tenant, actor uuid.UUID, req ForkRequest) (ForkResult, error)
	// CancelPendingInput removes one unconsumed queued user message from the active turn queue.
	CancelPendingInput(ctx context.Context, tenant, actor uuid.UUID, conversation, message string) (bool, error)
	// RenameConversation sets or clears a custom title for an owned conversation.
	RenameConversation(ctx context.Context, tenant, actor uuid.UUID, conversation, title string) error
	// SetConversationArchived archives or unarchives an owned conversation.
	SetConversationArchived(ctx context.Context, tenant, actor uuid.UUID, conversation string, archived bool) error
	// DeleteConversation permanently deletes an idle owned conversation.
	DeleteConversation(ctx context.Context, tenant, actor uuid.UUID, conversation string) error
	// UploadAttachment validates and stores one image or file attachment for the active tenant.
	UploadAttachment(ctx context.Context, in UploadAttachmentInput) (Attachment, error)
	// GetAttachment downloads a tenant-owned attachment or workspace media image by storage_key.
	GetAttachment(ctx context.Context, tenant, actor uuid.UUID, storageKey string) (AttachmentData, error)
	// SpawnSubagent creates a direct child subagent under an owned parent conversation and admits its initial task.
	SpawnSubagent(ctx context.Context, tenant, actor uuid.UUID, req SpawnSubagentRequest) (SpawnSubagentResponse, error)
	// Observer binds subsequent directory and history reads to the current customer.
	Observer(ctx context.Context, tenant, actor uuid.UUID) (Observer, error)
}

// Observer binds a customer's directory and conversation reads to the original
// tenant and actor. Each call needs its own matching authenticated context.
type Observer interface {
	// AwaitEvent performs a bounded, read-only poll without admitting work.
	AwaitEvent(ctx context.Context, conversation string, events []string, timeout *int64) (EventPoll, error)
	// SessionSQL returns the public query model or a bounded JSON query receipt.
	SessionSQL(ctx context.Context, schema bool, query string) ([]byte, error)
	// ListConversations pages through this customer's conversations using an opaque token.
	ListConversations(ctx context.Context, pageSize int32, token string) (ConversationPage, error)
	// ListConversationsFiltered pages through this customer's conversations, optionally including archived ones.
	ListConversationsFiltered(ctx context.Context, pageSize int32, token string, includeArchived bool) (ConversationPage, error)
	// ListConversationsByParent pages through either top-level root conversations (empty parentConversationID)
	// or direct child subagents of parentConversationID.
	ListConversationsByParent(ctx context.Context, pageSize int32, token string, includeArchived bool, parentConversationID string) (ConversationPage, error)
	// Observe emits replacement snapshots, starting with the current state.
	Observe(ctx context.Context, conversation string, emit func(Observation) error) error
	// State reads one observation without subscribing to further changes.
	State(ctx context.Context, conversation string) (Observation, error)
	// ControlResult looks up the original command, never the current settings.
	ControlResult(ctx context.Context, conversation, kind, commandID string, revision *int64) (ControlReceipt, error)
	// Index returns folded history before an exclusive position, optionally checking the revert clock.
	Index(ctx context.Context, conversation string, expected *int64, before *public.CommitPos, pageSize int32) (IndexPage, error)
	// History pages by whole groups, returning records in chronological order.
	History(ctx context.Context, q HistoryRange, fromEnd bool, pageSize int32) (HistoryPage, error)
	// Count includes all matching parts, even those without a visible message.
	Count(ctx context.Context, q HistoryRange) (HistoryHead, int64, error)
	// Usage sums all model requests within the selected bounds.
	Usage(ctx context.Context, q HistoryRange) (HistoryHead, ConversationUsage, error)
}
