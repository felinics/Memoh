package llmprovider

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

const (
	textPartKind   = "text"
	responseImage  = "input_image"
	responseFile   = "input_file"
	mediaKindAudio = "audio"
	mediaKindVideo = "video"
	mediaKindFile  = "file"
)

// Track storage keys by projected window index so identical resolved URLs and
// direct URLs never collapse into one lookup.
type mediaKeys struct {
	byIndex       map[int]map[int]string
	sources       map[int]*domain.ReplaySourcePos
	origins       map[int]string
	portableTools map[int]bool
}

// Only these Responses fields carry media. Preserve all other fields verbatim.
type responseMediaPart struct {
	Type     string         `json:"type"`
	Text     string         `json:"text,omitzero"`
	Refusal  string         `json:"refusal,omitzero"`
	Filename string         `json:"filename,omitzero"`
	ImageURL string         `json:"image_url,omitzero"`
	FileURL  string         `json:"file_url,omitzero"`
	FileData string         `json:"file_data,omitzero"`
	Extra    jsontext.Value `json:",embed"`
}

func messageParts(payload domain.CommitPayload) []domain.MessagePart {
	switch p := payload.(type) {
	case domain.UserMessagePayload:
		return p.Parts
	case domain.ImEventPayload:
		return imEventParts(p)
	case domain.CompletedToolPayload:
		return p.Result.Parts
	case domain.AssistantCommentaryPayload:
		return p.Parts
	case domain.AssistantFinalPayload:
		return p.Parts
	default:
		return nil
	}
}

// imEventParts renders the external event header once before its content.
func imEventParts(p domain.ImEventPayload) []domain.MessagePart {
	header := fmt.Sprintf("%s source=%q event_id=%q", p.PayloadType(), p.Source, p.EventID)
	if len(p.Metadata) != 0 {
		header += " metadata=" + string(p.Metadata)
	}
	parts := make([]domain.MessagePart, 0, len(p.Parts)+1)
	parts = append(parts, domain.MessagePart{Type: domain.MessagePartTypeText, Text: header + "\n"})
	return append(parts, p.Parts...)
}

func messageMediaKeys(payload domain.CommitPayload) map[int]string {
	parts := messageParts(payload)
	if len(parts) == 0 {
		return nil
	}
	partIdx := 0
	var keys map[int]string
	for i := range parts {
		part := &parts[i]
		if part.Text != "" {
			partIdx++
		}
		if part.Type == domain.MessagePartTypeText {
			continue
		}
		if part.StorageKey != "" {
			if keys == nil {
				keys = make(map[int]string)
			}
			keys[partIdx] = part.StorageKey
		}
		partIdx++
	}
	return keys
}

func (m *mediaKeys) bindItem(pos public.CommitPos, srcItem, dstItem int, item llm.InputItem, partKeys map[int]string, partMap map[int]int) error {
	if len(partKeys) == 0 {
		return nil
	}
	mappedKeys := partKeys
	if partMap != nil {
		mappedKeys = make(map[int]string, len(partKeys))
		for oldIdx, key := range partKeys {
			newIdx, ok := partMap[oldIdx]
			if !ok {
				return fmt.Errorf("dropped media reference at commit %d:%d item %d part %d", pos.CommitIndex, pos.PartIndex, srcItem, oldIdx)
			}
			mappedKeys[newIdx] = key
		}
	}
	visited := 0
	if _, err := mapMedia(item, func(partIdx int, url string) (string, error) {
		if _, ok := mappedKeys[partIdx]; ok {
			visited++
		}
		return url, nil
	}); err != nil {
		return err
	}
	if visited != len(mappedKeys) {
		return fmt.Errorf("unmatched media reference at commit %d:%d item %d", pos.CommitIndex, pos.PartIndex, srcItem)
	}
	if m == nil {
		return nil
	}
	if m.byIndex == nil {
		m.byIndex = make(map[int]map[int]string)
	}
	dst := m.byIndex[dstItem]
	if dst == nil {
		dst = make(map[int]string, len(mappedKeys))
		m.byIndex[dstItem] = dst
	}
	maps.Copy(dst, mappedKeys)
	return nil
}

func (m *mediaKeys) captureHistory(index int, raw map[int]string) {
	if m == nil || len(raw) == 0 {
		return
	}
	if m.byIndex == nil {
		m.byIndex = make(map[int]map[int]string)
	}
	keys := make(map[int]string, len(raw))
	for part, key := range raw {
		keys[part+1] = key
	}
	m.byIndex[index] = keys
}

func (m *mediaKeys) captureRetained(pos public.CommitPos, src, dst int, proj projectedItem, keys map[int]string) error {
	if m != nil {
		if proj.source != nil {
			m.sources[dst] = proj.source
		}
		if proj.origin != "" {
			m.origins[dst] = proj.origin
		}
	}
	return m.bindItem(pos, src, dst, proj.item, keys, proj.partMap)
}

func (m *mediaKeys) clearNonNativeOrigin(i int, next llm.InputItem) {
	if m != nil && !nativeItem(next) {
		delete(m.origins, i)
	}
}

func (m *mediaKeys) encodeRetained(items []llm.InputItem, start int) ([]jsontext.Value, error) {
	out := make([]jsontext.Value, len(items))
	for i, item := range items {
		keys := m.byIndex[start+i]
		if len(keys) != 0 {
			var err error
			item, err = stripItemMedia(item, keys, start+i)
			if err != nil {
				return nil, err
			}
		}
		_, tool := m.portableTools[start+i]
		ref := domain.RetainedItem{StorageKeys: keys, Item: item, PortableTool: tool, SourcePos: m.sources[start+i]}
		if nativeItem(item) && !tool {
			ref.Origin = m.origins[start+i]
		}
		raw, err := domain.EncodeRetainedItem(ref)
		if err != nil {
			return nil, err
		}
		out[i] = raw
	}
	return out, nil
}

func (p *responseMediaPart) mapURL(index int, resolve func(int, string) (string, error)) (bool, error) {
	switch p.Type {
	case responseImage:
		old := p.ImageURL
		next, err := resolve(index, old)
		if err != nil {
			return false, err
		}
		p.ImageURL = next
		return next != old, nil
	case responseFile:
		old := cmp.Or(p.FileURL, p.FileData)
		next, err := resolve(index, old)
		if err != nil {
			return false, err
		}
		if next == old {
			return false, nil
		}
		p.FileURL, p.FileData = next, ""
		if strings.HasPrefix(next, "data:") {
			p.FileURL, p.FileData = "", next
		}
		return true, nil
	}
	return false, nil
}

func stripItemMedia(item llm.InputItem, refs map[int]string, itemIdx int) (llm.InputItem, error) {
	visited := 0
	stable, err := mapMedia(item, func(partIdx int, url string) (string, error) {
		if _, ok := refs[partIdx]; !ok {
			return url, nil
		}
		visited++
		return "", nil
	})
	if err != nil {
		return nil, err
	}
	if visited != len(refs) {
		return nil, fmt.Errorf("unmatched media reference in item %d", itemIdx)
	}
	return stable, nil
}

func checkpointRetained(payload domain.CommitPayload) []jsontext.Value {
	switch p := payload.(type) {
	case domain.CompactionSummaryPayload:
		return p.RetainedItems
	case domain.CompactionHandoffPayload:
		return p.RetainedItems
	case domain.CompactionSwitchRepairPayload:
		return p.Items
	case domain.CompactionSwitchPrunePayload:
		return p.Items
	default:
		return nil
	}
}

func partURL(part llm.ContentPart) string {
	if part.Data != "" {
		if len(part.Data) >= 5 && strings.EqualFold(part.Data[:5], "data:") {
			return part.Data
		}
		mime := cmp.Or(strings.TrimSpace(part.MIMEType), "application/octet-stream")
		return "data:" + mime + ";base64," + part.Data
	}
	return part.URL
}

func mapMedia(item llm.InputItem, resolve func(int, string) (string, error)) (llm.InputItem, error) {
	switch v := item.(type) {
	case llm.MessageItem:
		parts, err := mapParts(v.Parts, resolve)
		v.Parts = parts
		return v, err
	case llm.ToolResultItem:
		parts, err := mapParts(v.Parts, resolve)
		v.Parts = parts
		return v, err
	case llm.UnknownItem:
		if v.Protocol.IsResponses() {
			return mapResponsesMedia(v, resolve)
		}
	case *llm.MessageItem:
		return mapMedia(*v, resolve)
	case *llm.ToolResultItem:
		return mapMedia(*v, resolve)
	case *llm.UnknownItem:
		return mapMedia(*v, resolve)
	}
	return item, nil
}

func mapParts(parts []llm.ContentPart, resolve func(int, string) (string, error)) ([]llm.ContentPart, error) {
	var out []llm.ContentPart
	for i, part := range parts {
		if part.Type == llm.ContentPartTypeText {
			continue
		}
		url := partURL(part)
		next, err := resolve(i, url)
		if err != nil {
			return nil, err
		}
		if next == url {
			continue
		}
		if out == nil {
			out = slices.Clone(parts)
		}
		mapped, mapErr := withMediaURL(part, next)
		if mapErr != nil {
			return nil, mapErr
		}
		out[i] = mapped
	}
	if out == nil {
		return parts, nil
	}
	return out, nil
}

// Responses preserves multimodal messages as UnknownItem. Edit only the
// protocol's media fields; text, annotations and other native fields stay opaque.
func mapResponsesMedia(item llm.UnknownItem, resolve func(int, string) (string, error)) (llm.InputItem, error) {
	var msg struct {
		Type   string                    `json:"type"`
		Fields map[string]jsontext.Value `json:",embed"`
	}
	if err := json.Unmarshal(item.Raw, &msg); err != nil {
		return nil, err
	}
	var field string
	switch msg.Type {
	case messageItemType:
		field = "content"
	case "function_call_output":
		field = "output"
	default:
		return item, nil
	}
	if msg.Fields[field].Kind() != '[' {
		return item, nil
	}
	updated, changed, err := mapResponsesMediaParts(msg.Fields[field], resolve)
	if err != nil {
		return nil, err
	}
	if !changed {
		return item, nil
	}
	msg.Fields[field] = updated
	item.Raw, err = json.Marshal(msg)
	return item, err
}

func mapResponsesMediaParts(raw jsontext.Value, resolve func(int, string) (string, error)) (jsontext.Value, bool, error) {
	var parts []responseMediaPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, false, err
	}
	changed := false
	for i := range parts {
		ok, err := parts[i].mapURL(i, resolve)
		if err != nil {
			return nil, false, err
		}
		if ok {
			changed = true
		}
	}
	if !changed {
		return raw, false, nil
	}
	updated, err := json.Marshal(parts)
	return updated, true, err
}
