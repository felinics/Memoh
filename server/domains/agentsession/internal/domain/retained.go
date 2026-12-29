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

const retainedMessageTag = "message"

// RetainedItem pairs one active input with its original replay metadata.
type RetainedItem struct {
	Item         llm.InputItem
	StorageKeys  map[int]string
	Origin       string
	PortableTool bool
	SourcePos    *ReplaySourcePos
}

type retainedEnvelope struct {
	Item         jsontext.Value   `json:"item"`
	StorageKeys  map[int]string   `json:"storage_keys,omitzero"`
	Origin       string           `json:"origin,omitzero"`
	PortableTool bool             `json:"portable_tool,omitzero"`
	SourcePos    *ReplaySourcePos `json:"source_pos,omitzero"`
}

// DecodeRetainedItem decodes a single-key tagged retained item object into its canonical value-type InputItem.
// Callers handle slice indexing, wrapper unwrapping, and error context wrapping.
func DecodeRetainedItem(raw jsontext.Value) (llm.InputItem, error) {
	var tagged map[string]jsontext.Value
	if err := json.Unmarshal(raw, &tagged); err != nil {
		return nil, err
	}
	return decodeTaggedRetainedItem(tagged)
}

func decodeTaggedRetainedItem(tagged map[string]jsontext.Value) (llm.InputItem, error) {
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
	case retainedMessageTag:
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

func derefInputItem[T llm.InputItem](p *T, kind string) (llm.InputItem, string, error) {
	if p == nil {
		return nil, "", fmt.Errorf("retained %s must not be nil", kind)
	}
	return *p, kind, nil
}

func normalizeInputItem(item llm.InputItem) (llm.InputItem, string, error) {
	switch v := item.(type) {
	case llm.MessageItem:
		return v, retainedMessageTag, nil
	case *llm.MessageItem:
		return derefInputItem(v, retainedMessageTag)
	case llm.ReasoningItem:
		return v, "reasoning", nil
	case *llm.ReasoningItem:
		return derefInputItem(v, "reasoning")
	case llm.ToolCallItem:
		return v, "tool_call", nil
	case *llm.ToolCallItem:
		return derefInputItem(v, "tool_call")
	case llm.ToolResultItem:
		return v, "tool_result", nil
	case *llm.ToolResultItem:
		return derefInputItem(v, "tool_result")
	case llm.UnknownItem:
		return v, "unknown", nil
	case *llm.UnknownItem:
		return derefInputItem(v, "unknown")
	default:
		return nil, "", fmt.Errorf("unsupported retained item %T", item)
	}
}

func encodeTaggedItem(item llm.InputItem) (llm.InputItem, jsontext.Value, error) {
	value, kind, err := normalizeInputItem(item)
	if err != nil {
		return nil, nil, err
	}
	raw, err := json.Marshal(map[string]llm.InputItem{kind: value})
	return value, raw, err
}

// EncodeInputItem tags a provider item without adding checkpoint metadata.
func EncodeInputItem(item llm.InputItem) (jsontext.Value, error) {
	_, raw, err := encodeTaggedItem(item)
	return raw, err
}

// EncodeRetainedItem preserves the bare encoding when no metadata is needed.
func EncodeRetainedItem(item RetainedItem) (jsontext.Value, error) {
	value, raw, err := encodeTaggedItem(item.Item)
	if err != nil {
		return nil, err
	}
	item.Item = value
	if err = validateRetained(item); err != nil {
		return nil, err
	}
	if item.StorageKeys == nil && item.Origin == "" && !item.PortableTool && item.SourcePos == nil {
		return raw, nil
	}
	return json.Marshal(retainedEnvelope{
		Item: raw, StorageKeys: item.StorageKeys, Origin: item.Origin,
		PortableTool: item.PortableTool, SourcePos: item.SourcePos,
	})
}

// DecodeRetained validates both bare items and metadata-bearing checkpoints.
func DecodeRetained(raw jsontext.Value) (RetainedItem, error) {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(raw, &fields); err != nil {
		return RetainedItem{}, err
	}
	var item llm.InputItem
	var err error
	var ref retainedEnvelope
	if _, wrapped := fields["item"]; wrapped {
		if err = json.Unmarshal(raw, &ref, json.RejectUnknownMembers(true)); err != nil {
			return RetainedItem{}, err
		}
		if err = ref.validateMetadata(fields); err != nil {
			return RetainedItem{}, err
		}
		item, err = DecodeRetainedItem(ref.Item)
	} else {
		item, err = decodeTaggedRetainedItem(fields)
	}
	if err != nil {
		return RetainedItem{}, err
	}
	out := RetainedItem{Item: item, StorageKeys: ref.StorageKeys, Origin: ref.Origin, PortableTool: ref.PortableTool, SourcePos: ref.SourcePos}
	if err = validateRetained(out); err != nil {
		return RetainedItem{}, err
	}
	return out, nil
}

func validateRetained(ref RetainedItem) error {
	if ref.Origin != "" && strings.TrimSpace(ref.Origin) == "" {
		return errors.New("invalid retained item metadata")
	}
	if ref.SourcePos != nil {
		if err := ref.SourcePos.validate(); err != nil {
			return err
		}
	}
	if err := validateRetainedStorageKeys(ref.StorageKeys); err != nil {
		return err
	}
	if ref.PortableTool {
		if _, ok := ref.Item.(llm.MessageItem); !ok || ref.Origin != "" || ref.SourcePos != nil && !ref.SourcePos.tool() {
			return errors.New("portable tool must be a projected message")
		}
	}
	return validateRetainedInputItem(ref.Item, ref.StorageKeys)
}

func (ref retainedEnvelope) validateMetadata(fields map[string]jsontext.Value) error {
	if len(fields) < 2 || fields["origin"] != nil && strings.TrimSpace(ref.Origin) == "" ||
		fields["portable_tool"] != nil && !ref.PortableTool || fields["source_pos"] != nil && ref.SourcePos == nil {
		return errors.New("invalid retained item metadata")
	}
	if keys, ok := fields["storage_keys"]; ok {
		return checkStorageKeysRaw(keys)
	}
	return nil
}

func validateRetainedStorageKeys(keys map[int]string) error {
	if keys == nil {
		return nil
	}
	if len(keys) == 0 {
		return errors.New("retained storage_keys must not be empty")
	}
	for idx, storageKey := range keys {
		if idx < 0 {
			return fmt.Errorf("retained storage_keys index %q must be a non-negative integer", strconv.Itoa(idx))
		}
		if strings.TrimSpace(storageKey) == "" {
			return fmt.Errorf("retained storage_keys[%d] must not be empty", idx)
		}
	}
	return nil
}

func checkStorageKeysRaw(raw jsontext.Value) error {
	if raw.Kind() != '{' {
		return errors.New("retained storage_keys must be an object")
	}
	var keys map[string]jsontext.Value
	if err := json.Unmarshal(raw, &keys); err != nil {
		return err
	}
	for k, v := range keys {
		idx, err := strconv.Atoi(k)
		if err != nil || idx < 0 || strconv.Itoa(idx) != k {
			return fmt.Errorf("retained storage_keys index %q must be a non-negative integer", k)
		}
		if v.Kind() != '"' {
			return fmt.Errorf("retained storage_keys[%d] must be a string", idx)
		}
	}
	return nil
}

func validateRetainedInputItem(item llm.InputItem, keys map[int]string) error {
	switch v := item.(type) {
	case llm.MessageItem:
		return validateRetainedMessage(v, keys)
	case llm.ReasoningItem:
		if len(keys) != 0 {
			return fmt.Errorf("retained storage_keys unsupported for %T", item)
		}
		return validateRetainedReasoning(v)
	case llm.ToolCallItem:
		if len(keys) != 0 {
			return fmt.Errorf("retained storage_keys unsupported for %T", item)
		}
		return validateRetainedToolCall(v)
	case llm.ToolResultItem:
		return validateRetainedToolResult(v, keys)
	case llm.UnknownItem:
		return validateRetainedUnknown(v, keys)
	default:
		return fmt.Errorf("unsupported retained item %T", item)
	}
}

func validateRetainedMessage(v llm.MessageItem, keys map[int]string) error {
	if err := ValidateNativeStrings(v.ID, v.Signature, signedText(v.Signature, v.Text)); err != nil {
		return err
	}
	if v.Signature != "" && slices.ContainsFunc(v.Parts, func(part llm.ContentPart) bool {
		return ValidateNativeStrings(part.Text) != nil
	}) {
		return ErrNativeNUL
	}
	switch v.Role {
	case llm.RoleUser, llm.RoleAssistant, llm.RoleDeveloper:
	default:
		return fmt.Errorf("retained message has unsupported role %q", v.Role)
	}
	if v.Text != "" && len(v.Parts) > 0 {
		return errors.New("retained message must not specify both text and parts")
	}
	hasSubstantivePart, err := validateRetainedContentParts(v.Parts, keys)
	if err != nil {
		return err
	}
	hasNativeBody := len(v.Parts) == 0 && strings.TrimSpace(v.ID) != "" || strings.TrimSpace(v.Signature) != ""
	if !hasSubstantivePart && !hasNativeBody && strings.TrimSpace(v.Text) == "" {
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
	return validateReasoningIdentity(v.ID, v.Signature, v.Text, v.EncryptedContent, v.RedactedData)
}

func validateRetainedToolCall(v llm.ToolCallItem) error {
	if err := ValidateNativeStrings(v.ID, v.CallID, v.Name, v.Signature); err != nil {
		return err
	}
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
	return checkNativeJSON(trimmed)
}

func validateRetainedToolResult(v llm.ToolResultItem, keys map[int]string) error {
	if err := ValidateNativeStrings(v.CallID, v.Name); err != nil {
		return err
	}
	if strings.TrimSpace(v.CallID) == "" {
		return errors.New("retained tool_result call_id must not be empty")
	}
	if v.Output != "" && len(v.Parts) > 0 {
		return errors.New("retained tool_result must not specify both output and parts")
	}
	_, err := validateRetainedContentParts(v.Parts, keys)
	return err
}

func validateRetainedUnknown(v llm.UnknownItem, keys map[int]string) error {
	if !v.Protocol.Valid() {
		return fmt.Errorf("retained unknown invalid protocol %q", v.Protocol)
	}
	trimmed := jsontext.Value(bytes.TrimSpace(v.Raw))
	if len(trimmed) == 0 || !trimmed.IsValid() || trimmed.Kind() != '{' {
		return errors.New("retained unknown raw must be a valid JSON object")
	}
	if err := checkNativeJSON(trimmed); err != nil {
		return err
	}
	// storage_keys indexes only Responses raw media arrays, never UnknownItem.Parts.
	if _, err := validateRetainedContentParts(v.Parts, nil); err != nil {
		return err
	}
	if len(keys) == 0 {
		return nil
	}
	return validateResponsesMediaIndices(v, keys)
}

func validateRetainedContentParts(parts []llm.ContentPart, keys map[int]string) (bool, error) {
	if err := validateContentMediaIndices(parts, keys); err != nil {
		return false, err
	}
	hasSubstantive := false
	for i, part := range parts {
		_, placeholder := keys[i]
		substantive, err := validateRetainedContentPart(part, placeholder)
		if err != nil {
			return false, fmt.Errorf("retained parts[%d]: %w", i, err)
		}
		hasSubstantive = hasSubstantive || substantive
	}
	return hasSubstantive, nil
}

func validateRetainedContentPart(part llm.ContentPart, placeholder bool) (bool, error) {
	if _, ok := part.FileMediaType(); !ok {
		return false, errors.New("invalid file media type")
	}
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

func validateContentMediaIndices(parts []llm.ContentPart, keys map[int]string) error {
	for idx := range keys {
		if idx < 0 || idx >= len(parts) {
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

func validateResponsesMediaIndices(item llm.UnknownItem, keys map[int]string) error {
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
	for idx := range keys {
		if idx < 0 || idx >= len(parts) {
			return fmt.Errorf("retained storage_keys index %d out of range", idx)
		}
		if parts[idx].Type != "input_image" && parts[idx].Type != "input_file" {
			return fmt.Errorf("retained storage_keys index %d references non-media part %q", idx, parts[idx].Type)
		}
	}
	return nil
}
