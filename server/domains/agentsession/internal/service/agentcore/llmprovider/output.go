package llmprovider

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const messageItemType = "message"

// A tool becomes dispatchable only after the response, pending set,
// continuation and usage share one committed group.
func (s *step) commitOutput(ctx context.Context, out *output, result llm.StreamResult) (int64, error) {
	parts, calls, err := s.collectOutput(out.items, result.FinishReason)
	if err != nil {
		return 0, err
	}
	parts, contID, terminalSuccess, err := appendOutputTermination(parts, calls, result)
	if err != nil {
		return 0, err
	}
	if c := s.nextContinuation(contID); c != nil {
		parts = append(parts, c)
	}
	closeTurn, err := s.prepareTerminalClose(ctx, terminalSuccess)
	if err != nil {
		return 0, err
	}
	res, err := s.AppendGroupWithClose(ctx, commitInputs(append(parts, out.log)), nil, closeTurn)
	if err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Kind == apperr.KindInvalidInput &&
			ae.Code == public.CodeInvalidPayload && errors.Is(err, domain.ErrNativeNUL) {
			return 0, invalidNativeOutput(err)
		}
		return 0, err
	}
	s.Owner.RecordCommittedGroup(res, closeTurn)
	return res.CommitIndex, nil
}

func invalidNativeOutput(err error) error {
	return apperr.Wrap(err, apperr.KindDependency, llm.CodeUpstreamFailed, "upstream response contains an invalid native value")
}

func appendOutputTermination(
	parts []domain.CommitPayload,
	calls []domain.PendingToolCall,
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
		return append(parts, domain.CompletedSuccessPayload{}), contID, true, nil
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

func (s *step) collectOutput(items []llm.InputItem, finish llm.FinishReason) ([]domain.CommitPayload, []domain.PendingToolCall, error) {
	parts := make([]domain.CommitPayload, 0, len(items)+4)
	var calls []domain.PendingToolCall
	acceptDynamic := s.acceptsNewDynamicWaits()
	for _, it := range items {
		switch v := it.(type) {
		case llm.ToolCallItem:
			call := pendingCall(v, len(parts)+len(calls), acceptDynamic)
			if err := s.validateToolCall(call); err != nil {
				return nil, nil, fmt.Errorf("agentcore: %w", err)
			}
			calls = append(calls, call)
		case llm.MessageItem:
			var err error
			parts, err = appendAssistantMessage(parts, v, finish)
			if err != nil {
				return nil, nil, err
			}
		case llm.ReasoningItem:
			if p, ok := s.reasoningPayload(v); ok {
				parts = append(parts, p)
			}
		case llm.UnknownItem:
			p, err := s.unknownPayload(v, finish)
			if err != nil {
				return nil, nil, err
			}
			parts = append(parts, p)
		default:
			return nil, nil, fmt.Errorf("agentcore: unsupported provider output %T", it)
		}
	}
	return parts, calls, nil
}

func (s *step) unknownPayload(v llm.UnknownItem, finish llm.FinishReason) (domain.CommitPayload, error) {
	protocol := cmp.Or(v.Protocol, s.Settings.Protocol)
	rawUnknown := domain.WorkUnknownPayload{
		Protocol: protocol,
		Raw:      v.Raw,
	}
	parts, err := assistantParts(llm.MessageItem{Text: v.Text, Parts: v.Parts})
	if err != nil {
		return nil, err
	}
	if len(parts) == 0 {
		return rawUnknown, nil
	}
	// The outer message owns the readable projection; keep the native
	// representation for same-origin replay without another copy of Parts.
	providerItem, err := domain.EncodeInputItem(llm.UnknownItem{Protocol: protocol, Raw: v.Raw})
	if err != nil {
		return nil, err
	}
	if finish == llm.FinishReasonStop && isFinalUnknown(rawUnknown) {
		return domain.AssistantFinalPayload{Parts: parts, ProviderItem: providerItem}, nil
	}
	return domain.AssistantCommentaryPayload{Parts: parts, ProviderItem: providerItem}, nil
}

func estimateAssistantOutput(parts []domain.MessagePart, providerItem []byte) int64 {
	items := make([]llm.ContentPart, len(parts))
	for i, p := range parts {
		part := llm.ContentPart{Text: p.Text, Filename: p.Name}
		switch p.Type {
		case domain.MessagePartTypeText:
			part.Type = llm.ContentPartTypeText
		case domain.MessagePartTypeImage:
			part.Type = llm.ContentPartTypeImageURL
		default:
			part.Type = llm.ContentPartTypeFile
		}
		items[i] = part
	}
	preview := estimateItem(llm.MessageItem{Parts: items})
	if item, ok := decodeProviderUnknown(providerItem); ok {
		return max(preview, estimateResponses(item))
	}
	return preview
}

func appendAssistantMessage(parts []domain.CommitPayload, v llm.MessageItem, finish llm.FinishReason) ([]domain.CommitPayload, error) {
	if v.Role != llm.RoleAssistant {
		return nil, errors.New("agentcore: invalid provider output role")
	}
	msgParts, err := assistantParts(v)
	if err != nil {
		return nil, err
	}
	if len(msgParts) == 0 && strings.TrimSpace(v.Signature) == "" {
		return parts, nil
	}
	if finish != llm.FinishReasonStop || v.Phase == llm.MessagePhaseCommentary {
		return append(parts, domain.AssistantCommentaryPayload{ItemID: v.ID, Signature: v.Signature, Parts: msgParts}), nil
	}
	return append(parts, domain.AssistantFinalPayload{ItemID: v.ID, Signature: v.Signature, Parts: msgParts}), nil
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

func (s *step) requestLog(profile llm.ModelProfile, response llm.StreamResult, digest string) domain.ProviderRequestLogPayload {
	model := cmp.Or(response.Model, profile.Model.ID, s.Settings.Model)
	usage := response.Usage
	return domain.ProviderRequestLogPayload{
		ProviderID: s.Settings.ProviderID, Protocol: s.Settings.Protocol, Model: model,
		EndpointDigest: profile.EndpointDigest,
		PrefixDigest:   digest,
		InputTokens:    tokenCount(usage.InputTokens), OutputTokens: tokenCount(usage.OutputTokens), CachedTokens: tokenCount(usage.CachedTokens),
		CacheCreationTokens: tokenCount(usage.CacheCreationTokens), ReasoningTokens: tokenCount(usage.ReasoningTokens),
		TotalTokens: tokenCount(usage.TotalTokens), ContextWindowTokens: profile.Model.ContextWindow,
		DurationMS: response.Elapsed.Milliseconds(), TTFTMS: response.TTFT.Milliseconds(),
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
	// Output alone does not establish how much context the prompt consumed.
	if input == 0 && total <= output {
		return 0, false
	}
	if !usageCoversOutput(log) {
		return input, true
	}
	return max(input+output, total), true
}

// Some adapters synthesize total from the input alone. In that case the
// response and its tool manifest still need a local estimate.
func usageCoversOutput(log domain.ProviderRequestLogPayload) bool {
	if log.InputTokens == nil || *log.InputTokens == 0 || log.OutputTokens != nil {
		return true
	}
	if log.TotalTokens == nil || *log.TotalTokens <= *log.InputTokens {
		return false
	}
	return log.ReasoningTokens == nil || *log.TotalTokens-*log.InputTokens >= *log.ReasoningTokens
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
	if _, ok := p.FileMediaType(); !ok {
		return domain.MessagePart{}, false, errors.New("agentcore: inconsistent assistant media type")
	}
	part := domain.MessagePart{Text: p.Text, URL: partURL(p), Name: p.Filename, MIMEType: p.MIMEType}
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
		switch p.MediaType {
		case mediaKindAudio:
			part.Metadata = []byte(`{"media_type":"audio"}`)
		case mediaKindVideo:
			part.Metadata = []byte(`{"media_type":"video"}`)
		}
	default:
		return domain.MessagePart{}, false, errors.New("agentcore: unsupported assistant content")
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
	var detail string
	switch reason {
	case llm.FinishReasonMaxTokens:
		cause = domain.AbortReasonMaxTokens
		detail = "model output reached max_tokens limit"
	case llm.FinishReasonContentFilter:
		cause = domain.AbortReasonContentFilter
		detail = "model output stopped by content_filter"
	default:
		detail = "model stopped with incomplete finish reason"
		if raw != "" {
			detail += ": " + raw
		}
	}
	return append(parts,
		domain.TurnAbortedPayload{AbortReason: cause, Message: detail, RawStopReason: raw},
		domain.CompletedFailurePayload{Kind: domain.FailureKindFailed, AbortReason: cause, Message: detail},
	)
}

func (s *step) acceptsNewDynamicWaits() bool {
	if s.Owner != nil && s.Owner.Spec.AcceptNewDynamicWaits != nil {
		return s.Owner.Spec.AcceptNewDynamicWaits()
	}
	return true
}

func (s *step) validateToolCall(call domain.PendingToolCall) error {
	// Unknown ordinary tools still settle as unsupported. Workspace calls
	// must match this request's offer, even if access has since returned.
	if call.Kind == domain.PendingCallKindTool {
		return call.Kind.ValidateStoredArguments(call.Arguments)
	}
	isAwait := call.Kind == domain.PendingCallKindAwaitEvent
	eventWait := isAwait && call.IsEventAwait()
	if !slices.ContainsFunc(s.tools, func(tool llm.ToolDefinition) bool {
		return tool.Name == call.Name && (!isAwait || eventWait || strings.Contains(string(tool.Parameters), `"execution_id"`))
	}) {
		if eventWait {
			return errors.New("await_event tool was not offered in this request")
		}
		return errors.New("workspace tool was not offered in this request")
	}
	if isAwait {
		return nil
	}
	return call.Kind.ValidateStoredArguments(call.Arguments)
}

func pendingCall(tool llm.ToolCallItem, outputIndex int, acceptNewDynamicWaits bool) domain.PendingToolCall {
	// Only the worker can bind a dispatch or register a wait. Arguments stay
	// on the provider descriptor, even when they contain runtime field names.
	call := domain.PendingToolCall{
		InstanceID:  domain.NewToolInstanceID(),
		Kind:        domain.ToolKind(tool.Name),
		ItemID:      tool.ID,
		CallID:      tool.CallID,
		Name:        tool.Name,
		Arguments:   tool.Arguments,
		Signature:   tool.Signature,
		OutputIndex: new(outputIndex),
	}
	if tool.Name != domain.AwaitEventToolName {
		return call
	}
	if domain.HasExecutionIDArg(tool.Arguments) {
		return call
	}
	parsed, err := domain.ParseAwaitEventArgs(tool.Arguments)
	if err != nil {
		// Keep syntax-invalid await_event as an ordinary tool call so the commit group
		// succeeds and settles deterministically with field-level structured error JSON.
		call.Kind = domain.PendingCallKindTool
		return call
	}
	// Pin admission of newly issued dynamic waits at primary snapshot commit time:
	// when dynamic events are disabled or draining, keep the call on the ordinary
	// tool path so recovery preserves the rejection instead of entering AwaitPending.
	if len(parsed.Events) > 0 && !acceptNewDynamicWaits {
		call.Kind = domain.PendingCallKindTool
		return call
	}
	meta, err := domain.EncodeAwaitMeta(domain.AwaitMeta{
		EventIDs: parsed.EventIDs(),
		Message:  parsed.Message,
	})
	if err != nil {
		return call
	}
	call.Kind = domain.PendingCallKindAwaitEvent
	call.TimeoutDuration = time.Duration(parsed.Timeout) * time.Second
	call.AwaitMeta = meta
	return call
}
