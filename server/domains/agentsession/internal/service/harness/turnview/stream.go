package turnview

import (
	"encoding/json/v2"
	"errors"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

// Request boundaries and tool results replay with the same offsets as deltas.
type streamItem struct {
	RequestIndex int32    `json:"request"`
	BaseIndex    int64    `json:"base,omitzero"`
	CommitIndex  int64    `json:"commit,omitzero"`
	OutputIndex  int      `json:"output,omitzero"`
	Text         string   `json:"text,omitzero"`
	Reasoning    string   `json:"reasoning,omitzero"`
	Tool         *op.Tool `json:"tool,omitzero"`
}

func EncodeFrame(event op.Event) ([]byte, error) {
	item := streamItem{RequestIndex: event.RequestIndex, CommitIndex: event.CommitIndex}
	switch content := event.Content.(type) {
	case op.TextDelta:
		item.BaseIndex, item.OutputIndex, item.Text = content.RequestBaseCommitIndex, content.OutputIndex, content.Text
	case op.ReasoningDelta:
		item.BaseIndex, item.OutputIndex, item.Reasoning = content.RequestBaseCommitIndex, content.OutputIndex, content.Text
	case op.Tool:
		if domain.ToolKind(content.Name).HistoryOnlyArguments() {
			content.ArgumentsJSON = ""
		}
		item.Tool = &content
	case op.RequestCommitted:
	default:
		return nil, errors.New("chat: invalid stream event")
	}
	return json.Marshal(item)
}

func EmitFrame(frame store.TurnFrame, emit func(op.Event) error) error {
	var item streamItem
	if err := json.Unmarshal([]byte(frame.Payload), &item); err != nil {
		return err
	}
	if item.Reasoning != "" && (item.Text != "" || item.Tool != nil || item.CommitIndex != 0) {
		return errors.New("chat: stream frame mixes reasoning with another event")
	}
	e := op.Event{RequestIndex: item.RequestIndex, CommitIndex: item.CommitIndex, Offset: frame.Offset}
	switch {
	case item.Tool != nil:
		e.Content = *item.Tool
	case item.CommitIndex != 0:
		e.Content = op.RequestCommitted{}
	case item.Reasoning != "":
		e.Content = op.ReasoningDelta{RequestBaseCommitIndex: item.BaseIndex, OutputIndex: item.OutputIndex, Text: item.Reasoning}
	default:
		e.Content = op.TextDelta{RequestBaseCommitIndex: item.BaseIndex, OutputIndex: item.OutputIndex, Text: item.Text}
	}
	return emit(e)
}
