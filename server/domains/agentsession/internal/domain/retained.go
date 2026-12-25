package domain

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

// DecodeRetainedItem decodes a single-key tagged retained item object into its canonical value-type InputItem.
// Callers handle slice indexing, wrapper unwrapping, and error context wrapping.
func DecodeRetainedItem(raw jsontext.Value) (llm.InputItem, error) {
	var tagged map[string]jsontext.Value
	if err := json.Unmarshal(raw, &tagged); err != nil {
		return nil, err
	}
	if len(tagged) != 1 {
		return nil, errors.New("retained item requires exactly one kind")
	}
	var kind string
	var body jsontext.Value
	for k, v := range tagged {
		kind, body = k, v
	}
	if body.Kind() != '{' {
		return nil, fmt.Errorf("retained %s must be an object", kind)
	}
	switch kind {
	case "message":
		return decodeRetainedItem[llm.MessageItem](body)
	case "reasoning":
		return decodeRetainedItem[llm.ReasoningItem](body)
	case "tool_call":
		return decodeRetainedItem[llm.ToolCallItem](body)
	case "tool_result":
		return decodeRetainedItem[llm.ToolResultItem](body)
	case "unknown":
		return decodeRetainedItem[llm.UnknownItem](body)
	default:
		return nil, fmt.Errorf("unsupported retained item kind %q", kind)
	}
}

func decodeRetainedItem[T llm.InputItem](raw jsontext.Value) (llm.InputItem, error) {
	var item T
	if err := json.Unmarshal(raw, &item, json.RejectUnknownMembers(true)); err != nil {
		return nil, err
	}
	return item, nil
}

// validateRetainedItem accepts either a single-key tagged retained item or the
// item with storage, native origin or portable tool metadata, decoding via DecodeRetainedItem and
// enforcing canonical InputItem semantics.
func validateRetainedItem(raw jsontext.Value, note bool) error {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	rawKeys, hasKeys := fields["storage_keys"]
	rawItem, hasItem := fields["item"]
	var indices []int
	if hasItem {
		if err := validateRetainedMetadata(fields); err != nil {
			return err
		}
		raw = rawItem
	}
	if hasKeys {
		var err error
		indices, err = parseRetainedMediaKeys(rawKeys)
		if err != nil {
			return err
		}
	}
	item, err := DecodeRetainedItem(raw)
	if err != nil {
		return err
	}
	if _, portableTool := fields["portable_tool"]; portableTool {
		if _, ok := item.(llm.MessageItem); !ok || note || fields["origin"] != nil {
			return errors.New("portable tool must be a projected message")
		}
	}
	if note {
		msg, ok := item.(llm.MessageItem)
		if !ok || msg.Role == llm.RoleAssistant || msg.Text == "" {
			return errors.New("progress offset must refer to a non-assistant text message")
		}
	}
	return validateRetainedInputItem(item, indices)
}

func validateRetainedMetadata(fields map[string]jsontext.Value) error {
	if len(fields) < 2 {
		return errors.New("retained item wrapper requires metadata")
	}
	for key, value := range fields {
		switch key {
		case "item", "storage_keys":
		case "origin":
			var origin string
			if json.Unmarshal(value, &origin) != nil || strings.TrimSpace(origin) == "" {
				return errors.New("invalid retained item origin")
			}
		case "portable_tool":
			var enabled bool
			if json.Unmarshal(value, &enabled) != nil || !enabled {
				return errors.New("invalid portable tool marker")
			}
		default:
			return fmt.Errorf("unknown retained item field %q", key)
		}
	}
	return nil
}

func parseRetainedMediaKeys(raw jsontext.Value) ([]int, error) {
	if raw.Kind() != '{' {
		return nil, errors.New("retained storage_keys must be an object")
	}
	var keys map[string]string
	if err := json.Unmarshal(raw, &keys); err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, errors.New("retained storage_keys must not be empty")
	}
	indices := make([]int, 0, len(keys))
	for k, storageKey := range keys {
		idx, err := strconv.Atoi(k)
		if err != nil || idx < 0 || strconv.Itoa(idx) != k {
			return nil, fmt.Errorf("retained storage_keys index %q must be a non-negative integer", k)
		}
		if strings.TrimSpace(storageKey) == "" {
			return nil, fmt.Errorf("retained storage_keys[%d] must not be empty", idx)
		}
		indices = append(indices, idx)
	}
	slices.Sort(indices)
	return indices, nil
}

func validateRetainedInputItem(item llm.InputItem, mediaIndices []int) error {
	switch v := item.(type) {
	case llm.MessageItem:
		return validateRetainedMessage(v, mediaIndices)
	case llm.ReasoningItem:
		if len(mediaIndices) != 0 {
			return fmt.Errorf("retained storage_keys unsupported for %T", item)
		}
		return validateRetainedReasoning(v)
	case llm.ToolCallItem:
		if len(mediaIndices) != 0 {
			return fmt.Errorf("retained storage_keys unsupported for %T", item)
		}
		return validateRetainedToolCall(v)
	case llm.ToolResultItem:
		return validateRetainedToolResult(v, mediaIndices)
	case llm.UnknownItem:
		return validateRetainedUnknown(v, mediaIndices)
	default:
		return fmt.Errorf("unsupported retained item %T", item)
	}
}

func validateRetainedMessage(v llm.MessageItem, mediaIndices []int) error {
	switch v.Role {
	case llm.RoleUser, llm.RoleAssistant, llm.RoleDeveloper:
	default:
		return fmt.Errorf("retained message has unsupported role %q", v.Role)
	}
	if v.Text != "" && len(v.Parts) > 0 {
		return errors.New("retained message must not specify both text and parts")
	}
	hasSubstantivePart, err := validateRetainedContentParts(v.Parts, mediaIndices)
	if err != nil {
		return err
	}
	hasIDEmptyBody := len(v.Parts) == 0 && strings.TrimSpace(v.ID) != ""
	if !hasSubstantivePart && !hasIDEmptyBody && strings.TrimSpace(v.Text) == "" && strings.TrimSpace(v.Signature) == "" {
		return errors.New("retained message must not be empty")
	}
	return nil
}

func validateRetainedReasoning(v llm.ReasoningItem) error {
	if strings.TrimSpace(v.Text) == "" &&
		strings.TrimSpace(v.EncryptedContent) == "" &&
		strings.TrimSpace(v.Signature) == "" &&
		strings.TrimSpace(v.RedactedData) == "" {
		return errors.New("retained reasoning requires text, encrypted_content, signature, or redacted_data")
	}
	return nil
}

func validateRetainedToolCall(v llm.ToolCallItem) error {
	if strings.TrimSpace(v.CallID) == "" {
		return errors.New("retained tool_call call_id must not be empty")
	}
	if strings.TrimSpace(v.Name) == "" {
		return errors.New("retained tool_call name must not be empty")
	}
	trimmed := jsontext.Value(bytes.TrimSpace(v.Arguments))
	if len(trimmed) == 0 {
		return nil
	}
	if !trimmed.IsValid() || trimmed.Kind() != '{' {
		return errors.New("retained tool_call arguments must be a valid JSON object")
	}
	return nil
}

func validateRetainedToolResult(v llm.ToolResultItem, mediaIndices []int) error {
	if strings.TrimSpace(v.CallID) == "" {
		return errors.New("retained tool_result call_id must not be empty")
	}
	if v.Output != "" && len(v.Parts) > 0 {
		return errors.New("retained tool_result must not specify both output and parts")
	}
	_, err := validateRetainedContentParts(v.Parts, mediaIndices)
	return err
}

func validateRetainedUnknown(v llm.UnknownItem, mediaIndices []int) error {
	if !v.Protocol.Valid() {
		return fmt.Errorf("retained unknown invalid protocol %q", v.Protocol)
	}
	trimmed := jsontext.Value(bytes.TrimSpace(v.Raw))
	if len(trimmed) == 0 || !trimmed.IsValid() || trimmed.Kind() != '{' {
		return errors.New("retained unknown raw must be a valid JSON object")
	}
	// storage_keys indexes only Responses raw media arrays, never UnknownItem.Parts.
	if _, err := validateRetainedContentParts(v.Parts, nil); err != nil {
		return err
	}
	if len(mediaIndices) == 0 {
		return nil
	}
	return validateResponsesMediaIndices(v, mediaIndices)
}

func validateRetainedContentParts(parts []llm.ContentPart, mediaIndices []int) (bool, error) {
	if err := validateContentMediaIndices(parts, mediaIndices); err != nil {
		return false, err
	}
	hasSubstantive := false
	for i, part := range parts {
		_, placeholder := slices.BinarySearch(mediaIndices, i)
		substantive, err := validateRetainedContentPart(part, placeholder)
		if err != nil {
			return false, fmt.Errorf("retained parts[%d]: %w", i, err)
		}
		hasSubstantive = hasSubstantive || substantive
	}
	return hasSubstantive, nil
}

func validateRetainedContentPart(part llm.ContentPart, placeholder bool) (bool, error) {
	url := strings.TrimSpace(part.URL)
	data := strings.TrimSpace(part.Data)
	switch part.Type {
	case llm.ContentPartTypeText:
		if url != "" || data != "" {
			return false, errors.New("text part must not specify url or data")
		}
		return strings.TrimSpace(part.Text) != "", nil
	case llm.ContentPartTypeImageURL:
		if data != "" {
			return false, errors.New("image_url part must not specify data")
		}
		if url == "" && !placeholder {
			return false, errors.New("image_url part requires url")
		}
		return true, nil
	case llm.ContentPartTypeImageBase64:
		if err := validateRetainedImageBase64(url, data, part.MIMEType, placeholder); err != nil {
			return false, err
		}
		return true, nil
	case llm.ContentPartTypeFile:
		if err := validateRetainedFile(url, data, placeholder); err != nil {
			return false, err
		}
		return true, nil
	default:
		return false, fmt.Errorf("unsupported content part type %q", part.Type)
	}
}

func validateRetainedImageBase64(url, data, mimeType string, placeholder bool) error {
	if url != "" {
		return errors.New("image_base64 part must not specify url")
	}
	if data == "" {
		if !placeholder {
			return errors.New("image_base64 part requires mime_type and data")
		}
		return nil
	}
	hasDataPrefix := len(data) >= 5 && strings.EqualFold(data[:5], "data:")
	if !hasDataPrefix && strings.TrimSpace(mimeType) == "" {
		return errors.New("image_base64 part requires mime_type and data")
	}
	return nil
}

func validateRetainedFile(url, data string, placeholder bool) error {
	if url != "" && data != "" {
		return errors.New("file part must not specify both url and data")
	}
	if url == "" && data == "" && !placeholder {
		return errors.New("file part requires url or data")
	}
	return nil
}

func validateContentMediaIndices(parts []llm.ContentPart, indices []int) error {
	for _, idx := range indices {
		if idx >= len(parts) {
			return fmt.Errorf("retained storage_keys index %d out of range", idx)
		}
		switch parts[idx].Type {
		case llm.ContentPartTypeImageURL, llm.ContentPartTypeImageBase64, llm.ContentPartTypeFile:
		default:
			return fmt.Errorf("retained storage_keys index %d references non-media part %q", idx, parts[idx].Type)
		}
	}
	return nil
}

func validateResponsesMediaIndices(item llm.UnknownItem, indices []int) error {
	if !item.Protocol.IsResponses() {
		return fmt.Errorf("retained storage_keys unsupported for unknown protocol %q", item.Protocol)
	}
	var msg struct {
		Type   string                    `json:"type"`
		Fields map[string]jsontext.Value `json:",embed"`
	}
	if err := json.Unmarshal(item.Raw, &msg); err != nil {
		return err
	}
	var field string
	switch msg.Type {
	case "message":
		field = "content"
	case "function_call_output":
		field = "output"
	default:
		return fmt.Errorf("retained storage_keys unsupported for responses item %q", msg.Type)
	}
	rawParts, ok := msg.Fields[field]
	if !ok || rawParts.Kind() != '[' {
		return fmt.Errorf("retained responses %s.%s must be an array", msg.Type, field)
	}
	var parts []struct {
		Type     string `json:"type"`
		ImageURL string `json:"image_url,omitzero"`
		FileURL  string `json:"file_url,omitzero"`
		FileData string `json:"file_data,omitzero"`
	}
	if err := json.Unmarshal(rawParts, &parts); err != nil {
		return err
	}
	for _, idx := range indices {
		if idx >= len(parts) {
			return fmt.Errorf("retained storage_keys index %d out of range", idx)
		}
		if parts[idx].Type != "input_image" && parts[idx].Type != "input_file" {
			return fmt.Errorf("retained storage_keys index %d references non-media part %q", idx, parts[idx].Type)
		}
	}
	return nil
}
