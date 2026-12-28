package wire_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/wire"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

const (
	expectRejected contextExpectation = iota
	expectOverflow
	expectUncertainOverflow
	expectEncryptedRejection
)

type contextExpectation uint8

func TestResponsesHTTP429(t *testing.T) {
	t.Parallel()
	target := newResponsesTestTarget(llm.ResponsesConfig{}, "https://provider.invalid")
	for _, tc := range []struct {
		body                 string
		retryable, uncertain bool
	}{
		{`{"error":{"message":"slow down"},"output":[{"type":"message"}]}`, true, true},
		{`{"error":{"code":"rate_limit_exceeded"},"output":[{"type":"message"}]}`, true, true},
		{`{"output":[{"type":"message"}]}`, true, true},
		{`[{"error":{"message":"slow down"}},{"response":{"output":[{"type":"message"}]}}]`, true, true},
		{`{"error":{"message":"slow down"}}`, true, false},
		{`{"error":{"message":"slow down"},"output":[]}`, true, false},
		{`[]`, true, false},
		{`slow down`, true, false},
		{`[gateway] slow down`, true, false},
		{"", true, false},
		{`{"error":{"code":"rate_limit_exceeded","message":"credit_balance_exhausted"}}`, true, false},
		{`{"error":{"code":"rate_limit_reached","type":"rate_limit_error"}}`, true, false},
		{`{"error":{"code":"rate_limit_exceeded","type":"upstream_error"}}`, true, false},
		{`{"error":{"code":"rate_limit_exceeded","type":"invalid_request_error"}}`, true, false},
		{`{"error":{"code":"upstream_error","type":"rate_limit_error"}}`, true, false},
		{`{"error":{"code":"upstream_error"}}`, true, false},
		{`{"error":{"type":"throttling_error"}}`, true, false},
		{`{"error":{"type":"too_many_requests_error"}}`, true, false},
		{`{"error":{"code":"server_error"}}`, true, false},
		{`{"error":{"code":"billing_hard_limit_reached"}}`, false, false},
		{`{"error":{"code":"billing_not_active"}}`, false, false},
		{`{"error":{"type":"billing_limit_reached"}}`, false, false},
		{`{"error":{"code":"billing_error"}}`, false, false},
		{`{"error":{"code":"billing_error","type":"rate_limit_error"}}`, false, false},
		{`{"error":{"code":"rate_limit_exceeded","type":"billing_error"}}`, false, false},
		{`{"error":{"code":"usage_limit_reached"}}`, false, false},
		{`{"error":{"code":"budget_reached"}}`, false, false},
		{`{"error":{"code":"spend_limit_exceeded"}}`, true, false},
		{`{"error":{"code":"project_spend_limit_exceeded_warning"}}`, true, false},
		{`{"error":{"code":"insufficient_quota"}}`, false, false},
		{`{"error":{"code":"credit_balance_exhausted"}}`, false, false},
		{`{"error":{"code":"spend_limit_reached"}}`, false, false},
		{`{"error":{"code":"api_key_spend_limit_exceeded"}}`, false, false},
		{`{"error":{"code":"project_spend_limit_exceeded"}}`, false, false},
		{`{"error":{"code":"organization_spend_limit_exceeded"}}`, false, false},
		{`{"error":{"code":"organization_usage_limit_exceeded"}}`, false, false},
		{`{"error":{"code":"usage_not_included"}}`, false, false},
		{`{"error":{"code":"rate_limit_error","type":"CREDIT_BALANCE_EXHAUSTED"}}`, false, false},
	} {
		exec := catalogExecutor(t, catalogReply{status: http.StatusTooManyRequests, body: tc.body})
		_, err := exec.Stream(t.Context(), target, llm.StreamRequest{}, nil)
		pe, ok := errors.AsType[*llm.ProtocolError](err)
		if !ok || pe.StatusCode != http.StatusTooManyRequests || pe.Retryable != tc.retryable || pe.OutcomeUncertain != tc.uncertain ||
			pe.ContinuationExpired || pe.ContinuationUnsupported || pe.EncryptedContentRejected {
			t.Errorf("%s: got %#v, want retryable=%t uncertain=%t", tc.body, err, tc.retryable, tc.uncertain)
		}
	}
}

func TestServiceUnavailableWithExplicitRejection(t *testing.T) {
	t.Parallel()
	target := newResponsesTestTarget(llm.ResponsesConfig{}, "https://provider.invalid")
	for _, body := range []string{
		`{"error":{"code":"billing_error"}}`,
		`{"error":{"code":"server_error","type":"billing_not_active"}}`,
		`{"error":{"type":"billing_hard_limit_reached"}}`,
		`{"error":{"code":"billing_limit_reached"}}`,
	} {
		exec := catalogExecutor(t, catalogReply{status: http.StatusServiceUnavailable, body: body})
		_, err := exec.Stream(t.Context(), target, llm.StreamRequest{}, nil)
		pe, ok := errors.AsType[*llm.ProtocolError](err)
		if !ok || pe.StatusCode != http.StatusServiceUnavailable || pe.Retryable || pe.OutcomeUncertain {
			t.Errorf("expected a terminal 503 refusal for %s, got %v", body, err)
		}
	}
}

func TestResponsesHTTPErrorBodyCompleteness(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		target := newResponsesTestTarget(llm.ResponsesConfig{}, "https://provider.invalid")
		check := func(status int, body io.ReadCloser, code string, uncertain bool) {
			t.Helper()
			client := &http.Client{Transport: catalogTransport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: status, Body: body}, nil
			})}
			exec := wire.NewExecutor(wire.Options{HTTPClient: client})
			_, err := exec.Stream(t.Context(), target, llm.StreamRequest{}, nil)
			pe, ok := errors.AsType[*llm.ProtocolError](err)
			if !ok || pe.StatusCode != status || pe.Code != code || !pe.Retryable || pe.OutcomeUncertain != uncertain {
				t.Errorf("got %#v, want HTTP %d code=%q retryable=true uncertain=%t", err, status, code, uncertain)
			}
		}

		limit := strings.Repeat(" ", 64<<10)
		check(http.StatusTooManyRequests, io.NopCloser(strings.NewReader(limit)), "", false)
		check(http.StatusTooManyRequests, io.NopCloser(strings.NewReader(limit+"x")), "", true)
		check(http.StatusTooManyRequests, io.NopCloser(strings.NewReader(limit+`{"output":[{"type":"message"}]}`)), "", true)

		// Even a valid JSON prefix does not establish that the response ended.
		interrupted := func() io.ReadCloser {
			return io.NopCloser(io.MultiReader(strings.NewReader(`{"error":{"code":"rate_limit"}}`), iotest.ErrReader(io.ErrUnexpectedEOF)))
		}
		check(http.StatusTooManyRequests, interrupted(), "rate_limit", true)
		check(http.StatusInternalServerError, interrupted(), "rate_limit", false)
		check(http.StatusServiceUnavailable, io.NopCloser(strings.NewReader(`{"error":{"code":"upstream_error"}}`)), "upstream_error", false)

		// A non-429 must not wait for another byte once it reaches the limit.
		oversized := strings.NewReader(limit + "x")
		check(http.StatusInternalServerError, io.NopCloser(oversized), "", false)
		if oversized.Len() != 1 {
			t.Errorf("500 left %d bytes unread, want 1", oversized.Len())
		}

		stalled, writer := io.Pipe()
		defer func() { _ = writer.Close() }()
		check(http.StatusTooManyRequests, stalled, "stream_idle_timeout", true)
	})
}

func (want contextExpectation) assertErr(t *testing.T, label string, err error, status int, nonRetryable bool) {
	t.Helper()
	pe, ok := errors.AsType[*llm.ProtocolError](err)
	if !ok {
		t.Fatalf("%s: got %T (%v), want *llm.ProtocolError", label, err, err)
	}
	wantCtx := want == expectOverflow || want == expectUncertainOverflow
	if pe.StatusCode != status ||
		pe.ContextWindowExceeded != wantCtx ||
		pe.OutcomeUncertain != (want == expectUncertainOverflow) ||
		pe.EncryptedContentRejected != (want == expectEncryptedRejection) ||
		pe.ContinuationExpired || pe.ContinuationUnsupported ||
		(nonRetryable && pe.Retryable) {
		t.Fatalf("%s: got %#v, want status=%d exp=%d nonRetryable=%t", label, pe, status, want, nonRetryable)
	}
}

func sendHTTPErr(t *testing.T, cfg llm.ProtocolConfig, status int, body io.ReadCloser) error {
	t.Helper()
	client := &http.Client{Transport: catalogTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Body: body}, nil
	})}
	req := llm.StreamRequest{}
	if cfg.Protocol() == llm.ProtocolDeepSeekResponses {
		req.ReasoningEffort = llm.ReasoningEffortHigh
	}
	exec := wire.NewExecutor(wire.Options{HTTPClient: client})
	_, err := exec.Stream(t.Context(), newResponsesTestTarget(cfg, "https://provider.invalid"), req, nil)
	return err
}

func TestContextWindowInvariants(t *testing.T) {
	t.Parallel()
	const (
		badReq     = http.StatusBadRequest
		basePrompt = "prompt is too long"
		baseShort  = "Context window exceeded."
		baseComb   = "input length and max_tokens exceed context limit"
		reproRange = `"code":"invalid_parameter","param":"max_output_tokens","message":"max_output_tokens must be between 1 and the model context window."`
		reproUnsup = `"code":"unsupported_parameter","message":"Custom context length is not supported with this model."`
		bigNum     = "99999999999999999999999999"
		lim        = uint64(262144)
		capLim     = uint64(8192)
		inTok      = uint64(8000)
		outTok     = uint64(1000)
	)
	longSlash := "vendor/" + strings.Repeat("a", 70) + "/"
	errObj := func(fields string) string { return `{"error":{` + fields + `}}` }
	fmtU := func(v uint64) string { return strconv.FormatUint(v, 10) }
	check := func(name string, status int, body io.ReadCloser, want contextExpectation) {
		t.Helper()
		want.assertErr(t, name, sendHTTPErr(t, llm.ResponsesConfig{}, status, body), status, false)
	}
	check400 := func(name, body string, want contextExpectation) {
		t.Helper()
		check(name, badReq, io.NopCloser(strings.NewReader(body)), want)
	}

	// Dedicated codes: equivalence transforms, corruptions, status guard, and source precedence.
	codeMsg := errObj(`"code":"context_length_exceeded","message":"` + basePrompt + `"`)
	for _, code := range []string{"context_length_exceeded", "context_window_exceeded", "input_token_limit_exceeded", "prompt_too_long"} {
		for _, raw := range []string{code, "  " + strings.ToUpper(code) + "  ", longSlash + code} {
			check400("code_ok/"+raw, errObj(`"code":"`+raw+`","param":"max_output_tokens","message":"x"`), expectOverflow)
		}
		for _, raw := range []string{"not_" + code, code + "_hint", code + "/extra", strings.Replace(code, "_", " ", 1), strings.Replace(code, "_", `\n`, 1)} {
			check400("code_bad/"+raw, errObj(`"code":"`+raw+`","message":"x"`), expectRejected)
		}
	}
	for _, st := range []int{http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity} {
		check("status_ok/"+strconv.Itoa(st), st, io.NopCloser(strings.NewReader(codeMsg)), expectOverflow)
	}
	for _, st := range []int{http.StatusTooManyRequests, http.StatusInternalServerError} {
		check("status_bad/"+strconv.Itoa(st), st, io.NopCloser(strings.NewReader(codeMsg)), expectRejected)
	}
	for _, fields := range []string{
		`"code":422,"status":"vendor/INPUT_TOKEN_LIMIT_EXCEEDED","type":"invalid_request_error"`,
		`"type":"prompt_too_long"`,
	} {
		check400("src_ok/"+fields, errObj(fields), expectOverflow)
	}
	for _, fields := range []string{
		`"code":"invalid_request_error","type":"context_length_exceeded"`,
		`"code":400,"status":"INVALID_ARGUMENT","type":"prompt_too_long"`,
		`"code":"invalid_request_error","message":"See context_length_exceeded."`,
	} {
		check400("src_bad/"+fields, errObj(fields), expectRejected)
	}

	// Domain-generated numeric relations, requested-total conservation, and uniform anchor corruptions.
	encoders := []func(actual, limit string) string{
		func(a, l string) string {
			return "The input token count (" + a + ") exceeds the maximum input token limit (" + l + ")."
		},
		func(a, l string) string {
			return "The input token count (" + a + ") exceeds the maximum number of tokens allowed (" + l + ")."
		},
		func(a, l string) string { return basePrompt + ": " + a + " tokens > " + l + " maximum" },
		func(a, l string) string {
			return "This model's maximum context length is " + l + " tokens. However, your messages resulted in " + a + " tokens. Please reduce the length of the messages."
		},
	}
	validMsgs := make([]string, 0, len(encoders)+2)
	validMsgs = append(validMsgs, basePrompt)
	for ei, enc := range encoders {
		okMsg := enc(fmtU(lim+1), fmtU(lim))
		validMsgs = append(validMsgs, okMsg)
		check400("ord_ok/"+strconv.Itoa(ei), errObj(`"message":"`+okMsg+`"`), expectOverflow)
		for _, p := range [][2]string{{fmtU(lim), fmtU(lim)}, {fmtU(lim - 1), fmtU(lim)}, {fmtU(lim + 1), "0"}, {bigNum, fmtU(lim)}} {
			check400("ord_bad/"+strconv.Itoa(ei)+"/"+p[0], errObj(`"message":"`+enc(p[0], p[1])+`"`), expectRejected)
		}
	}
	for _, phrase := range []string{"the maximum input token limit", "the maximum number of tokens allowed"} {
		check400("gem_plain/"+phrase, errObj(`"message":"The input token count exceeds `+phrase+`."`), expectOverflow)
		check400("gem_half/"+phrase, errObj(`"message":"The input token count (300000) exceeds `+phrase+`."`), expectRejected)
	}
	reqMsg := func(l, tot, in, out, sep, prep, sfx string) string {
		return "This model's maximum context length is " + l + " tokens." + sep +
			"However, you requested " + tot + " tokens (" + in + " in the messages, " + out + " " + prep + " the completion). " +
			"Please reduce the length of the messages" + sfx + "."
	}
	validMsgs = append(validMsgs, reqMsg(fmtU(capLim), fmtU(inTok+outTok), fmtU(inTok), fmtU(outTok), " ", "in", ""))
	for _, f := range [][3]string{{" ", "in", ""}, {`\n`, "for", " or completion"}} {
		check400("sum_ok/"+f[1], errObj(`"message":"`+reqMsg(fmtU(capLim), fmtU(inTok+outTok), fmtU(inTok), fmtU(outTok), f[0], f[1], f[2])+`"`), expectOverflow)
		for _, v := range [][4]string{
			{fmtU(capLim), fmtU(capLim), fmtU(capLim - outTok), fmtU(outTok)},
			{fmtU(capLim), fmtU(inTok + outTok + 1), fmtU(inTok), fmtU(outTok)},
			{fmtU(capLim), fmtU(capLim + 1), "0", fmtU(capLim + 1)},
			{fmtU(capLim), bigNum, bigNum[:len(bigNum)-1] + "8", "1"},
		} {
			check400("sum_bad/"+f[1]+"/"+v[1], errObj(`"message":"`+reqMsg(v[0], v[1], v[2], v[3], f[0], f[1], f[2])+`"`), expectRejected)
		}
	}
	for _, msg := range validMsgs {
		for _, pfx := range []string{"Not, ", "This does not mean ", "my_"} {
			check400("anchor_pfx/"+pfx+msg, errObj(`"message":"`+pfx+msg+`"`), expectRejected)
		}
		for _, sfx := range []string{" extra", "_extra", ". Just kidding."} {
			check400("anchor_sfx/"+msg+sfx, errObj(`"message":"`+msg+sfx+`"`), expectRejected)
		}
	}

	// Field scope eligibility (param overrides details), framing transforms, and container guards.
	allowDetails := []string{
		`"details":[{"fieldViolations":[{"field":"input[0].content"},{"field":"messages.1"}]}]`,
		`"details":[{"fieldViolations":[{"field":"generation_config.max_output_tokens"}]}]`,
	}
	denyDetails := []string{
		`"details":[{"fieldViolations":[{"field":"input"},{"field":"model"}]}]`,
		`"details":[{"fieldViolations":[{"field":"temperature"}]}]`,
	}
	for _, msg := range []string{basePrompt, baseComb} {
		for _, p := range []string{"", "input", "max_output_tokens"} {
			param := ""
			if p != "" {
				param = `"param":"` + p + `",`
			}
			check400("scope_ok/p="+p+"/"+msg, errObj(`"code":"invalid_request_error",`+param+`"message":"`+msg+`"`), expectOverflow)
		}
		for _, p := range []string{"model", "input_schema", "tools[0].max_tokens", "thinking.budget_tokens"} {
			check400("scope_bad/p="+p+"/"+msg, errObj(`"code":"invalid_request_error","param":"`+p+`","message":"`+msg+`"`), expectRejected)
		}
		for _, d := range allowDetails {
			check400("scope_ok/d/"+msg, errObj(`"code":"invalid_request_error",`+d+`,"message":"`+msg+`"`), expectOverflow)
		}
		for _, d := range denyDetails {
			check400("scope_bad/d/"+msg, errObj(`"code":"invalid_request_error",`+d+`,"message":"`+msg+`"`), expectRejected)
		}
	}
	check400("scope_prec/allow_overrides", errObj(`"code":"invalid_request_error","param":"max_output_tokens",`+denyDetails[0]+`,"message":"`+basePrompt+`"`), expectOverflow)
	check400("scope_prec/deny_overrides", errObj(`"code":"invalid_request_error","param":"model",`+allowDetails[0]+`,"message":"`+basePrompt+`"`), expectRejected)
	for _, body := range []string{
		errObj(`"message":"Error: Context length exceeded."`),
		errObj(`"message":"` + basePrompt + `!"`),
		errObj(`"message":"input and output tokens exceed the context window"`),
		errObj(`"message":"input length and max_output_tokens exceed context limit"`),
		basePrompt + ": 210000 tokens > 200000 maximum",
	} {
		check400("pos/"+body, body, expectOverflow)
	}
	for _, body := range []string{
		errObj(`"message":"This model's maximum context length is 123456 tokens. Please reduce input."`),
		errObj(`"message":"too many tokens; please reduce the length of the messages"`),
		errObj(`"message":"See documentation: ` + baseShort + `"`),
		errObj(`"message":"Context window exceeded: false"`),
		`model context window is 128000`,
		`{invalid "` + basePrompt + `"`,
		`[{"error":{"message":"` + basePrompt + `"}},{"error":"string"}]`,
		`{"detail":"` + basePrompt + `"}`,
		`{"error":{"message":"bad request"},"output":[{"type":"message","role":"assistant"}]}`,
	} {
		check400("neg/"+body, body, expectRejected)
	}

	// Body completeness across {400,413,422}, codeless output prohibition, and HTTP/SSE parity.
	rawOv := errObj(`"code":"context_length_exceeded"`)
	atLim := rawOv + strings.Repeat(" ", (64<<10)-len(rawOv))
	cut := func(s string) io.ReadCloser {
		return io.NopCloser(io.MultiReader(strings.NewReader(s), iotest.ErrReader(io.ErrUnexpectedEOF)))
	}
	for _, st := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity} {
		p := strconv.Itoa(st)
		check("cap/"+p+"/exact", st, io.NopCloser(strings.NewReader(atLim)), expectOverflow)
		check("cap/"+p+"/over", st, io.NopCloser(strings.NewReader(atLim+" ")), expectUncertainOverflow)
		check("cap/"+p+"/hidden", st, io.NopCloser(strings.NewReader(atLim+`{"output":[{"type":"message"}]}`)), expectUncertainOverflow)
		check("cap/"+p+"/eof", st, cut(rawOv), expectUncertainOverflow)
	}
	nonOv := errObj(`"code":"invalid_request_error","message":"bad"`)
	check("cap/plain_eof", badReq, cut(basePrompt), expectUncertainOverflow)
	check("cap/trunc_json", badReq, cut(`{"error":{"code":"context_length_exceeded"`), expectRejected)
	check("cap/encrypted_eof", badReq, cut(errObj(`"code":"invalid_encrypted_content"`)), expectEncryptedRejection)
	check("cap/non_ov_over", badReq, io.NopCloser(strings.NewReader(nonOv+strings.Repeat(" ", (64<<10)-len(nonOv)+1))), expectRejected)

	for _, cfg := range []llm.ProtocolConfig{llm.ResponsesConfig{}, llm.DeepSeekResponsesConfig{}} {
		for _, body := range []string{
			`{"error":{"message":"` + basePrompt + `"},"output":[{"type":"message","role":"assistant"}]}`,
			`[{"error":{"message":"` + baseShort + `"}},{"delta":"hi"}]`,
		} {
			expectUncertainOverflow.assertErr(t, "output/"+string(cfg.Protocol()), sendHTTPErr(t, cfg, badReq, io.NopCloser(strings.NewReader(body))), badReq, false)
		}
	}

	streamSSE := func(cfg llm.ProtocolConfig, data string) error {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			evType := "error"
			if cfg.Protocol() == llm.ProtocolChatCompletions {
				evType = ""
			}
			writeSSE(w, evType, data)
		}))
		defer srv.Close()
		exec := wire.NewExecutor(wire.Options{HTTPClient: srv.Client(), AllowInsecureCustomBaseURL: true})
		_, err := exec.Stream(t.Context(), newResponsesTestTarget(cfg, srv.URL), llm.StreamRequest{}, nil)
		return err
	}
	checkParity := func(name string, cfg llm.ProtocolConfig, eb string, want contextExpectation) {
		httpBody := `{"error":` + eb + `}`
		sseData := httpBody
		switch cfg.Protocol() {
		case llm.ProtocolResponses, llm.ProtocolDeepSeekResponses:
			sseData = `{"type":"error",` + eb[1:]
		case llm.ProtocolMessages:
			sseData = `{"type":"error","error":` + eb + `}`
		case llm.ProtocolGeminiInteractions:
			sseData = `{"event_type":"error","error":` + eb + `}`
		case llm.ProtocolChatCompletions, llm.ProtocolACP:
		}
		want.assertErr(t, "parity/http/"+name, sendHTTPErr(t, cfg, badReq, io.NopCloser(strings.NewReader(httpBody))), badReq, false)
		want.assertErr(t, "parity/sse/"+name, streamSSE(cfg, sseData), 0, true)
	}
	for _, cfg := range []llm.ProtocolConfig{llm.ResponsesConfig{}, llm.ChatCompletionsConfig{}, llm.MessagesConfig{}, llm.GeminiInteractionsConfig{}} {
		for _, fields := range []string{reproRange, reproUnsup, `"param":"temperature","message":"` + basePrompt + `"`} {
			checkParity(string(cfg.Protocol())+"/bad/"+fields, cfg, `{`+fields+`}`, expectRejected)
		}
		for _, fields := range []string{`"code":"context_length_exceeded"`, `"message":"` + baseShort + `"`, `"param":"max_output_tokens","message":"` + baseComb + `"`, `"message":"` + encoders[1](fmtU(lim+1), fmtU(lim)) + `"`} {
			checkParity(string(cfg.Protocol())+"/ok/"+fields, cfg, `{`+fields+`}`, expectOverflow)
		}
	}
	checkParity("gem_code", llm.GeminiInteractionsConfig{}, `{"code":400,"status":"`+longSlash+`context_length_exceeded"}`, expectOverflow)
	for _, choices := range []string{`[{"delta":{"content":"partial"}}]`, `[{}]`} {
		expectUncertainOverflow.assertErr(t, "chat_choices/"+choices, streamSSE(llm.ChatCompletionsConfig{}, `{"choices":`+choices+`,"error":{"code":"context_length_exceeded"}}`), 0, true)
	}
}
