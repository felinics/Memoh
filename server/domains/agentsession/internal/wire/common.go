// Package wire implements HTTP model discovery and streaming inference for
// the configured provider protocol.
package wire

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptrace"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/tmaxmax/go-sse"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
	"github.com/felinics/memoh/v2/server/kernel/textkit"
)

const (
	defaultRequestTimeout        = 60 * time.Second
	defaultResponseHeaderTimeout = 60 * time.Second
	defaultStreamIdleTimeout     = 120 * time.Second
	wireMaxIdleConns             = 1024
	wireMaxIdleConnsPerHost      = 512
	maxSSEEventSize              = 8 << 20
	maxErrorBodyBytes            = 64 << 10
	maxErrorMessageLen           = 512
	maxErrorCodeLen              = 64
	sseDoneToken                 = "[DONE]"
	wireEventError               = "error"
	wireTypeText                 = "text"
	wireTypeOutputText           = "output_text"
	wireTypeThinking             = "thinking"
	wireTypeThought              = "thought"
	wireTypeToolUse              = "tool_use"
	wireTypeFunction             = "function"
	wireTypeFunctionCall         = "function_call"
	wireRoleSystem               = "system"
	wireRoleUser                 = "user"
	wireRoleAssistant            = "assistant"
	wireRoleDeveloper            = "developer"
	wireKeyType                  = "type"
	wireKeyName                  = "name"
	wireKeyCallID                = "call_id"
	wireKeyContent               = "content"
	wireKeyImage                 = "image"
	wireKeyImageURL              = "image_url"
	wireKeySource                = "source"
	wireKeyData                  = "data"
	wireKeyURL                   = "url"
	wireKeyAnnotations           = "annotations"
	wireTypeDocument             = "document"
	wireTypeFile                 = "file"
	wireTypeUserInput            = "user_input"
	wireTypeModelOutput          = "model_output"
	wireTypeReasoning            = "reasoning"
	wireStatusIncomplete         = "incomplete"
	wireEventResponseCompleted   = "response.completed"
	wireEventResponseIncomplete  = "response.incomplete"
	wireEventOutputItemDone      = "response.output_item.done"
	codeStreamTruncated          = "stream_truncated"
	codeStreamIdleTimeout        = "stream_idle_timeout"
	codeInvalidToolArguments     = "invalid_tool_arguments"
	codeInvalidToolCall          = "invalid_tool_call"
	codeDuplicateToolCallID      = "duplicate_tool_call_id"
	codeProtocolViolation        = "protocol_violation"
	codeUnsupportedParameter     = "unsupported_parameter"
	codeInvalidEncryptedContent  = "invalid_encrypted_content"
	maxRetryAfterHeaderDuration  = 24 * time.Hour
)

var (
	errStreamDone = errors.New("wire: stream terminated cleanly")

	contextPromptTooLongRe = regexp.MustCompile(
		`^(?:(?:the|your) )?prompt is too long(?:[.!]?$|: ([0-9]+) tokens > ([0-9]+) maximum[.!]?$)`,
	)
	contextGeminiLimitRe = regexp.MustCompile(
		`^(?:the )?input token count(?: \(([0-9]+)\))? exceeds (?:the maximum input token limit|the maximum number of tokens allowed)(?: \(([0-9]+)\))?[.!]?$`,
	)
	contextLimitRequestedRe = regexp.MustCompile(
		`^(?:(?:this|the) model's |the )?maximum context length is ([0-9]+) tokens[.,;: ]+(?:however[, ]+)?you requested ([0-9]+) tokens \(([0-9]+) in the messages, ([0-9]+) (?:in|for) the completion\)[.,;: ]+(?:please )?reduce the length of the messages(?: or completion)?[.!]?$`,
	)
	contextLimitMessagesRe = regexp.MustCompile(
		`^(?:(?:this|the) model's |the )?maximum context length is ([0-9]+) tokens[.,;: ]+(?:however[, ]+)?your messages resulted in ([0-9]+) tokens[.,;: ]+(?:please )?reduce the length of the messages[.!]?$`,
	)
)

// Options configures outbound HTTP timeouts, SSRF enforcement, telemetry, and optional test clients.
type Options struct {
	RequestTimeout             time.Duration
	ResponseHeaderTimeout      time.Duration
	StreamIdleTimeout          time.Duration
	AllowInsecureCustomBaseURL bool
	// EnableResponsesWebSocket overrides automatic WebSocket v2 selection for OpenAI Responses.
	// When nil, WebSocket v2 is enabled for official OpenAI endpoints without a test HTTPClient override.
	EnableResponsesWebSocket *bool
	MeterProvider            metric.MeterProvider
	TracerProvider           trace.TracerProvider
	HTTPClient               *http.Client
}

// Executor selects the catalog and streaming adapters by protocol.
type Executor struct {
	allowInsecure            bool
	enableResponsesWebSocket *bool
	requestTimeout           time.Duration
	headerTimeout            time.Duration
	streamIdleTimeout        time.Duration
	overrideClient           *http.Client
	officialClient           *http.Client
	customClient             *http.Client
	wsSessions               *responsesWSSessionPool
}

type errorEnvelope struct {
	Error *errorBody `json:"error"`
}

type errorBody struct {
	Type    string        `json:"type"`
	Code    any           `json:"code"`
	Status  string        `json:"status"`
	Param   string        `json:"param"`
	Message string        `json:"message"`
	Details []errorDetail `json:"details"`
}

type errorDetail struct {
	FieldViolations []struct {
		Field string `json:"field"`
	} `json:"fieldViolations"`
}

type upstreamErrorMeta struct {
	code                     string
	errType                  string
	param                    string
	message                  string
	contextTextExcluded      bool
	encryptedContentRejected bool
}

type errorClassificationCtx struct {
	hasContinuation bool
	responseStarted bool
	bodyIncomplete  bool
}

type streamProgress func()

type postBody struct {
	io.Reader
	close func() error
}

type idleTimeoutReader struct {
	body     io.ReadCloser
	timeout  time.Duration
	timedOut atomic.Bool
	mu       sync.Mutex
	closed   bool
	armed    bool
	deadline time.Time
	timer    *time.Timer

	// Only SSE carries unused read time across chunks until a substantive event.
	eventBudget time.Duration
}

// NewExecutor constructs an SSRF-hardened, OTel-instrumented Executor.
func NewExecutor(opts Options) *Executor {
	reqTimeout := opts.RequestTimeout
	if reqTimeout <= 0 {
		reqTimeout = defaultRequestTimeout
	}
	hdrTimeout := opts.ResponseHeaderTimeout
	if hdrTimeout <= 0 {
		hdrTimeout = defaultResponseHeaderTimeout
	}
	idleTimeout := opts.StreamIdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = defaultStreamIdleTimeout
	}
	exec := &Executor{
		allowInsecure:            opts.AllowInsecureCustomBaseURL,
		enableResponsesWebSocket: opts.EnableResponsesWebSocket,
		requestTimeout:           reqTimeout,
		headerTimeout:            hdrTimeout,
		streamIdleTimeout:        idleTimeout,
		overrideClient:           opts.HTTPClient,
		wsSessions:               newResponsesWSSessionPool(),
	}
	if opts.HTTPClient != nil {
		return exec
	}

	otelOpts := buildOTelHTTPOpts(opts.MeterProvider, opts.TracerProvider)

	officialCfg := httpclient.DefaultTrustedConfig()
	officialCfg.Timeout = 0
	officialCfg.ResponseHeaderTimeout = hdrTimeout
	officialCfg.MaxIdleConns = wireMaxIdleConns
	officialCfg.MaxIdleConnsPerHost = wireMaxIdleConnsPerHost
	officialCfg.DisableRedirects = true

	customCfg := httpclient.DefaultUntrustedConfig()
	customCfg.Timeout = 0
	customCfg.ResponseHeaderTimeout = hdrTimeout
	customCfg.MaxIdleConns = wireMaxIdleConns
	customCfg.MaxIdleConnsPerHost = wireMaxIdleConnsPerHost
	customCfg.DisableRedirects = true

	exec.officialClient = httpclient.NewExternal(officialCfg, otelOpts...)
	exec.customClient = httpclient.NewUntrusted(customCfg, otelOpts...)
	return exec
}

// Stream dispatches req to the target's configured protocol and streams canonical events to onEvent.
func (e *Executor) Stream(
	ctx context.Context,
	target domain.ResolvedTarget,
	req llm.StreamRequest,
	onEvent func(llm.StreamEvent) error,
) (llm.StreamResult, error) {
	if err := checkStreamCapabilities(target.Capabilities, req); err != nil {
		return llm.StreamResult{}, err
	}
	normReq, err := validateAndNormalizeStreamRequest(target.Endpoint.Protocol, req)
	if err != nil {
		return llm.StreamResult{}, err
	}
	if err = checkProtocolReasoningOptions(target.Endpoint.Protocol, normReq); err != nil {
		return llm.StreamResult{}, err
	}
	if err = e.checkTargetURL(target); err != nil {
		return llm.StreamResult{}, err
	}
	var stream func(context.Context, domain.ResolvedTarget, llm.StreamRequest, func(llm.StreamEvent) error) (llm.StreamResult, error)
	switch target.Endpoint.Protocol {
	case llm.ProtocolResponses, llm.ProtocolDeepSeekResponses:
		stream = e.streamResponses
	case llm.ProtocolChatCompletions:
		stream = e.streamChatCompletions
	case llm.ProtocolMessages:
		stream = e.streamAnthropic
	case llm.ProtocolGeminiInteractions:
		stream = e.streamGeminiInteractions
	default:
		return llm.StreamResult{}, apperr.FieldError(llm.CodeProviderInvalidInput, "unsupported LLM protocol", "protocol", apperr.ViolationInvalidEnum, "unsupported LLM protocol")
	}
	normReq.Model, err = validateNonEmptyModel(normReq.Model, target)
	if err != nil {
		return llm.StreamResult{}, err
	}
	return stream(ctx, target, normReq, wrapConsumerCallback(onEvent))
}

func checkStreamCapabilities(caps llm.ProviderCapabilities, req llm.StreamRequest) error {
	if caps.Transport != llm.TransportHTTP {
		return apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "provider does not execute over HTTP")
	}
	if strings.TrimSpace(req.ContinuationID) != "" && !caps.SupportsContinuation {
		return apperr.New(apperr.KindPrecondition, llm.CodeContinuationUnsupported, "provider does not support continuation tokens")
	}
	if req.Store != nil && !caps.SupportsStore {
		return apperr.New(apperr.KindPrecondition, llm.CodeStoreUnsupported, "provider does not support explicit response storage control")
	}
	return nil
}

func checkProtocolReasoningOptions(protocol llm.Protocol, req llm.StreamRequest) error {
	if protocol == llm.ProtocolResponses {
		return nil
	}
	if req.ReasoningSummary != "" {
		return apperr.FieldError(
			llm.CodeProviderInvalidInput,
			string(protocol)+" does not support reasoning_summary",
			"reasoning_summary",
			apperr.ViolationNotAllowed,
			"omit reasoning_summary for "+string(protocol),
		)
	}
	if req.IncludeEncryptedReasoning {
		return apperr.FieldError(
			llm.CodeProviderInvalidInput,
			string(protocol)+" does not support include_encrypted_reasoning",
			"include_encrypted_reasoning",
			apperr.ViolationNotAllowed,
			"omit include_encrypted_reasoning for "+string(protocol),
		)
	}
	return nil
}

func validateAndNormalizeStreamRequest(protocol llm.Protocol, req llm.StreamRequest) (llm.StreamRequest, error) {
	if req.MaxOutputTokens < 0 {
		return llm.StreamRequest{}, apperr.FieldError(llm.CodeProviderInvalidInput, "max_output_tokens must not be negative", "max_output_tokens", apperr.ViolationMinValue, "must be >= 0")
	}
	if err := llm.ValidateReasoning(protocol, req.ReasoningEffort, req.ThinkingBudgetTokens); err != nil {
		return llm.StreamRequest{}, err
	}
	if !req.ServiceTier.ValidFor(protocol) {
		return llm.StreamRequest{}, apperr.FieldError(llm.CodeProviderInvalidInput, "unsupported service tier for protocol", "service_tier", apperr.ViolationNotAllowed, "omit service_tier or select a supported OpenAI Responses tier")
	}
	if req.Temperature != nil && (math.IsNaN(*req.Temperature) || math.IsInf(*req.Temperature, 0)) {
		return llm.StreamRequest{}, apperr.FieldError(llm.CodeProviderInvalidInput, "temperature must be a finite number", "temperature", apperr.ViolationInvalidFormat, "must not be NaN or Inf")
	}
	if req.ReasoningEffort == llm.ReasoningEffortAuto {
		req.ReasoningEffort = ""
	}
	if req.ReasoningSummary != "" {
		switch strings.TrimSpace(req.ReasoningSummary) {
		case "auto", "concise", "detailed":
			req.ReasoningSummary = strings.TrimSpace(req.ReasoningSummary)
		default:
			return llm.StreamRequest{}, apperr.FieldError(llm.CodeProviderInvalidInput, "invalid reasoning_summary", "reasoning_summary", apperr.ViolationInvalidEnum, "must be auto, concise, or detailed")
		}
	}
	items, err := normalizeCanonicalInputItems(req.Input)
	if err != nil {
		return llm.StreamRequest{}, err
	}
	req.Input = items
	return req, nil
}

// normalizeCanonicalInputItems dereferences non-nil pointer variants, rejects nil/typed-nil/unknown
// Go representations, and validates MessageItem roles and multimodal parts.
func normalizeCanonicalInputItems(items []llm.InputItem) ([]llm.InputItem, error) {
	if len(items) == 0 {
		return nil, nil
	}
	out := make([]llm.InputItem, len(items))
	for i, raw := range items {
		norm, err := normalizeOneInputItem(raw)
		if err != nil {
			return nil, err
		}
		out[i] = norm
	}
	return out, nil
}

func normalizeOneInputItem(raw llm.InputItem) (llm.InputItem, error) {
	val, ok := derefInputItem(raw)
	if !ok {
		return nil, invalidInputItemError()
	}
	switch item := val.(type) {
	case llm.MessageItem:
		return normalizeMessageItem(item)
	case llm.ToolResultItem:
		return normalizeToolResultItem(item)
	default:
		return val, nil
	}
}

func derefInputItem(raw llm.InputItem) (llm.InputItem, bool) {
	switch item := raw.(type) {
	case llm.MessageItem, llm.ReasoningItem, llm.ToolCallItem, llm.ToolResultItem, llm.UnknownItem, llm.CompactionItem:
		return item, true
	case *llm.MessageItem:
		if item != nil {
			return *item, true
		}
	case *llm.ReasoningItem:
		if item != nil {
			return *item, true
		}
	case *llm.ToolCallItem:
		if item != nil {
			return *item, true
		}
	case *llm.ToolResultItem:
		if item != nil {
			return *item, true
		}
	case *llm.UnknownItem:
		if item != nil {
			return *item, true
		}
	case *llm.CompactionItem:
		if item != nil {
			return *item, true
		}
	}
	return nil, false
}

func normalizeMessageItem(item llm.MessageItem) (llm.MessageItem, error) {
	switch item.Role {
	case "", llm.RoleUser:
		item.Role = llm.RoleUser
	case llm.RoleAssistant, llm.RoleDeveloper:
	default:
		return llm.MessageItem{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"unsupported canonical message role",
			"input.role",
			apperr.ViolationInvalidEnum,
			"message role must be user, assistant, or developer",
		)
	}
	if item.Text != "" && len(item.Parts) > 0 {
		return llm.MessageItem{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"message item must not specify both text and parts",
			"input.parts",
			apperr.ViolationNotAllowed,
			"set either text or parts, not both",
		)
	}
	parts, err := normalizeContentParts(item.Parts, "input.parts")
	if err != nil {
		return llm.MessageItem{}, err
	}
	item.Parts = parts
	return item, nil
}

func normalizeToolResultItem(item llm.ToolResultItem) (llm.ToolResultItem, error) {
	if item.Output != "" && len(item.Parts) > 0 {
		return llm.ToolResultItem{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"tool result item must not specify both output and parts",
			"input.tool_result.parts",
			apperr.ViolationNotAllowed,
			"set either output or parts, not both",
		)
	}
	parts, err := normalizeContentParts(item.Parts, "input.tool_result.parts")
	if err != nil {
		return llm.ToolResultItem{}, err
	}
	item.Parts = parts
	return item, nil
}

func normalizeContentParts(parts []llm.ContentPart, field string) ([]llm.ContentPart, error) {
	var out []llm.ContentPart
	for i, p := range parts {
		norm, changed, err := normalizeContentPart(p, field)
		if err != nil {
			return nil, err
		}
		if changed {
			if out == nil {
				out = slices.Clone(parts)
			}
			out[i] = norm
		}
	}
	if out != nil {
		return out, nil
	}
	return parts, nil
}

func normalizeContentPart(p llm.ContentPart, field string) (llm.ContentPart, bool, error) {
	if p.MediaType != "" {
		if _, ok := p.FileMediaType(); !ok {
			return llm.ContentPart{}, false, apperr.FieldError(llm.CodeProviderInvalidInput, "invalid media type", field, apperr.ViolationInvalidFormat, "audio and video require a compatible file part")
		}
	}
	switch p.Type {
	case llm.ContentPartTypeText:
		// Text part may be empty only when validated by individual adapters.
		return p, false, nil
	case llm.ContentPartTypeImageURL, llm.ContentPartTypeImageBase64, llm.ContentPartTypeFile:
		return normalizeMediaContentPart(p, field)
	default:
		return llm.ContentPart{}, false, invalidContentPartTypeError(field)
	}
}

func normalizeMediaContentPart(p llm.ContentPart, field string) (llm.ContentPart, bool, error) {
	orig := p
	url := strings.TrimSpace(p.URL)
	data := strings.TrimSpace(p.Data)
	candidate, err := validateMediaSource(p.Type, url, data, field)
	if err != nil {
		return llm.ContentPart{}, false, err
	}
	errMsg := "invalid image data URL"
	if p.Type == llm.ContentPartTypeFile {
		errMsg = "invalid file data URL"
	}
	mime, body, isDataURL, err := parseBase64DataURL(candidate)
	if err != nil {
		return llm.ContentPart{}, false, apperr.WrapFieldError(err, llm.CodeProviderInvalidInput, errMsg, field, apperr.ViolationInvalidFormat, "expected a data URL with a media type and a base64-encoded payload")
	}
	if isDataURL {
		if p.Type == llm.ContentPartTypeImageURL {
			p.Type = llm.ContentPartTypeImageBase64
		}
		p.URL = ""
		p.MIMEType = mime
		p.Data = body
		return p, p != orig, nil
	}
	if p.Type == llm.ContentPartTypeImageBase64 && strings.TrimSpace(p.MIMEType) == "" {
		return llm.ContentPart{}, false, missingImageBase64Error(field)
	}
	if url != "" {
		p.URL, p.Data = url, ""
	} else {
		p.URL, p.Data = "", data
	}
	return p, p != orig, nil
}

func validateMediaSource(partType llm.ContentPartType, url, data, field string) (string, error) {
	switch partType {
	case llm.ContentPartTypeImageURL:
		if url == "" {
			return "", apperr.FieldError(llm.CodeProviderInvalidInput, "image_url content part requires url", field, apperr.ViolationRequired, "url is required for image_url")
		}
		if data != "" {
			return "", apperr.FieldError(llm.CodeProviderInvalidInput, "image_url content part must not specify data", field, apperr.ViolationNotAllowed, "set url without inline data for image_url")
		}
		return url, nil
	case llm.ContentPartTypeImageBase64:
		if url != "" {
			return "", apperr.FieldError(llm.CodeProviderInvalidInput, "image_base64 content part must not specify url", field, apperr.ViolationNotAllowed, "set inline data without url for image_base64")
		}
		if data == "" {
			return "", missingImageBase64Error(field)
		}
		return data, nil
	case llm.ContentPartTypeFile:
		return validateExclusiveMediaSource(url, data, field)
	default:
		return "", invalidContentPartTypeError(field)
	}
}

func validateExclusiveMediaSource(url, data, field string) (string, error) {
	if url != "" && data != "" {
		return "", apperr.FieldError(llm.CodeProviderInvalidInput, "file content part must not specify both url and data", field, apperr.ViolationNotAllowed, "set either url or data, not both")
	}
	if url == "" && data == "" {
		return "", apperr.FieldError(llm.CodeProviderInvalidInput, "file content part requires url or data", field, apperr.ViolationRequired, "url or base64 data is required for file")
	}
	if url != "" {
		return url, nil
	}
	return data, nil
}

func invalidContentPartTypeError(field string) error {
	return apperr.FieldError(llm.CodeProviderInvalidInput, "invalid content part type", field, apperr.ViolationInvalidEnum, "content part type must be text, image_url, image_base64, or file")
}

func missingImageBase64Error(field string) error {
	return apperr.FieldError(llm.CodeProviderInvalidInput, "image_base64 content part requires mime_type and data", field, apperr.ViolationRequired, "mime_type and data are required for image_base64")
}

func parseBase64DataURL(raw string) (string, string, bool, error) {
	const dataURLPrefix = "data:"
	if len(raw) < len(dataURLPrefix) || !strings.EqualFold(raw[:len(dataURLPrefix)], dataURLPrefix) {
		return "", "", false, nil
	}
	mime, body, found := strings.Cut(raw[len(dataURLPrefix):], ";base64,")
	mime = strings.TrimSpace(mime)
	body = strings.TrimSpace(body)
	if !found || mime == "" || body == "" {
		return "", "", true, errors.New("data URL must use data:<mime_type>;base64,<data>")
	}
	return mime, body, true, nil
}

func tokenCount(v *int64) *int64 {
	if v == nil || *v < 0 {
		return nil
	}
	n := *v
	return &n
}

func sumTokens(a, b *int64) *int64 {
	va, vb := tokenCount(a), tokenCount(b)
	if va == nil || vb == nil || *va > math.MaxInt64-*vb {
		return nil
	}
	sum := *va + *vb
	return &sum
}

func effectiveMessageParts(item llm.MessageItem) []llm.ContentPart {
	if len(item.Parts) > 0 {
		return item.Parts
	}
	return []llm.ContentPart{{Type: llm.ContentPartTypeText, Text: item.Text}}
}

func hasNonTextParts(parts []llm.ContentPart) bool {
	for _, p := range parts {
		if p.Type != llm.ContentPartTypeText {
			return true
		}
	}
	return false
}

func joinTextParts(parts []llm.ContentPart) string {
	var sb strings.Builder
	for _, p := range parts {
		if p.Type == llm.ContentPartTypeText {
			sb.WriteString(p.Text)
		}
	}
	return sb.String()
}

func toDataURL(mimeType, b64 string) string {
	if len(b64) >= 5 && strings.EqualFold(b64[:5], "data:") {
		return b64
	}
	mt := strings.TrimSpace(mimeType)
	if mt == "" {
		mt = "application/octet-stream"
	}
	return "data:" + mt + ";base64," + b64
}

func (e *Executor) checkTargetURL(target domain.ResolvedTarget) error {
	if e.overrideClient != nil || !target.Endpoint.IsCustomBaseURL || e.allowInsecure {
		return nil
	}
	if err := httpclient.ValidateExternalURL(target.Endpoint.BaseURL, false); err != nil {
		return apperr.Wrap(err, apperr.KindPrecondition, llm.CodeProviderInvalidInput, "custom provider base_url violates outbound URL policy")
	}
	return nil
}

func (e *Executor) httpClient(isCustomBaseURL bool) *http.Client {
	if e.overrideClient != nil {
		return e.overrideClient
	}
	if isCustomBaseURL && !e.allowInsecure {
		return e.customClient
	}
	return e.officialClient
}

func marshalRequestJSON(v any) (jsontext.Value, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, apperr.WrapFieldError(err, llm.CodeProviderInvalidInput, "failed to encode LLM request JSON", "request", apperr.ViolationInvalidFormat, "request payload must contain valid UTF-8 and JSON-encodable values")
	}
	return jsontext.Value(raw), nil
}

func (e *Executor) doJSONPost(
	ctx context.Context,
	target domain.ResolvedTarget,
	url string,
	headers map[string]string,
	body any,
	hasContinuation bool,
) (*http.Response, error) {
	payload, err := marshalRequestJSON(body)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, apperr.WrapFieldError(err, llm.CodeProviderInvalidInput, "failed to build outbound LLM HTTP request", "request", apperr.ViolationInvalidFormat, "outbound LLM request URL or context is invalid")
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	for k, v := range headers {
		if v != "" {
			httpReq.Header.Set(k, v)
		}
	}

	resp, err := e.postUntilHeaders(httpReq, target.Endpoint)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, e.readProtocolError(ctx, target.Endpoint.Protocol, resp, hasContinuation)
	}
	return resp, nil
}

func (b *postBody) Close() error { return b.close() }

// Transport.ResponseHeaderTimeout starts after the upload. Start one shared
// budget on the first connection instead, then hand off to the body reader.
func (e *Executor) postUntilHeaders(req *http.Request, ep domain.ResolvedEndpoint) (*http.Response, error) {
	parent := req.Context()
	ctx, cancel := context.WithCancelCause(parent)
	var mu sync.Mutex
	var deadline time.Time
	var timer *time.Timer
	handedOff := false
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) {
		mu.Lock()
		defer mu.Unlock()
		if handedOff || timer != nil {
			return
		}
		deadline = time.Now().Add(e.headerTimeout)
		timer = time.AfterFunc(time.Until(deadline), func() {
			mu.Lock()
			defer mu.Unlock()
			if !handedOff {
				cancel(context.DeadlineExceeded)
			}
		})
	}}
	resp, err := e.httpClient(ep.IsCustomBaseURL).Do(req.WithContext(httptrace.WithClientTrace(ctx, trace)))
	mu.Lock()
	handedOff = true
	if timer != nil {
		timer.Stop()
	}
	parentErr := parent.Err()
	expired := timer != nil && !time.Now().Before(deadline)
	mu.Unlock()

	if parentErr != nil || expired {
		cancel(cmp.Or(parentErr, context.DeadlineExceeded))
		if err == nil {
			_ = resp.Body.Close()
		}
		if parentErr != nil {
			return nil, parentErr
		}
		return nil, &llm.ProtocolError{
			Protocol: ep.Protocol, Message: "upstream upload or response headers timed out",
			Retryable: true, OutcomeUncertain: true, Err: context.DeadlineExceeded,
		}
	}
	if err != nil {
		cancel(err)
		return nil, err
	}
	body := resp.Body
	resp.Body = &postBody{Reader: body, close: sync.OnceValue(func() error {
		defer cancel(nil)
		return body.Close()
	})}
	return resp, nil
}

func (e *Executor) readProtocolError(ctx context.Context, protocol llm.Protocol, resp *http.Response, hasContinuation bool) *llm.ProtocolError {
	if resp.StatusCode == http.StatusSwitchingProtocols {
		_ = resp.Body.Close()
		pe := protocolViolationError(protocol, "unexpected upstream protocol upgrade", false)
		pe.StatusCode, pe.Err = resp.StatusCode, ctx.Err()
		return pe
	}
	reader := newIdleTimeoutReader(resp.Body, min(e.streamIdleTimeout, e.requestTimeout))
	defer func() { _ = reader.Close() }()
	// 429 and context-window statuses can trigger replay. Probe one extra byte
	// to distinguish EOF at the limit from a prefix that could be hiding output.
	rateLimited := resp.StatusCode == http.StatusTooManyRequests
	limit := int64(maxErrorBodyBytes)
	if rateLimited || isContextWindowStatus(resp.StatusCode) {
		limit++
	}
	// Bound the whole read, not the silence between individual chunks. Read
	// directly so bytes returned with the final error still count as output.
	start := time.Now()
	reader.arm(reader.timeout)
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, limit))
	reader.disarm()
	var budgetErr error
	if reader.timedOut.Load() || time.Since(start) >= reader.timeout {
		budgetErr = context.DeadlineExceeded
	}
	ctxErr := ctx.Err()
	cause := errors.Join(readErr, ctxErr, budgetErr)
	incomplete := readErr != nil || len(body) > maxErrorBodyBytes
	body = body[:min(len(body), maxErrorBodyBytes)]
	if pe := interruptedProtocolError(protocol, resp, body, rateLimited, ctxErr, budgetErr, cause); pe != nil {
		return pe
	}
	pe := parseProtocolError(protocol, resp.StatusCode, body, errorClassificationCtx{
		hasContinuation: hasContinuation,
		bodyIncomplete:  incomplete,
	})
	pe.RequestID = extractResponseRequestID(resp.Header)
	pe.RetryAfter, pe.RetryAfterAt = parseRetryAfterHeader(resp.Header.Get("Retry-After"))
	return pe
}

func interruptedProtocolError(
	protocol llm.Protocol,
	resp *http.Response,
	body []byte,
	rateLimited bool,
	ctxErr, budgetErr, cause error,
) *llm.ProtocolError {
	canceled := errors.Is(cause, context.Canceled)
	if !canceled && !domain.IsTimeout(cause) {
		return nil
	}
	code := ""
	if !canceled && budgetErr != nil {
		code = codeStreamIdleTimeout
	}
	retryAfter, retryAfterAt := parseRetryAfterHeader(resp.Header.Get("Retry-After"))
	return &llm.ProtocolError{
		StatusCode:       resp.StatusCode,
		Protocol:         protocol,
		Code:             code,
		RequestID:        extractResponseRequestID(resp.Header),
		Message:          "upstream error response body read interrupted",
		Retryable:        !errors.Is(ctxErr, context.Canceled),
		RetryAfter:       retryAfter,
		RetryAfterAt:     retryAfterAt,
		OutcomeUncertain: rateLimited || interruptedBodyHasOutput(protocol, body),
		Err:              cause,
	}
}

func interruptedBodyHasOutput(protocol llm.Protocol, body []byte) bool {
	if !protocol.IsResponses() {
		return false
	}
	if meta, _ := extractUpstreamError(body); sanitizeErrorCode(meta.code) != "" {
		return responsesErrorMayHaveOutput(body)
	}
	// Without a rejection code, require positive evidence in a decodable
	// element. A malformed sibling must not hide output in the same batch.
	var items []jsontext.Value
	if jsontext.Value(body).Kind() == '[' {
		if json.Unmarshal(body, &items) != nil {
			return false
		}
	} else {
		items = []jsontext.Value{body}
	}
	for _, item := range items {
		var msg responsesSSEPayload
		if json.Unmarshal(item, &msg) == nil && msg.hasOutput() {
			return true
		}
	}
	return false
}

func wrapConsumerCallback(onEvent func(llm.StreamEvent) error) func(llm.StreamEvent) error {
	if onEvent == nil {
		return func(llm.StreamEvent) error { return nil }
	}
	return func(ev llm.StreamEvent) error {
		if err := onEvent(ev); err != nil {
			return &domain.ConsumerError{Err: err}
		}
		return nil
	}
}

func newIdleTimeoutReader(body io.ReadCloser, timeout time.Duration) *idleTimeoutReader {
	return &idleTimeoutReader{body: body, timeout: timeout}
}

func (r *idleTimeoutReader) Read(p []byte) (int, error) {
	if r.timeout <= 0 {
		return r.body.Read(p)
	}
	r.arm(cmp.Or(r.eventBudget, r.timeout))
	start := time.Now()
	n, err := r.body.Read(p)
	elapsed := time.Since(start)
	r.disarm()
	if r.eventBudget == 0 {
		return n, err
	}
	r.eventBudget -= elapsed
	if r.eventBudget > 0 && !r.timedOut.Load() {
		return n, err
	}
	// A fast sequence of reads can beat the timer callback at expiry.
	r.timedOut.Store(true)
	if err == nil || errors.Is(err, io.EOF) {
		err = context.DeadlineExceeded
	}
	return 0, err
}

func (r *idleTimeoutReader) Close() error {
	r.mu.Lock()
	r.closed = true
	r.armed = false
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	r.mu.Unlock()
	return r.body.Close()
}

func (r *idleTimeoutReader) arm(timeout time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.armed = true
	r.deadline = time.Now().Add(timeout)
	if r.timer == nil {
		r.timer = time.AfterFunc(timeout, r.onTimeout)
		return
	}
	r.timer.Reset(timeout)
}

func (r *idleTimeoutReader) onTimeout() {
	r.mu.Lock()
	if r.closed || !r.armed || time.Until(r.deadline) > 0 {
		r.mu.Unlock()
		return
	}
	r.armed = false
	r.timedOut.Store(true)
	r.mu.Unlock()
	_ = r.body.Close()
}

func (r *idleTimeoutReader) disarm() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.armed = false
	if r.timer != nil {
		r.timer.Stop()
	}
}

func (p streamProgress) mark() {
	if p != nil {
		p()
	}
}

// A clean EOF is distinct from a terminal frame:
// only Chat can finalize at EOF, and only with a finish reason.
func (e *Executor) readSSEStream(
	ctx context.Context,
	protocol llm.Protocol,
	body io.ReadCloser,
	start time.Time,
	responseStarted *bool,
	handle func(sse.Event, streamProgress, func(llm.StreamEvent) error) error,
	onEvent func(llm.StreamEvent) error,
) (time.Duration, bool, error) {
	reader := newIdleTimeoutReader(body, e.streamIdleTimeout)
	reader.eventBudget = reader.timeout
	defer func() { _ = reader.Close() }()

	var ttft time.Duration
	seenFirst := false
	progress := func() {
		reader.eventBudget = reader.timeout
		if !seenFirst {
			ttft = time.Since(start)
			seenFirst = true
		}
	}
	for ev, err := range sse.Read(reader, &sse.ReadConfig{MaxEventSize: maxSSEEventSize}) {
		if err != nil {
			// HTTP already succeeded. A broken body, even before the first
			// event, cannot establish that the server rejected the request.
			return ttft, false, classifyStreamFailure(ctx, protocol, err, reader.timedOut.Load(), true)
		}
		if ctx.Err() != nil {
			return ttft, false, ctx.Err()
		}
		ev.Data = strings.TrimSpace(ev.Data)
		if ev.Data == "" {
			continue
		}
		// A ping can carry a real payload. Dispatch it without advancing
		// either the read budget or the adapter's progress history.
		notify := progress
		ev.Type = strings.TrimSpace(ev.Type)
		if strings.EqualFold(ev.Type, "ping") {
			notify = nil
		}
		if handleErr := handle(ev, notify, onEvent); handleErr != nil {
			if errors.Is(handleErr, errStreamDone) {
				return ttft, true, nil
			}
			return ttft, false, classifyStreamFailure(ctx, protocol, handleErr, false, *responseStarted)
		}
	}
	return ttft, false, ctx.Err()
}

func emitCompletion(onEvent func(llm.StreamEvent) error, reason llm.FinishReason, usage llm.Usage, hasUsage bool) error {
	if hasUsage {
		if err := onEvent(llm.UsageEvent{Usage: usage}); err != nil {
			return err
		}
	}
	return onEvent(llm.CompletedEvent{FinishReason: reason})
}

func classifyStreamFailure(
	ctx context.Context,
	protocol llm.Protocol,
	err error,
	timedOut bool,
	accepted bool,
) error {
	if _, isConsumer := errors.AsType[*domain.ConsumerError](err); isConsumer {
		return err
	}
	if timedOut {
		return &llm.ProtocolError{
			Protocol:         protocol,
			Code:             codeStreamIdleTimeout,
			Message:          "upstream SSE stream exceeded idle timeout",
			Retryable:        true,
			OutcomeUncertain: true,
			Err:              errors.Join(cmp.Or(ctx.Err(), context.DeadlineExceeded), err),
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if pe, ok := errors.AsType[*llm.ProtocolError](err); ok {
		if accepted && !pe.OutcomeUncertain {
			clone := *pe
			clone.OutcomeUncertain = true
			clone.ContinuationExpired = false
			clone.ContinuationUnsupported = false
			clone.EncryptedContentRejected = false
			return &clone
		}
		return pe
	}
	// HTTP already succeeded. Any non-ProtocolError failure (including a
	// malformed first JSON frame) cannot establish an explicit rejection.
	msg := "upstream stream failed before output started: " + err.Error()
	if accepted {
		msg = "upstream stream failed after acceptance: " + err.Error()
	}
	truncated := streamTruncatedError(protocol, msg)
	truncated.Err = err
	return truncated
}

func advanceStatus(previous *string, status string) bool {
	if status == "" || status == *previous {
		return false
	}
	*previous = status
	return true
}

func streamTruncatedError(protocol llm.Protocol, detail string) *llm.ProtocolError {
	return &llm.ProtocolError{
		Protocol:         protocol,
		Code:             codeStreamTruncated,
		Message:          sanitizeErrorMessage(detail),
		Retryable:        true,
		OutcomeUncertain: true,
	}
}

func protocolViolationError(protocol llm.Protocol, detail string, responseStarted bool) *llm.ProtocolError {
	return &llm.ProtocolError{
		Protocol:         protocol,
		Code:             codeProtocolViolation,
		Message:          sanitizeErrorMessage(detail),
		OutcomeUncertain: responseStarted,
	}
}

func invalidToolCallError(protocol llm.Protocol, detail string) *llm.ProtocolError {
	return &llm.ProtocolError{
		Protocol: protocol,
		Code:     codeInvalidToolCall,
		Message:  sanitizeErrorMessage(detail),
	}
}

func validateToolCallIdentity(protocol llm.Protocol, callID, name string) error {
	if strings.TrimSpace(callID) == "" {
		return invalidToolCallError(protocol, "upstream tool call missing required call_id")
	}
	if strings.TrimSpace(name) == "" {
		return invalidToolCallError(protocol, "upstream tool call missing required tool name")
	}
	if domain.ValidateNativeStrings(callID, name) != nil {
		return invalidToolCallError(protocol, "upstream tool identity contains NUL")
	}
	return nil
}

func invalidToolArgumentsError(protocol llm.Protocol, name string) *llm.ProtocolError {
	msg := "upstream tool call arguments are not a valid JSON object"
	if name != "" {
		msg = "upstream tool call arguments for " + name + " are not a valid JSON object"
	}
	return &llm.ProtocolError{
		Protocol: protocol,
		Code:     codeInvalidToolArguments,
		Message:  sanitizeErrorMessage(msg),
	}
}

func duplicateToolCallIDError(protocol llm.Protocol, callID string) *llm.ProtocolError {
	return &llm.ProtocolError{
		Protocol: protocol,
		Code:     codeDuplicateToolCallID,
		Message:  sanitizeErrorMessage("upstream emitted duplicate tool call id " + callID),
	}
}

func errorMetaFromBody(eb *errorBody) upstreamErrorMeta {
	if eb == nil {
		return upstreamErrorMeta{}
	}
	return upstreamErrorMeta{
		code:                     selectErrorCode(eb),
		errType:                  sanitizeErrorCode(eb.Type),
		param:                    extractErrorParam(eb),
		message:                  eb.Message,
		contextTextExcluded:      excludesContextTextFallback(eb),
		encryptedContentRejected: isExactEncryptedContentRejection(eb),
	}
}

func isExactEncryptedContentRejection(eb *errorBody) bool {
	if eb == nil {
		return false
	}
	if eb.Code != nil {
		raw, ok := eb.Code.(string)
		if !ok {
			return false
		}
		if raw != "" {
			return raw == codeInvalidEncryptedContent
		}
	}
	return eb.Status == "" && eb.Type == codeInvalidEncryptedContent
}

func streamProtocolError(protocol llm.Protocol, eb *errorBody, errCtx errorClassificationCtx) *llm.ProtocolError {
	meta := errorMetaFromBody(eb)
	contextWindowExceeded := isContextWindowExceededError(0, meta)
	meta.code = sanitizeErrorCode(meta.code)
	meta.message = cmp.Or(sanitizeErrorMessage(meta.message), "upstream stream reported an error")
	return classifyRejection(protocol, 0, meta, errCtx, contextWindowExceeded)
}

func parseProtocolError(protocol llm.Protocol, statusCode int, body []byte, errCtx errorClassificationCtx) *llm.ProtocolError {
	meta, hasPayload := extractUpstreamError(body)
	contextWindowExceeded := isContextWindowExceededError(statusCode, meta)
	meta.code = sanitizeErrorCode(meta.code)
	meta.message = cmp.Or(sanitizeErrorMessage(meta.message), http.StatusText(statusCode))
	errCtx.responseStarted = errCtx.responseStarted ||
		(errCtx.bodyIncomplete && (statusCode == http.StatusTooManyRequests || contextWindowExceeded))
	if protocol.IsResponses() && !errCtx.responseStarted &&
		(meta.code != "" || (hasPayload && (statusCode == http.StatusTooManyRequests || contextWindowExceeded))) {
		errCtx.responseStarted = responsesErrorMayHaveOutput(body)
	}
	return classifyRejection(protocol, statusCode, meta, errCtx, contextWindowExceeded)
}

func isPresentJSONValue(raw jsontext.Value) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func classifyRejection(protocol llm.Protocol, statusCode int, meta upstreamErrorMeta, errCtx errorClassificationCtx, contextWindowExceeded bool) *llm.ProtocolError {
	continued := protocol == llm.ProtocolGeminiInteractions && errCtx.hasContinuation && !errCtx.responseStarted
	continuationExpired := continued && isInteractionExpired(statusCode, meta.code, meta.param, meta.message)
	explicitRejection := !errCtx.responseStarted && (statusCode == 0 || statusCode == http.StatusBadRequest)
	continuationUnsupported := continued && !continuationExpired && explicitRejection && rejectsPreviousInteraction(meta.code, meta.param, meta.message)
	encryptedContentRejected := explicitRejection && protocol == llm.ProtocolResponses && meta.encryptedContentRejected
	retryable := !continuationExpired &&
		!continuationUnsupported &&
		!isPermanentRejection(statusCode, meta.code, meta.errType) &&
		(isRetryableStatus(statusCode) || isRetryableErrorCode(meta.code))
	return &llm.ProtocolError{
		StatusCode:               statusCode,
		Protocol:                 protocol,
		Code:                     meta.code,
		ErrorType:                meta.errType,
		ErrorParam:               sanitizeErrorCode(meta.param),
		Message:                  meta.message,
		Retryable:                retryable,
		ContinuationExpired:      continuationExpired,
		ContinuationUnsupported:  continuationUnsupported,
		EncryptedContentRejected: encryptedContentRejected,
		ContextWindowExceeded:    contextWindowExceeded,
		OutcomeUncertain:         errCtx.responseStarted,
	}
}

// parseRetryAfterHeader parses an HTTP Retry-After header containing either
// non-negative integer delay-seconds or an HTTP-date (RFC 1123 / RFC 850 / ANSIC).
func parseRetryAfterHeader(raw string) (time.Duration, *time.Time) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, nil
	}
	allDigits := true
	for _, r := range trimmed {
		if r < '0' || r > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		secs, err := strconv.ParseInt(trimmed, 10, 64)
		if err != nil || secs < 0 {
			return 0, nil
		}
		if secs > int64(maxRetryAfterHeaderDuration/time.Second) {
			return maxRetryAfterHeaderDuration, nil
		}
		return time.Duration(secs) * time.Second, nil
	}
	if ts, err := http.ParseTime(trimmed); err == nil {
		utc := ts.UTC()
		return 0, &utc
	}
	return 0, nil
}

func extractResponseRequestID(h http.Header) string {
	if h == nil {
		return ""
	}
	for _, key := range []string{"x-request-id", "x-oai-request-id", "request-id", "cf-ray"} {
		if val := sanitizeErrorCode(h.Get(key)); val != "" {
			return val
		}
	}
	return ""
}

// A code-less 429 can still carry output in an object or non-empty batch.
// Do not run the conservative output probe on plain text or an empty batch.
func extractUpstreamError(body []byte) (upstreamErrorMeta, bool) {
	trimmed := jsontext.Value(bytes.TrimSpace(body))
	var hasPayload bool
	switch trimmed.Kind() {
	case '[':
		var arr []errorEnvelope
		if err := json.Unmarshal(trimmed, &arr); err != nil {
			hasPayload = trimmed.IsValid()
		} else if len(arr) > 0 {
			if arr[0].Error != nil {
				return errorMetaFromBody(arr[0].Error), true
			}
			hasPayload = true
		}
	case '{':
		var env errorEnvelope
		if err := json.Unmarshal(trimmed, &env); err == nil && env.Error != nil {
			return errorMetaFromBody(env.Error), true
		}
		var direct errorBody
		err := json.Unmarshal(trimmed, &direct)
		if err == nil && (direct.Message != "" || direct.Type != "" || direct.Code != nil || direct.Status != "") {
			return errorMetaFromBody(&direct), true
		}
		hasPayload = err == nil || trimmed.IsValid()
	default:
		// A scalar or plain-text gateway message carries no structured output.
		return upstreamErrorMeta{message: string(trimmed)}, false
	}
	// Do not infer context-window exhaustion from malformed or unrecognized JSON containers.
	return upstreamErrorMeta{message: string(trimmed), contextTextExcluded: true}, hasPayload
}

func extractErrorParam(eb *errorBody) string {
	if eb == nil {
		return ""
	}
	if p := strings.TrimSpace(eb.Param); p != "" {
		return p
	}
	var found string
	for _, d := range eb.Details {
		for _, v := range d.FieldViolations {
			field := strings.TrimSpace(v.Field)
			if field == "" {
				continue
			}
			if found != "" && !strings.EqualFold(found, field) {
				return "multiple_fields"
			}
			found = field
		}
	}
	return found
}

func selectErrorCode(eb *errorBody) string {
	if eb == nil {
		return ""
	}
	switch v := eb.Code.(type) {
	case string:
		if sanitizeErrorCode(v) != "" {
			return v
		}
	case float64:
		if sanitizeErrorCode(eb.Status) != "" {
			return eb.Status
		}
		return strconv.FormatInt(int64(v), 10)
	}
	if sanitizeErrorCode(eb.Status) != "" {
		return eb.Status
	}
	return eb.Type
}

func formatErrorCode(eb *errorBody) string {
	return sanitizeErrorCode(selectErrorCode(eb))
}

func sanitizeErrorCode(raw string) string {
	var sb strings.Builder
	runes := 0
	for _, r := range strings.TrimSpace(raw) {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			continue
		}
		if runes >= maxErrorCodeLen {
			break
		}
		sb.WriteRune(r)
		runes++
	}
	return sb.String()
}

func isRetryableStatus(status int) bool {
	return status == http.StatusRequestTimeout ||
		status == http.StatusConflict ||
		status == http.StatusTooManyRequests ||
		status >= http.StatusInternalServerError
}

func isPermanentRejection(statusCode int, code, errType string) bool {
	for _, raw := range []string{code, errType} {
		lower := strings.ToLower(raw)
		if statusCode == http.StatusTooManyRequests {
			switch lower {
			case "budget_reached", "credit_balance_exhausted", "organization_usage_limit_exceeded", "usage_not_included",
				"spend_limit_reached", "api_key_spend_limit_exceeded", "project_spend_limit_exceeded", "organization_spend_limit_exceeded":
				return true
			}
		}
		if isTerminalErrorClass(lower) {
			return true
		}
		for _, marker := range []string{
			"insufficient_quota",
			"credit_balance_too_low",
			"insufficient_credits",
			"insufficient_balance",
			"quota_exceeded",
			"usage_limit_reached",
			"account_deactivated",
			"organization_deactivated",
		} {
			if strings.Contains(lower, marker) {
				return true
			}
		}
	}
	return false
}

// Classify each field independently: a gateway's rate-limit envelope must
// never override a terminal refusal from the model host (or vice versa).
// Bare HTTP failures and generic envelopes still use the status code.
func isTerminalErrorClass(value string) bool {
	switch value {
	case "", "invalid_request_error", "upstream_error", "gateway_error", "connection_error",
		"service_error", "network_error", "throttling_error", "too_many_requests_error":
		return false
	}
	return (strings.HasSuffix(value, "_limit_reached") || strings.HasSuffix(value, "_not_active") ||
		strings.HasSuffix(value, "_error")) && !isRetryableErrorCode(value)
}

func isRetryableErrorCode(code string) bool {
	lower := strings.ToLower(code)
	for _, marker := range []string{
		"rate_limit",
		"overloaded",
		"server_error",
		"api_error",
		"unavailable",
		"resource_exhausted",
		"internal",
		"timeout",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// An account can accept inference but not the optional previous-ID field.
// Never infer this from a generic 400, an authentication error or a timeout.
func rejectsPreviousInteraction(code, param, message string) bool {
	const field = "previous_interaction_id"
	if !strings.EqualFold(code, "invalid_argument") && code != codeUnsupportedParameter && code != "invalid_request_error" {
		return false
	}
	if p := strings.TrimSpace(param); p != "" {
		if !strings.EqualFold(p, field) {
			return false
		}
		if code == codeUnsupportedParameter {
			return true
		}
	}
	return matchesUnsupportedFieldMessage(message, field)
}

func matchesUnsupportedFieldMessage(message, field string) bool {
	msg := strings.ToLower(strings.TrimSpace(message))
	if rest, ok := strings.CutPrefix(msg, "unsupported parameter:"); ok {
		_, matched := cutFieldToken(strings.TrimSpace(rest), field)
		return matched
	}
	if strings.HasPrefix(msg, field+" is not supported") ||
		strings.HasPrefix(msg, field+" is unsupported") ||
		(strings.HasPrefix(msg, field+" requires ") && strings.Contains(msg, " account")) {
		return true
	}
	for _, prefix := range []string{"parameter ", "the parameter "} {
		if rest, ok := strings.CutPrefix(msg, prefix); ok {
			if after, matched := cutFieldToken(strings.TrimSpace(rest), field); matched {
				return strings.HasPrefix(after, " is not supported") || strings.HasPrefix(after, " is unsupported")
			}
		}
	}
	return false
}

func cutFieldToken(s, field string) (string, bool) {
	if s == "" {
		return "", false
	}
	if q := s[0]; q == '\'' || q == '"' || q == '`' {
		token, rest, ok := strings.Cut(s[1:], string(q))
		return rest, ok && token == field
	}
	rest, ok := strings.CutPrefix(s, field)
	if !ok {
		return "", false
	}
	if rest == "" {
		return "", true
	}
	switch rest[0] {
	case '.', ',', ':', ';', ' ', '\t':
		return rest, true
	default:
		return "", false
	}
}

func isInteractionExpired(status int, code, param, msg string) bool {
	if status != 0 && status != http.StatusBadRequest && status != http.StatusNotFound && status != http.StatusGone {
		return false
	}
	lowerCode := strings.ToLower(code)
	lowerMsg := strings.ToLower(msg)
	for _, marker := range []string{
		"previous_interaction_not_found",
		"invalid_previous_interaction_id",
		"previous_interaction_expired",
		"interaction_not_found",
	} {
		if strings.Contains(lowerCode, marker) || strings.Contains(lowerMsg, marker) {
			return true
		}
	}
	if isGeminiNotFoundStatus(status, lowerCode, lowerMsg) {
		return true
	}
	const field = "previous_interaction_id"
	if p := strings.TrimSpace(param); p != "" && !strings.EqualFold(p, field) {
		return false
	}
	return hasContinuationRefAndExpiryPhrase(field, lowerMsg)
}

func isGeminiNotFoundStatus(status int, lowerCode, lowerMsg string) bool {
	if lowerCode != "not_found" {
		return false
	}
	if status == http.StatusNotFound && strings.TrimSpace(lowerMsg) == "requested entity was not found." {
		return true
	}
	return strings.Contains(lowerMsg, "previous_interaction_id") || strings.Contains(lowerMsg, "previous interaction")
}

func hasContinuationRefAndExpiryPhrase(field, lowerMsg string) bool {
	if !strings.Contains(lowerMsg, field) {
		return false
	}
	for _, phrase := range []string{"not found", "expired", "no longer available", "does not exist", "invalid " + field} {
		if strings.Contains(lowerMsg, phrase) {
			return true
		}
	}
	return false
}

func excludesContextTextFallback(eb *errorBody) bool {
	if eb == nil {
		return false
	}
	if p := strings.TrimSpace(eb.Param); p != "" {
		return !isAllowedContextField(p)
	}
	for _, d := range eb.Details {
		for _, v := range d.FieldViolations {
			if field := strings.TrimSpace(v.Field); field != "" && !isAllowedContextField(field) {
				return true
			}
		}
	}
	return false
}

func isAllowedContextField(field string) bool {
	lower := strings.ToLower(strings.TrimSpace(field))
	switch lower {
	case "max_tokens", "max_output_tokens", "generation_config.max_output_tokens":
		return true
	}
	for _, root := range []string{"input", "messages", "prompt"} {
		if lower == root || strings.HasPrefix(lower, root+".") || strings.HasPrefix(lower, root+"[") {
			return true
		}
	}
	return false
}

func isContextWindowStatus(status int) bool {
	return status == 0 ||
		status == http.StatusBadRequest ||
		status == http.StatusRequestEntityTooLarge ||
		status == http.StatusUnprocessableEntity
}

func isContextWindowExceededError(status int, meta upstreamErrorMeta) bool {
	if !isContextWindowStatus(status) {
		return false
	}
	if isExactContextWindowCode(meta.code) {
		return true
	}
	if meta.contextTextExcluded {
		return false
	}
	return hasStrongContextWindowMessage(meta.message)
}

func isExactContextWindowCode(rawCode string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(rawCode))
	if idx := strings.LastIndexByte(trimmed, '/'); idx >= 0 {
		trimmed = trimmed[idx+1:]
	}
	switch trimmed {
	case "context_length_exceeded", "context_window_exceeded", "input_token_limit_exceeded", "prompt_too_long":
		return true
	default:
		return false
	}
}

func hasStrongContextWindowMessage(rawMessage string) bool {
	msg := strings.ToLower(strings.Join(strings.Fields(rawMessage), " "))
	if prefix, ok := strings.CutPrefix(msg, "error: "); ok {
		msg = prefix
	} else if prefix, ok := strings.CutPrefix(msg, "invalid request: "); ok {
		msg = prefix
	}
	switch strings.TrimRight(msg, ".!") {
	case "context window exceeded",
		"context length exceeded",
		"input length and max_tokens exceed context limit",
		"input length and max_output_tokens exceed context limit",
		"input and output tokens exceed the context window":
		return true
	}
	return matchesOptionalLimitPair(contextPromptTooLongRe, msg) ||
		matchesOptionalLimitPair(contextGeminiLimitRe, msg) ||
		matchesContextLimitRequested(msg) ||
		matchesContextLimitMessages(msg)
}

func matchesOptionalLimitPair(re *regexp.Regexp, msg string) bool {
	m := re.FindStringSubmatch(msg)
	if m == nil {
		return false
	}
	if m[1] == "" && m[2] == "" {
		return true
	}
	return m[1] != "" && m[2] != "" && exceedsTokenLimit(m[1], m[2])
}

func exceedsTokenLimit(actualRaw, limitRaw string) bool {
	actual, err1 := strconv.ParseUint(actualRaw, 10, 64)
	limit, err2 := strconv.ParseUint(limitRaw, 10, 64)
	return err1 == nil && err2 == nil && limit > 0 && actual > limit
}

func matchesContextLimitRequested(msg string) bool {
	m := contextLimitRequestedRe.FindStringSubmatch(msg)
	if m == nil {
		return false
	}
	limit, ok1 := strconv.ParseUint(m[1], 10, 64)
	requested, ok2 := strconv.ParseUint(m[2], 10, 64)
	input, ok3 := strconv.ParseUint(m[3], 10, 64)
	output, ok4 := strconv.ParseUint(m[4], 10, 64)
	return ok1 == nil && ok2 == nil && ok3 == nil && ok4 == nil &&
		limit > 0 && input > 0 && input <= math.MaxUint64-output &&
		requested == input+output && requested > limit
}

func matchesContextLimitMessages(msg string) bool {
	m := contextLimitMessagesRe.FindStringSubmatch(msg)
	return m != nil && exceedsTokenLimit(m[2], m[1])
}

func sanitizeErrorMessage(raw string) string {
	cleaned := strings.Join(strings.Fields(raw), " ")
	return textkit.TruncateRunes(cleaned, maxErrorMessageLen)
}

// validateJSONObject requires raw to be a valid, non-empty JSON object without allocating a map.
func validateJSONObject(raw jsontext.Value) (jsontext.Value, error) {
	trimmed := jsontext.Value(bytes.TrimSpace(raw))
	if len(trimmed) == 0 || !trimmed.IsValid() || trimmed.Kind() != '{' {
		return nil, errors.New("wire: expected valid JSON object")
	}
	return jsontext.Value(bytes.Clone(trimmed)), nil
}

// validateOptionalJSONObject returns fallback only when raw is empty/whitespace;
// any provided value must be a strictly valid JSON object.
func validateOptionalJSONObject(raw, fallback jsontext.Value) (jsontext.Value, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return fallback, nil
	}
	return validateJSONObject(raw)
}

func validateToolSchemaObject(raw jsontext.Value, toolName string) (jsontext.Value, error) {
	obj, err := validateOptionalJSONObject(raw, jsontext.Value(`{"type":"object","properties":{}}`))
	if err != nil {
		return nil, apperr.WrapFieldError(
			err,
			llm.CodeProviderInvalidInput,
			"tool parameters must be a valid JSON Schema object",
			"tools."+toolName+".parameters",
			apperr.ViolationInvalidSyntax,
			"must be a valid JSON object",
		)
	}
	return obj, nil
}

func encodeOpaqueJSONItem(item llm.UnknownItem, expectedProtocol llm.Protocol) (jsontext.Value, bool, error) {
	trimmed := jsontext.Value(bytes.TrimSpace(item.Raw))
	if item.Protocol != expectedProtocol || len(trimmed) == 0 {
		return nil, false, nil
	}
	if !trimmed.IsValid() || trimmed.Kind() != '{' {
		return nil, false, apperr.FieldError(llm.CodeProviderInvalidInput, "opaque input item must be a valid JSON object", "input", apperr.ViolationInvalidFormat, "opaque item must be a valid JSON object")
	}
	return jsontext.Value(bytes.Clone(trimmed)), true, nil
}

func rejectIncompatibleSameProtocolUnknown(item llm.UnknownItem, protocol llm.Protocol) error {
	if item.Protocol != protocol || len(bytes.TrimSpace(item.Raw)) == 0 {
		return nil
	}
	return apperr.FieldError(
		llm.CodeProviderInvalidInput,
		"opaque unknown item cannot be replayed on "+string(protocol),
		"input",
		apperr.ViolationNotAllowed,
		"protocol does not support raw opaque item replay",
	)
}

func invalidInputItemError() error {
	return apperr.FieldError(llm.CodeProviderInvalidInput, "invalid or nil input item", "input", apperr.ViolationInvalidFormat, "input items must be non-nil canonical values")
}

func validateRequestToolArgs(raw jsontext.Value, callID string) (jsontext.Value, error) {
	obj, err := validateOptionalJSONObject(raw, jsontext.Value(`{}`))
	if err != nil {
		return nil, apperr.WrapFieldError(
			err,
			llm.CodeProviderInvalidInput,
			"tool call arguments must be a valid JSON object",
			"input.tool_call."+callID+".arguments",
			apperr.ViolationInvalidSyntax,
			"must be a valid JSON object",
		)
	}
	return obj, nil
}

func parseUpstreamToolArgs(protocol llm.Protocol, toolName, raw string) (jsontext.Value, error) {
	obj, err := validateJSONObject(jsontext.Value(raw))
	if err != nil {
		return nil, invalidToolArgumentsError(protocol, toolName)
	}
	return obj, nil
}

func decodeJSONStringArg(
	protocol llm.Protocol,
	toolName string,
	raw jsontext.Value,
	allowEmpty bool,
) (string, error) {
	trimmed := jsontext.Value(bytes.TrimSpace(raw))
	if len(trimmed) == 0 {
		if allowEmpty {
			return "", nil
		}
		return "", invalidToolArgumentsError(protocol, toolName)
	}
	if !trimmed.IsValid() || trimmed.Kind() != '"' {
		return "", invalidToolArgumentsError(protocol, toolName)
	}
	var decoded string
	if err := json.Unmarshal(trimmed, &decoded); err != nil {
		return "", invalidToolArgumentsError(protocol, toolName)
	}
	return decoded, nil
}

func resolveStreamedToolArgs(
	protocol llm.Protocol,
	toolName, streamed string,
	initial jsontext.Value,
	defaultEmptyObject bool,
) (jsontext.Value, error) {
	if streamed != "" {
		return parseUpstreamToolArgs(protocol, toolName, streamed)
	}
	if len(bytes.TrimSpace(initial)) > 0 {
		obj, err := validateJSONObject(initial)
		if err != nil {
			return nil, invalidToolArgumentsError(protocol, toolName)
		}
		return obj, nil
	}
	if defaultEmptyObject {
		return jsontext.Value(`{}`), nil
	}
	return nil, invalidToolArgumentsError(protocol, toolName)
}

func joinVersionedPath(baseURL, versionPrefix, path string) string {
	trimmedBase := strings.TrimRight(baseURL, "/")
	if strings.HasSuffix(trimmedBase, versionPrefix) {
		return trimmedBase + path
	}
	return trimmedBase + versionPrefix + path
}

func buildOTelHTTPOpts(mp metric.MeterProvider, tp trace.TracerProvider) []otelhttp.Option {
	var opts []otelhttp.Option
	if mp != nil {
		opts = append(opts, otelhttp.WithMeterProvider(mp))
	}
	if tp != nil {
		opts = append(opts, otelhttp.WithTracerProvider(tp))
	}
	return opts
}

func normalizeTerminalFinishReason(reason llm.FinishReason, hasTools bool) llm.FinishReason {
	if reason != "" && reason != llm.FinishReasonStop {
		return reason
	}
	if hasTools {
		return llm.FinishReasonToolCalls
	}
	return llm.FinishReasonStop
}

func validateNonEmptyModel(reqModel string, target domain.ResolvedTarget) (string, error) {
	if id := target.BoundModelID(); id != "" {
		if reqModel != id {
			return "", apperr.FieldError(llm.CodeProviderInvalidInput, "request model does not match bound model", "model", apperr.ViolationMismatch, "model must match the bound model")
		}
		return id, nil
	}
	spec, err := domain.ResolveEffectiveModel(reqModel, target.Endpoint.ListModels(target.Models))
	return spec.ID, err
}
