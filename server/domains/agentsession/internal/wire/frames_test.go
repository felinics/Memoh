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

func TestDeepSeekReissuedIDs(t *testing.T) {
	t.Parallel()
	const (
		rDone   = `{"type":"reasoning","id":"r1","content":[{"type":"reasoning_text","text":"plan"}],"status":"in_progress"}`
		rPrime  = `{"type":"reasoning","id":"r2","content":[{"text":"plan","type":"reasoning_text"}]}`
		rDiff   = `{"type":"reasoning","id":"r2","content":[{"type":"reasoning_text","text":"other"}]}`
		rBlank  = `{"type":"reasoning","id":"   ","content":[{"type":"reasoning_text","text":"plan"}]}`
		rNoID   = `{"type":"reasoning","content":[{"type":"reasoning_text","text":"plan"}]}`
		mDone   = `{"type":"message","id":"m1","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"ok"}]}`
		mDiffP  = `{"type":"message","id":"m1","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"ok"}]}`
		mUser   = `{"type":"message","id":"m1","role":"user","phase":"final_answer","content":[{"type":"output_text","text":"ok"}]}`
		mSwap   = `{"type":"message","id":"r1","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"ok"}]}`
		fDone   = `{"type":"function_call","id":"f1","call_id":"c1","name":"ls","arguments":"{\"a\":1,\"b\":2}"}`
		fPrime  = `{"type":"function_call","id":"f2","call_id":"c1","name":"ls","arguments":"{\"a\":1,\"b\":2}"}`
		fEscEq  = `{"type":"function_call","id":"f2","call_id":"c1","name":"ls","arguments":"{\u0022a\u0022:1,\u0022b\u0022:2}"}`
		fNS     = `{"type":"function_call","id":"f2","call_id":"c1","name":"ls","namespace":"ns","arguments":"{\"a\":1,\"b\":2}"}`
		fKeyOrd = `{"type":"function_call","id":"f2","call_id":"c1","name":"ls","arguments":"{\"b\":2,\"a\":1}"}`
		fDiffC  = `{"type":"function_call","id":"f2","call_id":"c2","name":"ls","arguments":"{\"a\":1,\"b\":2}"}`
		fDiffN  = `{"type":"function_call","id":"f2","call_id":"c1","name":"cat","arguments":"{\"a\":1,\"b\":2}"}`
		fArgs   = `{"type":"response.function_call_arguments.done","item_id":"f1","call_id":"c1","name":"ls","arguments":"{\"a\":1,\"b\":2}"}`
		fBadA   = `{"type":"response.function_call_arguments.done","item_id":"f1","call_id":"c1","name":"ls","arguments":"{\"a\":2,\"b\":2}"}`
	)
	doneFrame := func(idx int, item string) string {
		return `{"type":"response.output_item.done","output_index":` + string(rune('0'+idx)) + `,"item":` + item + `}`
	}
	doneNoIdx := func(item string) string {
		return `{"type":"response.output_item.done","item":` + item + `}`
	}
	completed := func(items ...string) string {
		return `{"type":"response.completed","response":{"status":"completed","output":[` + strings.Join(items, ",") + `]}}`
	}

	// Accepted: [r,m] -> [r',m] preserves original done reasoning ID and ignores unmodeled status.
	_, evs, err := streamResponseFrames(t, llm.DeepSeekResponsesConfig{}, doneFrame(0, rDone), doneFrame(1, mDone), completed(rPrime, mDone))
	if err != nil || len(evs.items) != 2 || mustItem[llm.ReasoningItem](t, evs.items[0]).ID != "r1" || mustItem[llm.MessageItem](t, evs.items[1]).ID != "m1" {
		t.Fatalf("[r,m]->[r',m]: events=%+v err=%v", evs, err)
	}

	// Accepted: [r,f] -> [r',f'] keeps original done IDs without double tool registration and passes validateArguments.
	res, evs, err := streamResponseFrames(t, llm.DeepSeekResponsesConfig{}, doneFrame(0, rDone), doneFrame(1, fDone), fArgs, completed(rPrime, fPrime))
	if err != nil || res.FinishReason != llm.FinishReasonToolCalls || len(evs.items) != 2 ||
		mustItem[llm.ReasoningItem](t, evs.items[0]).ID != "r1" || mustItem[llm.ToolCallItem](t, evs.items[1]).ID != "f1" {
		t.Fatalf("[r,f]->[r',f']: result=%+v events=%+v err=%v", res, evs, err)
	}

	// Accepted: equivalent outer JSON escaping in arguments string decodes to the exact same Go string.
	res, evs, err = streamResponseFrames(t, llm.DeepSeekResponsesConfig{}, doneFrame(0, rDone), doneFrame(1, fDone), fArgs, completed(rPrime, fEscEq))
	if err != nil || res.FinishReason != llm.FinishReasonToolCalls || len(evs.items) != 2 ||
		mustItem[llm.ReasoningItem](t, evs.items[0]).ID != "r1" || mustItem[llm.ToolCallItem](t, evs.items[1]).ID != "f1" {
		t.Fatalf("equivalent escaped arguments: result=%+v events=%+v err=%v", res, evs, err)
	}

	// Accepted: absent summary equals [] and absent content equals null; absent encrypted_content/namespace equals null.
	const (
		rSumArr      = `{"type":"reasoning","id":"r2","summary":[],"content":[{"type":"reasoning_text","text":"plan"}]}`
		rContNull    = `{"type":"reasoning","id":"r2","content":null}`
		rNoCont      = `{"type":"reasoning","id":"r1"}`
		rSumNull     = `{"type":"reasoning","id":"r2","summary":null,"content":[{"type":"reasoning_text","text":"plan"}]}`
		rContArr     = `{"type":"reasoning","id":"r2","content":[]}`
		rEncEmpty    = `{"type":"reasoning","id":"r2","encrypted_content":"","content":[{"type":"reasoning_text","text":"plan"}]}`
		rEncNull     = `{"type":"reasoning","id":"r2","encrypted_content":null,"content":[{"type":"reasoning_text","text":"plan"}]}`
		fNSEmpty     = `{"type":"function_call","id":"f2","call_id":"c1","name":"ls","namespace":"","arguments":"{\"a\":1,\"b\":2}"}`
		fNSNull      = `{"type":"function_call","id":"f2","call_id":"c1","name":"ls","namespace":null,"arguments":"{\"a\":1,\"b\":2}"}`
		rBadSum      = `{"type":"reasoning","id":"r1","summary":123,"content":[{"type":"reasoning_text","text":"plan"}]}`
		rBadSumPrime = `{"type":"reasoning","id":"r2","summary":123,"content":[{"type":"reasoning_text","text":"plan"}]}`
		mBadContent  = `{"type":"message","id":"m1","role":"assistant","content":[{"type":"unknown"}]}`
		mBadPrime    = `{"type":"message","id":"m2","role":"assistant","content":[{"type":"unknown"}]}`
	)
	for name, frames := range map[string][]string{
		"summary absent equals empty array": {doneFrame(0, rDone), completed(rSumArr)},
		"content absent equals null":        {doneFrame(0, rNoCont), completed(rContNull)},
		"encrypted absent equals null":      {doneFrame(0, rDone), completed(rEncNull)},
		"namespace absent equals null":      {doneFrame(0, fDone), completed(fNSNull)},
	} {
		if _, eqEvs, eqErr := streamResponseFrames(t, llm.DeepSeekResponsesConfig{}, frames...); eqErr != nil || len(eqEvs.items) != 1 {
			t.Fatalf("%s: events=%+v err=%v", name, eqEvs, eqErr)
		}
	}

	// Same IDs take the normal positional path.
	_, evs, err = streamResponseFrames(t, llm.DeepSeekResponsesConfig{}, doneFrame(0, rDone), doneFrame(1, mDone), completed(rDone, mDone))
	if err != nil || len(evs.items) != 2 || mustItem[llm.ReasoningItem](t, evs.items[0]).ID != "r1" {
		t.Fatalf("same IDs: events=%+v err=%v", evs, err)
	}

	// Conflicting streaming arguments.done is still rejected by validateArguments.
	if _, _, err = streamResponseFrames(t, llm.DeepSeekResponsesConfig{}, doneFrame(0, rDone), doneFrame(1, fDone), fBadA, completed(rPrime, fPrime)); !isProtocolCode(err, "protocol_violation", false) {
		t.Fatalf("expected arguments conflict error, got %v", err)
	}

	// Terminal omitting reasoning still uses the existing omission reconciliation.
	_, evs, err = streamResponseFrames(t, llm.DeepSeekResponsesConfig{}, doneFrame(0, rDone), doneFrame(1, mDone), completed(mDone))
	if err != nil || len(evs.items) != 2 || mustItem[llm.ReasoningItem](t, evs.items[0]).ID != "r1" {
		t.Fatalf("omitted reasoning: events=%+v err=%v", evs, err)
	}

	// Incomplete terminal does not enter reissued-ID reconciliation.
	_, evs, err = streamResponseFrames(t, llm.DeepSeekResponsesConfig{}, doneFrame(0, rDone), `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[`+rPrime+`]}}`)
	if err != nil || len(evs.items) != 1 || mustItem[llm.ReasoningItem](t, evs.items[0]).ID != "r2" {
		t.Fatalf("incomplete should keep partial terminal output: events=%+v err=%v", evs, err)
	}

	// Rejected cases: changed content/phase/call_id/name/key-order, absent-vs-empty/null distinctions, invalid message content, missing/blank/dup/swapped IDs, sparse/unindexed/length mismatch, OpenAI.
	for name, tc := range map[string]struct {
		cfg    llm.ProtocolConfig
		frames []string
	}{
		"changed reasoning text":         {llm.DeepSeekResponsesConfig{}, []string{doneFrame(0, rDone), doneFrame(1, mDone), completed(rDiff, mDone)}},
		"summary absent vs null":         {llm.DeepSeekResponsesConfig{}, []string{doneFrame(0, rDone), completed(rSumNull)}},
		"content absent vs empty array":  {llm.DeepSeekResponsesConfig{}, []string{doneFrame(0, rNoCont), completed(rContArr)}},
		"encrypted absent vs empty":      {llm.DeepSeekResponsesConfig{}, []string{doneFrame(0, rDone), completed(rEncEmpty)}},
		"namespace absent vs empty":      {llm.DeepSeekResponsesConfig{}, []string{doneFrame(0, fDone), completed(fNSEmpty)}},
		"invalid reasoning summary type": {llm.DeepSeekResponsesConfig{}, []string{doneFrame(0, rBadSum), completed(rBadSumPrime)}},
		"downgraded unknown message":     {llm.DeepSeekResponsesConfig{}, []string{doneFrame(0, mBadContent), completed(mBadPrime)}},
		"changed message phase":          {llm.DeepSeekResponsesConfig{}, []string{doneFrame(0, rDone), doneFrame(1, mDone), completed(rPrime, mDiffP)}},
		"non-assistant message role":     {llm.DeepSeekResponsesConfig{}, []string{doneFrame(0, rDone), doneFrame(1, mUser), completed(rPrime, mUser)}},
		"non-empty tool namespace":       {llm.DeepSeekResponsesConfig{}, []string{doneFrame(0, rDone), doneFrame(1, fDone), completed(rPrime, fNS)}},
		"changed tool call_id":           {llm.DeepSeekResponsesConfig{}, []string{doneFrame(0, rDone), doneFrame(1, fDone), completed(rPrime, fDiffC)}},
		"changed tool name":              {llm.DeepSeekResponsesConfig{}, []string{doneFrame(0, rDone), doneFrame(1, fDone), completed(rPrime, fDiffN)}},
		"reordered argument json keys":   {llm.DeepSeekResponsesConfig{}, []string{doneFrame(0, rDone), doneFrame(1, fDone), completed(rPrime, fKeyOrd)}},
		"missing id":                     {llm.DeepSeekResponsesConfig{}, []string{doneFrame(0, rNoID), doneFrame(1, fDone), completed(rPrime, fPrime)}},
		"blank id":                       {llm.DeepSeekResponsesConfig{}, []string{doneFrame(0, rBlank), doneFrame(1, mDone), completed(rPrime, mDone)}},
		"duplicate or swapped id":        {llm.DeepSeekResponsesConfig{}, []string{doneFrame(0, rDone), doneFrame(1, mDone), completed(rPrime, mSwap)}},
		"sparse done indices":            {llm.DeepSeekResponsesConfig{}, []string{doneFrame(0, rDone), doneFrame(2, mDone), completed(rPrime, mDone)}},
		"unindexed done list":            {llm.DeepSeekResponsesConfig{}, []string{doneNoIdx(rDone), doneNoIdx(mDone), completed(rPrime, mDone)}},
		"length mismatch":                {llm.DeepSeekResponsesConfig{}, []string{doneFrame(0, rDone), completed(rPrime, mDone)}},
		"openai responses rejected":      {llm.ResponsesConfig{}, []string{doneFrame(0, rDone), doneFrame(1, mDone), completed(rPrime, mDone)}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, rejectErr := streamResponseFrames(t, tc.cfg, tc.frames...); rejectErr == nil {
				t.Fatalf("%s: expected rejection", name)
			}
		})
	}
}
