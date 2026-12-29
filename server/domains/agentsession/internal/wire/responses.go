package wire

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"maps"
	"math"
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
	wireTypeCustom                = "custom"
	wireTypeCustomToolCall        = "custom_tool_call"
	wireTypeCustomToolCallOutput  = "custom_tool_call_output"
	wireKeyCustomInput            = "input"
	wireEventFnArgsDelta          = "response.function_call_arguments.delta"
	wireEventFnArgsDone           = "response.function_call_arguments.done"
	wireEventCustomToolInputDelta = "response.custom_tool_call_input.delta"
	wireEventCustomToolInputDone  = "response.custom_tool_call_input.done"
	wireTypeSummaryText           = "summary_text"
	wireTypeMessage               = "message"
	wireTypeCompaction            = "compaction"
	wireTypeCompactionTrigger     = "compaction_trigger"
	headerCodexBetaFeatures       = "X-Codex-Beta-Features"
	remoteCompactionV2Feature     = "remote_compaction_v2"
	msgResponsesTerminalConflict  = "response terminal output conflicted with previously emitted output_item.done"
	msgResponsesTerminalAmbiguous = "response terminal output could not be uniquely aligned with output_item.done"
	msgResponsesArgumentConflict  = "response.function_call_arguments.done conflicted with the completed call"
)

const (
	previewKindReasoning previewKind = iota + 1
	previewKindMessage
)

const (
	reasoningKindNone reasoningKind = iota
	reasoningKindSummary
	reasoningKindContent
)

const (
	previewRoleStart previewEventRole = iota
	previewRoleFragment
	previewRoleFinalize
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
	Store              bool            `json:"store"`
	PreviousResponseID string          `json:"previous_response_id,omitzero"`
	Include            []string        `json:"include,omitzero"`
	Reasoning          responsesReason `json:"reasoning,omitzero"`
	ServiceTier        llm.ServiceTier `json:"service_tier,omitzero"`
	PromptCacheKey     string          `json:"prompt_cache_key,omitzero"`
	Temperature        *float64        `json:"temperature,omitempty"`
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
	Type        string                `json:"type"`
	Name        string                `json:"name"`
	Description string                `json:"description,omitzero"`
	Parameters  jsontext.Value        `json:"parameters,omitzero"`
	Strict      *bool                 `json:"strict,omitzero"`
	Format      *llm.CustomToolFormat `json:"format,omitzero"`
}

type responsesArgumentFrame struct {
	OutputIndex *int           `json:"output_index"`
	ItemID      string         `json:"item_id"`
	CallID      string         `json:"call_id"`
	Name        string         `json:"name"`
	Arguments   jsontext.Value `json:"arguments"`
	Input       jsontext.Value `json:"input"`
	isCustom    bool
}

type responsesSSEPayload struct {
	responsesArgumentFrame
	Output       []jsontext.Value   `json:"output"`
	Type         string             `json:"type"`
	Delta        string             `json:"delta"`
	Text         string             `json:"text"`
	Part         jsontext.Value     `json:"part"`
	SummaryIndex *int               `json:"summary_index"`
	ContentIndex *int               `json:"content_index"`
	Item         jsontext.Value     `json:"item"`
	Headers      map[string]string  `json:"headers"`
	Code         any                `json:"code"`
	Param        string             `json:"param"`
	Message      string             `json:"message"`
	Response     *responsesEnvelope `json:"response"`
	Error        *errorBody         `json:"error"`
}

type responsesEnvelope struct {
	ID                string               `json:"id"`
	Model             string               `json:"model"`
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
	Type             string                 `json:"type"`
	ID               string                 `json:"id"`
	Role             string                 `json:"role"`
	Phase            string                 `json:"phase"`
	CallID           string                 `json:"call_id"`
	Name             string                 `json:"name"`
	Arguments        jsontext.Value         `json:"arguments"`
	Input            jsontext.Value         `json:"input"`
	EncryptedContent string                 `json:"encrypted_content"`
	Content          jsontext.Value         `json:"content"`
	Summary          []responsesContentPart `json:"summary"`
}

type responsesContentPart struct {
	Type        string         `json:"type"`
	Text        *string        `json:"text"`
	Refusal     *string        `json:"refusal"`
	Annotations jsontext.Value `json:"annotations"`
}

type responsesStreamState struct {
	protocol          llm.Protocol
	responseID        string
	responseStarted   bool
	progressStatus    string
	terminalItems     []llm.InputItem
	callByItemID      map[string]responsesCallMeta
	callByOutputIndex map[int]responsesCallMeta
	callByCallID      map[string]responsesCallMeta
	previewSlots      *previewSlotAllocator
	reasoningPreviews map[int]*reasoningOutputPreview
	doneArguments     []responsesArgumentFrame
	toolErr           error
	doneByIndex       map[int]llm.InputItem
	doneRawByIndex    map[int]jsontext.Value
	seenNoIndexItems  []llm.InputItem
	seenNoIndexSlots  []int
	seenCallIDs       map[string]struct{}
	finishReason      llm.FinishReason
	usage             llm.Usage
	hasUsage          bool
	hasRefusal        bool
}

type previewKind uint8

type reasoningKind uint8

type previewEventRole uint8

type previewSlotKey struct {
	kind   previewKind
	itemID string
}

type previewNativeKey struct {
	kind  previewKind
	index int
}

type previewSlotMeta struct {
	kind      previewKind
	itemID    string
	nativeIdx *int
	closed    bool
	emitted   bool
}

type previewSlotAllocator struct {
	slots    map[int]*previewSlotMeta
	byItemID map[previewSlotKey]int
	byNative map[previewNativeKey]int
}

type reasoningPartState struct {
	buf       strings.Builder
	done      bool
	emitted   int
	sepSent   bool
	ambiguous bool
}

type reasoningSource struct {
	parts   map[int]*reasoningPartState
	tainted bool
}

type reasoningOutputPreview struct {
	slot             int
	contentImmediate bool
	summary          reasoningSource
	content          reasoningSource
	chosen           reasoningKind
	emittedUpTo      int
	emittedMax       bool
	emittedText      strings.Builder
}

type reasoningEmitStep struct {
	idx     int
	emitted int
	sepSent bool
}

type terminalReasoningPlan struct {
	origIdx int
	item    responsesWireItem
	partial bool
}

type responsesStrictDTO struct {
	Type             string         `json:"type"`
	ID               string         `json:"id"`
	EncryptedContent *string        `json:"encrypted_content"`
	Summary          jsontext.Value `json:"summary"`
	Content          jsontext.Value `json:"content"`
	Role             string         `json:"role"`
	Phase            string         `json:"phase"`
	CallID           string         `json:"call_id"`
	Name             string         `json:"name"`
	Namespace        *string        `json:"namespace"`
	Arguments        jsontext.Value `json:"arguments"`
	Input            jsontext.Value `json:"input"`
}

type responsesCallMeta struct {
	callID string
	name   string
}

// A call ID identifies a pending function, not an entire conversation.
type responsesToolBatch map[string]string

func newPreviewSlotAllocator() *previewSlotAllocator {
	return &previewSlotAllocator{
		slots:    make(map[int]*previewSlotMeta),
		byItemID: make(map[previewSlotKey]int),
		byNative: make(map[previewNativeKey]int),
	}
}

func (a *previewSlotAllocator) lookupKeys(kind previewKind, itemID string, nativeIdx *int) (int, bool, int, bool) {
	var idSlot, natSlot int
	var idOK, natOK bool
	if itemID != "" {
		idSlot, idOK = a.byItemID[previewSlotKey{kind: kind, itemID: itemID}]
	}
	if nativeIdx != nil && *nativeIdx >= 0 {
		natSlot, natOK = a.byNative[previewNativeKey{kind: kind, index: *nativeIdx}]
	}
	return idSlot, idOK, natSlot, natOK
}

func (a *previewSlotAllocator) slotIdentityCompatible(slot int, itemID string, nativeIdx *int) bool {
	meta := a.slots[slot]
	if meta == nil {
		return false
	}
	if itemID != "" && meta.itemID != "" && meta.itemID != itemID {
		return false
	}
	if nativeIdx != nil && *nativeIdx >= 0 && meta.nativeIdx != nil && *meta.nativeIdx != *nativeIdx {
		return false
	}
	return true
}

func (a *previewSlotAllocator) lookupExisting(kind previewKind, itemID string, nativeIdx *int) (int, bool) {
	idSlot, idOK, natSlot, natOK := a.lookupKeys(kind, itemID, nativeIdx)
	if idOK && natOK {
		if idSlot != natSlot {
			return -1, false
		}
		return idSlot, true
	}
	if idOK && a.slotIdentityCompatible(idSlot, itemID, nativeIdx) {
		return idSlot, true
	}
	if natOK && a.slotIdentityCompatible(natSlot, itemID, nativeIdx) {
		return natSlot, true
	}
	return -1, false
}

func (a *previewSlotAllocator) bindSlot(slot int, itemID string, nativeIdx *int) {
	meta := a.slots[slot]
	if itemID != "" && meta.itemID == "" {
		meta.itemID = itemID
		a.byItemID[previewSlotKey{kind: meta.kind, itemID: itemID}] = slot
	}
	if nativeIdx != nil && *nativeIdx >= 0 && meta.nativeIdx == nil {
		idx := *nativeIdx
		meta.nativeIdx = &idx
		a.byNative[previewNativeKey{kind: meta.kind, index: idx}] = slot
	}
}

func (a *previewSlotAllocator) detachAndClose(slot int) {
	meta := a.slots[slot]
	if meta == nil {
		return
	}
	if meta.itemID != "" {
		delete(a.byItemID, previewSlotKey{kind: meta.kind, itemID: meta.itemID})
		meta.itemID = ""
	}
	if meta.nativeIdx != nil {
		delete(a.byNative, previewNativeKey{kind: meta.kind, index: *meta.nativeIdx})
		meta.nativeIdx = nil
	}
	meta.closed = true
}

func (a *previewSlotAllocator) alloc(kind previewKind, itemID string, nativeIdx *int) int {
	var slot int
	if nativeIdx != nil && *nativeIdx >= 0 && a.slots[*nativeIdx] == nil {
		slot = *nativeIdx
	} else {
		for candidate := 0; ; candidate++ {
			if a.slots[candidate] == nil {
				slot = candidate
				break
			}
		}
	}
	a.slots[slot] = &previewSlotMeta{kind: kind}
	a.bindSlot(slot, itemID, nativeIdx)
	return slot
}

func (a *previewSlotAllocator) uniqueMatchingSlot(kind previewKind, reserved map[int]bool, match func(*previewSlotMeta) bool) (int, bool) {
	found := -1
	for slot, meta := range a.slots {
		if meta.kind != kind || meta.closed || reserved[slot] || !match(meta) {
			continue
		}
		if found >= 0 {
			return 0, false
		}
		found = slot
	}
	return found, found >= 0
}

func (a *previewSlotAllocator) resolveSingleHit(slot int, itemID string, nativeIdx *int) int {
	if a.slots[slot].closed || !a.slotIdentityCompatible(slot, itemID, nativeIdx) {
		return -1
	}
	a.bindSlot(slot, itemID, nativeIdx)
	return slot
}

func (a *previewSlotAllocator) resolveUnmatched(kind previewKind, itemID string, nativeIdx *int, role previewEventRole, reserved map[int]bool) int {
	hasNative := nativeIdx != nil && *nativeIdx >= 0
	if itemID == "" && !hasNative {
		if slot, ok := a.uniqueMatchingSlot(kind, reserved, func(m *previewSlotMeta) bool {
			return m.itemID == "" && m.nativeIdx == nil
		}); ok {
			return slot
		}
		if slot, ok := a.uniqueMatchingSlot(kind, reserved, func(*previewSlotMeta) bool { return true }); ok {
			return slot
		}
		return a.alloc(kind, "", nil)
	}
	if role == previewRoleFinalize {
		if slot, ok := a.uniqueMatchingSlot(kind, reserved, func(m *previewSlotMeta) bool {
			idOK := itemID == "" || m.itemID == "" || m.itemID == itemID
			natOK := !hasNative || m.nativeIdx == nil || *m.nativeIdx == *nativeIdx
			return idOK && natOK
		}); ok {
			a.bindSlot(slot, itemID, nativeIdx)
			return slot
		}
	}
	return a.alloc(kind, itemID, nativeIdx)
}

func (a *previewSlotAllocator) closeSlot(slot int) {
	if meta := a.slots[slot]; meta != nil {
		meta.closed = true
	}
}

func (src *reasoningSource) ensurePart(idx int) *reasoningPartState {
	if src.parts == nil {
		src.parts = make(map[int]*reasoningPartState)
	}
	p := src.parts[idx]
	if p == nil {
		p = &reasoningPartState{}
		src.parts[idx] = p
	}
	return p
}

func (src *reasoningSource) hasNonBlank() bool {
	for _, p := range src.parts {
		if strings.TrimSpace(p.buf.String()) != "" {
			return true
		}
	}
	return false
}

func (src *reasoningSource) hasEmittedAfter(partIdx int) bool {
	for idx, p := range src.parts {
		if idx > partIdx && (p.sepSent || p.emitted > 0) {
			return true
		}
	}
	return false
}

func newReasoningOutputPreview(slot int, contentImmediate bool) *reasoningOutputPreview {
	return &reasoningOutputPreview{
		slot:             slot,
		contentImmediate: contentImmediate,
	}
}

func (o *reasoningOutputPreview) sourceFor(kind reasoningKind) *reasoningSource {
	if kind == reasoningKindSummary {
		return &o.summary
	}
	return &o.content
}

func (o *reasoningOutputPreview) recordGrowth(kind reasoningKind, src *reasoningSource, partIdx int) {
	if o.chosen != kind || (!o.emittedMax && partIdx >= o.emittedUpTo) {
		return
	}
	if src.hasEmittedAfter(partIdx) {
		src.tainted = true
		return
	}
	o.emittedMax = false
	o.emittedUpTo = partIdx
}

func (o *reasoningOutputPreview) applyDelta(kind reasoningKind, partIdx int, delta string) {
	if delta == "" || (o.chosen != reasoningKindNone && o.chosen != kind) {
		return
	}
	src := o.sourceFor(kind)
	if src.tainted {
		return
	}
	src.ensurePart(partIdx).buf.WriteString(delta)
	o.recordGrowth(kind, src, partIdx)
}

func (o *reasoningOutputPreview) applySnapshot(kind reasoningKind, partIdx int, full string, markDone bool) {
	if o.chosen != reasoningKindNone && o.chosen != kind {
		return
	}
	src := o.sourceFor(kind)
	if src.tainted {
		return
	}
	p := src.ensurePart(partIdx)
	prev := p.buf.String()
	if p.ambiguous {
		prev = prev[:p.emitted]
		p.buf.Reset()
		p.buf.WriteString(prev)
		p.ambiguous = false
	}
	switch {
	case p.emitted == 0 && !p.sepSent:
		p.buf.Reset()
		p.buf.WriteString(full)
	case full == prev:
	case strings.HasPrefix(full, prev):
		p.buf.WriteString(full[len(prev):])
		o.recordGrowth(kind, src, partIdx)
	case strings.HasPrefix(prev, full):
	default:
		src.tainted = true
	}
	if markDone {
		p.done = true
	}
}

func (o *reasoningOutputPreview) selectSource(closed bool) reasoningKind {
	if o.chosen != reasoningKindNone {
		if o.sourceFor(o.chosen).tainted {
			return reasoningKindNone
		}
		return o.chosen
	}
	if !o.summary.tainted && o.summary.hasNonBlank() {
		return reasoningKindSummary
	}
	if (closed || o.contentImmediate) && !o.content.tainted && o.content.hasNonBlank() {
		return reasoningKindContent
	}
	return reasoningKindNone
}

func (o *reasoningOutputPreview) collectFlushChunk(src *reasoningSource, closed bool) (string, []reasoningEmitStep, int, bool) {
	if o.emittedMax {
		return "", nil, o.emittedUpTo, true
	}
	if !closed {
		return o.collectOpenFlushChunk(src)
	}
	return o.collectClosedFlushChunk(src)
}

func (o *reasoningOutputPreview) appendFlushPart(chunk *strings.Builder, steps *[]reasoningEmitStep, anyPart *bool, nextUpTo *int, hitMax *bool, idx int, p *reasoningPartState) {
	text := p.buf.String()
	step := reasoningEmitStep{idx: idx, emitted: p.emitted, sepSent: p.sepSent}
	if !p.sepSent {
		if *anyPart {
			chunk.WriteString("\n\n")
		}
		step.sepSent = true
	}
	if p.emitted < len(text) {
		chunk.WriteString(text[p.emitted:])
		step.emitted = len(text)
	}
	*anyPart = true
	*steps = append(*steps, step)
	if !p.done {
		return
	}
	if idx == math.MaxInt {
		*hitMax = true
		return
	}
	*nextUpTo = idx + 1
}

func (o *reasoningOutputPreview) collectOpenFlushChunk(src *reasoningSource) (string, []reasoningEmitStep, int, bool) {
	var chunk strings.Builder
	var steps []reasoningEmitStep
	anyPart, nextUpTo, hitMax := o.emittedText.Len() > 0, o.emittedUpTo, false
	for i := o.emittedUpTo; ; {
		p := src.parts[i]
		if p == nil || p.ambiguous || (p.buf.Len() == 0 && !p.done) {
			break
		}
		o.appendFlushPart(&chunk, &steps, &anyPart, &nextUpTo, &hitMax, i, p)
		if !p.done || hitMax {
			break
		}
		i = nextUpTo
	}
	return chunk.String(), steps, nextUpTo, hitMax
}

func (o *reasoningOutputPreview) collectClosedFlushChunk(src *reasoningSource) (string, []reasoningEmitStep, int, bool) {
	var chunk strings.Builder
	var steps []reasoningEmitStep
	anyPart, nextUpTo, hitMax := o.emittedText.Len() > 0, o.emittedUpTo, false
	for _, idx := range slices.Sorted(maps.Keys(src.parts)) {
		if hitMax || idx < o.emittedUpTo {
			continue
		}
		p := src.parts[idx]
		if p.ambiguous {
			break
		}
		o.appendFlushPart(&chunk, &steps, &anyPart, &nextUpTo, &hitMax, idx, p)
	}
	return chunk.String(), steps, nextUpTo, hitMax
}

func (o *reasoningOutputPreview) flush(meta *previewSlotMeta, onEvent func(llm.StreamEvent) error) error {
	closed := meta != nil && meta.closed
	kind := o.selectSource(closed)
	if kind == reasoningKindNone {
		return nil
	}
	src := o.sourceFor(kind)
	out, steps, nextUpTo, hitMax := o.collectFlushChunk(src, closed)
	if len(steps) == 0 || (o.emittedText.Len() == 0 && strings.TrimSpace(out) == "") {
		return nil
	}
	if out != "" {
		if err := onEvent(llm.ReasoningDeltaEvent{OutputIndex: o.slot, Text: out}); err != nil {
			return err
		}
		o.chosen = kind
		o.emittedText.WriteString(out)
		if meta != nil {
			meta.emitted = true
		}
	}
	for _, st := range steps {
		p := src.parts[st.idx]
		p.emitted = st.emitted
		p.sepSent = st.sepSent
	}
	o.emittedUpTo = nextUpTo
	o.emittedMax = hitMax
	return nil
}

func (o *reasoningOutputPreview) finalizeAuthoritative(meta *previewSlotMeta, authKind reasoningKind, fullText string, onEvent func(llm.StreamEvent) error) error {
	if o.chosen != reasoningKindNone {
		if o.sourceFor(o.chosen).tainted || authKind != o.chosen {
			return nil
		}
	} else if o.summary.tainted && o.content.tainted {
		return nil
	}
	out, ok := o.authoritativeTail(authKind, fullText)
	if !ok {
		return nil
	}
	if err := onEvent(llm.ReasoningDeltaEvent{OutputIndex: o.slot, Text: out}); err != nil {
		return err
	}
	if o.chosen == reasoningKindNone {
		o.chosen = authKind
	}
	o.emittedText.WriteString(out)
	if meta != nil {
		meta.emitted = true
	}
	return nil
}

func (o *reasoningOutputPreview) authoritativeTail(authKind reasoningKind, fullText string) (string, bool) {
	if o.emittedText.Len() == 0 {
		if authKind == reasoningKindNone || strings.TrimSpace(fullText) == "" {
			return "", false
		}
		return fullText, true
	}
	prev := o.emittedText.String()
	if fullText == prev {
		return "", false
	}
	if strings.HasPrefix(fullText, prev) {
		return fullText[len(prev):], true
	}
	o.sourceFor(o.chosen).tainted = true
	return "", false
}

func (e *Executor) streamResponses(
	ctx context.Context,
	target domain.ResolvedTarget,
	req llm.StreamRequest,
	onEvent func(llm.StreamEvent) error,
) (llm.StreamResult, error) {
	protocol := target.Endpoint.Protocol
	payload, err := buildResponsesRequest(protocol, target.Capabilities, req)
	if err != nil {
		return llm.StreamResult{}, err
	}
	if openAIReq, ok := payload.(openAIResponsesRequest); ok && protocol == llm.ProtocolResponses && req.ResponsesSessionKey != "" {
		if res, handled, wsErr := e.tryStreamResponsesWebSocket(ctx, target, req, openAIReq, onEvent); handled {
			return res, wsErr
		}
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
		previewSlots:      newPreviewSlotAllocator(),
		reasoningPreviews: make(map[int]*reasoningOutputPreview),
		doneByIndex:       make(map[int]llm.InputItem),
		doneRawByIndex:    make(map[int]jsontext.Value),
		seenCallIDs:       make(map[string]struct{}),
	}
	ttft, done, streamErr := e.readSSEStream(ctx, protocol, resp.Body, start, &state.responseStarted, state.handleEvent, onEvent)
	res := llm.StreamResult{Model: req.Model, Usage: state.usage, TTFT: ttft, Elapsed: time.Since(start)}
	if streamErr != nil {
		return res, streamErr
	}
	if !done {
		if state.toolErr != nil {
			return res, classifyStreamFailure(ctx, protocol, state.toolErr, false, state.responseStarted)
		}
		return res, streamTruncatedError(protocol, "responses stream ended before response.completed or response.incomplete")
	}
	res.FinishReason = state.finishReason
	return res, nil
}

func (s *responsesStreamState) madeProgress(kind, delta string) bool {
	switch kind {
	case "response.created", "response.queued", "response.in_progress":
		return advanceStatus(&s.progressStatus, kind)
	case "response.output_text.delta", "response.reasoning_summary_text.delta", "response.reasoning_text.delta", wireEventFnArgsDelta, wireEventCustomToolInputDelta:
		return delta != ""
	default:
		return strings.HasSuffix(kind, ".added") || strings.HasSuffix(kind, ".done") || kind == wireEventResponseCompleted || kind == wireEventResponseIncomplete
	}
}

func (s *responsesStreamState) handleEvent(ev sse.Event, progress streamProgress, onEvent func(llm.StreamEvent) error) error {
	if ev.Data == sseDoneToken {
		return nil
	}
	var msg responsesSSEPayload
	data := []byte(ev.Data)
	if err := json.Unmarshal(data, &msg); err != nil {
		// A malformed unrelated field must not hide the first valid delta.
		var probe struct {
			Type  string `json:"type"`
			Delta string `json:"delta"`
		}
		if progress != nil && json.Unmarshal(data, &probe) == nil && s.madeProgress(cmp.Or(probe.Type, ev.Type), probe.Delta) {
			progress()
		}
		return err
	}
	eventType := cmp.Or(msg.Type, ev.Type)
	if progress != nil && s.madeProgress(eventType, msg.Delta) {
		progress()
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
	return s.dispatchStreamEvent(eventType, msg, onEvent)
}

func (s *responsesStreamState) dispatchStreamEvent(eventType string, msg responsesSSEPayload, onEvent func(llm.StreamEvent) error) error {
	switch eventType {
	case "response.output_text.delta":
		return s.emitOptionalTextDelta(msg, onEvent)
	case "response.reasoning_summary_part.added":
		return s.handleReasoningSummaryPart(msg, false, onEvent)
	case "response.reasoning_summary_part.done":
		return s.handleReasoningSummaryPart(msg, true, onEvent)
	case "response.reasoning_summary_text.delta":
		return s.handleReasoningDelta(reasoningKindSummary, msg.SummaryIndex, "summary_index", msg, onEvent)
	case "response.reasoning_summary_text.done":
		return s.handleReasoningPartDone(reasoningKindSummary, msg.SummaryIndex, "summary_index", msg, onEvent)
	case "response.reasoning_text.delta":
		return s.handleReasoningDelta(reasoningKindContent, msg.ContentIndex, "content_index", msg, onEvent)
	case "response.reasoning_text.done":
		return s.handleReasoningPartDone(reasoningKindContent, msg.ContentIndex, "content_index", msg, onEvent)
	case "response.output_item.added":
		return s.handleItemAdded(msg.OutputIndex, msg.Item, onEvent)
	case wireEventFnArgsDelta, wireEventFnArgsDone,
		wireEventCustomToolInputDelta, wireEventCustomToolInputDone:
		return s.handleToolArgumentEvent(eventType, msg, onEvent)
	case wireEventOutputItemDone:
		return s.handleItemDone(msg.OutputIndex, msg.Item, onEvent)
	default:
		return nil
	}
}

func (s *responsesStreamState) handleToolArgumentEvent(eventType string, msg responsesSSEPayload, onEvent func(llm.StreamEvent) error) error {
	switch eventType {
	case wireEventFnArgsDelta, wireEventCustomToolInputDelta:
		meta := s.resolveCallMeta(msg)
		return onEvent(llm.ToolCallDeltaEvent{CallID: meta.callID, ToolName: meta.name, ArgumentsDelta: msg.Delta})
	case wireEventCustomToolInputDone:
		frame := msg.responsesArgumentFrame
		frame.isCustom = true
		s.doneArguments = append(s.doneArguments, frame)
		return nil
	default:
		s.doneArguments = append(s.doneArguments, msg.responsesArgumentFrame)
		return nil
	}
}

func (s *responsesStreamState) ensurePreviewState() {
	if s.previewSlots == nil {
		s.previewSlots = newPreviewSlotAllocator()
	}
	if s.reasoningPreviews == nil {
		s.reasoningPreviews = make(map[int]*reasoningOutputPreview)
	}
}

func (s *responsesStreamState) resolvePreviewSlot(kind previewKind, itemID string, nativeIdx *int, role previewEventRole, reserved map[int]bool) int {
	s.ensurePreviewState()
	a := s.previewSlots
	idSlot, idOK, natSlot, natOK := a.lookupKeys(kind, itemID, nativeIdx)
	if idOK && natOK {
		if idSlot == natSlot {
			if a.slots[idSlot].closed {
				return -1
			}
			return idSlot
		}
		return s.mergeComplementarySlots(kind, itemID, *nativeIdx, idSlot, natSlot)
	}
	if idOK {
		return a.resolveSingleHit(idSlot, itemID, nativeIdx)
	}
	if natOK {
		return a.resolveSingleHit(natSlot, itemID, nativeIdx)
	}
	return a.resolveUnmatched(kind, itemID, nativeIdx, role, reserved)
}

func (s *responsesStreamState) mergeComplementarySlots(kind previewKind, itemID string, nativeIdx, idSlot, natSlot int) int {
	a := s.previewSlots
	idMeta, natMeta := a.slots[idSlot], a.slots[natSlot]
	if idMeta.closed || natMeta.closed || idMeta.nativeIdx != nil || natMeta.itemID != "" {
		return -1
	}
	if kind == previewKindReasoning && idMeta.emitted && natMeta.emitted {
		for _, slot := range []int{idSlot, natSlot} {
			a.closeSlot(slot)
			if p := s.reasoningPreviews[slot]; p != nil {
				p.summary.tainted = true
				p.content.tainted = true
			}
		}
		return -1
	}
	keep, drop := natSlot, idSlot
	if idMeta.emitted && !natMeta.emitted {
		keep, drop = idSlot, natSlot
	}
	if kind == previewKindReasoning {
		s.mergeReasoningPreview(keep, drop)
	}
	a.detachAndClose(drop)
	idx := nativeIdx
	a.bindSlot(keep, itemID, &idx)
	return keep
}

func (s *responsesStreamState) mergeReasoningPreview(keepSlot, dropSlot int) {
	drop := s.reasoningPreviews[dropSlot]
	if drop == nil {
		return
	}
	keep := s.reasoningPreviews[keepSlot]
	if keep == nil {
		keep = newReasoningOutputPreview(keepSlot, s.protocol == llm.ProtocolDeepSeekResponses)
		s.reasoningPreviews[keepSlot] = keep
	}
	mergeReasoningSource(keep, reasoningKindSummary, &keep.summary, &drop.summary)
	mergeReasoningSource(keep, reasoningKindContent, &keep.content, &drop.content)
	delete(s.reasoningPreviews, dropSlot)
}

func mergeReasoningSource(keep *reasoningOutputPreview, kind reasoningKind, dst, src *reasoningSource) {
	if keep.chosen != reasoningKindNone && keep.chosen != kind {
		return
	}
	for partIdx, sp := range src.parts {
		if dst.parts == nil || dst.parts[partIdx] == nil {
			if dst.parts == nil {
				dst.parts = make(map[int]*reasoningPartState)
			}
			dst.parts[partIdx] = sp
			if keep.chosen == kind && sp.buf.Len() > 0 {
				keep.recordGrowth(kind, dst, partIdx)
			}
			continue
		}
		// Keep dst state when both sides touch the same part; pause streaming until a snapshot resolves ambiguity.
		dstPart := dst.parts[partIdx]
		dstPart.done = dstPart.done || sp.done
		if sp.buf.Len() > 0 {
			dstPart.ambiguous = true
		}
	}
}

func (s *responsesStreamState) reasoningPreviewFor(itemID string, outputIndex *int, role previewEventRole, reserved map[int]bool) (*reasoningOutputPreview, *previewSlotMeta, bool, error) {
	if outputIndex != nil && *outputIndex < 0 {
		return nil, nil, false, protocolViolationError(s.protocol, "negative reasoning output_index", true)
	}
	slot := s.resolvePreviewSlot(previewKindReasoning, itemID, outputIndex, role, reserved)
	if slot < 0 {
		return nil, nil, false, nil
	}
	preview := s.reasoningPreviews[slot]
	if preview == nil {
		preview = newReasoningOutputPreview(slot, s.protocol == llm.ProtocolDeepSeekResponses)
		s.reasoningPreviews[slot] = preview
	}
	return preview, s.previewSlots.slots[slot], true, nil
}

func (s *responsesStreamState) requirePartIndex(raw *int, field string) (int, error) {
	if raw == nil {
		return 0, nil
	}
	if *raw < 0 {
		return 0, protocolViolationError(s.protocol, "negative reasoning "+field, true)
	}
	return *raw, nil
}

func (s *responsesStreamState) emitOptionalTextDelta(msg responsesSSEPayload, onEvent func(llm.StreamEvent) error) error {
	if msg.Delta == "" {
		return nil
	}
	if msg.OutputIndex != nil && *msg.OutputIndex < 0 {
		return protocolViolationError(s.protocol, "negative text output_index", true)
	}
	slot := s.resolvePreviewSlot(previewKindMessage, msg.ItemID, msg.OutputIndex, previewRoleFragment, nil)
	if slot < 0 {
		return nil
	}
	if err := onEvent(llm.TextDeltaEvent{OutputIndex: slot, Text: msg.Delta}); err != nil {
		return err
	}
	if meta := s.previewSlots.slots[slot]; meta != nil {
		meta.emitted = true
	}
	return nil
}

func (s *responsesStreamState) handleReasoningSummaryPart(msg responsesSSEPayload, markDone bool, onEvent func(llm.StreamEvent) error) error {
	if s.protocol == llm.ProtocolDeepSeekResponses {
		return nil
	}
	partIdx, err := s.requirePartIndex(msg.SummaryIndex, "summary_index")
	if err != nil {
		return err
	}
	var part responsesContentPart
	if len(bytes.TrimSpace(msg.Part)) == 0 {
		return nil
	}
	if json.Unmarshal(msg.Part, &part) == nil && part.Type == wireTypeSummaryText && part.Text != nil {
		preview, meta, ok, pErr := s.reasoningPreviewFor(msg.ItemID, msg.OutputIndex, previewRoleFragment, nil)
		if pErr != nil || !ok {
			return pErr
		}
		preview.applySnapshot(reasoningKindSummary, partIdx, *part.Text, markDone)
		return preview.flush(meta, onEvent)
	}
	return nil
}

func (s *responsesStreamState) handleReasoningDelta(kind reasoningKind, rawPartIdx *int, field string, msg responsesSSEPayload, onEvent func(llm.StreamEvent) error) error {
	if kind == reasoningKindSummary && s.protocol == llm.ProtocolDeepSeekResponses {
		return nil
	}
	if msg.Delta == "" {
		return nil
	}
	partIdx, err := s.requirePartIndex(rawPartIdx, field)
	if err != nil {
		return err
	}
	preview, meta, ok, err := s.reasoningPreviewFor(msg.ItemID, msg.OutputIndex, previewRoleFragment, nil)
	if err != nil || !ok {
		return err
	}
	preview.applyDelta(kind, partIdx, msg.Delta)
	return preview.flush(meta, onEvent)
}

func (s *responsesStreamState) handleReasoningPartDone(kind reasoningKind, rawPartIdx *int, field string, msg responsesSSEPayload, onEvent func(llm.StreamEvent) error) error {
	if kind == reasoningKindSummary && s.protocol == llm.ProtocolDeepSeekResponses {
		return nil
	}
	partIdx, err := s.requirePartIndex(rawPartIdx, field)
	if err != nil {
		return err
	}
	preview, meta, ok, err := s.reasoningPreviewFor(msg.ItemID, msg.OutputIndex, previewRoleFragment, nil)
	if err != nil || !ok {
		return err
	}
	preview.applySnapshot(kind, partIdx, msg.Text, true)
	return preview.flush(meta, onEvent)
}

func (s *responsesStreamState) applyReasoningItemStart(outputIndex *int, wi responsesWireItem, onEvent func(llm.StreamEvent) error) error {
	preview, meta, ok, err := s.reasoningPreviewFor(wi.ID, outputIndex, previewRoleStart, nil)
	if err != nil || !ok {
		return err
	}
	if s.protocol != llm.ProtocolDeepSeekResponses {
		for i, part := range wi.Summary {
			if part.Type == wireTypeSummaryText && part.Text != nil {
				preview.applySnapshot(reasoningKindSummary, i, *part.Text, false)
			}
		}
	}
	for i, part := range decodeResponsesContentPartArray(wi.Content) {
		if part.Text != nil && isResponsesReasoningContentType(part.Type) {
			preview.applySnapshot(reasoningKindContent, i, *part.Text, false)
		}
	}
	return preview.flush(meta, onEvent)
}

func (s *responsesStreamState) finalizeReasoningPreview(preview *reasoningOutputPreview, meta *previewSlotMeta, wi responsesWireItem, onEvent func(llm.StreamEvent) error) error {
	meta.closed = true
	authKind, fullText := extractResponsesReasoningChoice(s.protocol, wi)
	return preview.finalizeAuthoritative(meta, authKind, fullText, onEvent)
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
	switch wi.Type {
	case wireTypeReasoning:
		return s.applyReasoningItemStart(outputIndex, wi, onEvent)
	case wireTypeMessage:
		if outputIndex != nil && *outputIndex < 0 {
			return protocolViolationError(s.protocol, "negative text output_index", true)
		}
		s.resolvePreviewSlot(previewKindMessage, wi.ID, outputIndex, previewRoleStart, nil)
		return nil
	case wireTypeFunctionCall, wireTypeCustomToolCall:
	default:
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

func (s *responsesStreamState) handleItemDone(outputIndex *int, raw jsontext.Value, onEvent func(llm.StreamEvent) error) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := s.recordDoneItem(outputIndex, s.decodeItem(raw), raw); err != nil {
		return err
	}
	var wi responsesWireItem
	if json.Unmarshal(raw, &wi) == nil {
		switch wi.Type {
		case wireTypeReasoning:
			preview, meta, ok, err := s.reasoningPreviewFor(wi.ID, outputIndex, previewRoleFinalize, nil)
			if err != nil || !ok {
				return err
			}
			if outputIndex == nil && len(s.seenNoIndexSlots) > 0 {
				s.seenNoIndexSlots[len(s.seenNoIndexSlots)-1] = preview.slot
			}
			return s.finalizeReasoningPreview(preview, meta, wi, onEvent)
		case wireTypeMessage:
			slot := s.resolvePreviewSlot(previewKindMessage, wi.ID, outputIndex, previewRoleFinalize, nil)
			if slot >= 0 {
				s.previewSlots.closeSlot(slot)
			}
		}
	}
	return nil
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

func (s *responsesStreamState) recordDoneItem(outputIndex *int, item llm.InputItem, raw jsontext.Value) error {
	if outputIndex != nil {
		return s.recordIndexedItem(*outputIndex, item, raw)
	}
	if len(s.doneByIndex) > 0 {
		return protocolViolationError(s.protocol, "responses stream mixed indexed and unindexed output_item.done events", s.responseStarted)
	}
	if err := s.registerToolCall(item); err != nil {
		return err
	}
	s.seenNoIndexItems = append(s.seenNoIndexItems, item)
	s.seenNoIndexSlots = append(s.seenNoIndexSlots, -1)
	return nil
}

func (s *responsesStreamState) recordIndexedItem(idx int, item llm.InputItem, raw jsontext.Value) error {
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
	if s.protocol == llm.ProtocolDeepSeekResponses {
		if s.doneRawByIndex == nil {
			s.doneRawByIndex = make(map[int]jsontext.Value)
		}
		s.doneRawByIndex[idx] = bytes.Clone(raw)
	}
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
	if resp != nil && resp.ID != "" {
		s.responseID = resp.ID
	}
	s.recordUsage(resp)
	if err := s.validateTerminalStatus(eventType, resp); err != nil {
		return err
	}
	reason, err := s.resolveTerminalReason(eventType, resp)
	if err != nil {
		return err
	}
	reconciled, plans, partial, err := s.terminalOutput(resp, reason)
	if err != nil {
		return err
	}
	if s.hasRefusal && reason == llm.FinishReasonStop {
		reason = llm.FinishReasonContentFilter
	}
	reason = normalizeTerminalFinishReason(reason, len(s.seenCallIDs) > 0)
	if err := s.flushTerminalReasoningPreviews(resp, partial, plans, onEvent); err != nil {
		return err
	}
	for _, item := range reconciled {
		if err := onEvent(llm.OutputItemEvent{Item: item}); err != nil {
			return err
		}
	}
	s.terminalItems = slices.Clone(reconciled)
	if err := emitCompletion(onEvent, reason, s.usage, s.hasUsage); err != nil {
		return err
	}
	s.finishReason = reason
	return errStreamDone
}

func (s *responsesStreamState) findClosedPartialSlot(plan terminalReasoningPlan, reserved map[int]bool) (int, bool) {
	s.ensurePreviewState()
	origIdx := plan.origIdx
	if slot, ok := s.previewSlots.lookupExisting(previewKindReasoning, plan.item.ID, &origIdx); ok {
		return slot, true
	}
	if len(s.doneByIndex) != 0 || origIdx < 0 || origIdx >= len(s.seenNoIndexSlots) {
		return -1, false
	}
	slot := s.seenNoIndexSlots[origIdx]
	if slot < 0 || reserved[slot] {
		return -1, false
	}
	meta := s.previewSlots.slots[slot]
	if meta == nil || meta.kind != previewKindReasoning || !meta.closed || !s.previewSlots.slotIdentityCompatible(slot, plan.item.ID, &origIdx) {
		return -1, false
	}
	return slot, true
}

func (s *responsesStreamState) flushClosedPartialPlan(plan terminalReasoningPlan, reserved map[int]bool, onEvent func(llm.StreamEvent) error) (bool, error) {
	if !plan.partial {
		return false, nil
	}
	slot, ok := s.findClosedPartialSlot(plan, reserved)
	if !ok {
		return false, nil
	}
	meta := s.previewSlots.slots[slot]
	if meta == nil || !meta.closed {
		return false, nil
	}
	if p := s.reasoningPreviews[slot]; p != nil {
		return true, s.finalizeReasoningPreview(p, meta, plan.item, onEvent)
	}
	return true, nil
}

func (s *responsesStreamState) reserveTerminalPlanSlots(plans []terminalReasoningPlan) map[int]bool {
	s.ensurePreviewState()
	var reserved map[int]bool
	reserve := func(slot int) {
		if reserved == nil {
			reserved = make(map[int]bool)
		}
		reserved[slot] = true
	}
	for _, plan := range plans {
		origIdx := plan.origIdx
		idSlot, idOK, natSlot, natOK := s.previewSlots.lookupKeys(previewKindReasoning, plan.item.ID, &origIdx)
		if idOK {
			reserve(idSlot)
		}
		if natOK {
			reserve(natSlot)
		}
	}
	return reserved
}

func (s *responsesStreamState) flushTerminalReasoningPreviews(resp *responsesEnvelope, partial bool, plans []terminalReasoningPlan, onEvent func(llm.StreamEvent) error) error {
	if resp == nil || resp.Output == nil {
		return s.flushOpenReasoningPreviews(partial, onEvent)
	}
	reserved := s.reserveTerminalPlanSlots(plans)
	for _, plan := range plans {
		handled, err := s.flushClosedPartialPlan(plan, reserved, onEvent)
		if err != nil {
			return err
		}
		if handled {
			continue
		}
		origIdx := plan.origIdx
		preview, meta, ok, err := s.reasoningPreviewFor(plan.item.ID, &origIdx, previewRoleFinalize, reserved)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if err := s.finalizeReasoningPreview(preview, meta, plan.item, onEvent); err != nil {
			return err
		}
	}
	return nil
}

func (s *responsesStreamState) flushOpenReasoningPreviews(partial bool, onEvent func(llm.StreamEvent) error) error {
	if s.previewSlots == nil || len(s.reasoningPreviews) == 0 {
		return nil
	}
	for _, slot := range slices.Sorted(maps.Keys(s.reasoningPreviews)) {
		meta := s.previewSlots.slots[slot]
		if meta == nil || meta.closed {
			continue
		}
		p := s.reasoningPreviews[slot]
		meta.closed = true
		if !partial && p.chosen == reasoningKindNone {
			continue
		}
		if err := p.flush(meta, onEvent); err != nil {
			return err
		}
	}
	return nil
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

func (s *responsesStreamState) terminalOutput(resp *responsesEnvelope, reason llm.FinishReason) ([]llm.InputItem, []terminalReasoningPlan, bool, error) {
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
	partial := reason != llm.FinishReasonStop || s.hasRefusal
	if partial {
		var plans []terminalReasoningPlan
		if hasOutput {
			plans = collectTerminalReasoningPlans(*resp.Output, items, nil, true)
		}
		return slices.DeleteFunc(items, func(item llm.InputItem) bool {
			_, call := item.(llm.ToolCallItem)
			return item == nil || call
		}), plans, true, nil
	}
	if s.toolErr != nil {
		return nil, nil, false, s.toolErr
	}
	var plans []terminalReasoningPlan
	if hasOutput {
		var err error
		items, plans, err = s.reconcileTerminalOutput(items, resp.Output)
		if err != nil {
			return nil, nil, false, err
		}
	}
	if err := s.validateArguments(items, indices); err != nil {
		return nil, nil, false, err
	}
	return items, plans, false, nil
}

func collectTerminalReasoningPlans(rawOutput []jsontext.Value, items []llm.InputItem, onlyIndices []int, partial bool) []terminalReasoningPlan {
	var plans []terminalReasoningPlan
	appendAt := func(origIdx int) {
		if _, ok := items[origIdx].(llm.ReasoningItem); !ok {
			return
		}
		var wi responsesWireItem
		if json.Unmarshal(rawOutput[origIdx], &wi) != nil || wi.Type != wireTypeReasoning {
			return
		}
		plans = append(plans, terminalReasoningPlan{
			origIdx: origIdx,
			item:    wi,
			partial: partial,
		})
	}
	if onlyIndices == nil {
		for idx := range items {
			appendAt(idx)
		}
		return plans
	}
	for _, idx := range onlyIndices {
		appendAt(idx)
	}
	return plans
}

func (s *responsesStreamState) observedItemAt(idx int) (llm.InputItem, bool) {
	if prev, ok := s.doneByIndex[idx]; ok {
		return prev, true
	}
	if len(s.doneByIndex) == 0 && idx >= 0 && idx < len(s.seenNoIndexItems) {
		return s.seenNoIndexItems[idx], true
	}
	return nil, false
}

func (s *responsesStreamState) reconcileTerminalOutput(terminal []llm.InputItem, rawTerminal *[]jsontext.Value) ([]llm.InputItem, []terminalReasoningPlan, error) {
	reconciled, unmatched, posErr := s.tryReconcilePositional(terminal)
	if posErr == nil {
		var plans []terminalReasoningPlan
		if rawTerminal != nil && len(unmatched) > 0 {
			plans = collectTerminalReasoningPlans(*rawTerminal, terminal, unmatched, false)
		}
		return reconciled, plans, nil
	}
	if s.protocol != llm.ProtocolDeepSeekResponses || len(terminal) == 0 || isProtocolErrCode(posErr, codeDuplicateToolCallID) {
		return nil, nil, posErr
	}
	done, ok := s.contiguousDoneItems()
	if !ok || len(done) == 0 {
		return nil, nil, posErr
	}
	if len(s.doneByIndex) == len(terminal) && rawTerminal != nil && matchesReissuedIDs(done, s.doneRawByIndex, *rawTerminal) {
		return done, nil, nil
	}
	items, err := s.reconcileTextReasoningOmission(done, terminal)
	return items, nil, err
}

func matchesReissuedIDs(done []llm.InputItem, doneRaw map[int]jsontext.Value, terminalRaw []jsontext.Value) bool {
	n := len(terminalRaw)
	if n == 0 || len(done) != n || len(doneRaw) != n {
		return false
	}
	seenIDs := make(map[string]int, n)
	changed := false
	registerID := func(id string, slot int) bool {
		if strings.TrimSpace(id) == "" {
			return false
		}
		if prev, exists := seenIDs[id]; exists && prev != slot {
			return false
		}
		seenIDs[id] = slot
		return true
	}
	for i := range n {
		dRaw, ok := doneRaw[i]
		if !ok {
			return false
		}
		doneID, termID, equal := compareReissuedItemDTOs(done[i], dRaw, terminalRaw[i])
		if !equal || !registerID(doneID, i) || !registerID(termID, i) {
			return false
		}
		if doneID != termID {
			changed = true
		}
	}
	return changed
}

func compareReissuedItemDTOs(doneItem llm.InputItem, doneRaw, termRaw jsontext.Value) (string, string, bool) {
	var a, b responsesStrictDTO
	if json.Unmarshal(doneRaw, &a) != nil || json.Unmarshal(termRaw, &b) != nil || a.Type != b.Type {
		return "", "", false
	}
	return a.ID, b.ID, reissuedDTOEqual(doneItem, a, b)
}

func reissuedDTOEqual(doneItem llm.InputItem, a, b responsesStrictDTO) bool {
	switch a.Type {
	case wireTypeReasoning:
		return reissuedReasoningEqual(doneItem, a, b)
	case wireTypeMessage:
		return reissuedMessageEqual(doneItem, a, b)
	case wireTypeFunctionCall, wireTypeCustomToolCall:
		return reissuedToolCallEqual(doneItem, a, b)
	default:
		return false
	}
}

func reissuedToolCallEqual(doneItem llm.InputItem, a, b responsesStrictDTO) bool {
	if _, ok := doneItem.(llm.ToolCallItem); !ok || a.Namespace != nil || b.Namespace != nil || a.CallID != b.CallID || a.Name != b.Name {
		return false
	}
	if a.Type == wireTypeCustomToolCall {
		return strictJSONStringEqual(a.Input, b.Input)
	}
	return strictJSONStringEqual(a.Arguments, b.Arguments)
}

func reissuedReasoningEqual(doneItem llm.InputItem, a, b responsesStrictDTO) bool {
	_, ok := doneItem.(llm.ReasoningItem)
	return ok &&
		optionalStringPtrEqual(a.EncryptedContent, b.EncryptedContent) &&
		summaryJSONEqualLossless(a.Summary, b.Summary) &&
		isAbsentNullOrArray(a.Content) && isAbsentNullOrArray(b.Content) &&
		contentJSONEqualLossless(a.Content, b.Content)
}

func reissuedMessageEqual(doneItem llm.InputItem, a, b responsesStrictDTO) bool {
	_, isMsg := doneItem.(llm.MessageItem)
	return isMsg &&
		(a.Role == "" || a.Role == wireRoleAssistant) &&
		a.Role == b.Role && a.Phase == b.Phase &&
		contentJSONEqualLossless(a.Content, b.Content)
}

func isAbsentNullOrArray(raw jsontext.Value) bool {
	trimmed := jsontext.Value(bytes.TrimSpace(raw))
	return len(trimmed) == 0 || (trimmed.IsValid() && (trimmed.Kind() == 'n' || trimmed.Kind() == '['))
}

func optionalStringPtrEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func strictJSONStringEqual(a, b jsontext.Value) bool {
	sa, okA := strictJSONString(a)
	sb, okB := strictJSONString(b)
	return okA && okB && sa == sb
}

func strictJSONString(raw jsontext.Value) (string, bool) {
	trimmed := jsontext.Value(bytes.TrimSpace(raw))
	if len(trimmed) == 0 || !trimmed.IsValid() || trimmed.Kind() != '"' {
		return "", false
	}
	var s string
	if json.Unmarshal(trimmed, &s) != nil {
		return "", false
	}
	return s, true
}

func summaryJSONEqualLossless(a, b jsontext.Value) bool {
	ta := jsontext.Value(bytes.TrimSpace(a))
	tb := jsontext.Value(bytes.TrimSpace(b))
	if len(ta) == 0 {
		ta = jsontext.Value("[]")
	}
	if len(tb) == 0 {
		tb = jsontext.Value("[]")
	}
	return ta.IsValid() && ta.Kind() == '[' && tb.IsValid() && tb.Kind() == '[' && domain.JSONValuesEqualLossless(ta, tb)
}

func contentJSONEqualLossless(a, b jsontext.Value) bool {
	ta := jsontext.Value(bytes.TrimSpace(a))
	tb := jsontext.Value(bytes.TrimSpace(b))
	if len(ta) == 0 {
		ta = jsontext.Value("null")
	}
	if len(tb) == 0 {
		tb = jsontext.Value("null")
	}
	return domain.JSONValuesEqualLossless(ta, tb)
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
		var (
			completed llm.InputItem
			decodeErr error
		)
		if frame.isCustom {
			completed, decodeErr = decodeResponsesCustomToolCall(s.protocol, responsesWireItem{
				ID:     frame.ItemID,
				CallID: cmp.Or(frame.CallID, call.CallID),
				Name:   cmp.Or(frame.Name, call.Name),
				Input:  frame.Input,
			})
		} else {
			completed, decodeErr = decodeResponsesFunctionCall(s.protocol, responsesWireItem{
				ID:        frame.ItemID,
				CallID:    cmp.Or(frame.CallID, call.CallID),
				Name:      cmp.Or(frame.Name, call.Name),
				Arguments: frame.Arguments,
			})
		}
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

func (s *responsesStreamState) tryReconcilePositional(terminal []llm.InputItem) ([]llm.InputItem, []int, error) {
	if err := s.validateTerminalOutputBounds(len(terminal)); err != nil {
		return nil, nil, err
	}
	reconciled := make([]llm.InputItem, len(terminal))
	var unmatched []int
	var newCalls []llm.InputItem
	for idx, item := range terminal {
		merged, matched, err := s.reconcileOnePositionalItem(idx, item)
		if err != nil {
			return nil, nil, err
		}
		if !matched {
			unmatched = append(unmatched, idx)
			newCalls = append(newCalls, merged)
		}
		reconciled[idx] = merged
	}
	for _, item := range newCalls {
		if err := s.registerToolCall(item); err != nil {
			return nil, nil, err
		}
	}
	return reconciled, unmatched, nil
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
	prev, exists := s.observedItemAt(idx)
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
	var pe *llm.ProtocolError
	switch {
	case msg.Error != nil:
		pe = streamProtocolError(s.protocol, msg.Error, errCtx)
	case msg.Response != nil && msg.Response.Error != nil:
		pe = streamProtocolError(s.protocol, msg.Response.Error, errCtx)
	default:
		errType := ""
		if strings.HasSuffix(msg.Type, "_error") {
			errType = msg.Type
		}
		pe = streamProtocolError(s.protocol, &errorBody{
			Type:    errType,
			Code:    msg.Code,
			Param:   msg.Param,
			Message: msg.Message,
		}, errCtx)
	}
	for k, v := range msg.Headers {
		if strings.EqualFold(k, "retry-after") {
			pe.RetryAfter, pe.RetryAfterAt = parseRetryAfterHeader(v)
			break
		}
	}
	return pe
}

func buildResponsesRequest(protocol llm.Protocol, caps llm.ProviderCapabilities, req llm.StreamRequest) (any, error) {
	if protocol == llm.ProtocolDeepSeekResponses && !req.ReasoningEffort.IsDeepSeekLevel() {
		return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "unresolved DeepSeek reasoning effort", "reasoning_effort", apperr.ViolationRequired, "resolve the model's reasoning effort before dispatch")
	}
	tools, customTools, err := buildResponsesTools(protocol, req.Tools)
	if err != nil {
		return nil, err
	}
	items, err := encodeResponsesInputWithCustomTools(protocol, caps, req.Input, customTools)
	if err != nil {
		return nil, err
	}
	base := responsesRequest{
		Model:           req.Model,
		Instructions:    req.SystemPrompt,
		Input:           items,
		Tools:           tools,
		MaxOutputTokens: req.MaxOutputTokens,
		Stream:          true,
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
		PromptCacheKey:   strings.TrimSpace(req.PromptCacheKey),
		Temperature:      req.Temperature,
	}
	if req.IncludeEncryptedReasoning {
		out.Include = []string{"reasoning.encrypted_content"}
	}
	return out, nil
}

func buildResponsesTools(protocol llm.Protocol, defs []llm.ToolDefinition) ([]responsesToolDef, map[string]bool, error) {
	customTools := make(map[string]bool)
	var strict *bool
	if protocol == llm.ProtocolResponses && len(defs) > 0 {
		// Responses can otherwise normalize optional parameters into required ones.
		strict = new(false)
	}
	var tools []responsesToolDef
	for _, t := range defs {
		if protocol == llm.ProtocolResponses && t.Custom != nil && strings.TrimSpace(t.Custom.Type) != "" {
			customTools[t.Name] = true
			tools = append(tools, responsesToolDef{
				Type:        wireTypeCustom,
				Name:        t.Name,
				Description: cmp.Or(t.CustomDescription, t.Description),
				Format:      t.Custom,
			})
			continue
		}
		params, paramErr := validateToolSchemaObject(t.Parameters, t.Name)
		if paramErr != nil {
			return nil, nil, paramErr
		}
		tools = append(tools, responsesToolDef{
			Type:        wireTypeFunction,
			Name:        t.Name,
			Description: t.Description,
			Parameters:  params,
			Strict:      strict,
		})
	}
	return tools, customTools, nil
}

func encodeResponsesInputWithCustomTools(protocol llm.Protocol, caps llm.ProviderCapabilities, items []llm.InputItem, customTools map[string]bool) ([]jsontext.Value, error) {
	out := make([]jsontext.Value, 0, len(items))
	pending := make(responsesToolBatch)
	customCallIDs := make(map[string]bool)
	settling := false
	for _, item := range items {
		if protocol == llm.ProtocolDeepSeekResponses && len(pending) != 0 && !inDeepSeekBatch(item, settling) {
			return nil, missingDeepSeekResult()
		}
		if err := pending.track(protocol, item); err != nil {
			return nil, err
		}
		_, settling = item.(llm.ToolResultItem)
		encoded, include, err := encodeOneResponsesItem(protocol, caps, item, customTools, customCallIDs)
		if err != nil {
			return nil, err
		}
		if include {
			out = append(out, encoded)
		}
	}
	if len(pending) != 0 {
		if protocol == llm.ProtocolDeepSeekResponses {
			return nil, missingDeepSeekResult()
		}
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

// Read the discriminator independently: a mistyped call_id must not turn a
// function call or result into opaque history that bypasses pairing checks.
func isResponsesToolItem(raw jsontext.Value) bool {
	var header struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(raw, &header) == nil &&
		(header.Type == wireTypeFunctionCall || header.Type == wireTypeFunctionCallOutput ||
			header.Type == wireTypeCustomToolCall || header.Type == wireTypeCustomToolCallOutput)
}

func (calls responsesToolBatch) track(protocol llm.Protocol, raw llm.InputItem) error {
	var id, name string
	switch item := raw.(type) {
	case llm.ToolCallItem:
		return calls.add(item.CallID, item.Name)
	case llm.ToolResultItem:
		id, name = item.CallID, item.Name
	case llm.UnknownItem:
		if protocol == llm.ProtocolDeepSeekResponses || !isResponsesToolItem(item.Raw) {
			return nil
		}
		var wi responsesWireItem
		if json.Unmarshal(item.Raw, &wi) != nil {
			return apperr.FieldError(llm.CodeProviderInvalidInput, "malformed Responses tool item", "input", apperr.ViolationInvalidFormat, "invalid native function call or result")
		}
		if wi.Type == wireTypeFunctionCall || wi.Type == wireTypeCustomToolCall {
			return calls.add(wi.CallID, wi.Name)
		}
		id, name = wi.CallID, wi.Name
	default:
		return nil
	}
	if want := calls[id]; want == "" || (name != "" && name != want) {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "unmatched Responses tool result", "input.tool_result", apperr.ViolationInvalidFormat, "each result must match one preceding call")
	}
	delete(calls, id)
	return nil
}

// Full replay preserves model output slots, including reasoning and assistant
// text. Once settlement begins, only the remaining results belong to this batch.
func inDeepSeekBatch(raw llm.InputItem, settling bool) bool {
	switch item := raw.(type) {
	case llm.ToolResultItem:
		return true
	case llm.ToolCallItem, llm.ReasoningItem:
		return !settling
	case llm.MessageItem:
		return !settling && item.Role == llm.RoleAssistant
	default:
		return false
	}
}

func missingDeepSeekResult() error {
	return apperr.FieldError(llm.CodeProviderInvalidInput, "missing DeepSeek tool result", "input.tool_result", apperr.ViolationRequired, "each call requires a result in the same group")
}

func encodeOneResponsesItem(protocol llm.Protocol, caps llm.ProviderCapabilities, rawItem llm.InputItem, customTools, customCallIDs map[string]bool) (jsontext.Value, bool, error) {
	switch item := rawItem.(type) {
	case llm.MessageItem:
		return encodeResponsesMessage(protocol, item)
	case llm.ReasoningItem:
		return encodeResponsesReasoning(protocol, item)
	case llm.ToolCallItem:
		raw, err := encodeResponsesCallItem(protocol, item, customTools, customCallIDs)
		return raw, true, err
	case llm.ToolResultItem:
		raw, err := encodeResponsesResultItem(protocol, item, customCallIDs)
		return raw, true, err
	case llm.CompactionItem:
		if protocol != llm.ProtocolResponses || !caps.SupportsEncryptedReasoning || strings.TrimSpace(item.EncryptedContent) == "" {
			return nil, false, apperr.FieldError(llm.CodeProviderInvalidInput, "unsupported Responses compaction item", "input", apperr.ViolationNotAllowed, "provider cannot replay this compaction item")
		}
		m := map[string]any{
			wireKeyType:         wireTypeCompaction,
			"encrypted_content": item.EncryptedContent,
		}
		if strings.TrimSpace(item.ID) != "" {
			m["id"] = item.ID
		}
		raw, err := marshalRequestJSON(m)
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
		wireKeyType:    wireTypeMessage,
		"role":         role,
		wireKeyContent: content,
	}
	if protocol == llm.ProtocolResponses && item.Role == llm.RoleAssistant && item.Phase != "" {
		m["phase"] = encodeResponsesPhase(item.Phase)
	}
	raw, err := marshalRequestJSON(m)
	return raw, true, err
}

func encodeResponsesCallItem(protocol llm.Protocol, item llm.ToolCallItem, customTools, customCallIDs map[string]bool) (jsontext.Value, error) {
	if protocol == llm.ProtocolResponses && customTools[item.Name] {
		if freeformInput, ok := extractCustomToolInput(item.Name, item.Arguments); ok {
			customCallIDs[item.CallID] = true
			return encodeResponsesCustomToolCall(item, freeformInput)
		}
	}
	return encodeResponsesToolCall(item)
}

func encodeResponsesResultItem(protocol llm.Protocol, item llm.ToolResultItem, customCallIDs map[string]bool) (jsontext.Value, error) {
	if protocol == llm.ProtocolResponses && customCallIDs[item.CallID] {
		return encodeResponsesCustomToolResult(item)
	}
	return encodeResponsesToolResult(item)
}

func extractCustomToolInput(name string, raw jsontext.Value) (string, bool) {
	var patchObj struct {
		Patch *string `json:"patch"`
		Name  *string `json:"name"`
	}
	if name == string(domain.PendingCallKindApplyPatch) && json.Unmarshal(raw, &patchObj, json.RejectUnknownMembers(true)) == nil && patchObj.Patch != nil {
		return *patchObj.Patch, true
	}
	var inputObj struct {
		Input *string `json:"input"`
	}
	if json.Unmarshal(raw, &inputObj, json.RejectUnknownMembers(true)) == nil && inputObj.Input != nil {
		return *inputObj.Input, true
	}
	return "", false
}

func encodeResponsesCustomToolCall(item llm.ToolCallItem, input string) (jsontext.Value, error) {
	return marshalRequestJSON(map[string]any{
		wireKeyType:        wireTypeCustomToolCall,
		wireKeyCallID:      item.CallID,
		wireKeyName:        item.Name,
		wireKeyCustomInput: input,
	})
}

func encodeResponsesCustomToolResult(item llm.ToolResultItem) (jsontext.Value, error) {
	var output any = item.Output
	if len(item.Parts) > 0 {
		output = encodeResponsesContentParts(item.Parts, "input_text")
	}
	return marshalRequestJSON(map[string]any{
		wireKeyType:   wireTypeCustomToolCallOutput,
		wireKeyCallID: item.CallID,
		"output":      output,
	})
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
			img := map[string]any{wireKeyType: "input_image", wireKeyImageURL: p.URL}
			if p.Detail != "" {
				img["detail"] = p.Detail
			}
			out = append(out, img)
		case llm.ContentPartTypeImageBase64:
			img := map[string]any{wireKeyType: "input_image", wireKeyImageURL: toDataURL(p.MIMEType, p.Data)}
			if p.Detail != "" {
				img["detail"] = p.Detail
			}
			out = append(out, img)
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
		summary = append(summary, map[string]string{wireKeyType: wireTypeSummaryText, wireTypeText: item.Text})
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
		case wireTypeMessage:
			item, hasRefusal := decodeResponsesMessageItem(protocol, wi, raw)
			return item, hasRefusal, nil
		case wireTypeReasoning:
			return decodeResponsesReasoningItem(protocol, wi), false, nil
		case wireTypeFunctionCall:
			item, err := decodeResponsesFunctionCall(protocol, wi)
			return item, false, err
		case wireTypeCustomToolCall:
			item, err := decodeResponsesCustomToolCall(protocol, wi)
			return item, false, err
		}
	} else if isResponsesToolItem(raw) {
		return nil, false, invalidToolCallError(protocol, "malformed Responses tool item")
	}
	return llm.UnknownItem{Protocol: protocol, Raw: bytes.Clone(raw)}, false, nil
}

func extractResponsesReasoningChoice(protocol llm.Protocol, wi responsesWireItem) (reasoningKind, string) {
	if protocol == llm.ProtocolDeepSeekResponses {
		// Some servers return an encrypted_content placeholder. It must not
		// become OpenAI replay state, nor may a summary stand in for the chain.
		text := extractResponsesReasoningParts(wi.Content)
		if strings.TrimSpace(text) != "" {
			return reasoningKindContent, text
		}
		return reasoningKindNone, text
	}
	if text := extractResponsesSummaryText(wi.Summary); text != "" {
		return reasoningKindSummary, text
	}
	text := extractResponsesReasoningParts(wi.Content)
	if strings.TrimSpace(text) != "" {
		return reasoningKindContent, text
	}
	return reasoningKindNone, text
}

func decodeResponsesReasoningItem(protocol llm.Protocol, wi responsesWireItem) llm.ReasoningItem {
	_, text := extractResponsesReasoningChoice(protocol, wi)
	if protocol == llm.ProtocolDeepSeekResponses {
		return llm.ReasoningItem{ID: wi.ID, Text: text}
	}
	if strings.TrimSpace(wi.EncryptedContent) == "" {
		wi.EncryptedContent = ""
	}
	return llm.ReasoningItem{
		ID:               wi.ID,
		Text:             text,
		EncryptedContent: wi.EncryptedContent,
	}
}

func decodeResponsesCustomToolCall(protocol llm.Protocol, wi responsesWireItem) (llm.InputItem, error) {
	if err := validateToolCallIdentity(protocol, wi.CallID, wi.Name); err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(wi.Input)
	if len(trimmed) == 0 {
		return nil, invalidToolCallError(protocol, "responses custom tool call missing input")
	}
	var freeform string
	if err := json.Unmarshal(trimmed, &freeform); err != nil {
		return nil, invalidToolCallError(protocol, "responses custom tool call input must be a JSON string")
	}
	payload := map[string]string{wireKeyCustomInput: freeform}
	if wi.Name == string(domain.PendingCallKindApplyPatch) {
		payload = map[string]string{"patch": freeform, "name": "Apply patch"}
	}
	wrapped, err := json.Marshal(payload)
	if err != nil {
		return nil, invalidToolCallError(protocol, "responses custom tool call input could not be normalized")
	}
	return llm.ToolCallItem{
		ID:        wi.ID,
		CallID:    wi.CallID,
		Name:      wi.Name,
		Arguments: jsontext.Value(wrapped),
	}, nil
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

func extractResponsesSummaryText(parts []responsesContentPart) string {
	texts, hasNonBlank := selectResponsesReasoningParts(parts, true)
	if !hasNonBlank {
		return ""
	}
	return strings.Join(texts, "\n\n")
}

func decodeResponsesContentPartArray(raw jsontext.Value) []responsesContentPart {
	trimmed := jsontext.Value(bytes.TrimSpace(raw))
	if len(trimmed) == 0 || !trimmed.IsValid() || trimmed.Kind() != '[' {
		return nil
	}
	var parts []responsesContentPart
	if json.Unmarshal(trimmed, &parts) != nil {
		return nil
	}
	return parts
}

func extractResponsesReasoningParts(raw jsontext.Value) string {
	parts := decodeResponsesContentPartArray(raw)
	if len(parts) == 0 {
		return ""
	}
	texts, _ := selectResponsesReasoningParts(parts, false)
	return strings.Join(texts, "\n\n")
}

func isResponsesReasoningContentType(partType string) bool {
	return partType == "reasoning_text" || partType == wireTypeText || partType == wireTypeOutputText
}

func selectResponsesReasoningParts(parts []responsesContentPart, summary bool) ([]string, bool) {
	var texts []string
	hasNonBlank := false
	for _, part := range parts {
		if part.Text == nil {
			continue
		}
		if summary {
			if part.Type != wireTypeSummaryText {
				continue
			}
		} else if !isResponsesReasoningContentType(part.Type) {
			continue
		}
		texts = append(texts, *part.Text)
		if strings.TrimSpace(*part.Text) != "" {
			hasNonBlank = true
		}
	}
	return texts, hasNonBlank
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
		TotalTokens:     tokenCount(u.TotalTokens),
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
