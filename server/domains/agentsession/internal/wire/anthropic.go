package wire

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/tmaxmax/go-sse"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const anthropicBlockServerToolUse = "server_tool_use"

type anthropicRequest struct {
	Model       string                `json:"model"`
	MaxTokens   int                   `json:"max_tokens"`
	System      []anthropicSystemText `json:"system,omitzero"`
	Messages    []anthropicMessage    `json:"messages"`
	Tools       []anthropicToolDef    `json:"tools,omitzero"`
	Thinking    *anthropicThinkingCfg `json:"thinking,omitzero"`
	Temperature *float64              `json:"temperature,omitempty"`
	Stream      bool                  `json:"stream"`
}

type anthropicSystemText struct {
	Type         string                `json:"type"`
	Text         string                `json:"text"`
	CacheControl *anthropicCacheMarker `json:"cache_control,omitzero"`
}

type anthropicCacheMarker struct {
	Type string `json:"type"`
}

type anthropicThinkingCfg struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens"`
}

type anthropicMessage struct {
	Role    string `json:"role"`
	Content []any  `json:"content"`
}

type anthropicToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitzero"`
	InputSchema jsontext.Value `json:"input_schema"`
}

type anthropicSSEEvent struct {
	Type    string `json:"type"`
	Index   *int   `json:"index"`
	Message *struct {
		Usage *anthropicUsage `json:"usage"`
	} `json:"message"`
	ContentBlock jsontext.Value `json:"content_block"`
	Delta        *struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		Signature   string `json:"signature"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage *anthropicUsage `json:"usage"`
	Error *errorBody      `json:"error"`
}

type anthropicContentBlockHeader struct {
	Type      string         `json:"type"`
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Text      string         `json:"text"`
	Thinking  string         `json:"thinking"`
	Signature string         `json:"signature"`
	Data      string         `json:"data"`
	Input     jsontext.Value `json:"input"`
}

type anthropicUsage struct {
	InputTokens              *int64 `json:"input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
}

type anthropicBlockState struct {
	blockType     string
	callID        string
	name          string
	text          strings.Builder
	signature     strings.Builder
	redactedData  string
	initialInput  jsontext.Value
	hasInputDelta bool
	argsJSON      strings.Builder
	rawBlock      jsontext.Value
}

type anthropicStreamState struct {
	blocks          map[int]*anthropicBlockState
	completed       map[int]*anthropicBlockState
	nextOutput      int
	seenCallIDs     map[string]struct{}
	responseStarted bool
	baseInput       *int64
	cachedInput     *int64
	cacheCreation   *int64
	outputTokens    *int64
	finishReason    llm.FinishReason
	emittedFinish   bool
}

func (e *Executor) streamAnthropic(
	ctx context.Context,
	target domain.ResolvedTarget,
	req llm.StreamRequest,
	onEvent func(llm.StreamEvent) error,
) (llm.StreamResult, error) {
	model, err := validateNonEmptyModel(req.Model, target)
	if err != nil {
		return llm.StreamResult{}, err
	}
	payload, err := buildAnthropicRequest(model, req)
	if err != nil {
		return llm.StreamResult{}, err
	}
	url := joinVersionedPath(target.Endpoint.BaseURL, "/v1", "/messages")
	start := time.Now()
	resp, err := e.doJSONPost(ctx, target, url, anthropicHeaders(target), payload, false)
	if err != nil {
		return llm.StreamResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	state := &anthropicStreamState{
		blocks:      make(map[int]*anthropicBlockState),
		completed:   make(map[int]*anthropicBlockState),
		seenCallIDs: make(map[string]struct{}),
	}
	var ttft time.Duration
	partialResult := func() llm.StreamResult {
		return llm.StreamResult{
			Model:   model,
			Usage:   state.usage(),
			TTFT:    ttft,
			Elapsed: time.Since(start),
		}
	}
	streamErr := e.readSSEStream(ctx, llm.ProtocolMessages, resp.Body, start, func() bool { return state.responseStarted }, func(d time.Duration) { ttft = d }, func(ev sse.Event) error {
		return state.handleEvent(ev, onEvent)
	})
	if streamErr != nil {
		return partialResult(), streamErr
	}
	if !state.emittedFinish {
		return partialResult(), streamTruncatedError(llm.ProtocolMessages, "anthropic stream ended before message_stop")
	}
	res := partialResult()
	res.FinishReason = state.finishReason
	return res, nil
}

func (s *anthropicStreamState) handleEvent(ev sse.Event, onEvent func(llm.StreamEvent) error) error {
	trimmed := strings.TrimSpace(ev.Data)
	if trimmed == "" {
		return nil
	}
	var msg anthropicSSEEvent
	if err := json.Unmarshal([]byte(trimmed), &msg); err != nil {
		return err
	}
	eventType := msg.Type
	if eventType == "" {
		eventType = strings.TrimSpace(ev.Type)
	}
	return s.dispatchEvent(eventType, msg, onEvent)
}

func (s *anthropicStreamState) dispatchEvent(eventType string, msg anthropicSSEEvent, onEvent func(llm.StreamEvent) error) error {
	if eventType == "ping" {
		return nil
	}
	if eventType == wireEventError {
		return streamProtocolError(llm.ProtocolMessages, msg.Error, errorClassificationCtx{
			responseStarted: s.responseStarted,
		})
	}
	s.responseStarted = true
	switch eventType {
	case "message_start":
		s.captureStartUsage(msg)
		return nil
	case "content_block_start":
		return s.handleBlockStart(msg, onEvent)
	case "content_block_delta":
		return s.handleBlockDelta(msg, onEvent)
	case "content_block_stop":
		return s.handleBlockStop(msg, onEvent)
	case "message_delta":
		return s.captureDelta(msg)
	case "message_stop":
		if err := s.emitTerminal(onEvent); err != nil {
			return err
		}
		return errStreamDone
	default:
		return nil
	}
}

func (s *anthropicStreamState) captureStartUsage(msg anthropicSSEEvent) {
	if msg.Message == nil {
		return
	}
	s.mergeUsage(msg.Message.Usage)
}

func (s *anthropicStreamState) captureDelta(msg anthropicSSEEvent) error {
	s.mergeUsage(msg.Usage)
	if msg.Delta != nil && msg.Delta.StopReason != "" {
		reason := normalizeAnthropicStopReason(msg.Delta.StopReason)
		if s.finishReason != "" && s.finishReason != reason {
			return protocolViolationError(llm.ProtocolMessages, "anthropic stream carried conflicting stop reasons", s.responseStarted)
		}
		s.finishReason = reason
	}
	return nil
}

func (s *anthropicStreamState) mergeUsage(u *anthropicUsage) {
	if u == nil {
		return
	}
	if v := tokenCount(u.InputTokens); v != nil {
		s.baseInput = v
	}
	if v := tokenCount(u.CacheReadInputTokens); v != nil {
		s.cachedInput = v
	}
	if v := tokenCount(u.CacheCreationInputTokens); v != nil {
		s.cacheCreation = v
	}
	if v := tokenCount(u.OutputTokens); v != nil {
		s.outputTokens = v
	}
}

func (s *anthropicStreamState) requireBlockIndex(msg anthropicSSEEvent, eventName string) (int, error) {
	if msg.Index == nil || *msg.Index < 0 {
		return 0, protocolViolationError(llm.ProtocolMessages, "anthropic "+eventName+" missing non-negative index", s.responseStarted)
	}
	return *msg.Index, nil
}

func (s *anthropicStreamState) handleBlockStart(msg anthropicSSEEvent, onEvent func(llm.StreamEvent) error) error {
	idx, err := s.requireBlockIndex(msg, "content_block_start")
	if err != nil {
		return err
	}
	if idx < s.nextOutput || s.blocks[idx] != nil || s.completed[idx] != nil {
		return protocolViolationError(llm.ProtocolMessages, "anthropic content_block_start reused an active or closed block index", s.responseStarted)
	}
	trimmed := jsontext.Value(bytes.TrimSpace(msg.ContentBlock))
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return protocolViolationError(llm.ProtocolMessages, "anthropic content_block_start missing content block", s.responseStarted)
	}
	var hdr anthropicContentBlockHeader
	if err := json.Unmarshal(trimmed, &hdr); err != nil {
		return err
	}
	blk := &anthropicBlockState{
		blockType:    hdr.Type,
		callID:       hdr.ID,
		name:         hdr.Name,
		redactedData: hdr.Data,
		initialInput: bytes.Clone(hdr.Input),
		rawBlock:     bytes.Clone(trimmed),
	}
	switch blk.blockType {
	case wireTypeText:
		blk.text.WriteString(hdr.Text)
	case wireTypeThinking:
		blk.text.WriteString(hdr.Thinking)
	}
	blk.signature.WriteString(hdr.Signature)
	if err := s.openBlock(idx, blk); err != nil {
		return err
	}
	return emitAnthropicBlockStart(idx, blk, hdr, onEvent)
}

func emitAnthropicBlockStart(idx int, blk *anthropicBlockState, hdr anthropicContentBlockHeader, onEvent func(llm.StreamEvent) error) error {
	switch blk.blockType {
	case wireTypeToolUse:
		return onEvent(llm.ToolCallDeltaEvent{
			CallID:   blk.callID,
			ToolName: blk.name,
		})
	case wireTypeText:
		if hdr.Text != "" {
			return onEvent(llm.TextDeltaEvent{OutputIndex: idx, Text: hdr.Text})
		}
	case wireTypeThinking:
		if hdr.Thinking != "" {
			return onEvent(llm.ReasoningDeltaEvent{OutputIndex: idx, Text: hdr.Thinking})
		}
	}
	return nil
}

func (s *anthropicStreamState) openBlock(idx int, blk *anthropicBlockState) error {
	if blk.blockType == wireTypeToolUse {
		if err := validateToolCallIdentity(llm.ProtocolMessages, blk.callID, blk.name); err != nil {
			return err
		}
		if _, dup := s.seenCallIDs[blk.callID]; dup {
			return duplicateToolCallIDError(llm.ProtocolMessages, blk.callID)
		}
		s.seenCallIDs[blk.callID] = struct{}{}
	}
	s.blocks[idx] = blk
	return nil
}

func (s *anthropicStreamState) handleBlockDelta(msg anthropicSSEEvent, onEvent func(llm.StreamEvent) error) error {
	idx, err := s.requireBlockIndex(msg, "content_block_delta")
	if err != nil {
		return err
	}
	if msg.Delta == nil {
		return nil
	}
	blk := s.blocks[idx]
	if blk == nil {
		return protocolViolationError(llm.ProtocolMessages, "anthropic content_block_delta referenced unknown or closed block index", s.responseStarted)
	}
	return s.applyBlockDelta(idx, blk, msg.Delta, onEvent)
}

func (s *anthropicStreamState) applyBlockDelta(idx int, blk *anthropicBlockState, delta *struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	Thinking    string `json:"thinking"`
	Signature   string `json:"signature"`
	PartialJSON string `json:"partial_json"`
	StopReason  string `json:"stop_reason"`
}, onEvent func(llm.StreamEvent) error,
) error {
	switch delta.Type {
	case "text_delta":
		if blk.blockType != wireTypeText {
			return nil
		}
		blk.text.WriteString(delta.Text)
		return onEvent(llm.TextDeltaEvent{OutputIndex: idx, Text: delta.Text})
	case "thinking_delta":
		if blk.blockType != wireTypeThinking {
			return nil
		}
		blk.text.WriteString(delta.Thinking)
		return onEvent(llm.ReasoningDeltaEvent{OutputIndex: idx, Text: delta.Thinking})
	case "signature_delta":
		if blk.blockType != wireTypeThinking {
			return nil
		}
		blk.signature.WriteString(delta.Signature)
		return nil
	case "input_json_delta":
		switch blk.blockType {
		case wireTypeToolUse:
			blk.argsJSON.WriteString(delta.PartialJSON)
			return onEvent(llm.ToolCallDeltaEvent{
				CallID:         blk.callID,
				ToolName:       blk.name,
				ArgumentsDelta: delta.PartialJSON,
			})
		case anthropicBlockServerToolUse:
			blk.hasInputDelta = true
			blk.argsJSON.WriteString(delta.PartialJSON)
			return nil
		default:
			return protocolViolationError(llm.ProtocolMessages, "anthropic input_json_delta is unsupported for content block type "+blk.blockType, s.responseStarted)
		}
	default:
		return nil
	}
}

func (s *anthropicStreamState) handleBlockStop(msg anthropicSSEEvent, onEvent func(llm.StreamEvent) error) error {
	idx, err := s.requireBlockIndex(msg, "content_block_stop")
	if err != nil {
		return err
	}
	blk := s.blocks[idx]
	if blk == nil {
		return protocolViolationError(llm.ProtocolMessages, "anthropic content_block_stop referenced unknown or already-closed block index", s.responseStarted)
	}
	delete(s.blocks, idx)
	s.completed[idx] = blk
	// The stop reason follows block closure. Hold the first tool and its
	// successors in content order until we know whether its input was cut off.
	for {
		next := s.completed[s.nextOutput]
		if next == nil || next.blockType == wireTypeToolUse {
			return nil
		}
		if err := next.emitOutput(onEvent); err != nil {
			return err
		}
		delete(s.completed, s.nextOutput)
		s.nextOutput++
	}
}

func (blk *anthropicBlockState) emitOutput(onEvent func(llm.StreamEvent) error) error {
	item, err := blk.outputItem()
	if err != nil {
		return err
	}
	return onEvent(llm.OutputItemEvent{Item: item})
}

func (blk *anthropicBlockState) outputItem() (llm.InputItem, error) {
	raw := blk.rawBlock
	switch blk.blockType {
	case wireTypeText:
		return llm.MessageItem{Role: llm.RoleAssistant, Text: blk.text.String()}, nil
	case wireTypeThinking:
		return llm.ReasoningItem{
			Text:      blk.text.String(),
			Signature: blk.signature.String(),
		}, nil
	case "redacted_thinking":
		return llm.ReasoningItem{RedactedData: blk.redactedData}, nil
	case wireTypeToolUse:
		args, err := resolveStreamedToolArgs(llm.ProtocolMessages, blk.name, blk.argsJSON.String(), blk.initialInput, false)
		if err != nil {
			return nil, err
		}
		return llm.ToolCallItem{CallID: blk.callID, Name: blk.name, Arguments: args}, nil
	case anthropicBlockServerToolUse:
		var err error
		raw, err = finalizeAnthropicServerToolBlock(blk)
		if err != nil {
			return nil, err
		}
	}
	return llm.UnknownItem{Protocol: llm.ProtocolMessages, Raw: raw}, nil
}

func (s *anthropicStreamState) usage() llm.Usage {
	input := tokenCount(s.baseInput)
	cached := tokenCount(s.cachedInput)
	cacheCreation := tokenCount(s.cacheCreation)
	output := tokenCount(s.outputTokens)
	inputTotal := input
	if inputTotal != nil && cached != nil {
		inputTotal = sumTokens(inputTotal, cached)
	}
	if inputTotal != nil && cacheCreation != nil {
		inputTotal = sumTokens(inputTotal, cacheCreation)
	}
	return llm.Usage{
		InputTokens:         inputTotal,
		OutputTokens:        output,
		CachedTokens:        cached,
		CacheCreationTokens: cacheCreation,
		TotalTokens:         totalTokens(nil, inputTotal, output),
	}
}

func (s *anthropicStreamState) emitTerminal(onEvent func(llm.StreamEvent) error) error {
	if len(s.blocks) > 0 {
		return streamTruncatedError(llm.ProtocolMessages, "anthropic message_stop received with unclosed content blocks")
	}
	hasToolCalls := len(s.seenCallIDs) != 0
	if s.finishReason == llm.FinishReasonToolCalls && !hasToolCalls {
		return protocolViolationError(llm.ProtocolMessages, "anthropic tool_use stop without a client tool call", s.responseStarted)
	}
	// Flush deferred tools and sparse indices in their original order.
	for _, idx := range slices.Sorted(maps.Keys(s.completed)) {
		blk := s.completed[idx]
		if blk.blockType == wireTypeToolUse && isToolInputCutoff(s.finishReason) {
			continue
		}
		if err := blk.emitOutput(onEvent); err != nil {
			return err
		}
	}
	s.emittedFinish = true
	s.finishReason = normalizeTerminalFinishReason(s.finishReason, hasToolCalls)
	u := s.usage()
	if hasAnthropicUsage(u) {
		if err := onEvent(llm.UsageEvent{Usage: u}); err != nil {
			return err
		}
	}
	return onEvent(llm.CompletedEvent{FinishReason: s.finishReason})
}

func finalizeAnthropicServerToolBlock(blk *anthropicBlockState) (jsontext.Value, error) {
	if !blk.hasInputDelta {
		return bytes.Clone(blk.rawBlock), nil
	}
	input, err := resolveStreamedToolArgs(llm.ProtocolMessages, blk.name, blk.argsJSON.String(), blk.initialInput, false)
	if err != nil {
		return nil, err
	}
	if blk.argsJSON.Len() == 0 {
		return bytes.Clone(blk.rawBlock), nil
	}
	fields, err := unmarshalRawObjectFields(blk.rawBlock)
	if err != nil {
		return nil, invalidToolArgumentsError(llm.ProtocolMessages, blk.name)
	}
	fields["input"] = input
	patched, err := json.Marshal(fields)
	if err != nil {
		return nil, invalidToolArgumentsError(llm.ProtocolMessages, blk.name)
	}
	return jsontext.Value(patched), nil
}

func hasAnthropicUsage(u llm.Usage) bool {
	return u.InputTokens != nil ||
		u.OutputTokens != nil ||
		u.CachedTokens != nil ||
		u.CacheCreationTokens != nil ||
		u.ReasoningTokens != nil ||
		u.TotalTokens != nil
}

func buildAnthropicRequest(model string, req llm.StreamRequest) (anthropicRequest, error) {
	maxTokens, err := req.EffectiveMaxOutputTokens(llm.ProtocolMessages, nil)
	if err != nil {
		return anthropicRequest{}, err
	}
	if req.ThinkingBudgetTokens > 0 && req.Temperature != nil && *req.Temperature != 1.0 {
		return anthropicRequest{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"temperature must be 1.0 or omitted when Anthropic thinking is enabled",
			"temperature",
			apperr.ViolationNotAllowed,
			"Anthropic extended thinking only accepts temperature=1.0",
		)
	}
	msgs, err := encodeAnthropicMessages(req.Input)
	if err != nil {
		return anthropicRequest{}, err
	}
	out := anthropicRequest{
		Model:       model,
		MaxTokens:   maxTokens,
		Messages:    msgs,
		Temperature: req.Temperature,
		Stream:      true,
	}
	if strings.TrimSpace(req.SystemPrompt) != "" {
		out.System = []anthropicSystemText{{
			Type:         wireTypeText,
			Text:         req.SystemPrompt,
			CacheControl: &anthropicCacheMarker{Type: "ephemeral"},
		}}
	}
	if req.ThinkingBudgetTokens > 0 {
		out.Thinking = &anthropicThinkingCfg{Type: "enabled", BudgetTokens: req.ThinkingBudgetTokens}
	}
	for _, t := range req.Tools {
		schema, schemaErr := validateToolSchemaObject(t.Parameters, t.Name)
		if schemaErr != nil {
			return anthropicRequest{}, schemaErr
		}
		out.Tools = append(out.Tools, anthropicToolDef{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: schema,
		})
	}
	return out, nil
}

func encodeAnthropicMessages(items []llm.InputItem) ([]anthropicMessage, error) {
	var msgs []anthropicMessage
	for _, item := range items {
		role, blocks, err := encodeAnthropicBlocks(item)
		if err != nil {
			return nil, err
		}
		if len(blocks) == 0 {
			continue
		}
		if len(msgs) > 0 && msgs[len(msgs)-1].Role == role {
			msgs[len(msgs)-1].Content = append(msgs[len(msgs)-1].Content, blocks...)
			continue
		}
		msgs = append(msgs, anthropicMessage{Role: role, Content: blocks})
	}
	return msgs, nil
}

func encodeAnthropicBlocks(rawItem llm.InputItem) (string, []any, error) {
	switch item := rawItem.(type) {
	case llm.MessageItem:
		role := wireRoleUser
		if item.Role == llm.RoleAssistant {
			role = wireRoleAssistant
		}
		return role, encodeAnthropicContentParts(effectiveMessageParts(item)), nil
	case llm.ReasoningItem:
		return encodeAnthropicReasoningBlock(item)
	case llm.ToolCallItem:
		args, err := validateRequestToolArgs(item.Arguments, item.CallID)
		if err != nil {
			return "", nil, err
		}
		return wireRoleAssistant, []any{map[string]any{
			wireKeyType: wireTypeToolUse,
			"id":        item.CallID,
			wireKeyName: item.Name,
			"input":     args,
		}}, nil
	case llm.ToolResultItem:
		var content any = item.Output
		if len(item.Parts) > 0 {
			content = encodeAnthropicContentParts(item.Parts)
		}
		blk := map[string]any{
			wireKeyType:    "tool_result",
			"tool_use_id":  item.CallID,
			wireKeyContent: content,
		}
		if item.IsError {
			blk["is_error"] = true
		}
		return wireRoleUser, []any{blk}, nil
	case llm.UnknownItem:
		raw, include, err := encodeOpaqueJSONItem(item, llm.ProtocolMessages)
		if err != nil || !include {
			return "", nil, err
		}
		return wireRoleAssistant, []any{raw}, nil
	default:
		return "", nil, invalidInputItemError()
	}
}

func encodeAnthropicContentParts(parts []llm.ContentPart) []any {
	out := make([]any, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case llm.ContentPartTypeText:
			if p.Text != "" {
				out = append(out, map[string]any{wireKeyType: wireTypeText, wireTypeText: p.Text})
			}
		case llm.ContentPartTypeImageURL:
			out = append(out, map[string]any{
				wireKeyType:   wireKeyImage,
				wireKeySource: map[string]string{wireKeyType: wireKeyURL, wireKeyURL: p.URL},
			})
		case llm.ContentPartTypeImageBase64:
			out = append(out, map[string]any{
				wireKeyType:   wireKeyImage,
				wireKeySource: map[string]string{wireKeyType: "base64", "media_type": p.MIMEType, wireKeyData: p.Data},
			})
		case llm.ContentPartTypeFile:
			src := map[string]string{}
			if p.Data != "" {
				src[wireKeyType] = "base64"
				src["media_type"] = p.MIMEType
				src[wireKeyData] = p.Data
			} else {
				src[wireKeyType] = wireKeyURL
				src[wireKeyURL] = p.URL
			}
			out = append(out, map[string]any{wireKeyType: wireTypeDocument, wireKeySource: src})
		}
	}
	return out
}

func encodeAnthropicReasoningBlock(item llm.ReasoningItem) (string, []any, error) {
	if item.RedactedData != "" {
		return wireRoleAssistant, []any{map[string]any{wireKeyType: "redacted_thinking", "data": item.RedactedData}}, nil
	}
	if item.Text == "" && item.Signature == "" {
		return "", nil, nil
	}
	blk := map[string]any{wireKeyType: wireTypeThinking, wireTypeThinking: item.Text}
	if item.Signature != "" {
		blk["signature"] = item.Signature
	}
	return wireRoleAssistant, []any{blk}, nil
}

func anthropicHeaders(target domain.ResolvedTarget) map[string]string {
	apiVersion := target.Endpoint.APIVersion
	if apiVersion == "" {
		apiVersion = domain.DefaultAnthropicAPIVersion
	}
	headers := map[string]string{
		"anthropic-version": apiVersion,
	}
	if key, ok := target.Credential.APIKey(); ok {
		headers["x-api-key"] = key.Reveal()
	}
	if len(target.Endpoint.BetaHeaders) > 0 {
		headers["anthropic-beta"] = strings.Join(target.Endpoint.BetaHeaders, ",")
	}
	return headers
}

func normalizeAnthropicStopReason(raw string) llm.FinishReason {
	switch raw {
	case "end_turn", "stop_sequence":
		return llm.FinishReasonStop
	case wireTypeToolUse:
		return llm.FinishReasonToolCalls
	case "max_tokens":
		return llm.FinishReasonMaxTokens
	case wireRefusal:
		return llm.FinishReasonContentFilter
	default:
		return llm.FinishReason(raw)
	}
}
