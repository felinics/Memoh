package wire

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"reflect"
	"slices"
	"testing"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func quotedMedia() llm.MessageItem {
	return llm.MessageItem{Role: llm.RoleUser, Parts: []llm.ContentPart{
		{Type: llm.ContentPartTypeText, Text: "begin"},
		{Type: llm.ContentPartTypeImageURL, URL: "https://example.org/image"},
		{Type: llm.ContentPartTypeText, Text: "end"},
	}}
}

func TestCrossProtocolHistoryOrderAndSignatures(t *testing.T) {
	t.Parallel()
	// Responses and DeepSeek preserve slot order and media sequence while isolating store & encrypted reasoning.
	for _, tc := range []struct {
		cfg    llm.ProtocolConfig
		role   llm.Role
		reason llm.ReasoningItem
	}{
		{llm.ResponsesConfig{}, llm.RoleDeveloper, llm.ReasoningItem{EncryptedContent: "sealed"}},
		{llm.DeepSeekResponsesConfig{}, llm.RoleUser, llm.ReasoningItem{Text: "plain"}},
	} {
		proto := tc.cfg.Protocol()
		body, err := buildResponsesRequest(proto, llm.CapabilitiesFor(tc.cfg), llm.StreamRequest{
			Model:           "model",
			ReasoningEffort: llm.ReasoningEffortHigh,
			Input: []llm.InputItem{
				quotedMedia(),
				llm.MessageItem{Role: tc.role, Text: "handoff"},
				tc.reason,
				llm.ToolCallItem{CallID: "c", Name: "read", Arguments: jsontext.Value(`{}`)},
				llm.ToolResultItem{CallID: "c", Name: "read", Output: "ok"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		var req struct {
			Store jsontext.Value `json:"store"`
			Input []struct {
				Role      string              `json:"role"`
				Type      string              `json:"type"`
				Call      string              `json:"call_id"`
				Encrypted string              `json:"encrypted_content"`
				Content   []map[string]string `json:"content"`
			} `json:"input"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Fatal(err)
		}
		in := req.Input
		if len(in) != 5 || in[0].Role != "user" || len(in[0].Content) != 3 || in[0].Content[0]["text"] != "begin" ||
			in[0].Content[1]["image_url"] != "https://example.org/image" || in[0].Content[2]["text"] != "end" ||
			in[1].Role != string(tc.role) || in[2].Type != "reasoning" || in[3].Type != "function_call" || in[4].Type != "function_call_output" {
			t.Fatalf("%s order mismatch: %s", proto, raw)
		}
		if proto == llm.ProtocolResponses && (string(req.Store) != "false" || in[2].Encrypted != "sealed") {
			t.Fatalf("responses store/cipher mismatch: %s", raw)
		}
		if proto == llm.ProtocolDeepSeekResponses && (len(req.Store) != 0 || in[2].Encrypted != "" || !reflect.DeepEqual(in[2].Content, []map[string]string{{"type": "reasoning_text", "text": "plain"}})) {
			t.Fatalf("deepseek plaintext mismatch: %s", raw)
		}
	}

	// Chat keeps quoted media part order across developer/system role mapping.
	for _, role := range []string{"developer", "system"} {
		msgs, err := encodeChatMessages(role == "developer", "static", []llm.InputItem{quotedMedia(), llm.MessageItem{Role: llm.RoleDeveloper, Text: "handoff"}})
		parts, ok := msgs[1].Content.([]map[string]any)
		if err != nil || len(msgs) != 3 || msgs[0].Role != "system" || msgs[2].Role != role ||
			!ok || len(parts) != 3 || parts[0]["text"] != "begin" || parts[1]["type"] != "image_url" || parts[2]["text"] != "end" {
			t.Fatalf("chat mapping (%s): %+v, %v", role, msgs, err)
		}
	}

	// Anthropic merges quoted user media, keeps padded signed & redacted order, rejects leading/unsigned history, and ignores opaque-only items.
	req, err := buildAnthropicRequest(llm.StreamRequest{Model: "model", SystemPrompt: "static", Input: []llm.InputItem{
		quotedMedia(),
		llm.ReasoningItem{Text: "unsigned", Signature: "  "},
		llm.MessageItem{Role: llm.RoleUser, Text: "handoff"},
		llm.ReasoningItem{Signature: " signed "},
		llm.ReasoningItem{RedactedData: "opaque", Signature: "unused", Text: "private"},
	}})
	want := []anthropicMessage{
		{Role: "user", Content: []any{
			map[string]any{"type": "text", "text": "begin"},
			map[string]any{"type": "image", "source": map[string]string{"type": "url", "url": "https://example.org/image"}},
			map[string]any{"type": "text", "text": "end"},
			map[string]any{"type": "text", "text": "handoff"},
		}},
		{Role: "assistant", Content: []any{
			map[string]any{"type": "thinking", "thinking": "", "signature": " signed "},
			map[string]any{"type": "redacted_thinking", "data": "opaque"},
		}},
	}
	if err != nil || len(req.System) != 1 || !reflect.DeepEqual(req.Messages, want) {
		t.Fatalf("anthropic blocks: %+v, %v", req, err)
	}
	for _, item := range []llm.InputItem{llm.ReasoningItem{Text: "unsigned"}, llm.ReasoningItem{Signature: " \t"}, llm.MessageItem{Role: llm.RoleAssistant, Text: "first"}} {
		if _, err := buildAnthropicRequest(llm.StreamRequest{Model: "model", Input: []llm.InputItem{item}}); err == nil {
			t.Fatalf("accepted invalid leading/unsigned item: %+v", item)
		}
	}
	for _, item := range []llm.ReasoningItem{{}, {ID: "id"}, {EncryptedContent: "ciphertext"}} {
		if out, err := buildAnthropicRequest(llm.StreamRequest{Model: "model", Input: []llm.InputItem{item}}); err != nil || len(out.Messages) != 0 {
			t.Fatalf("opaque reasoning %+v: %+v, %v", item, out, err)
		}
	}
}

func TestGeminiMediaValidationAndReplay(t *testing.T) {
	t.Parallel()
	// Conflicting media type/MIME/part combinations fail on both message and tool-result carriers.
	for _, p := range []llm.ContentPart{
		{Type: llm.ContentPartTypeFile, MediaType: "audio", MIMEType: "video/mp4", Data: "YQ=="},
		{Type: llm.ContentPartTypeFile, MediaType: "video", URL: "DATA:audio/ogg;base64,YQ=="},
		{Type: llm.ContentPartTypeFile, MediaType: "audio", MIMEType: " application/PDF ; key=value", Data: "YQ=="},
		{Type: llm.ContentPartTypeFile, MediaType: "image", Data: "YQ=="},
		{Type: llm.ContentPartTypeText, MediaType: "audio", Text: "not a file"},
	} {
		for _, item := range []llm.InputItem{llm.MessageItem{Parts: []llm.ContentPart{p}}, llm.ToolResultItem{CallID: "c", Parts: []llm.ContentPart{p}}} {
			if _, err := normalizeCanonicalInputItems([]llm.InputItem{item}); err == nil {
				t.Fatalf("accepted conflicting media: %+v", item)
			}
		}
	}
	if _, err := buildInitialGeminiMediaPart("audio", map[string]jsontext.Value{"data": jsontext.Value(`"YQ=="`), "mime_type": jsontext.Value(`"image/png"`)}, nil); err == nil {
		t.Fatal("accepted image content as audio")
	}
	if got, _, err := normalizeContentPart(llm.ContentPart{Type: llm.ContentPartTypeFile, MediaType: "audio", MIMEType: "video/mp4", URL: "DATA:audio/ogg;base64,YQ=="}, "input.parts"); err != nil ||
		got.MediaType != "audio" || got.MIMEType != "audio/ogg" || got.Data != "YQ==" || got.URL != "" {
		t.Fatalf("data URL MIME precedence: %+v, %v", got, err)
	}

	// JSON round-trip and full vs incremental replay preserve kind, order, and MIME casing.
	const uri = `"https://example.org/same.mp4"`
	parts := make([]llm.ContentPart, 0, 4)
	want := make([]map[string]any, 0, 4)
	for _, kind := range []string{"audio", "video", "document"} {
		part, partErr := buildInitialGeminiMediaPart(kind, map[string]jsontext.Value{"uri": jsontext.Value(uri)}, nil)
		p, ok := toPortableGeminiMediaPart(part)
		if partErr != nil || !ok {
			t.Fatalf("%s: %v %t", kind, partErr, ok)
		}
		parts = append(parts, p)
		want = append(want, map[string]any{"type": kind, "uri": "https://example.org/same.mp4"})
	}
	parts = append(parts, llm.ContentPart{Type: llm.ContentPartTypeFile, Data: "YQ==", MIMEType: "Audio/ogg; codecs=opus"})
	want = append(want, map[string]any{"type": "audio", "data": "YQ==", "mime_type": "Audio/ogg; codecs=opus"})
	raw, err := json.Marshal(parts)
	var restored []llm.ContentPart
	if err != nil || json.Unmarshal(raw, &restored) != nil || !slices.Equal(restored, parts) {
		t.Fatalf("media round trip: %s, %v", raw, err)
	}
	full, fullErr := encodeGeminiInteractionInput([]llm.InputItem{llm.MessageItem{Role: llm.RoleAssistant, Parts: restored}, llm.MessageItem{Role: llm.RoleUser, Text: "handoff"}}, false)
	delta, deltaErr := encodeGeminiInteractionInput([]llm.InputItem{llm.ToolResultItem{CallID: "c", Name: "read", Parts: restored}}, true)
	if fullErr != nil || deltaErr != nil ||
		!reflect.DeepEqual(full, []any{map[string]any{"type": "model_output", "content": want}, map[string]any{"type": "user_input", "content": []map[string]any{{"type": "text", "text": "handoff"}}}}) ||
		!reflect.DeepEqual(delta, []any{map[string]any{"type": "function_result", "call_id": "c", "name": "read", "result": want}}) {
		t.Fatalf("media replay: full=%+v (%v) delta=%+v (%v)", full, fullErr, delta, deltaErr)
	}
}
