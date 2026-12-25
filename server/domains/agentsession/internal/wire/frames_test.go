package wire_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/wire"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

const (
	frameCall        = `{"type":"function_call","id":"fc","call_id":"c","name":"lookup","arguments":"{\"id\":9007199254740993,\"n\":1}"}`
	frameArgs        = `{"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc","arguments":"{\"n\": 1, \"id\":9007199254740993}"}`
	frameDone        = `{"type":"response.output_item.done","output_index":0,"item":` + frameCall + `}`
	frameEnd         = `{"type":"response.completed","response":{"output":[` + frameCall + `],"usage":{"output_tokens":7}}}`
	frameEndNoOutput = `{"type":"response.completed","response":{"usage":{"output_tokens":7}}}`
	framePartial     = `{"type":"function_call","id":"fc","call_id":"c","name":"lookup","arguments":"{"}`
)

type frameEvents struct {
	items  []llm.InputItem
	usage  llm.Usage
	finish llm.FinishReason
}

func streamResponseFrames(t *testing.T, cfg llm.ProtocolConfig, frames ...string) (llm.StreamResult, frameEvents, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range frames {
			writeSSE(w, "", frame)
		}
	}))
	defer srv.Close()
	exec := wire.NewExecutor(wire.Options{HTTPClient: srv.Client(), AllowInsecureCustomBaseURL: true})
	var events frameEvents
	result, err := exec.Stream(t.Context(), newResponsesTestTarget(cfg, srv.URL), llm.StreamRequest{ReasoningEffort: llm.ReasoningEffortLow}, func(ev llm.StreamEvent) error {
		switch e := ev.(type) {
		case llm.OutputItemEvent:
			events.items = append(events.items, e.Item)
		case llm.UsageEvent:
			events.usage = e.Usage
		case llm.CompletedEvent:
			events.finish = e.FinishReason
		}
		return nil
	})
	return result, events, err
}

func TestResponsesRejectConflictingCompletions(t *testing.T) {
	t.Parallel()
	const conflict = `{"type":"response.function_call_arguments.done","output_index":0,"arguments":"{\"id\":9007199254740992,\"n\":1}"}`
	for name, frames := range map[string][]string{
		"terminal only":            {conflict, frameEnd},
		"item only":                {frameDone, conflict, frameEndNoOutput},
		"repeated completion":      {conflict, frameArgs, frameDone, frameEnd},
		"conflicting item aliases": {frameArgs, strings.Replace(frameArgs, `"fc"`, `"other"`, 1), strings.Replace(frameEnd, `"id":"fc",`, "", 1)},
		"wrong index":              {`{"type":"response.function_call_arguments.done","output_index":1,"item_id":"fc","arguments":"{\"n\":1,\"id\":9007199254740993}"}`, frameEnd},
		"wrong item":               {`{"type":"response.function_call_arguments.done","output_index":0,"item_id":"other","arguments":"{\"n\":1,\"id\":9007199254740993}"}`, frameEnd},
		"wrong call":               {`{"type":"response.function_call_arguments.done","item_id":"fc","call_id":"other","arguments":"{\"n\":1,\"id\":9007199254740993}"}`, frameEnd},
		"wrong name":               {`{"type":"response.function_call_arguments.done","item_id":"fc","name":"other","arguments":"{\"n\":1,\"id\":9007199254740993}"}`, frameEnd},
		"orphan":                   {frameArgs, frameEndNoOutput},
	} {
		t.Run(name, func(t *testing.T) {
			res, events, err := streamResponseFrames(t, llm.ResponsesConfig{}, frames...)
			if !isProtocolCode(err, "protocol_violation", false) || !llm.IsOutcomeUncertain(err) || len(events.items) != 0 || events.finish != "" || res.Usage.OutputTokens == nil || *res.Usage.OutputTokens != 7 {
				t.Fatalf("conflicting calls: result=%+v events=%+v err=%v", res, events, err)
			}
		})
	}
}

func TestResponsesFinalArgumentsRespectOutputOrder(t *testing.T) {
	t.Parallel()
	const (
		delta      = `{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{}"}`
		second     = `{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","id":"fc2","call_id":"c2","name":"next","arguments":"{}"}}`
		secondArgs = `{"type":"response.function_call_arguments.done","call_id":"c2","arguments":"{}"}`
	)
	for name, frames := range map[string][]string{
		"terminal alone":  {frameEnd},
		"corrected delta": {delta, frameArgs, frameDone, frameEnd},
		"no item done":    {frameArgs, frameEnd},
		"late arguments":  {frameDone, frameArgs, frameEndNoOutput},
		"sparse index":    {strings.Replace(frameDone, `"output_index":0`, `"output_index":4`, 1), strings.Replace(frameArgs, `"output_index":0`, `"output_index":4`, 1), frameEndNoOutput},
	} {
		t.Run(name, func(t *testing.T) {
			res, events, err := streamResponseFrames(t, llm.ResponsesConfig{}, frames...)
			if err != nil || res.FinishReason != llm.FinishReasonToolCalls || len(events.items) != 1 || mustItem[llm.ToolCallItem](t, events.items[0]).CallID != "c" {
				t.Fatalf("result=%+v events=%+v err=%v", res, events, err)
			}
		})
	}
	_, events, err := streamResponseFrames(t, llm.DeepSeekResponsesConfig{}, second, frameArgs, secondArgs, frameDone, frameEndNoOutput)
	if err != nil || len(events.items) != 2 || mustItem[llm.ToolCallItem](t, events.items[0]).CallID != "c" || mustItem[llm.ToolCallItem](t, events.items[1]).CallID != "c2" {
		t.Fatalf("out-of-order calls: events=%+v err=%v", events, err)
	}
	const reasoning = `{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","content":[{"type":"reasoning_text","text":"plan"}]}}`
	_, events, err = streamResponseFrames(t, llm.DeepSeekResponsesConfig{}, reasoning, strings.Replace(frameDone, `"output_index":0`, `"output_index":1`, 1), strings.Replace(frameArgs, `"output_index":0`, `"output_index":1`, 1), frameEnd)
	if err != nil || len(events.items) != 2 || mustItem[llm.ReasoningItem](t, events.items[0]).Text != "plan" || mustItem[llm.ToolCallItem](t, events.items[1]).CallID != "c" {
		t.Fatalf("omitted reasoning: events=%+v err=%v", events, err)
	}
}

func TestResponsesPartialCallsRespectTerminalReason(t *testing.T) {
	t.Parallel()
	const (
		partialDone = `{"type":"response.output_item.done","output_index":0,"item":` + framePartial + `}`
		partialArgs = `{"type":"response.function_call_arguments.done","output_index":0,"arguments":"{"}`
		limit       = `{"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"},"usage":{"output_tokens":7},"output":[` + framePartial + `]}}`
		filtered    = `{"type":"response.incomplete","response":{"incomplete_details":{"reason":"content_filter"},"usage":{"output_tokens":7}}}`
		refused     = `{"type":"response.completed","response":{"output":[` + framePartial + `,{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"declined"}]}],"usage":{"output_tokens":7}}}`
	)
	for _, tc := range []struct {
		frames []string
		reason llm.FinishReason
		items  int
	}{
		{[]string{limit}, llm.FinishReasonMaxTokens, 0},
		{[]string{partialArgs, partialDone, limit}, llm.FinishReasonMaxTokens, 0},
		{[]string{frameDone, filtered}, llm.FinishReasonContentFilter, 0},
		{[]string{refused}, llm.FinishReasonContentFilter, 1},
	} {
		res, events, err := streamResponseFrames(t, llm.ResponsesConfig{}, tc.frames...)
		if err != nil || res.FinishReason != tc.reason || events.finish != tc.reason || len(events.items) != tc.items ||
			res.Usage.OutputTokens == nil || *res.Usage.OutputTokens != 7 || events.usage.OutputTokens == nil || *events.usage.OutputTokens != 7 {
			t.Fatalf("want %s without tools: result=%+v events=%+v err=%v", tc.reason, res, events, err)
		}
		if tc.items != 0 && mustItem[llm.UnknownItem](t, events.items[0]).Text != "declined" {
			t.Fatalf("lost refusal: %+v", events.items)
		}
	}
	for _, frames := range [][]string{{partialDone, frameEndNoOutput}, {partialArgs, frameEnd}} {
		res, events, err := streamResponseFrames(t, llm.ResponsesConfig{}, frames...)
		if !isProtocolCode(err, "invalid_tool_arguments", false) || len(events.items) != 0 || res.Usage.OutputTokens == nil || *res.Usage.OutputTokens != 7 {
			t.Fatalf("malformed completed call: result=%+v events=%+v err=%v", res, events, err)
		}
	}
}
