package llmprovider

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

const messageItemType = "message"

// A tool becomes dispatchable only after the response, pending set,
// continuation and usage share one committed group.
func (s *step) commitOutput(ctx context.Context, items []llm.InputItem, result llm.StreamResult, retries int32) (int64, error) {
	parts, calls, hasFinal, err := s.collectOutput(items, result.FinishReason)
	if err != nil {
		return 0, err
	}
	parts, contID, terminalSuccess, err := appendOutputTermination(parts, calls, hasFinal, result)
	if err != nil {
		return 0, err
	}
	if c := s.nextContinuation(contID); c != nil {
		parts = append(parts, c)
	}
	log := s.requestLog(s.profile, result.Model, result.Usage, result.Elapsed, result.TTFT)
	log.Retries = retries
	closeTurn, err := s.prepareTerminalClose(ctx, terminalSuccess)
	if err != nil {
		return 0, err
	}
	res, err := s.appendGroupResult(ctx, append(parts, log), closeTurn)
	if err != nil {
		return 0, err
	}
	s.Owner.RecordCommittedGroup(res, closeTurn)
	return res.CommitIndex, nil
}

func appendOutputTermination(
	parts []domain.CommitPayload,
	calls []domain.PendingToolCall,
	hasFinal bool,
	result llm.StreamResult,
) ([]domain.CommitPayload, string, bool, error) {
	contID := result.ContinuationID
	switch result.FinishReason {
	case llm.FinishReasonToolCalls:
		if len(calls) == 0 {
			return nil, "", false, errors.New("agentcore: tool stop without complete tool calls")
		}
		return append(parts, domain.PendingToolsSnapshotPayload{Calls: calls}), contID, false, nil
	case llm.FinishReasonStop:
		if len(calls) != 0 {
			return nil, "", false, errors.New("agentcore: unexpected tool calls at final stop")
		}
		// Commentary remains eligible for another inference, however many
		// commentary steps preceded it. An empty normal stop is a success.
		if hasFinal || len(parts) == 0 {
			return append(parts, domain.CompletedSuccessPayload{}), contID, true, nil
		}
		return parts, contID, false, nil
	default:
		return appendStopFailure(parts, result.FinishReason), "", false, nil
	}
}

func (s *step) prepareTerminalClose(ctx context.Context, terminalSuccess bool) (bool, error) {
	if !terminalSuccess || s.Owner.Spec.BeforeTerminalCommit == nil {
		return false, nil
	}
	return s.Owner.Spec.BeforeTerminalCommit(ctx)
}

func (s *step) collectOutput(items []llm.InputItem, finish llm.FinishReason) ([]domain.CommitPayload, []domain.PendingToolCall, bool, error) {
	parts := make([]domain.CommitPayload, 0, len(items)+4)
	var calls []domain.PendingToolCall
	hasFinal := false
	for _, it := range items {
		switch v := it.(type) {
		case llm.ToolCallItem:
			calls = append(calls, pendingCall(v, len(parts)+len(calls)))
		case llm.MessageItem:
			var isFinal bool
			var err error
			parts, isFinal, err = appendAssistantMessage(parts, v, finish)
			if err != nil {
				return nil, nil, false, err
			}
			hasFinal = hasFinal || isFinal
		case llm.ReasoningItem:
			if p, ok := s.reasoningPayload(v); ok {
				parts = append(parts, p)
			}
		case llm.UnknownItem:
			p, isFinal, err := s.unknownPayload(v, finish)
			if err != nil {
				return nil, nil, false, err
			}
			parts = append(parts, p)
			hasFinal = hasFinal || isFinal
		default:
			return nil, nil, false, fmt.Errorf("agentcore: unsupported provider output %T", it)
		}
	}
	return parts, calls, hasFinal, nil
}

func (s *step) unknownPayload(v llm.UnknownItem, finish llm.FinishReason) (domain.CommitPayload, bool, error) {
	protocol := cmp.Or(v.Protocol, s.Settings.Protocol)
	rawUnknown := domain.WorkUnknownPayload{
		Protocol: protocol,
		Raw:      v.Raw,
	}
	isFinal := finish == llm.FinishReasonStop && isFinalUnknown(rawUnknown)
	parts, err := assistantParts(llm.MessageItem{Text: v.Text, Parts: v.Parts})
	if err != nil {
		return nil, false, err
	}
	if len(parts) == 0 {
		return rawUnknown, isFinal, nil
	}
	// The outer message owns the readable projection; keep the native
	// representation for same-origin replay without another copy of Parts.
	providerItem, err := encodeItem(llm.UnknownItem{Protocol: protocol, Raw: v.Raw})
	if err != nil {
		return nil, false, err
	}
	if isFinal {
		return domain.AssistantFinalPayload{Parts: parts, ProviderItem: providerItem}, true, nil
	}
	return domain.AssistantCommentaryPayload{Parts: parts, ProviderItem: providerItem}, false, nil
}

func appendAssistantMessage(parts []domain.CommitPayload, v llm.MessageItem, finish llm.FinishReason) ([]domain.CommitPayload, bool, error) {
	if v.Role != llm.RoleAssistant {
		return nil, false, errors.New("agentcore: invalid provider output role")
	}
	isFinal := finish == llm.FinishReasonStop && v.Phase != llm.MessagePhaseCommentary
	msgParts, err := assistantParts(v)
	if err != nil {
		return nil, false, err
	}
	if len(msgParts) == 0 && strings.TrimSpace(v.Signature) == "" {
		return parts, isFinal, nil
	}
	if !isFinal {
		return append(parts, domain.AssistantCommentaryPayload{ItemID: v.ID, Signature: v.Signature, Parts: msgParts}), false, nil
	}
	return append(parts, domain.AssistantFinalPayload{ItemID: v.ID, Signature: v.Signature, Parts: msgParts}), true, nil
}

func (s *step) reasoningPayload(v llm.ReasoningItem) (domain.ReasoningPayload, bool) {
	if s.Settings.Protocol == llm.ProtocolDeepSeekResponses {
		// Only OpenAI reasoning can carry replayable Responses ciphertext.
		v.EncryptedContent = ""
	}
	if strings.TrimSpace(v.Text) == "" &&
		strings.TrimSpace(v.EncryptedContent) == "" &&
		strings.TrimSpace(v.Signature) == "" &&
		strings.TrimSpace(v.RedactedData) == "" {
		return domain.ReasoningPayload{}, false
	}
	return domain.ReasoningPayload{
		Protocol: s.Settings.Protocol, ID: v.ID, VisibleText: v.Text,
		Signature: v.Signature, RedactedData: v.RedactedData, EncryptedContent: v.EncryptedContent,
	}, true
}

func (s *step) requestLog(profile llm.ModelProfile, model string, usage llm.Usage, elapsed, ttft time.Duration) domain.ProviderRequestLogPayload {
	model = cmp.Or(model, profile.Model.ID, s.Settings.Model)
	return domain.ProviderRequestLogPayload{
		ProviderID: s.Settings.ProviderID, Protocol: s.Settings.Protocol, Model: model,
		EndpointDigest: profile.EndpointDigest,
		PrefixDigest:   s.digest,
		InputTokens:    tokenCount(usage.InputTokens), OutputTokens: tokenCount(usage.OutputTokens), CachedTokens: tokenCount(usage.CachedTokens),
		CacheCreationTokens: tokenCount(usage.CacheCreationTokens), ReasoningTokens: tokenCount(usage.ReasoningTokens),
		TotalTokens: tokenCount(usage.TotalTokens), ContextWindowTokens: profile.Model.ContextWindow,
		DurationMS: elapsed.Milliseconds(), TTFTMS: ttft.Milliseconds(),
	}
}

// An upstream nil or negative sentinel means unknown, not zero.
func tokenCount(n *int64) *int64 {
	if n == nil || *n < 0 {
		return nil
	}
	return new(*n)
}

func usageBase(log domain.ProviderRequestLogPayload) (int64, bool) {
	count := func(n *int64) int64 {
		if n == nil {
			return 0
		}
		return *n
	}
	input, output, total := count(log.InputTokens), count(log.OutputTokens), count(log.TotalTokens)
	if input < 0 || output < 0 || total < 0 || input > math.MaxInt64-output {
		return 0, false
	}
	// Adapters may synthesize total from output alone when input is unknown.
	if input == 0 && total <= output {
		return 0, false
	}
	return max(input+output, total), true
}

func assistantParts(v llm.MessageItem) ([]domain.MessagePart, error) {
	if len(v.Parts) == 0 {
		if strings.TrimSpace(v.Text) == "" {
			return nil, nil
		}
		return []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: v.Text}}, nil
	}
	parts := make([]domain.MessagePart, 0, len(v.Parts))
	for _, p := range v.Parts {
		part, ok, err := assistantPart(p)
		if err != nil {
			return nil, err
		}
		if ok {
			parts = append(parts, part)
		}
	}
	return parts, nil
}

func assistantPart(p llm.ContentPart) (domain.MessagePart, bool, error) {
	part := domain.MessagePart{Text: p.Text, URL: p.URL, Name: p.Filename, MIMEType: p.MIMEType}
	switch p.Type {
	case llm.ContentPartTypeText:
		if strings.TrimSpace(p.Text) == "" {
			return domain.MessagePart{}, false, nil
		}
		part.Type = domain.MessagePartTypeText
	case llm.ContentPartTypeImageURL, llm.ContentPartTypeImageBase64:
		part.Type = domain.MessagePartTypeImage
	case llm.ContentPartTypeFile:
		part.Type = domain.MessagePartTypeFile
	default:
		return domain.MessagePart{}, false, errors.New("agentcore: unsupported assistant content")
	}
	if p.Data != "" {
		if strings.HasPrefix(p.Data, "data:") {
			part.URL = p.Data
		} else {
			mime := cmp.Or(strings.TrimSpace(p.MIMEType), "application/octet-stream")
			part.URL = "data:" + mime + ";base64," + p.Data
		}
	}
	return part, true, nil
}

func isFinalUnknown(p domain.WorkUnknownPayload) bool {
	var hdr struct {
		Type  string `json:"type"`
		Role  string `json:"role"`
		Phase string `json:"phase"`
	}
	if json.Unmarshal(p.Raw, &hdr) != nil {
		return false
	}
	if p.Protocol.IsResponses() {
		return hdr.Type == messageItemType && (hdr.Role == "" || hdr.Role == "assistant") && hdr.Phase != string(llm.MessagePhaseCommentary)
	}
	return p.Protocol == llm.ProtocolGeminiInteractions && hdr.Type == "model_output"
}

func appendStopFailure(parts []domain.CommitPayload, reason llm.FinishReason) []domain.CommitPayload {
	raw := string(reason)
	cause := domain.AbortReasonNonMessageStop
	var detail, notice string
	switch reason {
	case llm.FinishReasonMaxTokens:
		cause = domain.AbortReasonMaxTokens
		detail = "model output reached max_tokens limit"
		notice = "The response stopped because it reached the model's output token limit."
	case llm.FinishReasonContentFilter:
		cause = domain.AbortReasonContentFilter
		detail = "model output stopped by content_filter"
		notice = "The response was stopped by the provider's content filter."
	default:
		detail = "model stopped with incomplete finish reason"
		if raw != "" {
			detail += ": " + raw
		}
		notice = "The provider did not complete the response."
	}
	return append(parts,
		domain.TurnAbortedPayload{AbortReason: cause, Message: detail, RawStopReason: raw},
		domain.FailureNoticePayload{Message: notice},
		domain.CompletedFailurePayload{Kind: domain.FailureKindFailed, AbortReason: cause, Message: detail},
	)
}

func pendingCall(tool llm.ToolCallItem, outputIndex int) domain.PendingToolCall {
	return domain.PendingToolCall{
		InstanceID:  domain.NewToolInstanceID(),
		Kind:        domain.PendingCallKindTool,
		ItemID:      tool.ID,
		CallID:      tool.CallID,
		Name:        tool.Name,
		Arguments:   tool.Arguments,
		Signature:   tool.Signature,
		OutputIndex: new(outputIndex),
	}
}
