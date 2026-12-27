package wire

import (
	"bytes"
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
	wireTypeFunctionResult = "function_result"
	geminiStatusUpdate     = "interaction.status_update"
)

type geminiInteractionRequest struct {
	Model                 string                `json:"model"`
	SystemInstruction     string                `json:"system_instruction,omitzero"`
	PreviousInteractionID string                `json:"previous_interaction_id,omitzero"`
	Store                 *bool                 `json:"store,omitempty"`
	Background            bool                  `json:"background"`
	Input                 []any                 `json:"input,omitzero"`
	Tools                 []geminiInteractTool  `json:"tools,omitzero"`
	GenerationConfig      *geminiInteractGenCfg `json:"generation_config,omitzero"`
	Stream                bool                  `json:"stream"`
}

type geminiInteractTool struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitzero"`
	Parameters  jsontext.Value `json:"parameters,omitzero"`
}

type geminiInteractGenCfg struct {
	MaxOutputTokens int      `json:"max_output_tokens,omitzero"`
	Temperature     *float64 `json:"temperature,omitempty"`
	ThinkingLevel   string   `json:"thinking_level,omitzero"`
}

type geminiInteractDelta struct {
	Type      string         `json:"type"`
	Text      string         `json:"text"`
	Thought   string         `json:"thought"`
	Signature string         `json:"signature"`
	Arguments jsontext.Value `json:"arguments"`
	Content   *struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Metadata *struct {
		TotalUsage *geminiInteractUsage `json:"total_usage"`
	} `json:"metadata"`
}

type geminiInteractEvent struct {
	EventType     string `json:"event_type"`
	Index         *int   `json:"index"`
	InteractionID string `json:"interaction_id"`
	Status        string `json:"status"`
	Interaction   *struct {
		ID     string               `json:"id"`
		Status string               `json:"status"`
		Usage  *geminiInteractUsage `json:"usage"`
		Error  *errorBody           `json:"error"`
	} `json:"interaction"`
	Step     jsontext.Value `json:"step"`
	RawDelta jsontext.Value `json:"delta"`
	Metadata *struct {
		TotalUsage *geminiInteractUsage `json:"total_usage"`
	} `json:"metadata"`
	Usage   *geminiInteractUsage `json:"usage"`
	Error   *errorBody           `json:"error"`
	Code    string               `json:"code"`
	Message string               `json:"message"`
}

type geminiInteractStepWire struct {
	Type      string               `json:"type"`
	ID        string               `json:"id"`
	Name      string               `json:"name"`
	Arguments jsontext.Value       `json:"arguments"`
	Signature string               `json:"signature"`
	Content   jsontext.Value       `json:"content"`
	Summary   jsontext.Value       `json:"summary"`
	Usage     *geminiInteractUsage `json:"usage"`
}

type geminiContentPart struct {
	partType    string
	text        strings.Builder
	fields      map[string]jsontext.Value
	annotations []jsontext.Value
}

type geminiInteractStepState struct {
	index       int
	stepType    string
	callID      string
	name        string
	thought     strings.Builder
	signature   string
	initialArgs jsontext.Value
	argsJSON    strings.Builder
	rawStep     jsontext.Value
	parts       []*geminiContentPart
}

type geminiInteractUsage struct {
	TotalInputTokens   *int64 `json:"total_input_tokens"`
	TotalOutputTokens  *int64 `json:"total_output_tokens"`
	TotalCachedTokens  *int64 `json:"total_cached_tokens"`
	TotalThoughtTokens *int64 `json:"total_thought_tokens"`
	TotalTokens        *int64 `json:"total_tokens"`
}

type geminiInteractionsState struct {
	hasContinuation  bool
	storeDisabled    bool
	storeRequired    bool
	responseStarted  bool
	interactionID    string
	continuation     string
	steps            map[int]*geminiInteractStepState
	completedItems   map[int]llm.InputItem
	completedIndices map[int]bool
	nextEmitIdx      int
	seenCallIDs      map[string]struct{}
	hasToolCalls     bool
	hasModelOutput   bool
	rawUsage         geminiInteractUsage
	hasUsage         bool
	finishReason     llm.FinishReason
	emittedFinish    bool
}

func geminiHeaders(target domain.ResolvedTarget) map[string]string {
	key, ok := target.Credential.APIKey()
	if !ok {
		return nil
	}
	return map[string]string{
		"x-goog-api-key": key.Reveal(),
	}
}

func (e *Executor) streamGeminiInteractions(
	ctx context.Context,
	target domain.ResolvedTarget,
	req llm.StreamRequest,
	onEvent func(llm.StreamEvent) error,
) (llm.StreamResult, error) {
	model, err := validateNonEmptyModel(req.Model, target)
	if err != nil {
		return llm.StreamResult{}, err
	}
	payload, err := buildGeminiInteractionRequest(model, req)
	if err != nil {
		return llm.StreamResult{}, err
	}
	hasContinuation := strings.TrimSpace(payload.PreviousInteractionID) != ""
	storeDisabled := payload.Store != nil && !*payload.Store
	storeRequired := payload.Store != nil && *payload.Store
	endpoint := joinVersionedPath(target.Endpoint.BaseURL, "/v1beta", "/interactions?alt=sse")

	start := time.Now()
	resp, err := e.doJSONPost(ctx, target, endpoint, geminiHeaders(target), payload, hasContinuation)
	if err != nil {
		return llm.StreamResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	state := &geminiInteractionsState{
		hasContinuation:  hasContinuation,
		storeDisabled:    storeDisabled,
		storeRequired:    storeRequired,
		steps:            make(map[int]*geminiInteractStepState),
		completedItems:   make(map[int]llm.InputItem),
		completedIndices: make(map[int]bool),
		seenCallIDs:      make(map[string]struct{}),
	}
	var ttft time.Duration
	partialResult := func() llm.StreamResult {
		return llm.StreamResult{
			Model:          model,
			ContinuationID: state.continuation,
			Usage:          state.usage(),
			TTFT:           ttft,
			Elapsed:        time.Since(start),
		}
	}
	streamErr := e.readSSEStream(ctx, llm.ProtocolGeminiInteractions, resp.Body, start, func() bool { return state.responseStarted }, func(d time.Duration) { ttft = d }, func(ev sse.Event) error {
		return state.handleEvent(ev, onEvent)
	})
	if streamErr != nil {
		return partialResult(), streamErr
	}
	if !state.emittedFinish {
		return partialResult(), streamTruncatedError(llm.ProtocolGeminiInteractions, "gemini interactions stream ended before interaction.completed")
	}
	res := partialResult()
	res.FinishReason = state.finishReason
	return res, nil
}

func (s *geminiInteractionsState) handleEvent(ev sse.Event, onEvent func(llm.StreamEvent) error) error {
	trimmed := strings.TrimSpace(ev.Data)
	if trimmed == "" || trimmed == sseDoneToken {
		return nil
	}
	var msg geminiInteractEvent
	if err := json.Unmarshal([]byte(trimmed), &msg); err != nil {
		return err
	}
	eventType := msg.EventType
	if eventType == "" {
		eventType = strings.TrimSpace(ev.Type)
	}
	return s.dispatchEvent(eventType, msg, onEvent)
}

func (s *geminiInteractionsState) dispatchEvent(eventType string, msg geminiInteractEvent, onEvent func(llm.StreamEvent) error) error {
	switch eventType {
	case "interaction.created", geminiStatusUpdate:
		s.responseStarted = true
		if err := s.validateStatusUpdate(eventType, msg); err != nil {
			return err
		}
		return s.captureInteractionMeta(msg, onEvent)
	case "step.start":
		s.responseStarted = true
		return s.handleStepStart(msg, onEvent)
	case "step.delta":
		s.responseStarted = true
		return s.handleStepDelta(msg, onEvent)
	case "step.stop":
		s.responseStarted = true
		return s.handleStepStop(msg, onEvent)
	case "interaction.completed":
		s.responseStarted = true
		return s.handleComplete(msg, onEvent)
	case "interaction.failed", wireEventError:
		return streamProtocolError(llm.ProtocolGeminiInteractions, extractGeminiErrorBody(msg), errorClassificationCtx{
			hasContinuation: s.hasContinuation,
			responseStarted: s.responseStarted,
		})
	default:
		return nil
	}
}

func (s *geminiInteractionsState) validateStatusUpdate(eventType string, msg geminiInteractEvent) error {
	if eventType != geminiStatusUpdate {
		return nil
	}
	st, err := resolveGeminiEventStatus(msg, s.responseStarted)
	if err != nil {
		return err
	}
	if st == "requires_continuation" {
		return protocolViolationError(llm.ProtocolGeminiInteractions, "gemini interaction requested unsupported requires_continuation status", s.responseStarted)
	}
	return nil
}

func resolveGeminiEventStatus(msg geminiInteractEvent, responseStarted bool) (string, error) {
	topStatus := strings.ToLower(strings.TrimSpace(msg.Status))
	nestedStatus := ""
	if msg.Interaction != nil {
		nestedStatus = strings.ToLower(strings.TrimSpace(msg.Interaction.Status))
	}
	if topStatus != "" && nestedStatus != "" && topStatus != nestedStatus {
		return "", protocolViolationError(llm.ProtocolGeminiInteractions, "gemini event carried conflicting top-level and nested interaction statuses", responseStarted)
	}
	if topStatus != "" {
		return topStatus, nil
	}
	return nestedStatus, nil
}

func extractGeminiErrorBody(msg geminiInteractEvent) *errorBody {
	if msg.Error != nil {
		return msg.Error
	}
	if msg.Interaction != nil && msg.Interaction.Error != nil {
		return msg.Interaction.Error
	}
	if msg.Code != "" || msg.Message != "" {
		return &errorBody{Code: msg.Code, Message: msg.Message}
	}
	return nil
}

func (s *geminiInteractionsState) captureInteractionMeta(msg geminiInteractEvent, onEvent func(llm.StreamEvent) error) error {
	s.mergeEventUsage(msg)
	id, err := resolveGeminiEventInteractionID(msg, s.responseStarted)
	if err != nil || id == "" {
		return err
	}
	if s.interactionID != "" && s.interactionID != id {
		return protocolViolationError(llm.ProtocolGeminiInteractions, "gemini interaction.id changed mid-stream", s.responseStarted)
	}
	s.interactionID = id
	if s.storeDisabled || id == s.continuation {
		return nil
	}
	s.continuation = id
	return onEvent(llm.ContinuationEvent{ContinuationID: s.continuation})
}

func (s *geminiInteractionsState) mergeEventUsage(msg geminiInteractEvent) {
	if msg.Usage != nil {
		s.mergeUsage(msg.Usage)
	}
	if msg.Metadata != nil && msg.Metadata.TotalUsage != nil {
		s.mergeUsage(msg.Metadata.TotalUsage)
	}
	if msg.Interaction != nil && msg.Interaction.Usage != nil {
		s.mergeUsage(msg.Interaction.Usage)
	}
}

func resolveGeminiEventInteractionID(msg geminiInteractEvent, responseStarted bool) (string, error) {
	topID := strings.TrimSpace(msg.InteractionID)
	nestedID := ""
	if msg.Interaction != nil {
		nestedID = strings.TrimSpace(msg.Interaction.ID)
	}
	if topID != "" && nestedID != "" && topID != nestedID {
		return "", protocolViolationError(llm.ProtocolGeminiInteractions, "gemini event carried conflicting top-level and nested interaction IDs", responseStarted)
	}
	if topID != "" {
		return topID, nil
	}
	return nestedID, nil
}

func (s *geminiInteractionsState) mergeUsage(u *geminiInteractUsage) {
	if u == nil {
		return
	}
	hasValid := mergeMaxTokenCount(&s.rawUsage.TotalInputTokens, u.TotalInputTokens)
	hasValid = mergeMaxTokenCount(&s.rawUsage.TotalOutputTokens, u.TotalOutputTokens) || hasValid
	hasValid = mergeMaxTokenCount(&s.rawUsage.TotalCachedTokens, u.TotalCachedTokens) || hasValid
	hasValid = mergeMaxTokenCount(&s.rawUsage.TotalThoughtTokens, u.TotalThoughtTokens) || hasValid
	hasValid = mergeMaxTokenCount(&s.rawUsage.TotalTokens, u.TotalTokens) || hasValid
	if hasValid {
		s.hasUsage = true
	}
}

func mergeMaxTokenCount(dst **int64, src *int64) bool {
	if src == nil {
		return false
	}
	if *dst == nil || *src > **dst {
		v := *src
		*dst = &v
	}
	return tokenCount(src) != nil
}

func (s *geminiInteractionsState) usage() llm.Usage {
	if !s.hasUsage {
		return llm.Usage{}
	}
	return mapGeminiInteractUsage(&s.rawUsage)
}

func (s *geminiInteractionsState) requireStepIndex(msg geminiInteractEvent, eventName string) (int, error) {
	if msg.Index == nil || *msg.Index < 0 {
		return 0, protocolViolationError(llm.ProtocolGeminiInteractions, "gemini interactions "+eventName+" missing non-negative index", s.responseStarted)
	}
	return *msg.Index, nil
}

func (s *geminiInteractionsState) handleStepStart(msg geminiInteractEvent, onEvent func(llm.StreamEvent) error) error {
	idx, err := s.requireStepIndex(msg, "step.start")
	if err != nil {
		return err
	}
	if _, open := s.steps[idx]; open || s.completedIndices[idx] {
		return protocolViolationError(llm.ProtocolGeminiInteractions, "duplicate gemini step.start index", s.responseStarted)
	}
	rawStep := jsontext.Value(bytes.TrimSpace(msg.Step))
	if len(rawStep) == 0 || bytes.Equal(rawStep, []byte("null")) {
		return protocolViolationError(llm.ProtocolGeminiInteractions, "gemini step.start missing step object", s.responseStarted)
	}
	var wireStep geminiInteractStepWire
	if err := json.Unmarshal(rawStep, &wireStep); err != nil {
		return err
	}
	if wireStep.Usage != nil {
		s.mergeUsage(wireStep.Usage)
	}
	step := &geminiInteractStepState{
		index:       idx,
		stepType:    wireStep.Type,
		callID:      wireStep.ID,
		name:        wireStep.Name,
		signature:   wireStep.Signature,
		initialArgs: bytes.Clone(wireStep.Arguments),
		rawStep:     bytes.Clone(rawStep),
	}
	return s.initializeStartedStep(idx, step, wireStep, onEvent)
}

func (s *geminiInteractionsState) initializeStartedStep(
	idx int,
	step *geminiInteractStepState,
	wireStep geminiInteractStepWire,
	onEvent func(llm.StreamEvent) error,
) error {
	switch step.stepType {
	case wireTypeFunctionCall:
		if err := validateToolCallIdentity(llm.ProtocolGeminiInteractions, step.callID, step.name); err != nil {
			return err
		}
		if _, dup := s.seenCallIDs[step.callID]; dup {
			return duplicateToolCallIDError(llm.ProtocolGeminiInteractions, step.callID)
		}
		s.seenCallIDs[step.callID] = struct{}{}
		s.steps[idx] = step
		return onEvent(llm.ToolCallDeltaEvent{CallID: step.callID, ToolName: step.name})
	case wireTypeThought:
		initText := extractGeminiStepParts(wireStep.Summary)
		if strings.TrimSpace(initText) == "" {
			initText = extractGeminiStepParts(wireStep.Content)
		}
		step.thought.WriteString(initText)
		s.steps[idx] = step
		if initText != "" {
			return onEvent(llm.ReasoningDeltaEvent{OutputIndex: idx, Text: initText})
		}
		return nil
	case wireTypeModelOutput:
		return s.initializeModelOutputStep(idx, step, wireStep.Content, onEvent)
	default:
		s.steps[idx] = step
		return nil
	}
}

func (s *geminiInteractionsState) initializeModelOutputStep(
	idx int,
	step *geminiInteractStepState,
	rawContent jsontext.Value,
	onEvent func(llm.StreamEvent) error,
) error {
	parts, err := extractGeminiStepContentParts(rawContent)
	if err != nil {
		return protocolViolationError(llm.ProtocolGeminiInteractions, err.Error(), s.responseStarted)
	}
	step.parts = parts
	s.steps[idx] = step
	if initText := extractMergedGeminiText(parts); initText != "" {
		return onEvent(llm.TextDeltaEvent{OutputIndex: idx, Text: initText})
	}
	return nil
}

func (s *geminiInteractionsState) handleStepDelta(msg geminiInteractEvent, onEvent func(llm.StreamEvent) error) error {
	idx, err := s.requireStepIndex(msg, "step.delta")
	if err != nil {
		return err
	}
	if msg.Metadata != nil && msg.Metadata.TotalUsage != nil {
		s.mergeUsage(msg.Metadata.TotalUsage)
	}
	rawDelta := jsontext.Value(bytes.TrimSpace(msg.RawDelta))
	if len(rawDelta) == 0 || bytes.Equal(rawDelta, []byte("null")) {
		return protocolViolationError(llm.ProtocolGeminiInteractions, "gemini step.delta missing delta payload", s.responseStarted)
	}
	var delta geminiInteractDelta
	if err := json.Unmarshal(rawDelta, &delta); err != nil {
		return err
	}
	if delta.Metadata != nil && delta.Metadata.TotalUsage != nil {
		s.mergeUsage(delta.Metadata.TotalUsage)
	}
	step := s.steps[idx]
	if step == nil {
		return protocolViolationError(llm.ProtocolGeminiInteractions, "gemini step.delta referenced unknown or closed step index", s.responseStarted)
	}
	return s.applyStepDelta(step, delta, rawDelta, onEvent)
}

func isGeminiInputEchoStep(stepType string) bool {
	return stepType == wireTypeUserInput || stepType == wireTypeFunctionResult
}

func (s *geminiInteractionsState) applyStepDelta(
	step *geminiInteractStepState,
	delta geminiInteractDelta,
	rawDelta jsontext.Value,
	onEvent func(llm.StreamEvent) error,
) error {
	if isGeminiInputEchoStep(step.stepType) {
		return nil
	}
	switch step.stepType {
	case wireTypeModelOutput:
		return s.applyModelOutputDelta(step, delta, rawDelta, onEvent)
	case wireTypeThought:
		return s.applyThoughtDelta(step, delta, onEvent)
	case wireTypeFunctionCall:
		return s.applyFunctionCallDelta(step, delta, onEvent)
	default:
		return nil
	}
}

func (s *geminiInteractionsState) applyModelOutputDelta(
	step *geminiInteractStepState,
	delta geminiInteractDelta,
	rawDelta jsontext.Value,
	onEvent func(llm.StreamEvent) error,
) error {
	switch {
	case delta.Type == wireTypeText:
		return s.applyModelOutputTextDelta(step, delta.Text, rawDelta, onEvent)
	case isGeminiMediaContentType(delta.Type):
		return s.applyModelOutputMediaDelta(step, delta.Type, rawDelta)
	case delta.Type == "text_annotation_delta" || delta.Type == "image_annotation_delta":
		return s.applyModelOutputAnnotationDelta(step, delta.Type, rawDelta)
	default:
		return protocolViolationError(llm.ProtocolGeminiInteractions, "unsupported delta type "+delta.Type+" for model_output step", s.responseStarted)
	}
}

func (s *geminiInteractionsState) applyModelOutputTextDelta(
	step *geminiInteractStepState,
	textDelta string,
	rawDelta jsontext.Value,
	onEvent func(llm.StreamEvent) error,
) error {
	fields, err := unmarshalRawObjectFields(rawDelta)
	if err != nil || !hasJSONStringField(fields, wireTypeText) {
		return protocolViolationError(llm.ProtocolGeminiInteractions, "gemini text delta missing string text field", s.responseStarted)
	}
	anns, annErr := extractOptionalAnnotationsFromFields(fields)
	if annErr != nil {
		return protocolViolationError(llm.ProtocolGeminiInteractions, "gemini text delta carried invalid annotations", s.responseStarted)
	}
	part := ensureTrailingGeminiTextPart(&step.parts)
	part.text.WriteString(textDelta)
	part.annotations = append(part.annotations, anns...)
	mergeExtraGeminiPartFields(part, fields)
	if textDelta == "" {
		return nil
	}
	return onEvent(llm.TextDeltaEvent{OutputIndex: step.index, Text: textDelta})
}

func (s *geminiInteractionsState) applyModelOutputMediaDelta(
	step *geminiInteractStepState,
	deltaType string,
	rawDelta jsontext.Value,
) error {
	fields, err := unmarshalRawObjectFields(rawDelta)
	if err != nil || !validateGeminiMediaPartFields(deltaType, fields) {
		return protocolViolationError(llm.ProtocolGeminiInteractions, "gemini media delta missing required data, image mime_type, or uri", s.responseStarted)
	}
	anns, annErr := extractOptionalAnnotationsFromFields(fields)
	if annErr != nil {
		return protocolViolationError(llm.ProtocolGeminiInteractions, "gemini media delta carried invalid annotations", s.responseStarted)
	}
	delete(fields, wireKeyType)
	delete(fields, wireKeyAnnotations)
	part := &geminiContentPart{partType: deltaType, fields: fields, annotations: anns}
	step.parts = append(step.parts, part)
	return nil
}

func (s *geminiInteractionsState) applyModelOutputAnnotationDelta(
	step *geminiInteractStepState,
	deltaType string,
	rawDelta jsontext.Value,
) error {
	targetType := wireTypeText
	if deltaType == "image_annotation_delta" {
		targetType = wireKeyImage
	}
	if len(step.parts) == 0 || step.parts[len(step.parts)-1].partType != targetType {
		return protocolViolationError(llm.ProtocolGeminiInteractions, "gemini "+deltaType+" arrived without matching preceding "+targetType+" content", s.responseStarted)
	}
	fields, err := unmarshalRawObjectFields(rawDelta)
	if err != nil {
		return protocolViolationError(llm.ProtocolGeminiInteractions, "gemini "+deltaType+" must be a JSON object", s.responseStarted)
	}
	anns, err := extractRequiredAnnotationsFromFields(fields)
	if err != nil {
		return protocolViolationError(llm.ProtocolGeminiInteractions, "gemini "+deltaType+" missing valid annotations array", s.responseStarted)
	}
	target := step.parts[len(step.parts)-1]
	target.annotations = append(target.annotations, anns...)
	return nil
}

func (s *geminiInteractionsState) applyThoughtDelta(
	step *geminiInteractStepState,
	delta geminiInteractDelta,
	onEvent func(llm.StreamEvent) error,
) error {
	switch delta.Type {
	case wireTypeText:
		if delta.Text == "" {
			return nil
		}
		step.thought.WriteString(delta.Text)
		return onEvent(llm.ReasoningDeltaEvent{OutputIndex: step.index, Text: delta.Text})
	case "thought_summary", wireTypeThought:
		thoughtText := extractGeminiThoughtDelta(delta)
		if thoughtText == "" {
			return nil
		}
		step.thought.WriteString(thoughtText)
		return onEvent(llm.ReasoningDeltaEvent{OutputIndex: step.index, Text: thoughtText})
	case "thought_signature":
		return s.applyStepSignature(step, delta.Signature)
	default:
		return protocolViolationError(llm.ProtocolGeminiInteractions, "unsupported delta type "+delta.Type+" for thought step", s.responseStarted)
	}
}

func (s *geminiInteractionsState) applyFunctionCallDelta(
	step *geminiInteractStepState,
	delta geminiInteractDelta,
	onEvent func(llm.StreamEvent) error,
) error {
	if delta.Type != "arguments_delta" {
		return protocolViolationError(llm.ProtocolGeminiInteractions, "unsupported delta type "+delta.Type+" for function_call step", s.responseStarted)
	}
	argDelta, err := decodeJSONStringArg(llm.ProtocolGeminiInteractions, step.name, delta.Arguments, true)
	if err != nil {
		return err
	}
	step.argsJSON.WriteString(argDelta)
	return onEvent(llm.ToolCallDeltaEvent{
		CallID:         step.callID,
		ToolName:       step.name,
		ArgumentsDelta: argDelta,
	})
}

func (s *geminiInteractionsState) applyStepSignature(step *geminiInteractStepState, sig string) error {
	if sig == "" || step.signature == sig {
		return nil
	}
	if step.signature != "" {
		return protocolViolationError(llm.ProtocolGeminiInteractions, "gemini step received conflicting thought_signature values", s.responseStarted)
	}
	step.signature = sig
	return nil
}

func (s *geminiInteractionsState) handleStepStop(msg geminiInteractEvent, onEvent func(llm.StreamEvent) error) error {
	idx, err := s.requireStepIndex(msg, "step.stop")
	if err != nil {
		return err
	}
	if msg.Usage != nil {
		s.mergeUsage(msg.Usage)
	}
	step := s.steps[idx]
	if step == nil {
		return protocolViolationError(llm.ProtocolGeminiInteractions, "gemini step.stop referenced unknown or already-closed step index", s.responseStarted)
	}
	delete(s.steps, idx)

	item, hasItem, err := s.materializeStep(step)
	if err != nil {
		return err
	}
	s.completedIndices[idx] = true
	if hasItem {
		s.completedItems[idx] = item
	}
	return s.flushOrderedPrefix(onEvent)
}

func (s *geminiInteractionsState) materializeStep(step *geminiInteractStepState) (llm.InputItem, bool, error) {
	if isGeminiInputEchoStep(step.stepType) {
		return nil, false, nil
	}
	switch step.stepType {
	case wireTypeThought:
		if step.thought.Len() == 0 && step.signature == "" {
			return nil, false, nil
		}
		return llm.ReasoningItem{
			Text:      step.thought.String(),
			Signature: step.signature,
		}, true, nil
	case wireTypeModelOutput:
		item, hasItem, err := step.modelOutput()
		s.hasModelOutput = s.hasModelOutput || hasItem
		return item, hasItem, err
	case wireTypeFunctionCall:
		args, err := resolveGeminiInteractionsToolArgs(step.name, step.argsJSON.String(), step.initialArgs)
		if err != nil {
			return nil, false, err
		}
		s.hasToolCalls = true
		return llm.ToolCallItem{
			CallID:    step.callID,
			Name:      step.name,
			Arguments: args,
		}, true, nil
	default:
		if len(bytes.TrimSpace(step.rawStep)) == 0 {
			return nil, false, nil
		}
		return llm.UnknownItem{
			Protocol: llm.ProtocolGeminiInteractions,
			Raw:      bytes.Clone(step.rawStep),
		}, true, nil
	}
}

func (step *geminiInteractStepState) modelOutput() (llm.InputItem, bool, error) {
	text := extractMergedGeminiText(step.parts)
	hasMedia, structured := false, step.signature != ""
	for _, part := range step.parts {
		hasMedia = hasMedia || part.partType != wireTypeText
		structured = structured || len(part.fields) > 0 || len(part.annotations) > 0
	}
	if text == "" && !hasMedia {
		return nil, false, nil
	}
	if !hasMedia && !structured {
		return llm.MessageItem{Role: llm.RoleAssistant, Text: text}, true, nil
	}
	raw, err := buildMergedGeminiModelOutputStep(step.rawStep, step.parts)
	if err != nil {
		return nil, false, err
	}
	item := llm.UnknownItem{Protocol: llm.ProtocolGeminiInteractions, Raw: raw, Text: text}
	if hasMedia {
		item.Parts = step.portableParts()
	}
	return item, true, nil
}

// The native step still carries annotations and signatures. For a different
// upstream only its ordered, user-visible content is portable.
func (step *geminiInteractStepState) portableParts() []llm.ContentPart {
	out := make([]llm.ContentPart, 0, len(step.parts))
	for _, p := range step.parts {
		if p.partType == wireTypeText {
			if p.text.Len() != 0 {
				out = append(out, llm.ContentPart{Type: llm.ContentPartTypeText, Text: p.text.String()})
			}
			continue
		}
		if part, ok := toPortableGeminiMediaPart(p); ok {
			out = append(out, part)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func toPortableGeminiMediaPart(p *geminiContentPart) (llm.ContentPart, bool) {
	data, uri, mimeType := extractGeminiMediaFields(p.fields)
	part := llm.ContentPart{MIMEType: mimeType}
	if p.partType == wireKeyImage {
		if data != "" && mimeType != "" {
			part.Type = llm.ContentPartTypeImageBase64
			part.Data = data
			return part, true
		}
		if uri != "" {
			part.Type = llm.ContentPartTypeImageURL
			part.URL = uri
			return part, true
		}
		return llm.ContentPart{}, false
	}
	if data != "" {
		part.Type = llm.ContentPartTypeFile
		part.Data = data
		return part, true
	}
	if uri != "" {
		part.Type = llm.ContentPartTypeFile
		part.URL = uri
		return part, true
	}
	return llm.ContentPart{}, false
}

func extractMergedGeminiText(parts []*geminiContentPart) string {
	if len(parts) == 1 {
		return parts[0].text.String()
	}
	var sb strings.Builder
	for _, p := range parts {
		if p.partType == wireTypeText && p.text.Len() > 0 {
			sb.WriteString(p.text.String())
		}
	}
	return sb.String()
}

func (s *geminiInteractionsState) flushOrderedPrefix(onEvent func(llm.StreamEvent) error) error {
	for s.completedIndices[s.nextEmitIdx] {
		if item, ok := s.completedItems[s.nextEmitIdx]; ok {
			// Keep the first call and its successors in order until requires_action is confirmed.
			if _, tool := item.(llm.ToolCallItem); tool {
				return nil
			}
			delete(s.completedItems, s.nextEmitIdx)
			if err := onEvent(llm.OutputItemEvent{Item: item}); err != nil {
				return err
			}
		}
		s.nextEmitIdx++
	}
	return nil
}

func (s *geminiInteractionsState) flushAllRemainingCompleted(onEvent func(llm.StreamEvent) error) error {
	for _, idx := range slices.Sorted(maps.Keys(s.completedItems)) {
		item := s.completedItems[idx]
		delete(s.completedItems, idx)
		if err := onEvent(llm.OutputItemEvent{Item: item}); err != nil {
			return err
		}
	}
	return nil
}

func (s *geminiInteractionsState) handleComplete(msg geminiInteractEvent, onEvent func(llm.StreamEvent) error) error {
	if err := s.captureInteractionMeta(msg, onEvent); err != nil {
		return err
	}
	if len(s.steps) > 0 {
		return streamTruncatedError(llm.ProtocolGeminiInteractions, "gemini interaction.completed arrived with unclosed steps")
	}
	reason, err := s.validateTerminalInteractionStatus(msg)
	if err != nil {
		return err
	}
	if err := s.flushAllRemainingCompleted(onEvent); err != nil {
		return err
	}
	if s.hasUsage {
		if err := onEvent(llm.UsageEvent{Usage: s.usage()}); err != nil {
			return err
		}
	}
	if err := onEvent(llm.CompletedEvent{FinishReason: reason}); err != nil {
		return err
	}
	s.finishReason = reason
	s.emittedFinish = true
	return errStreamDone
}

func (s *geminiInteractionsState) validateTerminalInteractionStatus(msg geminiInteractEvent) (llm.FinishReason, error) {
	status, err := resolveGeminiEventStatus(msg, s.responseStarted)
	if err != nil {
		return "", err
	}
	switch status {
	case "completed", "requires_action":
		if msg.Error != nil || msg.Interaction != nil && msg.Interaction.Error != nil {
			return "", protocolViolationError(llm.ProtocolGeminiInteractions, "gemini interaction.completed reported success with an embedded error", s.responseStarted)
		}
		return s.validateSuccessTerminalStatus(status)
	case "failed", "cancelled", "canceled", wireStatusIncomplete:
		return "", s.buildTerminalFailureError(status, msg)
	default:
		return "", protocolViolationError(llm.ProtocolGeminiInteractions, "gemini interaction.completed carried missing or unexpected status "+status, s.responseStarted)
	}
}

func (s *geminiInteractionsState) validateSuccessTerminalStatus(status string) (llm.FinishReason, error) {
	if s.storeRequired && s.interactionID == "" {
		return "", protocolViolationError(llm.ProtocolGeminiInteractions, "stored gemini interaction completed without an interaction id", s.responseStarted)
	}
	if status == "requires_action" {
		if !s.hasToolCalls {
			return "", protocolViolationError(llm.ProtocolGeminiInteractions, "gemini interaction.completed reported requires_action without any tool calls", s.responseStarted)
		}
		return llm.FinishReasonToolCalls, nil
	}
	if s.hasToolCalls {
		return "", protocolViolationError(llm.ProtocolGeminiInteractions, "gemini interaction reported completed status despite pending function calls", s.responseStarted)
	}
	if !s.hasModelOutput {
		return "", protocolViolationError(llm.ProtocolGeminiInteractions, "gemini interaction completed without any model output", s.responseStarted)
	}
	return llm.FinishReasonStop, nil
}

func (s *geminiInteractionsState) buildTerminalFailureError(status string, msg geminiInteractEvent) error {
	if msg.Interaction != nil && msg.Interaction.Error != nil {
		return streamProtocolError(llm.ProtocolGeminiInteractions, msg.Interaction.Error, errorClassificationCtx{
			hasContinuation: s.hasContinuation,
			responseStarted: s.responseStarted,
		})
	}
	return &llm.ProtocolError{
		Protocol:         llm.ProtocolGeminiInteractions,
		Code:             "interaction_" + status,
		Message:          "gemini interaction ended with terminal status " + status,
		Retryable:        status == "failed" || status == wireStatusIncomplete,
		OutcomeUncertain: s.responseStarted,
	}
}

func resolveGeminiInteractionsToolArgs(toolName, streamed string, initial jsontext.Value) (jsontext.Value, error) {
	hasInitial := len(bytes.TrimSpace(initial)) > 0
	if streamed != "" && hasInitial {
		streamedObj, err := parseUpstreamToolArgs(llm.ProtocolGeminiInteractions, toolName, streamed)
		if err != nil {
			return nil, err
		}
		initialObj, err := validateJSONObject(initial)
		if err != nil {
			return nil, invalidToolArgumentsError(llm.ProtocolGeminiInteractions, toolName)
		}
		if !domain.JSONValuesEqualLossless(initialObj, jsontext.Value(`{}`)) && !domain.JSONValuesEqualLossless(streamedObj, initialObj) {
			return nil, invalidToolArgumentsError(llm.ProtocolGeminiInteractions, toolName)
		}
		return streamedObj, nil
	}
	return resolveStreamedToolArgs(llm.ProtocolGeminiInteractions, toolName, streamed, initial, true)
}

func isGeminiMediaContentType(partType string) bool {
	switch partType {
	case wireKeyImage, "audio", "video", wireTypeDocument, wireTypeFile:
		return true
	default:
		return false
	}
}

func extractGeminiMediaFields(fields map[string]jsontext.Value) (string, string, string) {
	return strings.TrimSpace(decodeRawStringField(fields[wireKeyData])),
		strings.TrimSpace(decodeRawStringField(fields["uri"])),
		strings.TrimSpace(decodeRawStringField(fields["mime_type"]))
}

func validateGeminiMediaPartFields(partType string, fields map[string]jsontext.Value) bool {
	data, uri, mimeType := extractGeminiMediaFields(fields)
	if uri != "" {
		return true
	}
	if data == "" {
		return false
	}
	return partType != wireKeyImage || mimeType != ""
}

func extractGeminiStepContentParts(raw jsontext.Value) ([]*geminiContentPart, error) {
	trimmed := jsontext.Value(bytes.TrimSpace(raw))
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if !trimmed.IsValid() {
		return nil, errors.New("gemini model_output content is invalid JSON")
	}
	if trimmed.Kind() == '"' {
		var plain string
		if err := json.Unmarshal(trimmed, &plain); err != nil {
			return nil, errors.New("gemini model_output string content failed to decode")
		}
		if plain == "" {
			return nil, nil
		}
		part := &geminiContentPart{partType: wireTypeText}
		part.text.WriteString(plain)
		return []*geminiContentPart{part}, nil
	}
	if trimmed.Kind() != '[' {
		return nil, errors.New("gemini model_output content must be a string or array")
	}
	var rawParts []jsontext.Value
	if err := json.Unmarshal(trimmed, &rawParts); err != nil {
		return nil, errors.New("gemini model_output content array failed to decode")
	}
	out := make([]*geminiContentPart, 0, len(rawParts))
	for _, rp := range rawParts {
		part, err := parseOneGeminiContentPart(rp)
		if err != nil {
			return nil, err
		}
		out = append(out, part)
	}
	return out, nil
}

func parseOneGeminiContentPart(raw jsontext.Value) (*geminiContentPart, error) {
	fields, err := unmarshalRawObjectFields(raw)
	if err != nil {
		return nil, errors.New("gemini model_output content part must be a JSON object")
	}
	anns, annErr := extractOptionalAnnotationsFromFields(fields)
	if annErr != nil {
		return nil, errors.New("gemini model_output content part carried invalid annotations")
	}
	delete(fields, wireKeyAnnotations)

	partType, hasType, typeErr := decodeGeminiPartType(fields)
	if typeErr != nil {
		return nil, typeErr
	}
	if (!hasType && hasJSONStringField(fields, wireTypeText)) || partType == wireTypeText {
		return buildInitialGeminiTextPart(fields, anns)
	}
	if isGeminiMediaContentType(partType) {
		return buildInitialGeminiMediaPart(partType, fields, anns)
	}
	return nil, errors.New("gemini model_output carried unsupported content part type " + partType)
}

func decodeGeminiPartType(fields map[string]jsontext.Value) (string, bool, error) {
	typeRaw, hasType := fields[wireKeyType]
	if !hasType {
		return "", false, nil
	}
	if !hasJSONStringField(fields, wireKeyType) {
		return "", true, errors.New("gemini model_output content part type must be a string")
	}
	return decodeRawStringField(typeRaw), true, nil
}

func buildInitialGeminiTextPart(
	fields map[string]jsontext.Value,
	anns []jsontext.Value,
) (*geminiContentPart, error) {
	if !hasJSONStringField(fields, wireTypeText) {
		return nil, errors.New("gemini model_output text content part missing string text")
	}
	txt := decodeRawStringField(fields[wireTypeText])
	delete(fields, wireKeyType)
	delete(fields, wireTypeText)
	part := &geminiContentPart{partType: wireTypeText, fields: fields, annotations: anns}
	part.text.WriteString(txt)
	return part, nil
}

func buildInitialGeminiMediaPart(
	partType string,
	fields map[string]jsontext.Value,
	anns []jsontext.Value,
) (*geminiContentPart, error) {
	if !validateGeminiMediaPartFields(partType, fields) {
		return nil, errors.New("gemini model_output " + partType + " content missing required data, image mime_type, or uri")
	}
	delete(fields, wireKeyType)
	return &geminiContentPart{partType: partType, fields: fields, annotations: anns}, nil
}

func mergeExtraGeminiPartFields(part *geminiContentPart, fields map[string]jsontext.Value) {
	for k, v := range fields {
		if k == wireKeyType || k == wireTypeText || k == wireKeyAnnotations {
			continue
		}
		trimmed := jsontext.Value(bytes.TrimSpace(v))
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		if part.fields == nil {
			part.fields = make(map[string]jsontext.Value)
		}
		part.fields[k] = bytes.Clone(trimmed)
	}
}

func ensureTrailingGeminiTextPart(parts *[]*geminiContentPart) *geminiContentPart {
	if n := len(*parts); n > 0 && (*parts)[n-1].partType == wireTypeText {
		return (*parts)[n-1]
	}
	part := &geminiContentPart{partType: wireTypeText}
	*parts = append(*parts, part)
	return part
}

func buildMergedGeminiModelOutputStep(rawStep jsontext.Value, parts []*geminiContentPart) (jsontext.Value, error) {
	stepFields, err := unmarshalRawObjectFields(rawStep)
	if err != nil {
		stepFields = make(map[string]jsontext.Value)
	}
	if _, ok := stepFields[wireKeyType]; !ok {
		typeRaw, encErr := json.Marshal(wireTypeModelOutput)
		if encErr != nil {
			return nil, encErr
		}
		stepFields[wireKeyType] = jsontext.Value(typeRaw)
	}
	encodedParts := make([]jsontext.Value, 0, len(parts))
	for _, p := range parts {
		rawPart, encErr := marshalGeminiContentPart(p)
		if encErr != nil {
			return nil, encErr
		}
		encodedParts = append(encodedParts, rawPart)
	}
	contentRaw, err := json.Marshal(encodedParts)
	if err != nil {
		return nil, err
	}
	stepFields[wireKeyContent] = jsontext.Value(contentRaw)
	merged, err := json.Marshal(stepFields)
	if err != nil {
		return nil, err
	}
	return jsontext.Value(merged), nil
}

func marshalGeminiContentPart(p *geminiContentPart) (jsontext.Value, error) {
	fields := make(map[string]jsontext.Value, len(p.fields)+3)
	maps.Copy(fields, p.fields)
	typeRaw, err := json.Marshal(p.partType)
	if err != nil {
		return nil, err
	}
	fields[wireKeyType] = jsontext.Value(typeRaw)
	if p.partType == wireTypeText {
		textRaw, textErr := json.Marshal(p.text.String())
		if textErr != nil {
			return nil, textErr
		}
		fields[wireTypeText] = jsontext.Value(textRaw)
	}
	if len(p.annotations) > 0 {
		annRaw, annErr := json.Marshal(p.annotations)
		if annErr != nil {
			return nil, annErr
		}
		fields[wireKeyAnnotations] = jsontext.Value(annRaw)
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	return jsontext.Value(out), nil
}

func unmarshalRawObjectFields(raw jsontext.Value) (map[string]jsontext.Value, error) {
	trimmed := jsontext.Value(bytes.TrimSpace(raw))
	if len(trimmed) == 0 || !trimmed.IsValid() || trimmed.Kind() != '{' {
		return nil, errors.New("expected JSON object")
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		fields = make(map[string]jsontext.Value)
	}
	return fields, nil
}

func decodeRawStringField(raw jsontext.Value) string {
	trimmed := jsontext.Value(bytes.TrimSpace(raw))
	if len(trimmed) == 0 || trimmed.Kind() != '"' {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) != nil {
		return ""
	}
	return s
}

func hasJSONStringField(fields map[string]jsontext.Value, key string) bool {
	raw, exists := fields[key]
	if !exists {
		return false
	}
	trimmed := jsontext.Value(bytes.TrimSpace(raw))
	return len(trimmed) > 0 && trimmed.Kind() == '"'
}

func extractOptionalAnnotationsFromFields(fields map[string]jsontext.Value) ([]jsontext.Value, error) {
	annRaw, exists := fields[wireKeyAnnotations]
	if !exists {
		return nil, nil
	}
	trimmed := jsontext.Value(bytes.TrimSpace(annRaw))
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	return decodeJSONArrayValues(trimmed)
}

func extractRequiredAnnotationsFromFields(fields map[string]jsontext.Value) ([]jsontext.Value, error) {
	annRaw, exists := fields[wireKeyAnnotations]
	if !exists {
		return nil, errors.New("missing annotations array")
	}
	return decodeJSONArrayValues(jsontext.Value(bytes.TrimSpace(annRaw)))
}

func decodeJSONArrayValues(trimmed jsontext.Value) ([]jsontext.Value, error) {
	if len(trimmed) == 0 || trimmed.Kind() != '[' {
		return nil, errors.New("expected JSON array for annotations")
	}
	var anns []jsontext.Value
	if err := json.Unmarshal(trimmed, &anns); err != nil {
		return nil, err
	}
	return anns, nil
}

func extractGeminiThoughtDelta(delta geminiInteractDelta) string {
	if delta.Content != nil && delta.Content.Text != "" && (delta.Content.Type == "" || delta.Content.Type == wireTypeText) {
		return delta.Content.Text
	}
	if delta.Text != "" {
		return delta.Text
	}
	return delta.Thought
}

func extractGeminiStepParts(raw jsontext.Value) string {
	trimmed := jsontext.Value(bytes.TrimSpace(raw))
	if len(trimmed) == 0 || !trimmed.IsValid() {
		return ""
	}
	if trimmed.Kind() == '"' {
		var plain string
		if json.Unmarshal(trimmed, &plain) == nil {
			return plain
		}
		return ""
	}
	if trimmed.Kind() != '[' {
		return ""
	}
	var parts []struct {
		Type string  `json:"type"`
		Text *string `json:"text"`
	}
	if json.Unmarshal(trimmed, &parts) != nil {
		return ""
	}
	var texts []string
	for _, p := range parts {
		if p.Text == nil || (p.Type != "" && p.Type != wireTypeText) {
			continue
		}
		texts = append(texts, *p.Text)
	}
	return strings.Join(texts, "\n\n")
}

func buildGeminiInteractionRequest(model string, req llm.StreamRequest) (geminiInteractionRequest, error) {
	continuationID := strings.TrimSpace(req.ContinuationID)
	if req.Store != nil && !*req.Store && continuationID != "" {
		return geminiInteractionRequest{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"store=false cannot be combined with continuation_id on Gemini Interactions",
			"store",
			apperr.ViolationNotAllowed,
			"omit continuation_id when store is false",
		)
	}
	thinkingLevel := mapGeminiThinkingLevel(req.ReasoningEffort)
	input, err := encodeGeminiInteractionInput(req.Input, continuationID != "")
	if err != nil {
		return geminiInteractionRequest{}, err
	}
	out := geminiInteractionRequest{
		Model:                 model,
		SystemInstruction:     req.SystemPrompt,
		PreviousInteractionID: continuationID,
		Store:                 req.Store,
		Input:                 input,
		Stream:                true,
	}
	if req.MaxOutputTokens > 0 || req.Temperature != nil || thinkingLevel != "" {
		out.GenerationConfig = &geminiInteractGenCfg{
			MaxOutputTokens: req.MaxOutputTokens,
			Temperature:     req.Temperature,
			ThinkingLevel:   thinkingLevel,
		}
	}
	for _, t := range req.Tools {
		params, paramErr := validateToolSchemaObject(t.Parameters, t.Name)
		if paramErr != nil {
			return geminiInteractionRequest{}, paramErr
		}
		out.Tools = append(out.Tools, geminiInteractTool{
			Type:        wireTypeFunction,
			Name:        t.Name,
			Description: t.Description,
			Parameters:  params,
		})
	}
	return out, nil
}

func mapGeminiThinkingLevel(e llm.ReasoningEffort) string {
	switch e {
	case "", llm.ReasoningEffortNone, llm.ReasoningEffortAuto:
		return ""
	case llm.ReasoningEffortMinimal:
		return "minimal"
	case llm.ReasoningEffortLow:
		return "low"
	case llm.ReasoningEffortMedium:
		return "medium"
	case llm.ReasoningEffortHigh, llm.ReasoningEffortXHigh, llm.ReasoningEffortMax:
		return "high"
	default:
		return ""
	}
}

func encodeGeminiInteractionInput(items []llm.InputItem, hasContinuation bool) ([]any, error) {
	if hasContinuation {
		return encodeGeminiIncrementalSteps(items)
	}
	return encodeGeminiFullStepList(items)
}

func encodeGeminiIncrementalSteps(items []llm.InputItem) ([]any, error) {
	var out []any
	for _, rawItem := range items {
		switch item := rawItem.(type) {
		case llm.MessageItem:
			if item.Role == llm.RoleAssistant {
				return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "continuation input only accepts user or developer messages", "input", apperr.ViolationNotAllowed, "omit continuation_id to replay full conversation history")
			}
			out = append(out, map[string]any{
				wireKeyType:    wireTypeUserInput,
				wireKeyContent: encodeGeminiInteractionContentParts(effectiveMessageParts(item)),
			})
		case llm.ToolResultItem:
			out = append(out, encodeGeminiFunctionResultStep(item))
		default:
			return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "continuation input only accepts user messages and tool results", "input", apperr.ViolationNotAllowed, "omit continuation_id to replay full conversation history")
		}
	}
	return out, nil
}

func encodeGeminiFullStepList(items []llm.InputItem) ([]any, error) {
	var out []any
	for _, item := range items {
		step, include, err := encodeGeminiStep(item)
		if err != nil {
			return nil, err
		}
		if include {
			out = append(out, step)
		}
	}
	return out, nil
}

func encodeGeminiStep(rawItem llm.InputItem) (any, bool, error) {
	switch item := rawItem.(type) {
	case llm.MessageItem:
		stepType := wireTypeUserInput
		if item.Role == llm.RoleAssistant {
			stepType = wireTypeModelOutput
		}
		return map[string]any{
			wireKeyType:    stepType,
			wireKeyContent: encodeGeminiInteractionContentParts(effectiveMessageParts(item)),
		}, true, nil
	case llm.ReasoningItem:
		if item.Text == "" && item.Signature == "" {
			return nil, false, nil
		}
		step := map[string]any{wireKeyType: wireTypeThought}
		if item.Signature != "" {
			step["signature"] = item.Signature
		}
		if item.Text != "" {
			step["summary"] = []map[string]string{{wireKeyType: wireTypeText, wireTypeText: item.Text}}
		}
		return step, true, nil
	case llm.ToolCallItem:
		return encodeGeminiFunctionCallStep(item)
	case llm.ToolResultItem:
		return encodeGeminiFunctionResultStep(item), true, nil
	case llm.UnknownItem:
		return encodeOpaqueJSONItem(item, llm.ProtocolGeminiInteractions)
	default:
		return nil, false, invalidInputItemError()
	}
}

func encodeGeminiInteractionContentParts(parts []llm.ContentPart) []map[string]any {
	out := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case llm.ContentPartTypeText:
			out = append(out, map[string]any{wireKeyType: wireTypeText, wireTypeText: p.Text})
		case llm.ContentPartTypeImageURL:
			m := map[string]any{wireKeyType: wireKeyImage, "uri": p.URL}
			if p.MIMEType != "" {
				m["mime_type"] = p.MIMEType
			}
			out = append(out, m)
		case llm.ContentPartTypeImageBase64:
			out = append(out, map[string]any{wireKeyType: wireKeyImage, wireKeyData: p.Data, "mime_type": p.MIMEType})
		case llm.ContentPartTypeFile:
			m := map[string]any{wireKeyType: wireTypeDocument}
			if p.Data != "" {
				m[wireKeyData] = p.Data
			} else if p.URL != "" {
				m["uri"] = p.URL
			}
			if p.MIMEType != "" {
				m["mime_type"] = p.MIMEType
			}
			out = append(out, m)
		}
	}
	return out
}

// Gemini Interactions attaches thought signatures to thought steps, not function_call steps.
func encodeGeminiFunctionCallStep(item llm.ToolCallItem) (map[string]any, bool, error) {
	args, err := validateRequestToolArgs(item.Arguments, item.CallID)
	if err != nil {
		return nil, false, err
	}
	return map[string]any{
		wireKeyType: wireTypeFunctionCall,
		"id":        item.CallID,
		wireKeyName: item.Name,
		"arguments": args,
	}, true, nil
}

func encodeGeminiFunctionResultStep(item llm.ToolResultItem) map[string]any {
	var result any = item.Output
	if len(item.Parts) > 0 {
		result = encodeGeminiInteractionContentParts(item.Parts)
	}
	step := map[string]any{
		wireKeyType:   wireTypeFunctionResult,
		wireKeyCallID: item.CallID,
		wireKeyName:   item.Name,
		"result":      result,
	}
	if item.IsError {
		step["is_error"] = true
	}
	return step
}

func mapGeminiInteractUsage(u *geminiInteractUsage) llm.Usage {
	if u == nil {
		return llm.Usage{}
	}
	inputTokens := tokenCount(u.TotalInputTokens)
	outputTokens := tokenCount(u.TotalOutputTokens)
	cachedTokens := tokenCount(u.TotalCachedTokens)
	reasoningTokens := tokenCount(u.TotalThoughtTokens)
	// Interactions reports visible output separately from thoughts.
	if reasoningTokens != nil {
		outputTokens = sumTokens(outputTokens, reasoningTokens)
	}
	return llm.Usage{
		InputTokens:     inputTokens,
		OutputTokens:    outputTokens,
		CachedTokens:    cachedTokens,
		ReasoningTokens: reasoningTokens,
		TotalTokens:     totalTokens(u.TotalTokens, inputTokens, outputTokens),
	}
}
