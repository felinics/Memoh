package domain

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

// TrimHistoryLegacy preserves readable content without claiming a specific source.
const TrimHistoryLegacy = "legacy"

// TrimCompactionPrefix contains inert history, never executable replay inputs.
type TrimCompactionPrefix struct {
	Items []TrimHistoryItem `json:"items"`
}

type replaySources struct {
	slots  map[[3]int64]struct{}
	groups map[[2]int64]string
	tools  map[string]ReplaySourcePos
}

// TrimHistoryItem stores only public content, before quotation or media resolution.
type TrimHistoryItem struct {
	Kind        string            `json:"kind"`
	Text        string            `json:"text,omitzero"`
	Parts       []llm.ContentPart `json:"parts,omitzero"`
	StorageKeys map[int]string    `json:"storage_keys,omitzero"`
	SourcePos   *ReplaySourcePos  `json:"source_pos,omitzero"`
	ToolName    string            `json:"tool_name,omitzero"`
	ToolTitle   string            `json:"tool_title,omitzero"`
	Outcome     CompletionOutcome `json:"outcome,omitzero"`
}

// ReplaySourcePos identifies an original business event and its projected slot.
// Group can span several commits, for example a call and its eventual result.
type ReplaySourcePos struct {
	CommitIndex int64  `json:"commit_index"`
	PartIndex   int32  `json:"part_index"`
	Slot        int    `json:"slot"`
	Kind        string `json:"kind"`
	Group       string `json:"group,omitzero"`
	ToolName    string `json:"tool_name,omitzero"`
	ToolTitle   string `json:"tool_title,omitzero"`
	InstanceID  string `json:"instance_id,omitzero"`
}

// ReplayBoundary describes active input and native answers by zero-based window index.
type ReplayBoundary struct {
	Questions    []int `json:"questions,omitzero"`
	NativeFinals []int `json:"native_finals,omitzero"`
	Failed       bool  `json:"failed,omitzero"`
}

// Only the nested checkpoint structures are closed to future fields. A null
// pointer otherwise looks like a legacy envelope with an absent member.
func checkCheckpointFields(raw []byte, kind string) error {
	var fields struct {
		Prefix   jsontext.Value `json:"prefix"`
		Boundary jsontext.Value `json:"replay_boundary"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	if fields.Prefix != nil && (kind != PayloadTypeCompactionHandoff || fields.Prefix.Kind() != '{') {
		return errors.New("invalid checkpoint prefix")
	}
	if fields.Boundary != nil && fields.Boundary.Kind() != '{' {
		return errors.New("invalid replay boundary")
	}
	return nil
}

// UnmarshalJSON rejects unknown fields throughout the history tree.
func (p *TrimCompactionPrefix) UnmarshalJSON(raw []byte) error {
	type prefix TrimCompactionPrefix
	if err := json.Unmarshal(raw, (*prefix)(p), json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	if p.Items == nil {
		return errors.New("history prefix requires an items array")
	}
	return nil
}

// UnmarshalJSON keeps history leaves separate from the extensible commit envelope.
func (h *TrimHistoryItem) UnmarshalJSON(raw []byte) error {
	type leaf TrimHistoryItem
	if err := json.Unmarshal(raw, (*leaf)(h), json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	var fields struct {
		Parts     jsontext.Value `json:"parts"`
		Text      jsontext.Value `json:"text"`
		Source    jsontext.Value `json:"source_pos"`
		Keys      jsontext.Value `json:"storage_keys"`
		ToolTitle jsontext.Value `json:"tool_title"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	if fields.Source.Kind() == 'n' || fields.Parts.Kind() == 'n' || fields.Text.Kind() == 'n' || fields.ToolTitle.Kind() == 'n' {
		return errors.New("null history member")
	}
	if fields.Keys != nil {
		if err := checkStorageKeysRaw(fields.Keys); err != nil {
			return err
		}
		return validateRetainedStorageKeys(h.StorageKeys)
	}
	return nil
}

// UnmarshalJSON requires explicit coordinates even for the first part and slot.
func (s *ReplaySourcePos) UnmarshalJSON(raw []byte) error {
	type source ReplaySourcePos
	if err := json.Unmarshal(raw, (*source)(s), json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	var fields struct {
		Part  *int32         `json:"part_index"`
		Slot  *int           `json:"slot"`
		Group jsontext.Value `json:"group"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	if fields.Part == nil || fields.Slot == nil {
		return errors.New("missing source part or slot")
	}
	if fields.Group.Kind() == 'n' {
		return errors.New("null source group")
	}
	return s.validate()
}

// UnmarshalJSON disallows null indices, which would otherwise become zero.
func (b *ReplayBoundary) UnmarshalJSON(raw []byte) error {
	type boundary ReplayBoundary
	if err := json.Unmarshal(raw, (*boundary)(b), json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	for dec.PeekKind() != '}' {
		token, err := dec.ReadToken()
		if err != nil {
			return err
		}
		if token.Kind() == 'n' {
			return errors.New("null replay boundary member")
		}
	}
	return nil
}

// IsPublicTrimTool recognizes public names, including the former launch name
// in stored checkpoints. A history label never grants permission to run a tool.
func IsPublicTrimTool(name string) bool {
	return name == "spawn_terminal" || ToolKind(name) != PendingCallKindTool
}

func (s ReplaySourcePos) tool() bool {
	return s.Kind == string(CommitTypeWorkCompletedTool) || s.Kind == string(CommitTypeSnapshotPendingTools)
}

func (s ReplaySourcePos) validate() error {
	if s.CommitIndex <= 0 || s.PartIndex < 0 || s.Slot < 0 || strings.TrimSpace(s.Group) != s.Group || strings.TrimSpace(s.InstanceID) != s.InstanceID {
		return errors.New("invalid replay source coordinates")
	}
	if s.tool() {
		return s.validateToolIdentity()
	}
	if s.ToolName != "" || s.ToolTitle != "" || s.InstanceID != "" {
		return errors.New("unexpected tool identity")
	}
	switch s.Kind {
	case PayloadTypeUserMessage, PayloadTypeAskUserAnswered, PayloadTypeSchedule, PayloadTypeImEvent,
		PayloadTypeSubagentCompleted, PayloadTypeSubagentAsk, PayloadTypeTurnAborted, PayloadTypeProgressNote,
		PayloadTypeSubagentCreated, PayloadTypeExecutionUpdated, PayloadTypeDynamicEventObserved, PayloadTypeAwaitTimedOut,
		"Work.Event.TerminalExited", // Source coordinates in legacy checkpoints.
		string(CommitTypeAssistantMessageCommentary), string(CommitTypeAssistantMessageFinal),
		string(CommitTypeWorkReasoning), string(CommitTypeWorkUnknown), PayloadTypeLogGeminiModelSteps:
		return nil
	default:
		return errors.New("invalid replay source kind")
	}
}

func (s ReplaySourcePos) validateToolIdentity() error {
	if s.ToolName != "" && !IsPublicTrimTool(s.ToolName) {
		return errors.New("invalid public tool name")
	}
	if s.ToolTitle == "" {
		return nil
	}
	if s.ToolName == "" {
		return errors.New("tool title requires tool name")
	}
	if title, err := ValidateToolTitle(s.ToolTitle); err != nil || title != s.ToolTitle {
		return errors.New("invalid public tool title")
	}
	return nil
}

func (r *replaySources) add(s *ReplaySourcePos) error {
	if s == nil {
		return nil
	}
	if r.slots == nil {
		r.slots = make(map[[3]int64]struct{})
		r.groups = make(map[[2]int64]string)
		r.tools = make(map[string]ReplaySourcePos)
	}
	slot := [3]int64{s.CommitIndex, int64(s.PartIndex), int64(s.Slot)}
	if _, dup := r.slots[slot]; dup {
		return errors.New("duplicate replay source slot")
	}
	r.slots[slot] = struct{}{}
	pos := [2]int64{s.CommitIndex, int64(s.PartIndex)}
	if group, ok := r.groups[pos]; ok && group != s.Group {
		return errors.New("conflicting replay source group")
	}
	r.groups[pos] = s.Group
	return r.addTool(s)
}

func (r *replaySources) addTool(s *ReplaySourcePos) error {
	if s.InstanceID == "" {
		return nil
	}
	prev, ok := r.tools[s.InstanceID]
	if !ok {
		r.tools[s.InstanceID] = *s
		return nil
	}
	if prev.Group != s.Group ||
		(prev.ToolName != "" && s.ToolName != "" && prev.ToolName != s.ToolName) ||
		(prev.ToolTitle != "" && s.ToolTitle != "" && prev.ToolTitle != s.ToolTitle) {
		return errors.New("conflicting tool source")
	}
	if prev.ToolName == "" {
		r.tools[s.InstanceID] = *s
		return nil
	}
	if prev.ToolTitle == "" && s.ToolTitle != "" {
		prev.ToolTitle = s.ToolTitle
		r.tools[s.InstanceID] = prev
	}
	return nil
}

func (p TrimCompactionPrefix) validate(sources *replaySources) error {
	if p.Items == nil {
		return errors.New("nil history items")
	}
	for i, item := range p.Items {
		if err := item.Validate(); err != nil {
			return fmt.Errorf("history item %d: %w", i, err)
		}
		if err := sources.add(item.SourcePos); err != nil {
			return err
		}
	}
	return nil
}

// Validate checks the allowed content of one inert history leaf.
func (h TrimHistoryItem) Validate() error {
	if s := h.SourcePos; s != nil {
		if err := s.validate(); err != nil {
			return err
		}
		if s.Kind != h.Kind ||
			s.ToolName != "" && s.ToolName != h.ToolName ||
			s.ToolTitle != "" && s.ToolTitle != h.ToolTitle {
			return errors.New("history source mismatch")
		}
	}
	if h.Kind == string(CommitTypeWorkCompletedTool) {
		return h.validateTool()
	}
	if h.ToolName != "" || h.ToolTitle != "" || h.Kind != PayloadTypeSubagentCompleted && h.Outcome != "" {
		return errors.New("unexpected history metadata")
	}
	return h.validateContent()
}

func (h TrimHistoryItem) validateTool() error {
	if !IsPublicTrimTool(h.ToolName) || h.Text != "" || h.Parts != nil || h.StorageKeys != nil || h.Outcome != "" {
		return errors.New("invalid tool intent")
	}
	if h.ToolTitle != "" {
		if title, err := ValidateToolTitle(h.ToolTitle); err != nil || title != h.ToolTitle {
			return errors.New("invalid tool title")
		}
	}
	return nil
}

func (h TrimHistoryItem) validateContent() error {
	switch h.Kind {
	case PayloadTypeUserMessage, PayloadTypeImEvent, string(CommitTypeAssistantMessageCommentary), string(CommitTypeAssistantMessageFinal), TrimHistoryLegacy:
		return h.validateMessage()
	case PayloadTypeSubagentCompleted:
		if h.Outcome != CompletionOutcomeSuccess && h.Outcome != CompletionOutcomeFailure {
			return errors.New("invalid child outcome")
		}
	case PayloadTypeSchedule, PayloadTypeAskUserAnswered, PayloadTypeProgressNote, PayloadTypeSubagentCreated, PayloadTypeSubagentAsk:
	default:
		return errors.New("unsupported history kind")
	}
	if h.Parts != nil || h.StorageKeys != nil || h.Outcome == "" && strings.TrimSpace(h.Text) == "" {
		return errors.New("invalid history text")
	}
	return nil
}

func (h TrimHistoryItem) validateMessage() error {
	if err := validateRetainedStorageKeys(h.StorageKeys); err != nil {
		return err
	}
	for i := range h.StorageKeys {
		if i >= len(h.Parts) || h.Parts[i].URL != "" || h.Parts[i].Data != "" {
			return errors.New("invalid history media reference")
		}
	}
	return validateRetainedMessage(llm.MessageItem{Role: llm.RoleUser, Text: h.Text, Parts: h.Parts}, h.StorageKeys)
}

func (b *ReplayBoundary) validate(first, size int, trim bool) error {
	if b == nil {
		return nil
	}
	if b.Failed && len(b.Questions) == 0 {
		return errors.New("failure without questions")
	}
	minQuestion := 0
	if trim {
		minQuestion = first
	}
	if !orderedWithin(b.Questions, minQuestion, size) || !orderedWithin(b.NativeFinals, 0, first) {
		return errors.New("invalid replay boundary indices")
	}
	return nil
}

func orderedWithin(indices []int, start, end int) bool {
	for _, i := range indices {
		if i < start || i >= end {
			return false
		}
		start = i + 1
	}
	return true
}

func (b *ReplayBoundary) isQuestion(i int) bool {
	if b == nil {
		return false
	}
	_, ok := slices.BinarySearch(b.Questions, i)
	return ok
}

func (b *ReplayBoundary) validateItem(i int, ref RetainedItem, note, trim bool) error {
	msg, message := ref.Item.(llm.MessageItem)
	if note && (!message || msg.Role == llm.RoleAssistant || msg.Text == "" || ref.PortableTool) {
		return errors.New("progress offset must refer to a non-assistant text message")
	}
	if b == nil {
		return nil
	}
	if b.isQuestion(i) && (note || !ref.ValidQuestion(trim)) {
		return errors.New("invalid replay question")
	}
	if _, final := slices.BinarySearch(b.NativeFinals, i); final && !ref.validNativeFinal() {
		return errors.New("invalid native final")
	}
	return nil
}

// ValidQuestion reports whether ref is a non-blank input
// eligible as a replay question. When trim is true, transport metadata must be empty.
func (ref RetainedItem) ValidQuestion(trim bool) bool {
	msg, ok := ref.Item.(llm.MessageItem)
	if !ok || msg.Role != llm.RoleUser || ref.PortableTool {
		return false
	}
	if src := ref.SourcePos; src != nil {
		switch src.Kind {
		case PayloadTypeUserMessage, PayloadTypeAskUserAnswered, PayloadTypeSchedule, PayloadTypeImEvent,
			PayloadTypeExecutionUpdated, PayloadTypeDynamicEventObserved:
		default:
			return false
		}
	}
	if strings.TrimSpace(msg.Text) == "" && !slices.ContainsFunc(msg.Parts, func(part llm.ContentPart) bool {
		return part.Type != llm.ContentPartTypeText || strings.TrimSpace(part.Text) != ""
	}) {
		return false
	}
	return !trim || msg.ID == "" && msg.Signature == "" && msg.Phase == "" && ref.Origin == ""
}

func (ref RetainedItem) validNativeFinal() bool {
	item, ok := ref.Item.(llm.UnknownItem)
	var header struct {
		Type string `json:"type"`
	}
	return ok && item.Protocol == llm.ProtocolGeminiInteractions && json.Unmarshal(item.Raw, &header) == nil && header.Type == "model_output" &&
		(ref.SourcePos == nil || ref.SourcePos.Kind == string(CommitTypeAssistantMessageFinal))
}
