package llmprovider

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

const toolResultItemType = "tool_result"

// A single member tags the canonical item without rewriting its fields.
func encodeItem(item llm.InputItem) (jsontext.Value, error) {
	var kind string
	switch item.(type) {
	case llm.MessageItem, *llm.MessageItem:
		kind = messageItemType
	case llm.ReasoningItem, *llm.ReasoningItem:
		kind = "reasoning"
	case llm.ToolCallItem, *llm.ToolCallItem:
		kind = "tool_call"
	case llm.ToolResultItem, *llm.ToolResultItem:
		kind = toolResultItemType
	case llm.UnknownItem, *llm.UnknownItem:
		kind = "unknown"
	default:
		return nil, fmt.Errorf("unsupported retained item %T", item)
	}
	return json.Marshal(map[string]llm.InputItem{kind: item})
}
