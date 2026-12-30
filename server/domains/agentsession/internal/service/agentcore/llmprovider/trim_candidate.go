package llmprovider

import (
	"cmp"
	"encoding/json/v2"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

// Only the caller knows that a record precedes all unfinished work. Never
// inspect tool arguments and results for a title.
func trimRecord(r domain.CommitRecord) (domain.TrimHistoryItem, bool) {
	if r.Payload == nil {
		return domain.TrimHistoryItem{}, false
	}
	source := &domain.ReplaySourcePos{CommitIndex: r.CommitIndex, PartIndex: r.PartIndex, Kind: r.Payload.PayloadType()}
	h := domain.TrimHistoryItem{Kind: source.Kind, SourcePos: source}
	switch p := r.Payload.(type) {
	case domain.UserMessagePayload, domain.ImEventPayload:
		return trimParts(h, messageParts(p))
	case domain.AssistantCommentaryPayload:
		return trimAssistant(h, p.Parts, p.ProviderItem)
	case domain.AssistantFinalPayload:
		return trimAssistant(h, p.Parts, p.ProviderItem)
	case domain.AskUserAnsweredPayload:
		h.Text = string(p.Questions) + "\n" + string(p.Answer)
	case domain.SchedulePayload:
		h.Text = p.Message
	case domain.ProgressNotePayload:
		if p.ExcludedFromTrim() {
			return domain.TrimHistoryItem{}, false
		}
		h.Text = p.Message
	case domain.SubagentCreatedPayload:
		h.Text = cmp.Or(strings.TrimSpace(p.ChildName+" "+p.Role), "Subagent created.")
	case domain.SubagentAskPayload:
		h.Text = string(p.Questions)
	case domain.SubagentCompletedPayload:
		h.Text, h.Outcome = p.Summary, p.Outcome
	case domain.CompletedToolPayload:
		return trimIntent(source, p.Call.Name, domain.PublicTrimToolTitle(p.Call.Name, p.Call.Arguments))
	default:
		return domain.TrimHistoryItem{}, false
	}
	return h, true
}

func trimIntent(src *domain.ReplaySourcePos, name, title string) (domain.TrimHistoryItem, bool) {
	if !domain.IsPublicTrimTool(name) {
		return domain.TrimHistoryItem{}, false
	}
	if title != "" {
		var err error
		title, err = domain.ValidateToolTitle(title)
		if err != nil {
			title = ""
		}
	}
	return domain.TrimHistoryItem{Kind: src.Kind, SourcePos: src, ToolName: name, ToolTitle: title}, true
}

func trimAssistant(h domain.TrimHistoryItem, parts []domain.MessagePart, raw []byte) (domain.TrimHistoryItem, bool) {
	for _, part := range parts {
		if part.Type != domain.MessagePartTypeText {
			return trimParts(h, parts)
		}
	}
	if item, ok := decodeProviderUnknown(raw); ok && item.Protocol.IsResponses() {
		if projected, valid := trimResponses(item, nil, h); valid {
			return projected, true
		}
	}
	return trimParts(h, parts)
}

// Responses text previews may omit media. Map keys before stripping URLs,
// since skipped native parts change the indices of subsequent images.
func trimResponses(item llm.UnknownItem, keys map[int]string, h domain.TrimHistoryItem) (domain.TrimHistoryItem, bool) {
	projection, err := portableResponsesUnknown(item, llm.RoleUser, nil)
	msg, ok := projection.item.(llm.MessageItem)
	if err != nil || !ok || len(msg.Parts) == 0 {
		return domain.TrimHistoryItem{}, false
	}
	var mapped map[int]string
	if len(keys) > 0 {
		mapped = make(map[int]string, len(keys))
		for i, key := range keys {
			j, found := projection.partMap[i]
			if !found {
				return domain.TrimHistoryItem{}, false
			}
			mapped[j] = key
		}
	}
	h.Parts, h.StorageKeys = msg.Parts, mapped
	return stripTrimURLs(h), true
}

func trimParts(h domain.TrimHistoryItem, parts []domain.MessagePart) (domain.TrimHistoryItem, bool) {
	for _, part := range parts {
		if part.Text != "" {
			h.Parts = append(h.Parts, llm.ContentPart{Type: llm.ContentPartTypeText, Text: part.Text})
		}
		if part.Type == domain.MessagePartTypeText {
			continue
		}
		if part.StorageKey != "" {
			if h.StorageKeys == nil {
				h.StorageKeys = make(map[int]string)
			}
			h.StorageKeys[len(h.Parts)] = part.StorageKey
			part.URL = ""
		}
		media, err := mediaPart(part)
		if err != nil {
			return domain.TrimHistoryItem{}, false
		}
		h.Parts = append(h.Parts, media)
	}
	if len(h.Parts) == 1 && h.Parts[0].Type == llm.ContentPartTypeText {
		h.Text, h.Parts = h.Parts[0].Text, nil
	}
	return h, strings.TrimSpace(h.Text) != "" || len(h.Parts) > 0
}

// A completed exchange has exactly one title, taken from the result source,
// not from a pending manifest or the text of a portable tool message.
func trimClosed(item domain.RetainedItem, progress bool) (domain.TrimHistoryItem, bool) {
	src := item.SourcePos
	if src == nil {
		if item.PortableTool {
			return domain.TrimHistoryItem{}, false
		}
		return trimRetained(item.Item, item.StorageKeys, progress)
	}
	switch src.Kind {
	case string(domain.CommitTypeWorkCompletedTool):
		return trimIntent(src, src.ToolName, src.ToolTitle)
	case domain.PayloadTypeUserMessage, domain.PayloadTypeImEvent, string(domain.CommitTypeAssistantMessageCommentary), string(domain.CommitTypeAssistantMessageFinal):
		return trimMessage(item.Item, item.StorageKeys, src.Kind, src)
	case domain.PayloadTypeSchedule:
		return trimClosedSchedule(item, src)
	case domain.PayloadTypeProgressNote, domain.PayloadTypeSubagentCreated, domain.PayloadTypeSubagentAsk, domain.PayloadTypeSubagentCompleted, domain.PayloadTypeAskUserAnswered:
		msg, ok := item.Item.(llm.MessageItem)
		if !ok {
			return domain.TrimHistoryItem{}, false
		}
		ct := domain.CommitTypeIndexEventSteer
		if src.Kind == domain.PayloadTypeProgressNote || src.Kind == domain.PayloadTypeSubagentCreated {
			ct = domain.CommitTypeIndexEventNoSteer
		}
		p, err := domain.UnmarshalCommitPayload(ct, []byte(msg.Text))
		if err != nil || p.PayloadType() != src.Kind {
			return domain.TrimHistoryItem{}, false
		}
		h, ok := trimRecord(domain.CommitRecord{CommitIndex: src.CommitIndex, PartIndex: src.PartIndex, Payload: p})
		h.SourcePos = src
		return h, ok
	default:
		return domain.TrimHistoryItem{}, false
	}
}

func trimClosedSchedule(item domain.RetainedItem, src *domain.ReplaySourcePos) (domain.TrimHistoryItem, bool) {
	msg, ok := item.Item.(llm.MessageItem)
	if !ok {
		return domain.TrimHistoryItem{}, false
	}
	if p, err := domain.UnmarshalCommitPayload(domain.CommitTypeIndexEventSteer, []byte(msg.Text)); err == nil && p.PayloadType() == src.Kind {
		h, ok := trimRecord(domain.CommitRecord{CommitIndex: src.CommitIndex, PartIndex: src.PartIndex, Payload: p})
		h.SourcePos = src
		return h, ok
	}
	if len(msg.Parts) == 0 && len(item.StorageKeys) == 0 && strings.TrimSpace(msg.Text) != "" {
		return domain.TrimHistoryItem{Kind: domain.PayloadTypeSchedule, Text: msg.Text, SourcePos: src}, true
	}
	return domain.TrimHistoryItem{}, false
}

// A user role in a legacy checkpoint does not prove a real user occurrence.
// Only a recorded progress offset allows decoding an embedded event.
func trimRetained(item llm.InputItem, keys map[int]string, progress bool) (domain.TrimHistoryItem, bool) {
	if native, ok := item.(llm.UnknownItem); ok && native.Protocol.IsResponses() {
		return trimResponses(native, keys, domain.TrimHistoryItem{Kind: domain.TrimHistoryLegacy})
	}
	msg, ok := item.(llm.MessageItem)
	if !ok {
		return domain.TrimHistoryItem{}, false
	}
	if progress {
		p, err := domain.UnmarshalCommitPayload(domain.CommitTypeIndexEventNoSteer, []byte(msg.Text))
		if err == nil {
			h, allowed := trimRecord(domain.CommitRecord{Payload: p})
			h.SourcePos = nil
			return h, allowed
		}
		if msg.Text == domain.LegacyRevertNoticeText || strings.TrimSpace(msg.Text) == "" || legacyEnvelope(msg.Text) {
			return domain.TrimHistoryItem{}, false
		}
		return domain.TrimHistoryItem{Kind: domain.PayloadTypeProgressNote, Text: msg.Text}, true
	}
	switch msg.Role {
	case llm.RoleAssistant:
		kind := domain.TrimHistoryLegacy
		switch msg.Phase {
		case llm.MessagePhaseCommentary:
			kind = string(domain.CommitTypeAssistantMessageCommentary)
		case llm.MessagePhaseFinal:
			kind = string(domain.CommitTypeAssistantMessageFinal)
		}
		return trimMessage(msg, keys, kind, nil)
	case llm.RoleUser:
		if legacyEnvelope(msg.Text) {
			return domain.TrimHistoryItem{}, false
		}
		return trimMessage(msg, keys, domain.TrimHistoryLegacy, nil)
	default:
		return domain.TrimHistoryItem{}, false
	}
}

// Do not quote an ambiguous old event verbatim or infer authority from it.
func legacyEnvelope(text string) bool {
	if !strings.HasPrefix(strings.TrimSpace(text), "{") {
		return false
	}
	var header struct {
		Type string `json:"type"`
	}
	return json.Unmarshal([]byte(text), &header) == nil && (strings.HasPrefix(header.Type, "IndexEvent.") || strings.HasPrefix(header.Type, "Work."))
}

func trimMessage(item llm.InputItem, keys map[int]string, kind string, src *domain.ReplaySourcePos) (domain.TrimHistoryItem, bool) {
	h := domain.TrimHistoryItem{Kind: kind, SourcePos: src, StorageKeys: keys}
	switch m := item.(type) {
	case llm.MessageItem:
		h.Text, h.Parts = m.Text, slices.Clone(m.Parts)
	case llm.UnknownItem:
		if m.Protocol.IsResponses() {
			if projected, ok := trimResponses(m, keys, h); ok {
				return projected, true
			}
		}
		h.Text, h.Parts = m.Text, slices.Clone(m.Parts)
	default:
		return domain.TrimHistoryItem{}, false
	}
	return stripTrimURLs(h), strings.TrimSpace(h.Text) != "" || len(h.Parts) > 0
}

func stripTrimURLs(h domain.TrimHistoryItem) domain.TrimHistoryItem {
	for i := range h.Parts {
		if h.StorageKeys[i] != "" {
			h.Parts[i].URL, h.Parts[i].Data = "", ""
			if h.Parts[i].Type == llm.ContentPartTypeImageBase64 {
				h.Parts[i].Type = llm.ContentPartTypeImageURL
			}
		}
	}
	return h
}
