package wire

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tmaxmax/go-sse"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

type chatCompletionsRequest struct {
	Model           string             `json:"model"`
	Messages        []chatMessage      `json:"messages"`
	Tools           []chatToolDef      `json:"tools,omitzero"`
	Stream          bool               `json:"stream"`
	StreamOptions   *chatStreamOptions `json:"stream_options,omitzero"`
	MaxTokens       int                `json:"max_tokens,omitzero"`
	Temperature     *float64           `json:"temperature,omitempty"`
	ReasoningEffort string             `json:"reasoning_effort,omitzero"`
}

type chatStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatMessage struct {
	Role             string         `json:"role"`
	Content          any            `json:"content,omitzero"`
	ReasoningContent string         `json:"reasoning_content,omitzero"`
	ToolCalls        []chatToolCall `json:"tool_calls,omitzero"`
	ToolCallID       string         `json:"tool_call_id,omitzero"`
}

type chatToolDef struct {
	Type     string           `json:"type"`
	Function chatFunctionSpec `json:"function"`
}

type chatFunctionSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitzero"`
	Parameters  jsontext.Value `json:"parameters,omitzero"`
}

type chatToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function chatFunctionCall `json:"function"`
}

type chatFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type chatToolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string         `json:"name"`
		Arguments jsontext.Value `json:"arguments"`
	} `json:"function"`
}

type chatSSEChunk struct {
	Error   *errorBody `json:"error"`
	Choices []struct {
		Delta struct {
			Content          string              `json:"content"`
			Refusal          string              `json:"refusal"`
			ReasoningContent string              `json:"reasoning_content"`
			ToolCalls        []chatToolCallDelta `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *chatUsage `json:"usage"`
}

type chatUsage struct {
	PromptTokens         *int64 `json:"prompt_tokens"`
	CompletionTokens     *int64 `json:"completion_tokens"`
	TotalTokens          *int64 `json:"total_tokens"`
	PromptCacheHitTokens *int64 `json:"prompt_cache_hit_tokens"`
	PromptTokensDetails  *struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens *int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

type chatToolAccumulator struct {
	callID string
	name   string
	args   strings.Builder
}

type chatStreamState struct {
	responseStarted bool
	text            strings.Builder
	reasoning       strings.Builder
	toolCalls       map[int]*chatToolAccumulator
	finishReason    llm.FinishReason
	usage           llm.Usage
	hasUsage        bool
	sawRefusal      bool
}

func (e *Executor) streamChatCompletions(
	ctx context.Context,
	target domain.ResolvedTarget,
	req llm.StreamRequest,
	onEvent func(llm.StreamEvent) error,
) (llm.StreamResult, error) {
	payload, err := buildChatCompletionsRequest(target.Capabilities, req)
	if err != nil {
		return llm.StreamResult{}, err
	}
	start := time.Now()
	resp, err := e.doJSONPost(ctx, target, responsesURL(target.Endpoint.BaseURL, "/chat/completions"), openAIHeaders(target), payload, false)
	if err != nil {
		return llm.StreamResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	state := &chatStreamState{
		toolCalls: make(map[int]*chatToolAccumulator),
	}
	ttft, done, streamErr := e.readSSEStream(ctx, llm.ProtocolChatCompletions, resp.Body, start, &state.responseStarted, state.handleEvent, onEvent)
	if streamErr == nil {
		if !done && state.finishReason == "" {
			streamErr = streamTruncatedError(llm.ProtocolChatCompletions, "chat completions stream ended before finish_reason or [DONE]")
		} else if err := state.finalize(onEvent); err != nil {
			streamErr = classifyStreamFailure(ctx, llm.ProtocolChatCompletions, err, false, state.responseStarted)
		}
	}
	res := llm.StreamResult{Model: req.Model, Usage: state.usage, TTFT: ttft, Elapsed: time.Since(start)}
	if streamErr != nil {
		return res, streamErr
	}
	res.FinishReason = state.finishReason
	return res, nil
}

func (chunk chatSSEChunk) madeProgress() bool {
	if len(chunk.Choices) == 0 {
		return false
	}
	choice := chunk.Choices[0]
	delta := choice.Delta
	if choice.FinishReason != "" || delta.Content != "" || delta.ReasoningContent != "" || delta.Refusal != "" {
		return true
	}
	return slices.ContainsFunc(delta.ToolCalls, func(call chatToolCallDelta) bool {
		return call.ID != "" || call.Function.Name != "" || len(call.Function.Arguments) > 2
	})
}

func (s *chatStreamState) handleEvent(ev sse.Event, progress streamProgress, onEvent func(llm.StreamEvent) error) error {
	if ev.Data == sseDoneToken {
		return errStreamDone
	}
	var chunk chatSSEChunk
	if err := json.Unmarshal([]byte(ev.Data), &chunk); err != nil {
		return err
	}
	if progress != nil && chunk.madeProgress() {
		progress()
	}
	if chunk.Usage != nil {
		s.usage = mapChatUsage(chunk.Usage)
		s.hasUsage = true
	}
	if chunk.Error != nil {
		return streamProtocolError(llm.ProtocolChatCompletions, chunk.Error, errorClassificationCtx{
			responseStarted: s.responseStarted || len(chunk.Choices) > 0,
		})
	}
	s.responseStarted = true
	if len(chunk.Choices) == 0 {
		return nil
	}
	delta := chunk.Choices[0].Delta
	return s.handleChoice(chunk.Choices[0].FinishReason, delta.ReasoningContent, delta.Content, delta.Refusal, delta.ToolCalls, onEvent)
}

func (s *chatStreamState) handleChoice(
	finishReason, reasoningDelta, contentDelta, refusalDelta string,
	toolCalls []chatToolCallDelta,
	onEvent func(llm.StreamEvent) error,
) error {
	stopped := s.finishReason == llm.FinishReasonStop
	if finishReason != "" {
		reason := normalizeChatFinishReason(finishReason)
		if s.finishReason != "" && s.finishReason != reason {
			return protocolViolationError(llm.ProtocolChatCompletions, "chat completions stream carried conflicting finish reasons", s.responseStarted)
		}
		s.finishReason = reason
		if finishReason == wireRefusal {
			s.sawRefusal = true
		}
	}
	if reasoningDelta != "" {
		s.reasoning.WriteString(reasoningDelta)
		if err := onEvent(llm.ReasoningDeltaEvent{OutputIndex: 0, Text: reasoningDelta}); err != nil {
			return err
		}
	}
	if contentDelta != "" {
		s.text.WriteString(contentDelta)
		if err := onEvent(llm.TextDeltaEvent{OutputIndex: 1, Text: contentDelta}); err != nil {
			return err
		}
	}
	if refusalDelta != "" {
		s.sawRefusal = true
		s.text.WriteString(refusalDelta)
		if err := onEvent(llm.TextDeltaEvent{OutputIndex: 1, Text: refusalDelta}); err != nil {
			return err
		}
	}
	return s.handleToolCallDeltas(toolCalls, stopped, onEvent)
}

func (acc *chatToolAccumulator) empty() bool {
	return acc == nil || acc.callID == "" && acc.name == "" && acc.args.Len() == 0
}

func (s *chatStreamState) handleToolCallDeltas(deltas []chatToolCallDelta, stopped bool, onEvent func(llm.StreamEvent) error) error {
	for _, tc := range deltas {
		if tc.Index < 0 {
			return protocolViolationError(llm.ProtocolChatCompletions, "negative tool call index", s.responseStarted)
		}
		acc := s.toolCalls[tc.Index]
		if stopped && acc.empty() {
			return protocolViolationError(llm.ProtocolChatCompletions, "new tool call after stop", s.responseStarted)
		}
		if acc == nil {
			acc = &chatToolAccumulator{}
			s.toolCalls[tc.Index] = acc
		}
		if tc.ID != "" {
			if acc.callID != "" && tc.ID != acc.callID {
				return invalidToolCallError(llm.ProtocolChatCompletions, fmt.Sprintf("upstream tool call index %d changed id from %q to %q", tc.Index, acc.callID, tc.ID))
			}
			acc.callID = tc.ID
		}
		if tc.Function.Name != "" {
			if acc.name != "" && tc.Function.Name != acc.name {
				return invalidToolCallError(llm.ProtocolChatCompletions, fmt.Sprintf("upstream tool call index %d changed name", tc.Index))
			}
			acc.name = tc.Function.Name
		}
		argDelta, err := decodeJSONStringArg(llm.ProtocolChatCompletions, acc.name, tc.Function.Arguments, true)
		if err != nil {
			return err
		}
		if argDelta != "" {
			acc.args.WriteString(argDelta)
		}
		if err := onEvent(llm.ToolCallDeltaEvent{
			CallID:         acc.callID,
			ToolName:       acc.name,
			ArgumentsDelta: argDelta,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *chatStreamState) resolveTerminalState() error {
	if s.finishReason == llm.FinishReasonToolCalls && len(s.toolCalls) == 0 {
		return protocolViolationError(llm.ProtocolChatCompletions, "tool_calls finish without a tool call", s.responseStarted)
	}
	if s.sawRefusal && len(s.toolCalls) > 0 && !isToolInputCutoff(s.finishReason) {
		return protocolViolationError(llm.ProtocolChatCompletions, "chat completions output combined refusal with tool calls", s.responseStarted)
	}
	if s.sawRefusal && (s.finishReason == "" || s.finishReason == llm.FinishReasonStop) {
		s.finishReason = llm.FinishReasonContentFilter
	}
	s.finishReason = normalizeTerminalFinishReason(s.finishReason, len(s.toolCalls) > 0)
	return nil
}

func (s *chatStreamState) finalize(onEvent func(llm.StreamEvent) error) error {
	if err := s.resolveTerminalState(); err != nil {
		return err
	}
	toolItems, err := s.materializeToolCalls()
	if err != nil {
		return err
	}
	if s.reasoning.Len() > 0 {
		if err := onEvent(llm.OutputItemEvent{Item: llm.ReasoningItem{Text: s.reasoning.String()}}); err != nil {
			return err
		}
	}
	if s.text.Len() > 0 {
		if err := onEvent(llm.OutputItemEvent{Item: llm.MessageItem{Role: llm.RoleAssistant, Text: s.text.String()}}); err != nil {
			return err
		}
	}
	for _, tc := range toolItems {
		if err := onEvent(llm.OutputItemEvent{Item: tc}); err != nil {
			return err
		}
	}
	return emitCompletion(onEvent, s.finishReason, s.usage, s.hasUsage)
}

func (s *chatStreamState) materializeToolCalls() ([]llm.ToolCallItem, error) {
	if len(s.toolCalls) == 0 {
		return nil, nil
	}
	indices := make([]int, 0, len(s.toolCalls))
	for idx := range s.toolCalls {
		indices = append(indices, idx)
	}
	slices.Sort(indices)
	items := make([]llm.ToolCallItem, 0, len(indices))
	seenIDs := make(map[string]struct{}, len(indices))
	cutoff := isToolInputCutoff(s.finishReason)
	for _, idx := range indices {
		acc := s.toolCalls[idx]
		if err := validateToolCallIdentity(llm.ProtocolChatCompletions, acc.callID, acc.name); err != nil {
			if cutoff {
				continue
			}
			return nil, err
		}
		if _, dup := seenIDs[acc.callID]; dup {
			return nil, duplicateToolCallIDError(llm.ProtocolChatCompletions, acc.callID)
		}
		seenIDs[acc.callID] = struct{}{}
		if cutoff {
			continue
		}
		args, err := parseUpstreamToolArgs(llm.ProtocolChatCompletions, acc.name, acc.args.String())
		if err != nil {
			return nil, err
		}
		items = append(items, llm.ToolCallItem{
			CallID:    acc.callID,
			Name:      acc.name,
			Arguments: args,
		})
	}
	return items, nil
}

func buildChatCompletionsRequest(caps llm.ProviderCapabilities, req llm.StreamRequest) (chatCompletionsRequest, error) {
	msgs, err := encodeChatMessages(caps.SupportsDeveloperRole, req.SystemPrompt, req.Input)
	if err != nil {
		return chatCompletionsRequest{}, err
	}
	out := chatCompletionsRequest{
		Model:           req.Model,
		Messages:        msgs,
		Stream:          true,
		StreamOptions:   &chatStreamOptions{IncludeUsage: true},
		MaxTokens:       req.MaxOutputTokens,
		Temperature:     req.Temperature,
		ReasoningEffort: string(domain.WireEffortLevel(llm.ProtocolChatCompletions, req.ReasoningEffort)),
	}
	for _, t := range req.Tools {
		params, paramErr := validateToolSchemaObject(t.Parameters, t.Name)
		if paramErr != nil {
			return chatCompletionsRequest{}, paramErr
		}
		out.Tools = append(out.Tools, chatToolDef{
			Type: wireTypeFunction,
			Function: chatFunctionSpec{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  params,
			},
		})
	}
	return out, nil
}

func encodeChatMessages(supportsDeveloperRole bool, systemPrompt string, items []llm.InputItem) ([]chatMessage, error) {
	msgs := make([]chatMessage, 0, len(items)+1)
	if strings.TrimSpace(systemPrompt) != "" {
		msgs = append(msgs, chatMessage{Role: wireRoleSystem, Content: systemPrompt})
	}
	var pendingAssistant *chatMessage
	for _, rawItem := range items {
		var err error
		msgs, pendingAssistant, err = appendChatItem(supportsDeveloperRole, msgs, pendingAssistant, rawItem)
		if err != nil {
			return nil, err
		}
	}
	if pendingAssistant != nil {
		msgs = append(msgs, *pendingAssistant)
	}
	return msgs, nil
}

func appendChatItem(
	supportsDeveloperRole bool,
	msgs []chatMessage,
	pendingAssistant *chatMessage,
	rawItem llm.InputItem,
) ([]chatMessage, *chatMessage, error) {
	flush := func() {
		if pendingAssistant != nil {
			msgs = append(msgs, *pendingAssistant)
			pendingAssistant = nil
		}
	}
	switch item := rawItem.(type) {
	case llm.ReasoningItem:
		if item.Text != "" {
			pendingAssistant = ensureAssistantMessage(pendingAssistant)
			pendingAssistant.ReasoningContent += item.Text
		}
	case llm.MessageItem:
		return appendChatMessageItem(supportsDeveloperRole, msgs, pendingAssistant, item)
	case llm.ToolCallItem:
		args, err := validateRequestToolArgs(item.Arguments, item.CallID)
		if err != nil {
			return nil, nil, err
		}
		pendingAssistant = ensureAssistantMessage(pendingAssistant)
		pendingAssistant.ToolCalls = append(pendingAssistant.ToolCalls, chatToolCall{
			ID:   item.CallID,
			Type: wireTypeFunction,
			Function: chatFunctionCall{
				Name:      item.Name,
				Arguments: string(args),
			},
		})
	case llm.ToolResultItem:
		toolMsg, err := encodeChatToolResult(item)
		if err != nil {
			return nil, nil, err
		}
		flush()
		msgs = append(msgs, toolMsg)
	case llm.UnknownItem:
		if err := rejectIncompatibleSameProtocolUnknown(item, llm.ProtocolChatCompletions); err != nil {
			return nil, nil, err
		}
	default:
		return nil, nil, invalidInputItemError()
	}
	return msgs, pendingAssistant, nil
}

func encodeChatToolResult(item llm.ToolResultItem) (chatMessage, error) {
	var content any = item.Output
	if len(item.Parts) > 0 {
		if err := validateChatExternalFiles(item.Parts); err != nil {
			return chatMessage{}, err
		}
		content = encodeChatContentParts(item.Parts)
	}
	return chatMessage{
		Role:       "tool",
		ToolCallID: item.CallID,
		Content:    content,
	}, nil
}

func validateChatExternalFiles(parts []llm.ContentPart) error {
	for _, p := range parts {
		if p.IsExternalFile() {
			return apperr.FieldError(
				llm.CodeProviderInvalidInput,
				"chat completions messages do not support external file URLs",
				"input.parts",
				apperr.ViolationNotAllowed,
				"use inline file data or a file ID instead of a URL",
			)
		}
	}
	return nil
}

func appendChatMessageItem(
	supportsDeveloperRole bool,
	msgs []chatMessage,
	pendingAssistant *chatMessage,
	item llm.MessageItem,
) ([]chatMessage, *chatMessage, error) {
	parts := effectiveMessageParts(item)
	if err := validateChatExternalFiles(parts); err != nil {
		return nil, nil, err
	}
	if item.Role == llm.RoleAssistant {
		pendingAssistant = ensureAssistantMessage(pendingAssistant)
		pendingAssistant.Content = mergeChatAssistantContent(pendingAssistant.Content, parts)
		return msgs, pendingAssistant, nil
	}
	if pendingAssistant != nil {
		msgs = append(msgs, *pendingAssistant)
	}
	nonText := hasNonTextParts(parts)
	role := wireRoleUser
	switch {
	case item.Role == llm.RoleDeveloper && supportsDeveloperRole:
		role = wireRoleDeveloper
	case item.Role == llm.RoleDeveloper && nonText:
		return nil, nil, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"developer message with non-text parts cannot be translated to system role",
			"input.parts",
			apperr.ViolationNotAllowed,
			"system_for_developer only supports plain-text developer messages",
		)
	case item.Role == llm.RoleDeveloper:
		role = wireRoleSystem
	}
	var content any = joinTextParts(parts)
	if nonText {
		content = encodeChatContentParts(parts)
	}
	return append(msgs, chatMessage{Role: role, Content: content}), nil, nil
}

func mergeChatAssistantContent(existing any, parts []llm.ContentPart) any {
	if !hasNonTextParts(parts) {
		if prevParts, ok := existing.([]map[string]any); ok {
			return append(prevParts, encodeChatContentParts(parts)...)
		}
		prev, _ := existing.(string)
		return prev + joinTextParts(parts)
	}
	var out []map[string]any
	switch prev := existing.(type) {
	case string:
		if prev != "" {
			out = append(out, map[string]any{wireKeyType: wireTypeText, wireTypeText: prev})
		}
	case []map[string]any:
		out = append(out, prev...)
	}
	return append(out, encodeChatContentParts(parts)...)
}

func encodeChatContentParts(parts []llm.ContentPart) []map[string]any {
	out := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case llm.ContentPartTypeText:
			out = append(out, map[string]any{wireKeyType: wireTypeText, wireTypeText: p.Text})
		case llm.ContentPartTypeImageURL:
			img := map[string]string{wireKeyURL: p.URL}
			if p.Detail != "" {
				img["detail"] = p.Detail
			}
			out = append(out, map[string]any{wireKeyType: wireKeyImageURL, wireKeyImageURL: img})
		case llm.ContentPartTypeImageBase64:
			img := map[string]string{wireKeyURL: toDataURL(p.MIMEType, p.Data)}
			if p.Detail != "" {
				img["detail"] = p.Detail
			}
			out = append(out, map[string]any{wireKeyType: wireKeyImageURL, wireKeyImageURL: img})
		case llm.ContentPartTypeFile:
			f := map[string]string{}
			if p.Filename != "" {
				f["filename"] = p.Filename
			}
			if p.Data != "" {
				f["file_data"] = toDataURL(p.MIMEType, p.Data)
			} else if p.URL != "" {
				f["file_id"] = p.URL
			}
			out = append(out, map[string]any{wireKeyType: wireTypeFile, wireTypeFile: f})
		}
	}
	return out
}

func ensureAssistantMessage(cur *chatMessage) *chatMessage {
	if cur != nil {
		return cur
	}
	return &chatMessage{Role: wireRoleAssistant}
}

func mapChatUsage(u *chatUsage) llm.Usage {
	if u == nil {
		return llm.Usage{}
	}
	input := tokenCount(u.PromptTokens)
	output := tokenCount(u.CompletionTokens)
	var cached *int64
	if u.PromptTokensDetails != nil {
		cached = tokenCount(u.PromptTokensDetails.CachedTokens)
	}
	if cached == nil {
		cached = tokenCount(u.PromptCacheHitTokens)
	}
	var reasoning *int64
	if u.CompletionTokensDetails != nil {
		reasoning = tokenCount(u.CompletionTokensDetails.ReasoningTokens)
	}
	return llm.Usage{
		InputTokens:     input,
		OutputTokens:    output,
		CachedTokens:    cached,
		ReasoningTokens: reasoning,
		TotalTokens:     tokenCount(u.TotalTokens),
	}
}

func isToolInputCutoff(reason llm.FinishReason) bool {
	return reason == llm.FinishReasonMaxTokens || reason == llm.FinishReasonContentFilter
}

func normalizeChatFinishReason(raw string) llm.FinishReason {
	switch raw {
	case "length":
		return llm.FinishReasonMaxTokens
	case "tool_calls", wireTypeFunctionCall:
		return llm.FinishReasonToolCalls
	case "stop":
		return llm.FinishReasonStop
	case string(llm.FinishReasonContentFilter), wireRefusal:
		return llm.FinishReasonContentFilter
	default:
		return llm.FinishReason(raw)
	}
}
