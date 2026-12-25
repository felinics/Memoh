package wire

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/tmaxmax/go-sse"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	wireRefusal                   = "refusal"
	wireTypeFunctionCallOutput    = "function_call_output"
	msgResponsesTerminalConflict  = "response terminal output conflicted with previously emitted output_item.done"
	msgResponsesTerminalAmbiguous = "response terminal output could not be uniquely aligned with output_item.done"
	msgResponsesArgumentConflict  = "response.function_call_arguments.done conflicted with the completed call"
)

type responsesRequest struct {
	Model           string             `json:"model"`
	Instructions    string             `json:"instructions,omitzero"`
	Input           []jsontext.Value   `json:"input"`
	Tools           []responsesToolDef `json:"tools,omitzero"`
	MaxOutputTokens int                `json:"max_output_tokens,omitzero"`
	Stream          bool               `json:"stream"`
}

type openAIResponsesRequest struct {
	responsesRequest
	Store       bool            `json:"store"`
	Include     []string        `json:"include,omitzero"`
	Reasoning   responsesReason `json:"reasoning,omitzero"`
	ServiceTier llm.ServiceTier `json:"service_tier,omitzero"`
	Temperature *float64        `json:"temperature,omitempty"`
}

type responsesReason struct {
	Effort  llm.ReasoningEffort `json:"effort,omitzero"`
	Summary string              `json:"summary,omitzero"`
}

// Keep the DeepSeek field list explicit, including inside reasoning.
type deepSeekResponsesRequest struct {
	responsesRequest
	Reasoning struct {
		Effort llm.ReasoningEffort `json:"effort"`
	} `json:"reasoning"`
	ToolChoice string `json:"tool_choice,omitzero"`
}

type responsesToolDef struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitzero"`
	Parameters  jsontext.Value `json:"parameters,omitzero"`
	Strict      *bool          `json:"strict,omitzero"`
}

type responsesArgumentFrame struct {
	OutputIndex *int           `json:"output_index"`
	ItemID      string         `json:"item_id"`
	CallID      string         `json:"call_id"`
	Name        string         `json:"name"`
	Arguments   jsontext.Value `json:"arguments"`
}

type responsesSSEPayload struct {
	responsesArgumentFrame
	Output   []jsontext.Value   `json:"output"`
	Type     string             `json:"type"`
	Delta    string             `json:"delta"`
	Item     jsontext.Value     `json:"item"`
	Code     any                `json:"code"`
	Param    string             `json:"param"`
	Message  string             `json:"message"`
	Response *responsesEnvelope `json:"response"`
	Error    *errorBody         `json:"error"`
}

type responsesEnvelope struct {
	Status            string               `json:"status"`
	Output            *[]jsontext.Value    `json:"output"`
	Usage             *responsesUsage      `json:"usage"`
	Error             *errorBody           `json:"error"`
	IncompleteDetails *responsesIncomplete `json:"incomplete_details"`
}

type responsesIncomplete struct {
	Reason string `json:"reason"`
}

type responsesUsage struct {
	InputTokens        *int64 `json:"input_tokens"`
	OutputTokens       *int64 `json:"output_tokens"`
	TotalTokens        *int64 `json:"total_tokens"`
	InputTokensDetails *struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails *struct {
		ReasoningTokens *int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

type responsesWireItem struct {
	Type             string         `json:"type"`
	ID               string         `json:"id"`
	Role             string         `json:"role"`
	Phase            string         `json:"phase"`
	CallID           string         `json:"call_id"`
	Name             string         `json:"name"`
	Arguments        jsontext.Value `json:"arguments"`
	EncryptedContent string         `json:"encrypted_content"`
	Content          jsontext.Value `json:"content"`
	Summary          []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"summary"`
}

type responsesContentPart struct {
	Type        string         `json:"type"`
	Text        *string        `json:"text"`
	Refusal     *string        `json:"refusal"`
	Annotations jsontext.Value `json:"annotations"`
}

type responsesStreamState struct {
	protocol          llm.Protocol
	responseStarted   bool
	callByItemID      map[string]responsesCallMeta
	callByOutputIndex map[int]responsesCallMeta
	callByCallID      map[string]responsesCallMeta
	doneArguments     []responsesArgumentFrame
	toolErr           error
	doneByIndex       map[int]llm.InputItem
	seenNoIndexItems  []llm.InputItem
	seenCallIDs       map[string]struct{}
	finishReason      llm.FinishReason
	usage             llm.Usage
	hasUsage          bool
	hasRefusal        bool
	emittedFinish     bool
}

type responsesCallMeta struct {
	callID string
	name   string
}

// A call ID identifies a pending function, not an entire conversation.
type responsesToolBatch map[string]string

func (e *Executor) streamResponses(
	ctx context.Context,
	target domain.ResolvedTarget,
	req llm.StreamRequest,
	onEvent func(llm.StreamEvent) error,
) (llm.StreamResult, error) {
	model, err := validateNonEmptyModel(req.Model, target)
	if err != nil {
		return llm.StreamResult{}, err
	}
	protocol := target.Endpoint.Protocol
	payload, err := buildResponsesRequest(protocol, target.Capabilities, model, req)
	if err != nil {
		return llm.StreamResult{}, err
	}

	start := time.Now()
	resp, err := e.doJSONPost(ctx, target, responsesURL(target.Endpoint.BaseURL, "/responses"), openAIHeaders(target), payload, false)
	if err != nil {
		return llm.StreamResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	state := &responsesStreamState{
		protocol:          protocol,
		callByItemID:      make(map[string]responsesCallMeta),
		callByOutputIndex: make(map[int]responsesCallMeta),
		callByCallID:      make(map[string]responsesCallMeta),
		doneByIndex:       make(map[int]llm.InputItem),
		seenCallIDs:       make(map[string]struct{}),
	}
	var ttft time.Duration
	partialResult := func() llm.StreamResult {
		return llm.StreamResult{
			Model:   model,
			Usage:   state.usage,
			TTFT:    ttft,
			Elapsed: time.Since(start),
		}
	}
	streamErr := e.readSSEStream(ctx, protocol, resp.Body, start, func() bool { return state.responseStarted }, func(d time.Duration) { ttft = d }, func(ev sse.Event) error {
		return state.handleEvent(ev, onEvent)
	})
	if streamErr != nil {
		return partialResult(), streamErr
	}
	if !state.emittedFinish {
		if state.toolErr != nil {
			return partialResult(), classifyStreamFailure(ctx, protocol, state.toolErr, false, state.responseStarted)
		}
		return partialResult(), streamTruncatedError(protocol, "responses stream ended before response.completed or response.incomplete")
	}
	res := partialResult()
	res.FinishReason = state.finishReason
	return res, nil
}

func (s *responsesStreamState) handleEvent(ev sse.Event, onEvent func(llm.StreamEvent) error) error {
	trimmed := strings.TrimSpace(ev.Data)
	if trimmed == "" || trimmed == sseDoneToken {
		return nil
	}
	var msg responsesSSEPayload
	if err := json.Unmarshal([]byte(trimmed), &msg); err != nil {
		return err
	}
	eventType := msg.Type
	if eventType == "" {
		eventType = strings.TrimSpace(ev.Type)
	}
	return s.dispatchEvent(eventType, msg, onEvent)
}

// Some proxies wrap HTTP errors in an array. The first error supplies the
// rejection code, but output in any element rules out a safe replay.
func responsesErrorMayHaveOutput(body []byte) bool {
	if jsontext.Value(body).Kind() == '[' {
		var msgs []responsesSSEPayload
		return json.Unmarshal(body, &msgs) != nil || len(msgs) == 0 || slices.ContainsFunc(msgs, responsesSSEPayload.hasOutput)
	}
	var msg responsesSSEPayload
	return json.Unmarshal(body, &msg) != nil || msg.hasOutput()
}

// HTTP errors and the first SSE error can carry output in the rejection itself.
func (msg responsesSSEPayload) hasOutput() bool {
	return msg.OutputIndex != nil || msg.ItemID != "" || msg.CallID != "" ||
		msg.Delta != "" || isPresentJSONValue(msg.Item) || len(msg.Output) != 0 ||
		(msg.Response != nil && msg.Response.Output != nil && len(*msg.Response.Output) != 0)
}

func (s *responsesStreamState) dispatchEvent(eventType string, msg responsesSSEPayload, onEvent func(llm.StreamEvent) error) error {
	if strings.EqualFold(eventType, "ping") {
		return nil
	}
	if eventType == "response.completed" || eventType == wireEventResponseIncomplete {
		s.responseStarted = true
		if msg.Error != nil {
			s.recordUsage(msg.Response)
			return protocolViolationError(s.protocol, terminalErrorDetail(eventType, "", msg.Error), s.responseStarted)
		}
		return s.handleTerminal(eventType, msg.Response, onEvent)
	}
	if isResponsesErrorPayload(eventType, msg) {
		s.responseStarted = s.responseStarted || msg.hasOutput()
		s.recordUsage(msg.Response)
		return s.buildStreamProtocolError(msg)
	}
	s.responseStarted = true
	switch eventType {
	case "response.output_text.delta":
		return s.emitOptionalTextDelta(msg, onEvent)
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		return emitOptionalReasoningDelta(msg.Delta, onEvent)
	case "response.output_item.added":
		return s.handleItemAdded(msg.OutputIndex, msg.Item, onEvent)
	case "response.function_call_arguments.delta":
		meta := s.resolveCallMeta(msg)
		return onEvent(llm.ToolCallDeltaEvent{CallID: meta.callID, ToolName: meta.name, ArgumentsDelta: msg.Delta})
	case "response.function_call_arguments.done":
		s.doneArguments = append(s.doneArguments, msg.responsesArgumentFrame)
		return nil
	case "response.output_item.done":
		return s.handleItemDone(msg.OutputIndex, msg.Item)
	default:
		return nil
	}
}

func (s *responsesStreamState) emitOptionalTextDelta(msg responsesSSEPayload, onEvent func(llm.StreamEvent) error) error {
	if msg.Delta == "" {
		return nil
	}
	delta := llm.TextDeltaEvent{Text: msg.Delta}
	if msg.OutputIndex != nil {
		if *msg.OutputIndex < 0 {
			return protocolViolationError(s.protocol, "negative text output_index", true)
		}
		delta.OutputIndex = *msg.OutputIndex
	}
	return onEvent(delta)
}

func emitOptionalReasoningDelta(delta string, onEvent func(llm.StreamEvent) error) error {
	if delta == "" {
		return nil
	}
	return onEvent(llm.ReasoningDeltaEvent{Text: delta})
}

func (s *responsesStreamState) resolveCallMeta(msg responsesSSEPayload) responsesCallMeta {
	if msg.ItemID != "" {
		if meta, ok := s.callByItemID[msg.ItemID]; ok {
			return meta
		}
	}
	if msg.CallID != "" {
		if meta, ok := s.callByCallID[msg.CallID]; ok {
			return meta
		}
	}
	if msg.OutputIndex != nil {
		if meta, ok := s.callByOutputIndex[*msg.OutputIndex]; ok {
			return meta
		}
	}
	return responsesCallMeta{callID: msg.CallID}
}

func (s *responsesStreamState) handleItemAdded(outputIndex *int, raw jsontext.Value, onEvent func(llm.StreamEvent) error) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var wi responsesWireItem
	if err := json.Unmarshal(raw, &wi); err != nil {
		return err
	}
	if wi.Type != wireTypeFunctionCall {
		return nil
	}
	meta := responsesCallMeta{callID: wi.CallID, name: wi.Name}
	if wi.ID != "" {
		s.callByItemID[wi.ID] = meta
	}
	if wi.CallID != "" {
		s.callByCallID[wi.CallID] = meta
	}
	if outputIndex != nil {
		s.callByOutputIndex[*outputIndex] = meta
	}
	return onEvent(llm.ToolCallDeltaEvent{
		CallID:   meta.callID,
		ToolName: meta.name,
	})
}

func isResponsesErrorPayload(eventType string, msg responsesSSEPayload) bool {
	if eventType == "response.failed" || eventType == wireEventError || msg.Error != nil {
		return true
	}
	return strings.HasSuffix(eventType, "_error") && (msg.Message != "" || msg.Code != nil)
}

func (s *responsesStreamState) handleItemDone(outputIndex *int, raw jsontext.Value) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return s.recordDoneItem(outputIndex, s.decodeItem(raw))
}

// A truncated call may precede the refusal or token limit that explains it.
// Keep its position until the terminal frame determines whether tools apply.
func (s *responsesStreamState) decodeItem(raw jsontext.Value) llm.InputItem {
	item, hasRefusal, err := decodeResponsesItem(s.protocol, raw)
	s.hasRefusal = s.hasRefusal || hasRefusal
	if err != nil && s.toolErr == nil {
		s.toolErr = err
	}
	return item
}

func (s *responsesStreamState) recordDoneItem(outputIndex *int, item llm.InputItem) error {
	if outputIndex != nil {
		return s.recordIndexedItem(*outputIndex, item)
	}
	if len(s.doneByIndex) > 0 {
		return protocolViolationError(s.protocol, "responses stream mixed indexed and unindexed output_item.done events", s.responseStarted)
	}
	if err := s.registerToolCall(item); err != nil {
		return err
	}
	s.seenNoIndexItems = append(s.seenNoIndexItems, item)
	return nil
}

func (s *responsesStreamState) recordIndexedItem(idx int, item llm.InputItem) error {
	if idx < 0 {
		return protocolViolationError(s.protocol, "responses output_item.done carried negative output_index", s.responseStarted)
	}
	if len(s.seenNoIndexItems) > 0 {
		return protocolViolationError(s.protocol, "responses stream mixed indexed and unindexed output_item.done events", s.responseStarted)
	}
	if _, dup := s.doneByIndex[idx]; dup {
		return protocolViolationError(s.protocol, "responses stream emitted duplicate output_index", s.responseStarted)
	}
	if err := s.registerToolCall(item); err != nil {
		return err
	}
	s.doneByIndex[idx] = item
	return nil
}

func (s *responsesStreamState) registerToolCall(item llm.InputItem) error {
	tc, isCall := item.(llm.ToolCallItem)
	if !isCall {
		return nil
	}
	if _, dup := s.seenCallIDs[tc.CallID]; dup {
		return duplicateToolCallIDError(s.protocol, tc.CallID)
	}
	s.seenCallIDs[tc.CallID] = struct{}{}
	return nil
}

func (s *responsesStreamState) recordUsage(resp *responsesEnvelope) {
	if resp != nil && resp.Usage != nil {
		s.usage = mapResponsesUsage(resp.Usage)
		s.hasUsage = true
	}
}

func (s *responsesStreamState) contiguousDoneItems() ([]llm.InputItem, bool) {
	if len(s.doneByIndex) == 0 {
		return slices.Clone(s.seenNoIndexItems), true
	}
	out := make([]llm.InputItem, len(s.doneByIndex))
	for i := range len(s.doneByIndex) {
		item, ok := s.doneByIndex[i]
		if !ok {
			return nil, false
		}
		out[i] = item
	}
	return out, true
}

func (s *responsesStreamState) handleTerminal(eventType string, resp *responsesEnvelope, onEvent func(llm.StreamEvent) error) error {
	// Save terminal usage before validation failures or abortable consumer callbacks.
	s.recordUsage(resp)
	if err := s.validateTerminalStatus(eventType, resp); err != nil {
		return err
	}
	reason, err := s.resolveTerminalReason(eventType, resp)
	if err != nil {
		return err
	}
	reconciled, err := s.terminalOutput(resp, reason)
	if err != nil {
		return err
	}
	if s.hasRefusal && reason == llm.FinishReasonStop {
		reason = llm.FinishReasonContentFilter
	}
	reason = normalizeTerminalFinishReason(reason, len(s.seenCallIDs) > 0)
	for _, item := range reconciled {
		if err := onEvent(llm.OutputItemEvent{Item: item}); err != nil {
			return err
		}
	}
	if s.hasUsage {
		if err := onEvent(llm.UsageEvent{Usage: s.usage}); err != nil {
			return err
		}
	}
	s.finishReason = reason
	s.emittedFinish = true
	if err := onEvent(llm.CompletedEvent{FinishReason: reason}); err != nil {
		return err
	}
	return errStreamDone
}

func (s *responsesStreamState) validateTerminalStatus(eventType string, resp *responsesEnvelope) error {
	if resp == nil {
		return nil
	}
	status := strings.ToLower(strings.TrimSpace(resp.Status))
	if resp.Error != nil {
		return protocolViolationError(s.protocol, terminalErrorDetail(eventType, status, resp.Error), s.responseStarted)
	}
	if eventType == "response.completed" {
		if resp.IncompleteDetails != nil {
			return protocolViolationError(s.protocol, "response.completed carried incomplete_details", s.responseStarted)
		}
		if status != "" && status != "completed" {
			return protocolViolationError(s.protocol, "response.completed carried non-completed status "+status, s.responseStarted)
		}
		return nil
	}
	if eventType == wireEventResponseIncomplete && status != "" && status != wireStatusIncomplete {
		return protocolViolationError(s.protocol, "response.incomplete carried non-incomplete status "+status, s.responseStarted)
	}
	return nil
}

func (s *responsesStreamState) resolveTerminalReason(eventType string, resp *responsesEnvelope) (llm.FinishReason, error) {
	if eventType != wireEventResponseIncomplete {
		return llm.FinishReasonStop, nil
	}
	rawReason := ""
	if resp != nil && resp.IncompleteDetails != nil {
		rawReason = resp.IncompleteDetails.Reason
	}
	reason, ok := normalizeResponsesIncompleteReason(rawReason)
	if !ok {
		detail := "response.incomplete missing incomplete_details.reason"
		if trimmed := strings.TrimSpace(rawReason); trimmed != "" {
			detail = "response.incomplete carried unknown reason " + trimmed
		}
		return "", protocolViolationError(s.protocol, detail, s.responseStarted)
	}
	return reason, nil
}

func (s *responsesStreamState) orderedDoneItems() ([]llm.InputItem, []int) {
	if len(s.doneByIndex) > 0 {
		keys := slices.Sorted(maps.Keys(s.doneByIndex))
		out := make([]llm.InputItem, 0, len(keys))
		for _, idx := range keys {
			out = append(out, s.doneByIndex[idx])
		}
		return out, keys
	}
	return slices.Clone(s.seenNoIndexItems), nil
}

func (s *responsesStreamState) terminalOutput(resp *responsesEnvelope, reason llm.FinishReason) ([]llm.InputItem, error) {
	var items []llm.InputItem
	var indices []int
	hasOutput := resp != nil && resp.Output != nil
	if hasOutput {
		items = make([]llm.InputItem, len(*resp.Output))
		for idx, raw := range *resp.Output {
			items[idx] = s.decodeItem(raw)
		}
	} else {
		items, indices = s.orderedDoneItems()
	}
	if reason != llm.FinishReasonStop || s.hasRefusal {
		return slices.DeleteFunc(items, func(item llm.InputItem) bool {
			_, call := item.(llm.ToolCallItem)
			return item == nil || call
		}), nil
	}
	if s.toolErr != nil {
		return nil, s.toolErr
	}
	if hasOutput {
		var err error
		items, err = s.reconcileTerminalOutput(items)
		if err != nil {
			return nil, err
		}
	}
	if err := s.validateArguments(items, indices); err != nil {
		return nil, err
	}
	return items, nil
}

func (s *responsesStreamState) reconcileTerminalOutput(terminal []llm.InputItem) ([]llm.InputItem, error) {
	reconciled, posErr := s.tryReconcilePositional(terminal)
	if posErr == nil || s.protocol != llm.ProtocolDeepSeekResponses || len(terminal) == 0 || isProtocolErrCode(posErr, codeDuplicateToolCallID) {
		return reconciled, posErr
	}
	done, ok := s.contiguousDoneItems()
	if !ok || len(done) == 0 {
		return nil, posErr
	}
	return s.reconcileTextReasoningOmission(done, terminal)
}

// Check final arguments only after restoring the stream order, including any
// reasoning that DeepSeek omitted from the terminal array. Deltas are previews.
func (s *responsesStreamState) validateArguments(items []llm.InputItem, indices []int) error {
	if len(s.doneArguments) == 0 {
		return nil
	}
	ids, err := s.indexResponsesItemIDs(items, "responses output emitted duplicate item identity")
	if err != nil {
		return err
	}
	for _, frame := range s.doneArguments {
		pos, ok := frame.position(ids, indices)
		if !ok || pos < 0 || pos >= len(items) {
			return protocolViolationError(s.protocol, msgResponsesArgumentConflict, s.responseStarted)
		}
		call, ok := items[pos].(llm.ToolCallItem)
		if !ok {
			return protocolViolationError(s.protocol, msgResponsesArgumentConflict, s.responseStarted)
		}
		completed, decodeErr := decodeResponsesFunctionCall(s.protocol, responsesWireItem{
			ID:        frame.ItemID,
			CallID:    cmp.Or(frame.CallID, call.CallID),
			Name:      cmp.Or(frame.Name, call.Name),
			Arguments: frame.Arguments,
		})
		if decodeErr != nil {
			return decodeErr
		}
		merged, ok := mergeToolCallItems(call, completed)
		if !ok {
			return protocolViolationError(s.protocol, msgResponsesArgumentConflict, s.responseStarted)
		}
		items[pos] = merged
		if frame.ItemID != "" {
			ids["id:"+frame.ItemID] = pos
		}
	}
	return nil
}

func (s *responsesStreamState) tryReconcilePositional(terminal []llm.InputItem) ([]llm.InputItem, error) {
	if err := s.validateTerminalOutputBounds(len(terminal)); err != nil {
		return nil, err
	}
	reconciled := make([]llm.InputItem, len(terminal))
	var newCalls []llm.InputItem
	for idx, item := range terminal {
		merged, matched, err := s.reconcileOnePositionalItem(idx, item)
		if err != nil {
			return nil, err
		}
		if !matched {
			newCalls = append(newCalls, merged)
		}
		reconciled[idx] = merged
	}
	for _, item := range newCalls {
		if err := s.registerToolCall(item); err != nil {
			return nil, err
		}
	}
	return reconciled, nil
}

func (s *responsesStreamState) validateTerminalOutputBounds(outputLen int) error {
	if len(s.seenNoIndexItems) > outputLen {
		return protocolViolationError(s.protocol, "responses terminal output omitted previously emitted items", s.responseStarted)
	}
	for idx := range s.doneByIndex {
		if idx >= outputLen {
			return protocolViolationError(s.protocol, "responses output_item.done exceeded terminal output array bounds", s.responseStarted)
		}
	}
	return nil
}

func (s *responsesStreamState) reconcileOnePositionalItem(idx int, item llm.InputItem) (llm.InputItem, bool, error) {
	prev, exists := s.doneByIndex[idx]
	if !exists && len(s.doneByIndex) == 0 && idx < len(s.seenNoIndexItems) {
		prev, exists = s.seenNoIndexItems[idx], true
	}
	if !exists {
		return item, false, nil
	}
	merged, ok := mergeCompatibleResponsesItem(prev, item)
	if !ok {
		return nil, false, protocolViolationError(s.protocol, msgResponsesTerminalConflict, s.responseStarted)
	}
	return merged, true, nil
}

func (s *responsesStreamState) reconcileTextReasoningOmission(done, terminal []llm.InputItem) ([]llm.InputItem, error) {
	doneIDs, err := s.indexResponsesItemIDs(done, "responses stream emitted duplicate item identity")
	if err != nil {
		return nil, err
	}
	termIDs, err := s.indexResponsesItemIDs(terminal, "responses terminal output emitted duplicate item identity")
	if err != nil {
		return nil, err
	}
	boundTerm, boundDone, boundItems, err := s.bindSharedResponsesIDs(done, terminal, doneIDs, termIDs)
	if err != nil {
		return nil, err
	}
	merged, tail, err := s.alignTextReasoningLinear(done, terminal, boundTerm, boundDone, boundItems)
	if err != nil {
		return nil, err
	}
	for _, item := range tail {
		if regErr := s.registerToolCall(item); regErr != nil {
			return nil, regErr
		}
	}
	return append(merged, tail...), nil
}

func (s *responsesStreamState) bindSharedResponsesIDs(done, terminal []llm.InputItem, doneIDs, termIDs map[string]int) ([]int, []int, []llm.InputItem, error) {
	boundTerm := slices.Repeat([]int{-1}, len(done))
	boundDone := slices.Repeat([]int{-1}, len(terminal))
	boundItems := make([]llm.InputItem, len(done))
	for id, dPos := range doneIDs {
		tPos, exists := termIDs[id]
		if !exists || (boundTerm[dPos] == tPos && boundDone[tPos] == dPos) {
			continue
		}
		if boundTerm[dPos] != -1 || boundDone[tPos] != -1 {
			return nil, nil, nil, protocolViolationError(s.protocol, msgResponsesTerminalConflict, s.responseStarted)
		}
		merged, ok := mergeCompatibleResponsesItem(done[dPos], terminal[tPos])
		if !ok {
			return nil, nil, nil, protocolViolationError(s.protocol, msgResponsesTerminalConflict, s.responseStarted)
		}
		boundTerm[dPos] = tPos
		boundDone[tPos] = dPos
		boundItems[dPos] = merged
	}
	return boundTerm, boundDone, boundItems, nil
}

func (s *responsesStreamState) alignTextReasoningLinear(done, terminal []llm.InputItem, boundTerm, boundDone []int, boundItems []llm.InputItem) ([]llm.InputItem, []llm.InputItem, error) {
	merged := make([]llm.InputItem, 0, len(done))
	ti, omitted, lastMatched := 0, 0, true
	for di, item := range done {
		matched, omittedItem, err := s.stepTextReasoningLinear(done, di, item, terminal, ti, boundTerm, boundDone, boundItems)
		if err != nil {
			return nil, nil, err
		}
		merged = append(merged, matched)
		if omittedItem {
			omitted++
			lastMatched = false
			continue
		}
		ti++
		lastMatched = true
	}
	tail := terminal[ti:]
	if omitted == 0 || (len(tail) > 0 && (!lastMatched || hasReasoningItem(tail))) {
		return nil, nil, protocolViolationError(s.protocol, msgResponsesTerminalConflict, s.responseStarted)
	}
	return merged, tail, nil
}

func (s *responsesStreamState) stepTextReasoningLinear(done []llm.InputItem, di int, item llm.InputItem, terminal []llm.InputItem, ti int, boundTerm, boundDone []int, boundItems []llm.InputItem) (llm.InputItem, bool, error) {
	if bt := boundTerm[di]; bt != -1 {
		if bt != ti {
			return nil, false, protocolViolationError(s.protocol, msgResponsesTerminalConflict, s.responseStarted)
		}
		return boundItems[di], false, nil
	}
	omittable := isPlainTextReasoning(item)
	var combined llm.InputItem
	var matched bool
	if ti < len(terminal) && boundDone[ti] == -1 {
		combined, matched = mergeCompatibleResponsesItem(item, terminal[ti])
	}
	if !matched {
		if omittable {
			return item, true, nil
		}
		return nil, false, protocolViolationError(s.protocol, msgResponsesTerminalConflict, s.responseStarted)
	}
	if omittable && hasAmbiguousReasoningMatch(done, di, boundTerm, terminal[ti]) {
		return nil, false, protocolViolationError(s.protocol, msgResponsesTerminalAmbiguous, s.responseStarted)
	}
	return combined, false, nil
}

func isPlainTextReasoning(item llm.InputItem) bool {
	r, ok := item.(llm.ReasoningItem)
	return ok && r.EncryptedContent == ""
}

func hasAmbiguousReasoningMatch(done []llm.InputItem, di int, boundTerm []int, termItem llm.InputItem) bool {
	for j := di + 1; j < len(done); j++ {
		if boundTerm[j] != -1 || !isPlainTextReasoning(done[j]) {
			return false
		}
		if _, ok := mergeCompatibleResponsesItem(done[j], termItem); ok {
			return true
		}
	}
	return false
}

func (s *responsesStreamState) indexResponsesItemIDs(items []llm.InputItem, dupMsg string) (map[string]int, error) {
	out := make(map[string]int)
	for pos, item := range items {
		for _, id := range responsesItemStableIDs(item) {
			if _, dup := out[id]; dup {
				return nil, protocolViolationError(s.protocol, dupMsg, s.responseStarted)
			}
			out[id] = pos
		}
	}
	return out, nil
}

func (f responsesArgumentFrame) position(ids map[string]int, indices []int) (int, bool) {
	byID, known := ids["id:"+f.ItemID]
	if f.OutputIndex == nil {
		if known {
			return byID, true
		}
		pos, ok := ids["call:"+f.CallID]
		return pos, ok
	}
	pos := *f.OutputIndex
	if indices != nil {
		rank, found := slices.BinarySearch(indices, pos)
		if !found {
			return 0, false
		}
		pos = rank
	}
	return pos, !known || byID == pos
}

func responsesItemStableIDs(item llm.InputItem) []string {
	switch v := item.(type) {
	case llm.ToolCallItem:
		ids := []string{"call:" + v.CallID}
		if strings.TrimSpace(v.ID) != "" {
			ids = append(ids, "id:"+v.ID)
		}
		return ids
	case llm.MessageItem:
		return optionalStableID(v.ID)
	case llm.ReasoningItem:
		return optionalStableID(v.ID)
	case llm.UnknownItem:
		var hdr struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(v.Raw, &hdr) == nil {
			return optionalStableID(hdr.ID)
		}
		return nil
	default:
		return nil
	}
}

func optionalStableID(id string) []string {
	if strings.TrimSpace(id) == "" {
		return nil
	}
	return []string{"id:" + id}
}

func hasReasoningItem(items []llm.InputItem) bool {
	for _, item := range items {
		if _, ok := item.(llm.ReasoningItem); ok {
			return true
		}
	}
	return false
}

func isProtocolErrCode(err error, code string) bool {
	pe, ok := errors.AsType[*llm.ProtocolError](err)
	return ok && pe != nil && pe.Code == code
}

func mergeCompatibleResponsesItem(prev, term llm.InputItem) (llm.InputItem, bool) {
	switch va := prev.(type) {
	case llm.ToolCallItem:
		return mergeToolCallItems(va, term)
	case llm.MessageItem:
		return mergeMessageItems(va, term)
	case llm.ReasoningItem:
		return mergeReasoningItems(va, term)
	case llm.UnknownItem:
		vb, ok := term.(llm.UnknownItem)
		if !ok || va.Protocol != vb.Protocol || va.Text != vb.Text || !domain.JSONValuesEqualLossless(va.Raw, vb.Raw) {
			return nil, false
		}
		return va, true
	default:
		return nil, false
	}
}

func mergeToolCallItems(va llm.ToolCallItem, b llm.InputItem) (llm.InputItem, bool) {
	vb, ok := b.(llm.ToolCallItem)
	if !ok || va.CallID != vb.CallID || va.Name != vb.Name || !domain.JSONValuesEqualLossless(va.Arguments, vb.Arguments) || !compatibleOptionalID(va.ID, vb.ID) {
		return nil, false
	}
	if va.ID == "" {
		va.ID = vb.ID
	}
	return va, true
}

func mergeMessageItems(va llm.MessageItem, b llm.InputItem) (llm.InputItem, bool) {
	vb, ok := b.(llm.MessageItem)
	if !ok || va.Role != vb.Role || va.Phase != vb.Phase || va.Text != vb.Text || !compatibleOptionalID(va.ID, vb.ID) {
		return nil, false
	}
	if va.ID == "" {
		va.ID = vb.ID
	}
	return va, true
}

func mergeReasoningItems(va llm.ReasoningItem, b llm.InputItem) (llm.InputItem, bool) {
	vb, ok := b.(llm.ReasoningItem)
	if !ok || va.Text != vb.Text || va.EncryptedContent != vb.EncryptedContent || !compatibleOptionalID(va.ID, vb.ID) {
		return nil, false
	}
	if va.ID == "" {
		va.ID = vb.ID
	}
	return va, true
}

func compatibleOptionalID(a, b string) bool {
	return a == "" || b == "" || a == b
}

func terminalErrorDetail(eventType, status string, eb *errorBody) string {
	parts := []string{eventType + " carried embedded error"}
	if status != "" {
		parts = append(parts, "status="+status)
	}
	if eb != nil {
		if code := formatErrorCode(eb); code != "" {
			parts = append(parts, "code="+code)
		}
		if msg := sanitizeErrorMessage(eb.Message); msg != "" {
			parts = append(parts, msg)
		}
	}
	return strings.Join(parts, ": ")
}

func (s *responsesStreamState) buildStreamProtocolError(msg responsesSSEPayload) error {
	errCtx := errorClassificationCtx{responseStarted: s.responseStarted}
	switch {
	case msg.Error != nil:
		return streamProtocolError(s.protocol, msg.Error, errCtx)
	case msg.Response != nil && msg.Response.Error != nil:
		return streamProtocolError(s.protocol, msg.Response.Error, errCtx)
	default:
		errType := ""
		if strings.HasSuffix(msg.Type, "_error") {
			errType = msg.Type
		}
		return streamProtocolError(s.protocol, &errorBody{
			Type:    errType,
			Code:    msg.Code,
			Param:   msg.Param,
			Message: msg.Message,
		}, errCtx)
	}
}

func buildResponsesRequest(protocol llm.Protocol, caps llm.ProviderCapabilities, model string, req llm.StreamRequest) (any, error) {
	if protocol == llm.ProtocolDeepSeekResponses && !req.ReasoningEffort.IsDeepSeekLevel() {
		return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "unresolved DeepSeek reasoning effort", "reasoning_effort", apperr.ViolationRequired, "resolve the model's reasoning effort before dispatch")
	}
	items, err := encodeResponsesInput(protocol, caps, req.Input)
	if err != nil {
		return nil, err
	}
	base := responsesRequest{
		Model:           model,
		Instructions:    req.SystemPrompt,
		Input:           items,
		MaxOutputTokens: req.MaxOutputTokens,
		Stream:          true,
	}
	var strict *bool
	if protocol == llm.ProtocolResponses && len(req.Tools) > 0 {
		// Responses can otherwise normalize optional parameters into required ones.
		strict = new(false)
	}
	for _, t := range req.Tools {
		params, paramErr := validateToolSchemaObject(t.Parameters, t.Name)
		if paramErr != nil {
			return nil, paramErr
		}
		base.Tools = append(base.Tools, responsesToolDef{
			Type:        wireTypeFunction,
			Name:        t.Name,
			Description: t.Description,
			Parameters:  params,
			Strict:      strict,
		})
	}
	if protocol == llm.ProtocolDeepSeekResponses {
		out := deepSeekResponsesRequest{responsesRequest: base}
		out.Reasoning.Effort = req.ReasoningEffort
		if len(base.Tools) > 0 {
			out.ToolChoice = "auto"
		}
		return out, nil
	}
	out := openAIResponsesRequest{
		responsesRequest: base,
		Store:            false,
		Reasoning:        responsesReason{Effort: req.ReasoningEffort, Summary: req.ReasoningSummary},
		ServiceTier:      req.ServiceTier,
		Temperature:      req.Temperature,
	}
	if req.IncludeEncryptedReasoning {
		out.Include = []string{"reasoning.encrypted_content"}
	}
	return out, nil
}

func encodeResponsesInput(protocol llm.Protocol, caps llm.ProviderCapabilities, items []llm.InputItem) ([]jsontext.Value, error) {
	out := make([]jsontext.Value, 0, len(items))
	pending := make(responsesToolBatch)
	for len(items) > 0 {
		if protocol == llm.ProtocolDeepSeekResponses {
			switch items[0].(type) {
			case llm.ToolCallItem, llm.ToolResultItem:
				var err error
				out, items, err = appendDeepSeekTools(out, items, caps)
				if err != nil {
					return nil, err
				}
				continue
			}
		} else if err := pending.trackOpenAI(items[0]); err != nil {
			return nil, err
		}
		encoded, include, err := encodeOneResponsesItem(protocol, caps, items[0])
		if err != nil {
			return nil, err
		}
		if include {
			out = append(out, encoded)
		}
		items = items[1:]
	}
	if len(pending) != 0 {
		return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "missing OpenAI tool result", "input.tool_result", apperr.ViolationRequired, "each call requires a result in the same request")
	}
	return out, nil
}

func (calls responsesToolBatch) add(id, name string) error {
	if _, dup := calls[id]; dup || strings.TrimSpace(id) == "" || strings.TrimSpace(name) == "" {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "invalid Responses tool call", "input.tool_call", apperr.ViolationInvalidFormat, "each call needs a unique call_id and a name")
	}
	calls[id] = name
	return nil
}

func (calls responsesToolBatch) checkResult(id, name string) error {
	if want := calls[id]; want == "" || (name != "" && name != want) {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "unmatched Responses tool result", "input.tool_result", apperr.ViolationInvalidFormat, "each result must match one preceding call")
	}
	return nil
}

// Read the discriminator independently: a mistyped call_id must not turn a
// function call or result into opaque history that bypasses pairing checks.
func isResponsesToolItem(raw jsontext.Value) bool {
	var header struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(raw, &header) == nil &&
		(header.Type == wireTypeFunctionCall || header.Type == wireTypeFunctionCallOutput)
}

// Keep OpenAI history in place, including native items retained for replay.
func (calls responsesToolBatch) trackOpenAI(raw llm.InputItem) error {
	var id, name string
	switch item := raw.(type) {
	case llm.ToolCallItem:
		return calls.add(item.CallID, item.Name)
	case llm.ToolResultItem:
		id, name = item.CallID, item.Name
	case llm.UnknownItem:
		if !isResponsesToolItem(item.Raw) {
			return nil
		}
		var wi responsesWireItem
		if json.Unmarshal(item.Raw, &wi) != nil {
			return apperr.FieldError(llm.CodeProviderInvalidInput, "malformed Responses tool item", "input", apperr.ViolationInvalidFormat, "invalid native function call or result")
		}
		if wi.Type == wireTypeFunctionCall {
			return calls.add(wi.CallID, wi.Name)
		}
		id, name = wi.CallID, wi.Name
	default:
		return nil
	}
	if err := calls.checkResult(id, name); err != nil {
		return err
	}
	delete(calls, id)
	return nil
}

// Only consecutive, distinct call/result pairs are indistinguishable from
// legacy interleaved history. A reused ID starts a new batch.
func (calls responsesToolBatch) startsPair(items []llm.InputItem) bool {
	if len(items) < 2 {
		return false
	}
	call, ok := items[0].(llm.ToolCallItem)
	if !ok {
		return false
	}
	_, used := calls[call.CallID]
	result, ok := items[1].(llm.ToolResultItem)
	return !used && ok && result.CallID == call.CallID
}

// Full replay preserves model output slots, including reasoning and assistant
// text. Once settlement begins, only the remaining results belong to this batch.
func (calls responsesToolBatch) acceptDeepSeek(raw llm.InputItem, settling bool) (bool, error) {
	switch item := raw.(type) {
	case llm.ToolCallItem:
		if settling {
			return false, nil
		}
		return true, calls.add(item.CallID, item.Name)
	case llm.ToolResultItem:
		if err := calls.checkResult(item.CallID, item.Name); err != nil {
			return false, err
		}
		// Keep settled IDs reserved until this DeepSeek batch closes.
		calls[item.CallID] = ""
	case llm.ReasoningItem:
		return !settling, nil
	case llm.MessageItem:
		return !settling && item.Role == llm.RoleAssistant, nil
	default:
		return false, nil
	}
	return true, nil
}

// Buffer only results. Close a balanced batch before inspecting the next
// hop's model output, except for a run of adjacent legacy pairs.
func appendDeepSeekTools(out []jsontext.Value, items []llm.InputItem, caps llm.ProviderCapabilities) ([]jsontext.Value, []llm.InputItem, error) {
	calls := make(responsesToolBatch)
	legacy := calls.startsPair(items)
	var results []jsontext.Value
	for len(items) > 0 {
		accepted, err := calls.acceptDeepSeek(items[0], !legacy && len(results) != 0)
		if err != nil {
			return nil, nil, err
		}
		if !accepted {
			break
		}
		raw, include, err := encodeOneResponsesItem(llm.ProtocolDeepSeekResponses, caps, items[0])
		if err != nil {
			return nil, nil, err
		}
		if _, isResult := items[0].(llm.ToolResultItem); isResult {
			results = append(results, raw)
		} else if include {
			out = append(out, raw)
		}
		items = items[1:]
		if len(results) == len(calls) && (!legacy || !calls.startsPair(items)) {
			break
		}
	}
	if len(results) != len(calls) {
		return nil, nil, apperr.FieldError(llm.CodeProviderInvalidInput, "missing DeepSeek tool result", "input.tool_result", apperr.ViolationRequired, "each call requires a result in the same group")
	}
	return append(out, results...), items, nil
}

func encodeOneResponsesItem(protocol llm.Protocol, caps llm.ProviderCapabilities, rawItem llm.InputItem) (jsontext.Value, bool, error) {
	switch item := rawItem.(type) {
	case llm.MessageItem:
		return encodeResponsesMessage(protocol, item)
	case llm.ReasoningItem:
		return encodeResponsesReasoning(protocol, item)
	case llm.ToolCallItem:
		raw, err := encodeResponsesToolCall(item)
		return raw, true, err
	case llm.ToolResultItem:
		raw, err := encodeResponsesToolResult(item)
		return raw, true, err
	case llm.UnknownItem:
		if protocol != llm.ProtocolResponses || item.Protocol != protocol || !item.CanReplayOn(caps) {
			return nil, false, apperr.FieldError(llm.CodeProviderInvalidInput, "unsupported opaque Responses state", "input", apperr.ViolationNotAllowed, "provider cannot replay this native item")
		}
		return encodeOpaqueJSONItem(item, protocol)
	default:
		return nil, false, invalidInputItemError()
	}
}

func encodeResponsesMessage(protocol llm.Protocol, item llm.MessageItem) (jsontext.Value, bool, error) {
	role := string(item.Role)
	if role == "" {
		role = wireRoleUser
	}
	textType := "input_text"
	if item.Role == llm.RoleAssistant {
		textType = wireTypeOutputText
	}
	content := encodeResponsesContentParts(effectiveMessageParts(item), textType)
	m := map[string]any{
		wireKeyType:    "message",
		"role":         role,
		wireKeyContent: content,
	}
	if protocol == llm.ProtocolResponses && item.Role == llm.RoleAssistant && item.Phase != "" {
		m["phase"] = encodeResponsesPhase(item.Phase)
	}
	raw, err := marshalRequestJSON(m)
	return raw, true, err
}

func encodeResponsesToolCall(item llm.ToolCallItem) (jsontext.Value, error) {
	args, err := validateRequestToolArgs(item.Arguments, item.CallID)
	if err != nil {
		return nil, err
	}
	return marshalRequestJSON(map[string]any{
		wireKeyType:   wireTypeFunctionCall,
		wireKeyCallID: item.CallID,
		wireKeyName:   item.Name,
		"arguments":   string(args),
	})
}

func encodeResponsesToolResult(item llm.ToolResultItem) (jsontext.Value, error) {
	var output any = item.Output
	if len(item.Parts) > 0 {
		output = encodeResponsesContentParts(item.Parts, "input_text")
	}
	return marshalRequestJSON(map[string]any{
		wireKeyType:   wireTypeFunctionCallOutput,
		wireKeyCallID: item.CallID,
		"output":      output,
	})
}

func encodeResponsesContentParts(parts []llm.ContentPart, textType string) []map[string]any {
	out := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case llm.ContentPartTypeText:
			out = append(out, map[string]any{wireKeyType: textType, wireTypeText: p.Text})
		case llm.ContentPartTypeImageURL:
			out = append(out, map[string]any{wireKeyType: "input_image", wireKeyImageURL: p.URL})
		case llm.ContentPartTypeImageBase64:
			out = append(out, map[string]any{wireKeyType: "input_image", wireKeyImageURL: toDataURL(p.MIMEType, p.Data)})
		case llm.ContentPartTypeFile:
			f := map[string]any{wireKeyType: "input_file"}
			if p.URL != "" {
				f["file_url"] = p.URL
			}
			if p.Data != "" {
				f["file_data"] = toDataURL(p.MIMEType, p.Data)
			}
			if p.Filename != "" {
				f["filename"] = p.Filename
			}
			out = append(out, f)
		}
	}
	return out
}

func encodeResponsesReasoning(protocol llm.Protocol, item llm.ReasoningItem) (jsontext.Value, bool, error) {
	if protocol == llm.ProtocolDeepSeekResponses {
		if item.EncryptedContent != "" || item.Signature != "" || item.RedactedData != "" {
			return nil, false, apperr.FieldError(
				llm.CodeProviderInvalidInput,
				"DeepSeek requires plaintext reasoning",
				"input.reasoning",
				apperr.ViolationNotAllowed,
				"omit private reasoning state from other protocols",
			)
		}
		if item.Text == "" {
			return nil, false, nil
		}
		m := map[string]any{
			wireKeyType:    wireTypeReasoning,
			wireKeyContent: []map[string]string{{wireKeyType: "reasoning_text", wireTypeText: item.Text}},
		}
		raw, err := marshalRequestJSON(m)
		return raw, true, err
	}
	if strings.TrimSpace(item.EncryptedContent) == "" {
		return nil, false, nil
	}
	summary := make([]map[string]string, 0, 1)
	if item.Text != "" {
		summary = append(summary, map[string]string{wireKeyType: "summary_text", wireTypeText: item.Text})
	}
	raw, err := marshalRequestJSON(map[string]any{
		wireKeyType:         wireTypeReasoning,
		"summary":           summary,
		"encrypted_content": item.EncryptedContent,
	})
	return raw, true, err
}

func decodeResponsesItem(protocol llm.Protocol, raw jsontext.Value) (llm.InputItem, bool, error) {
	var wi responsesWireItem
	if json.Unmarshal(raw, &wi) == nil {
		switch wi.Type {
		case "message":
			item, hasRefusal := decodeResponsesMessageItem(protocol, wi, raw)
			return item, hasRefusal, nil
		case wireTypeReasoning:
			return decodeResponsesReasoningItem(protocol, wi), false, nil
		case wireTypeFunctionCall:
			item, err := decodeResponsesFunctionCall(protocol, wi)
			return item, false, err
		}
	} else if isResponsesToolItem(raw) {
		return nil, false, invalidToolCallError(protocol, "malformed Responses tool item")
	}
	return llm.UnknownItem{Protocol: protocol, Raw: bytes.Clone(raw)}, false, nil
}

func decodeResponsesReasoningItem(protocol llm.Protocol, wi responsesWireItem) llm.ReasoningItem {
	if protocol == llm.ProtocolDeepSeekResponses {
		// Some servers return an encrypted_content placeholder. It must not
		// become OpenAI replay state, nor may a summary stand in for the chain.
		text, _ := decodeResponsesReasoningContent(wi.Content)
		return llm.ReasoningItem{ID: wi.ID, Text: text}
	}
	if strings.TrimSpace(wi.EncryptedContent) == "" {
		wi.EncryptedContent = ""
	}
	var sb strings.Builder
	for _, part := range wi.Summary {
		sb.WriteString(part.Text)
	}
	if sb.Len() == 0 && len(bytes.TrimSpace(wi.Content)) > 0 {
		if text, ok := decodeResponsesReasoningContent(wi.Content); ok {
			sb.WriteString(text)
		}
	}
	return llm.ReasoningItem{
		ID:               wi.ID,
		Text:             sb.String(),
		EncryptedContent: wi.EncryptedContent,
	}
}

func decodeResponsesFunctionCall(protocol llm.Protocol, wi responsesWireItem) (llm.InputItem, error) {
	if err := validateToolCallIdentity(protocol, wi.CallID, wi.Name); err != nil {
		return nil, err
	}
	argStr, err := decodeJSONStringArg(protocol, wi.Name, wi.Arguments, false)
	if err != nil {
		return nil, err
	}
	args, err := parseUpstreamToolArgs(protocol, wi.Name, argStr)
	if err != nil {
		return nil, err
	}
	return llm.ToolCallItem{
		ID:        wi.ID,
		CallID:    wi.CallID,
		Name:      wi.Name,
		Arguments: args,
	}, nil
}

func decodeResponsesMessageItem(protocol llm.Protocol, wi responsesWireItem, raw jsontext.Value) (llm.InputItem, bool) {
	var role llm.Role
	switch wi.Role {
	case wireRoleUser:
		role = llm.RoleUser
	case wireRoleDeveloper:
		role = llm.RoleDeveloper
	case "", wireRoleAssistant:
		role = llm.RoleAssistant
	default:
		return llm.UnknownItem{Protocol: protocol, Raw: bytes.Clone(raw)}, false
	}
	isAssistant := role == llm.RoleAssistant
	text, preserveRaw, hasRefusal := decodeResponsesMessageContent(wi.Content, isAssistant)
	if preserveRaw {
		unknown := llm.UnknownItem{Protocol: protocol, Raw: bytes.Clone(raw)}
		if isAssistant {
			unknown.Text = text
		}
		return unknown, hasRefusal
	}
	return llm.MessageItem{
		ID:    wi.ID,
		Role:  role,
		Phase: decodeResponsesPhase(wi.Phase),
		Text:  text,
	}, false
}

func encodeResponsesPhase(phase llm.MessagePhase) string {
	switch phase {
	case llm.MessagePhaseFinal:
		return "final_answer"
	default:
		return string(phase)
	}
}

func decodeResponsesPhase(raw string) llm.MessagePhase {
	switch strings.TrimSpace(raw) {
	case "final_answer", string(llm.MessagePhaseFinal):
		return llm.MessagePhaseFinal
	case string(llm.MessagePhaseCommentary):
		return llm.MessagePhaseCommentary
	default:
		return llm.MessagePhase(strings.TrimSpace(raw))
	}
}

func decodeResponsesReasoningContent(raw jsontext.Value) (string, bool) {
	trimmed := jsontext.Value(bytes.TrimSpace(raw))
	if len(trimmed) == 0 || !trimmed.IsValid() || trimmed.Kind() != '[' {
		return "", false
	}
	var parts []responsesContentPart
	if json.Unmarshal(trimmed, &parts) != nil {
		return "", false
	}
	var sb strings.Builder
	for _, part := range parts {
		if (part.Type == "reasoning_text" || part.Type == wireTypeText || part.Type == wireTypeOutputText) && part.Text != nil {
			sb.WriteString(*part.Text)
		}
	}
	return sb.String(), sb.Len() > 0
}

func decodeResponsesMessageContent(raw jsontext.Value, isAssistant bool) (string, bool, bool) {
	trimmed := jsontext.Value(bytes.TrimSpace(raw))
	if len(trimmed) == 0 || !trimmed.IsValid() {
		return "", true, false
	}
	switch trimmed.Kind() {
	case '"':
		var plain string
		if json.Unmarshal(trimmed, &plain) != nil {
			return "", true, false
		}
		return plain, false, false
	case '[':
		return decodeResponsesMessageParts(trimmed, isAssistant)
	default:
		return "", true, false
	}
}

func decodeResponsesMessageParts(raw jsontext.Value, isAssistant bool) (string, bool, bool) {
	var parts []responsesContentPart
	if json.Unmarshal(raw, &parts) != nil {
		return "", true, false
	}
	var sb strings.Builder
	preserveRaw, hasRefusal := false, false
	for _, part := range parts {
		partText, keepRaw, refusal := decodeOneResponsesMessagePart(part, isAssistant)
		sb.WriteString(partText)
		preserveRaw = preserveRaw || keepRaw
		hasRefusal = hasRefusal || refusal
	}
	return sb.String(), preserveRaw, hasRefusal
}

func decodeOneResponsesMessagePart(part responsesContentPart, isAssistant bool) (string, bool, bool) {
	switch part.Type {
	case wireTypeOutputText, wireTypeText:
		if part.Text == nil {
			return "", true, false
		}
		return *part.Text, !isEmptyOrNullJSONArray(part.Annotations), false
	case "input_text":
		if isAssistant || part.Text == nil {
			return "", true, false
		}
		return *part.Text, !isEmptyOrNullJSONArray(part.Annotations), false
	case wireRefusal:
		if !isAssistant {
			return "", true, false
		}
		text := ""
		if part.Refusal != nil {
			text = *part.Refusal
		}
		return text, true, true
	default:
		return "", true, false
	}
}

func isEmptyOrNullJSONArray(raw jsontext.Value) bool {
	trimmed := jsontext.Value(bytes.TrimSpace(raw))
	if len(trimmed) == 0 || (trimmed.IsValid() && trimmed.Kind() == 'n') {
		return true
	}
	if !trimmed.IsValid() || trimmed.Kind() != '[' {
		return false
	}
	var elems []jsontext.Value
	return json.Unmarshal(trimmed, &elems) == nil && len(elems) == 0
}

func normalizeResponsesIncompleteReason(raw string) (llm.FinishReason, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "max_output_tokens", string(llm.FinishReasonMaxTokens):
		return llm.FinishReasonMaxTokens, true
	case string(llm.FinishReasonContentFilter):
		return llm.FinishReasonContentFilter, true
	default:
		return "", false
	}
}

func mapResponsesUsage(u *responsesUsage) llm.Usage {
	if u == nil {
		return llm.Usage{}
	}
	var cached, reasoning *int64
	if u.InputTokensDetails != nil {
		cached = tokenCount(u.InputTokensDetails.CachedTokens)
	}
	if u.OutputTokensDetails != nil {
		reasoning = tokenCount(u.OutputTokensDetails.ReasoningTokens)
	}
	input := tokenCount(u.InputTokens)
	output := tokenCount(u.OutputTokens)
	return llm.Usage{
		InputTokens:     input,
		OutputTokens:    output,
		CachedTokens:    cached,
		ReasoningTokens: reasoning,
		TotalTokens:     totalTokens(u.TotalTokens, input, output),
	}
}

func openAIHeaders(target domain.ResolvedTarget) map[string]string {
	headers := make(map[string]string, 2)
	if key, ok := target.Credential.APIKey(); ok {
		headers["Authorization"] = "Bearer " + key.Reveal()
	}
	if target.Endpoint.Protocol != llm.ProtocolDeepSeekResponses && target.Endpoint.Organization != "" {
		headers["OpenAI-Organization"] = target.Endpoint.Organization
	}
	return headers
}

func responsesURL(baseURL, suffix string) string {
	return strings.TrimRight(baseURL, "/") + suffix
}
