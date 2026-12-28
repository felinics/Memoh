// Package turnview projects committed history and transient output into customer events.
package turnview

import (
	"context"
	"strings"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func AnchorContent(record domain.CommitRecord) op.ItemContent {
	switch p := record.Payload.(type) {
	case domain.AskUserAnsweredPayload:
		if item, ok := p.HistoryAnswer(CustomerMessageID(record.SourceEventID)); ok {
			return item
		}
	case domain.SchedulePayload:
		// The firing source is internal, not a client command receipt.
		return op.UserMessage{Text: p.Message}
	case domain.UserMessagePayload:
		if text := messageText(p.Parts); text != "" {
			return op.UserMessage{MessageID: CustomerMessageID(record.SourceEventID), Text: text}
		}
	case domain.AssistantCommentaryPayload:
		if text := messageText(p.Parts); text != "" {
			return op.Commentary(text)
		}
	case domain.AssistantFinalPayload:
		if text := messageText(p.Parts); text != "" {
			return op.FinalText(text)
		}
	case domain.ProgressNotePayload:
		return op.Progress(p.Message)
	case domain.FailureNoticePayload:
		return op.FailureNotice(p.Message)
	case domain.CompletedSuccessPayload:
		return op.OutcomeSuccess
	case domain.CompletedFailurePayload:
		return FailureOutcome(p)
	}
	// Signatures and model-facing details are not separate chat rows.
	return nil
}

// FailureNotice reads the customer notice from the same group, never the internal failure message.
func FailureNotice(ctx context.Context, st *store.Store, r db.Reader, record domain.CommitRecord) (string, error) {
	group, err := st.GetCommitExact(ctx, r, store.GetCommitExactParams{
		TenantID: record.TenantID, SessionID: record.SessionID, CommitIndex: record.CommitIndex,
	})
	if err != nil {
		return "", err
	}
	for _, part := range group {
		if notice, ok := part.Payload.(domain.FailureNoticePayload); ok {
			return notice.Message, nil
		}
	}
	return "", nil
}

func FailureOutcome(failure domain.CompletedFailurePayload) op.Outcome {
	if failure.Kind == domain.FailureKindCancelled {
		return op.OutcomeCancelled
	}
	switch failure.AbortReason {
	case domain.AbortReasonInterrupted:
		return op.OutcomeInterrupted
	case domain.AbortReasonDeadlineExceeded:
		return op.OutcomeDeadlineExceeded
	case domain.AbortReasonUpstreamFailed:
		return op.OutcomeUpstreamFailed
	case domain.AbortReasonRequestLimit:
		return op.OutcomeRequestLimit
	case domain.AbortReasonToolLimit:
		return op.OutcomeToolLimit
	case domain.AbortReasonMaxTokens:
		return op.OutcomeMaxTokens
	case domain.AbortReasonContentFilter:
		return op.OutcomeContentFilter
	case domain.AbortReasonNonMessageStop:
		return op.OutcomeIncomplete
	default:
		return op.OutcomeFailed
	}
}

func VisibleCall(call domain.PendingToolCall) op.Tool {
	out := op.Tool{
		InstanceID:    call.InstanceID,
		Name:          call.Name,
		ArgumentsJSON: string(call.Arguments),
	}
	if call.IsAwaitCall() && call.TimeoutAt != nil && !call.TimeoutAt.IsZero() {
		deadline := call.TimeoutAt.UTC()
		out.TimeoutAt = &deadline
	}
	return out
}

// VisibleSettledCall projects a completed tool call without transient pending timeout metadata.
func VisibleSettledCall(call domain.PendingToolCall, result domain.ToolResult) op.Tool {
	out := VisibleCall(call)
	out.TimeoutAt = nil
	out.ResultJSON = string(result.Output)
	out.IsError = result.IsError
	return out
}

// ErrorCode classifies immediate and recovered outcomes alike, without
// forwarding provider diagnostics to Redis.
func ErrorCode(outcome op.Outcome) string {
	switch outcome {
	case op.OutcomeSuccess:
		return ""
	case op.OutcomeCancelled:
		return apperr.CodeRPCCanceled
	case op.OutcomeDeadlineExceeded:
		return apperr.CodeRPCDeadlineExceeded
	case op.OutcomeRequestLimit:
		return public.CodeRequestLimit
	case op.OutcomeToolLimit:
		return public.CodeToolLimit
	case op.OutcomeInterrupted:
		return "agentcore.interrupted"
	case op.OutcomeMaxTokens:
		return "agentcore.max_tokens"
	case op.OutcomeContentFilter:
		return "agentcore.content_filter"
	case op.OutcomeIncomplete:
		return "agentcore.incomplete"
	case op.OutcomeUpstreamFailed:
		return llm.CodeUpstreamFailed
	default:
		return "agentcore.turn_failed"
	}
}

// CustomerMessageID returns value normalized as a canonical non-nil customer UUID,
// or an empty string for internal prefixed control or owner identifiers.
func CustomerMessageID(value string) string {
	if id, err := uuid.Parse(value); err == nil && id != uuid.Nil() {
		return id.String()
	}
	return ""
}

func messageText(parts []domain.MessagePart) string {
	var text strings.Builder
	for _, part := range parts {
		if part.Type == domain.MessagePartTypeText {
			text.WriteString(part.Text)
		}
	}
	return text.String()
}
