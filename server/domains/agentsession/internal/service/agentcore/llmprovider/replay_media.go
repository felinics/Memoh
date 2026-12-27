package llmprovider

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

const (
	textPartKind  = "text"
	responseImage = "input_image"
	responseFile  = "input_file"
)

// Track storage keys by source coordinate and projected window index so
// identical resolved URLs and direct URLs never collapse into one lookup.
type mediaKeys struct {
	urls          map[string]string
	bySource      map[public.CommitPos]map[int]map[int]string
	byIndex       map[int]map[int]string
	origin        string
	portableTools map[int]bool
}

// Keys are indexed by content part within a single retained item.
type retainedMedia struct {
	Keys         map[int]string `json:"storage_keys,omitzero"`
	Origin       string         `json:"origin,omitzero"`
	PortableTool bool           `json:"portable_tool,omitzero"`
	Item         jsontext.Value `json:"item"`
	pos          public.CommitPos
	item         int
	target       *jsontext.Value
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

func (m *mediaKeys) recordSource(pos public.CommitPos, item, part int, key string) {
	if m.bySource == nil {
		m.bySource = make(map[public.CommitPos]map[int]map[int]string)
	}
	items := m.bySource[pos]
	if items == nil {
		items = make(map[int]map[int]string)
		m.bySource[pos] = items
	}
	parts := items[item]
	if parts == nil {
		parts = make(map[int]string)
		items[item] = parts
	}
	parts[part] = key
}

func (m *mediaKeys) encodeRetained(items []llm.InputItem, start int) ([]jsontext.Value, error) {
	out := make([]jsontext.Value, len(items))
	for i, item := range items {
		keys := m.byIndex[start+i]
		if len(keys) != 0 {
			var err error
			item, err = stripItemMedia(item, keys, m.urls, start+i)
			if err != nil {
				return nil, err
			}
		}
		raw, err := encodeItem(item)
		if err != nil {
			return nil, err
		}
		_, tool := m.portableTools[start+i]
		ref := retainedMedia{Keys: keys, Item: raw, PortableTool: tool}
		if nativeItem(item) {
			ref.Origin = m.origin
		}
		if len(keys) != 0 || ref.Origin != "" || tool {
			raw, err = json.Marshal(ref)
			if err != nil {
				return nil, err
			}
		}
		out[i] = raw
	}
	return out, nil
}

func (ref retainedMedia) restore(urls map[string]string) error {
	decoded, err := domain.DecodeRetainedItem(ref.Item)
	if err != nil {
		return err
	}
	item, err := mapMedia(decoded, func(index int, url string) (string, error) {
		if key, ok := ref.Keys[index]; ok {
			delete(ref.Keys, index)
			return urls[key], nil
		}
		return url, nil
	})
	if err != nil {
		return err
	}
	if len(ref.Keys) != 0 {
		return errors.New("unmatched media reference in retained item")
	}
	ref.Item, err = encodeItem(item)
	if err != nil {
		return err
	}
	*ref.target = ref.Item
	if ref.Origin != "" || ref.PortableTool {
		ref.Keys = nil
		*ref.target, err = json.Marshal(ref)
	}
	return err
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

func stripItemMedia(item llm.InputItem, refs map[int]string, urls map[string]string, itemIdx int) (llm.InputItem, error) {
	visited := 0
	stable, err := mapMedia(item, func(partIdx int, url string) (string, error) {
		key, ok := refs[partIdx]
		if !ok {
			return url, nil
		}
		if urls[key] != "" && url != urls[key] {
			return "", fmt.Errorf("media reference mismatch at item %d part %d", itemIdx, partIdx)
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

func storedMedia(record domain.CommitRecord) ([]retainedMedia, error) {
	values := checkpointRetained(record.Payload)
	var refs []retainedMedia
	for i, value := range values {
		var ref retainedMedia
		if err := json.Unmarshal(value, &ref); err != nil {
			return nil, err
		}
		if len(ref.Keys) != 0 {
			ref.pos = record.Pos()
			ref.item = i
			ref.target = &values[i]
			refs = append(refs, ref)
		}
	}
	return refs, nil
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
