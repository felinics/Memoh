package wire

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/tmaxmax/go-sse"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

const (
	responsesWebSocketBetaHeader = "Openai-Beta"
	responsesWebSocketBetaValue  = "responses_websockets=2026-02-06"
	responsesWSCreateType        = "response.create"
	responsesWSMaxMessageBytes   = 16 << 20
	responsesWSHandshakeTimeout  = 15 * time.Second
	responsesWSSessionIdleTTL    = 5 * time.Minute
	responsesWSMaxSessions       = 64
)

type responsesWSScope struct {
	endpointDigest  string
	baseURL         string
	model           string
	instructions    string
	toolsJSON       string
	maxOutputTokens int
	includeJSON     string
	reasoningEffort llm.ReasoningEffort
	reasoningSum    string
	serviceTier     llm.ServiceTier
	promptCacheKey  string
	temperatureKey  string
}

type responsesWSSession struct {
	mu             sync.Mutex
	conn           *websocket.Conn
	scope          responsesWSScope
	lastInput      []jsontext.Value
	lastOutput     []jsontext.Value
	lastResponseID string
	disabled       bool
	lastUsed       time.Time
}

type responsesWSSessionPool struct {
	mu       sync.Mutex
	sessions map[string]*responsesWSSession
}

type responsesWSCreateFrame struct {
	Type string `json:"type"`
	openAIResponsesRequest
}

type remoteCompactionCollector struct {
	responseStarted bool
	compactionCount int
	compactionID    string
	encrypted       string
	usage           llm.Usage
	completed       bool
}

func newResponsesWSSessionPool() *responsesWSSessionPool {
	return &responsesWSSessionPool{sessions: make(map[string]*responsesWSSession)}
}

func (p *responsesWSSessionPool) getOrCreate(key string) *responsesWSSession {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sessions == nil {
		p.sessions = make(map[string]*responsesWSSession)
	}
	p.evictExpiredLocked(key, now)
	if sess, ok := p.sessions[key]; ok {
		return sess
	}
	if len(p.sessions) >= responsesWSMaxSessions {
		p.evictOldestLocked()
	}
	sess := &responsesWSSession{lastUsed: now}
	p.sessions[key] = sess
	return sess
}

func (p *responsesWSSessionPool) evictExpiredLocked(keepKey string, now time.Time) {
	for k, sess := range p.sessions {
		if k == keepKey || !sess.mu.TryLock() {
			continue
		}
		if now.Sub(sess.lastUsed) > responsesWSSessionIdleTTL {
			sess.closeConnLocked()
			delete(p.sessions, k)
		}
		sess.mu.Unlock()
	}
}

func (p *responsesWSSessionPool) evictOldestLocked() {
	var oldestKey string
	var oldestTime time.Time
	for k, sess := range p.sessions {
		if !sess.mu.TryLock() {
			continue
		}
		if oldestKey == "" || sess.lastUsed.Before(oldestTime) {
			oldestKey = k
			oldestTime = sess.lastUsed
		}
		sess.mu.Unlock()
	}
	if oldestKey == "" {
		return
	}
	if victim := p.sessions[oldestKey]; victim != nil && victim.mu.TryLock() {
		victim.closeConnLocked()
		victim.mu.Unlock()
	}
	delete(p.sessions, oldestKey)
}

func (s *responsesWSSession) closeConnLocked() {
	if s.conn != nil {
		_ = s.conn.CloseNow()
		s.conn = nil
	}
	s.clearBaselineLocked()
}

func (s *responsesWSSession) clearBaselineLocked() {
	s.lastInput = nil
	s.lastOutput = nil
	s.lastResponseID = ""
}

func (e *Executor) responsesWebSocketAllowed(target domain.ResolvedTarget) bool {
	if target.Endpoint.Protocol != llm.ProtocolResponses {
		return false
	}
	if e.enableResponsesWebSocket != nil {
		return *e.enableResponsesWebSocket
	}
	// Default on for official OpenAI endpoints; custom gateways and test HTTPClient overrides stay on HTTP SSE unless opted in.
	return e.overrideClient == nil && !target.Endpoint.IsCustomBaseURL
}

func buildResponsesWebSocketURL(baseURL string) (string, error) {
	raw := responsesURL(baseURL, "/responses")
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		parsed.Scheme = "wss"
	case "http":
		parsed.Scheme = "ws"
	default:
		return "", fmt.Errorf("unsupported websocket scheme %q", parsed.Scheme)
	}
	return parsed.String(), nil
}

func buildResponsesWSScope(target domain.ResolvedTarget, req openAIResponsesRequest) responsesWSScope {
	toolsRaw, _ := json.Marshal(req.Tools)
	includeRaw, _ := json.Marshal(req.Include)
	tempKey := ""
	if req.Temperature != nil {
		tempKey = fmt.Sprintf("%.17g", *req.Temperature)
	}
	return responsesWSScope{
		endpointDigest:  target.EndpointDigest,
		baseURL:         target.Endpoint.BaseURL,
		model:           req.Model,
		instructions:    req.Instructions,
		toolsJSON:       string(toolsRaw),
		maxOutputTokens: req.MaxOutputTokens,
		includeJSON:     string(includeRaw),
		reasoningEffort: req.Reasoning.Effort,
		reasoningSum:    req.Reasoning.Summary,
		serviceTier:     req.ServiceTier,
		promptCacheKey:  req.PromptCacheKey,
		temperatureKey:  tempKey,
	}
}

// extractStrictWSIncrementalDelta returns suffix D when currentInput == previousInput ++ previousOutput ++ D
// item-by-item and D is non-empty; otherwise returns nil to force a full request.
func extractStrictWSIncrementalDelta(previousInput, previousOutput, currentInput []jsontext.Value) []jsontext.Value {
	prefixSize := len(previousInput) + len(previousOutput)
	if len(currentInput) <= prefixSize {
		return nil
	}
	for i, prev := range previousInput {
		if !canonicalJSONEqual(prev, currentInput[i]) {
			return nil
		}
	}
	for i, prev := range previousOutput {
		if !canonicalJSONEqual(prev, currentInput[len(previousInput)+i]) {
			return nil
		}
	}
	return slices.Clone(currentInput[prefixSize:])
}

func canonicalJSONEqual(a, b jsontext.Value) bool {
	ca := jsontext.Value(bytes.Clone(a))
	cb := jsontext.Value(bytes.Clone(b))
	if err := ca.Canonicalize(); err != nil {
		return false
	}
	if err := cb.Canonicalize(); err != nil {
		return false
	}
	return bytes.Equal(ca, cb)
}

func encodeResponsesWSFrame(req openAIResponsesRequest) ([]byte, error) {
	frame := responsesWSCreateFrame{
		Type:                   responsesWSCreateType,
		openAIResponsesRequest: req,
	}
	return json.Marshal(frame)
}

func (e *Executor) tryStreamResponsesWebSocket(
	ctx context.Context,
	target domain.ResolvedTarget,
	req llm.StreamRequest,
	fullReq openAIResponsesRequest,
	onEvent func(llm.StreamEvent) error,
) (llm.StreamResult, bool, error) {
	if !e.responsesWebSocketAllowed(target) || e.wsSessions == nil {
		return llm.StreamResult{}, false, nil
	}
	wsURL, err := buildResponsesWebSocketURL(target.Endpoint.BaseURL)
	if err != nil {
		return llm.StreamResult{}, false, nil
	}
	sess := e.wsSessions.getOrCreate(req.ResponsesSessionKey)
	sess.mu.Lock()
	defer sess.mu.Unlock()
	sess.lastUsed = time.Now()
	if sess.disabled {
		return llm.StreamResult{}, false, nil
	}
	scope := buildResponsesWSScope(target, fullReq)
	sess.reconcileScopeLocked(scope)

	for attempt := range 2 {
		res, handled, retryFull, attemptErr := e.runWSAttemptLocked(ctx, sess, target, wsURL, scope, req, fullReq, attempt, onEvent)
		if retryFull {
			continue
		}
		return res, handled, attemptErr
	}
	return llm.StreamResult{}, false, nil
}

func (s *responsesWSSession) reconcileScopeLocked(scope responsesWSScope) {
	if s.conn == nil || s.scope == scope {
		return
	}
	if s.scope.endpointDigest != scope.endpointDigest || s.scope.baseURL != scope.baseURL {
		s.closeConnLocked()
		return
	}
	s.clearBaselineLocked()
}

func (e *Executor) ensureWSConnectionLocked(
	ctx context.Context,
	sess *responsesWSSession,
	target domain.ResolvedTarget,
	wsURL string,
	scope responsesWSScope,
) (bool, bool, error) {
	if sess.conn != nil {
		return true, true, nil
	}
	conn, disable, dialErr := e.dialResponsesWebSocket(ctx, target, wsURL)
	if dialErr != nil {
		if ctx.Err() != nil {
			return false, true, ctx.Err()
		}
		if disable {
			sess.disabled = true
		}
		return false, false, nil
	}
	sess.conn = conn
	sess.scope = scope
	sess.clearBaselineLocked()
	return false, true, nil
}

func (e *Executor) runWSAttemptLocked(
	ctx context.Context,
	sess *responsesWSSession,
	target domain.ResolvedTarget,
	wsURL string,
	scope responsesWSScope,
	req llm.StreamRequest,
	fullReq openAIResponsesRequest,
	attempt int,
	onEvent func(llm.StreamEvent) error,
) (llm.StreamResult, bool, bool, error) {
	reused, connected, connErr := e.ensureWSConnectionLocked(ctx, sess, target, wsURL, scope)
	if !connected || connErr != nil {
		return llm.StreamResult{}, connErr != nil, false, connErr
	}
	wireReq, usedIncremental := sess.selectWSWireRequestLocked(reused, scope, fullReq)
	payload, encErr := encodeResponsesWSFrame(wireReq)
	if encErr != nil || len(payload) > responsesWSMaxMessageBytes {
		return llm.StreamResult{}, false, false, encErr
	}
	start := time.Now()
	if writeErr := e.writeWSFrame(ctx, sess.conn, payload); writeErr != nil {
		sess.closeConnLocked()
		if ctx.Err() != nil {
			return llm.StreamResult{}, true, false, ctx.Err()
		}
		return llm.StreamResult{}, false, false, writeErr
	}
	res, state, streamErr := e.readResponsesWSStream(ctx, sess.conn, req.Model, start, onEvent)
	if streamErr == nil {
		sess.recordWSBaselineLocked(scope, target.Capabilities, fullReq.Input, customToolNames(fullReq.Tools), state)
		return res, true, false, nil
	}
	if shouldRetryWSFullRequest(usedIncremental, attempt, state.responseStarted, streamErr) {
		sess.clearBaselineLocked()
		return llm.StreamResult{}, false, true, streamErr
	}
	sess.closeConnLocked()
	return res, true, false, streamErr
}

func shouldRetryWSFullRequest(usedIncremental bool, attempt int, responseStarted bool, err error) bool {
	return usedIncremental && attempt == 0 && !responseStarted && isResponsesMissingContinuationError(err)
}

func (s *responsesWSSession) selectWSWireRequestLocked(reused bool, scope responsesWSScope, fullReq openAIResponsesRequest) (openAIResponsesRequest, bool) {
	if !reused || s.lastResponseID == "" || s.scope != scope {
		return fullReq, false
	}
	delta := extractStrictWSIncrementalDelta(s.lastInput, s.lastOutput, fullReq.Input)
	if len(delta) == 0 {
		return fullReq, false
	}
	wireReq := fullReq
	wireReq.PreviousResponseID = s.lastResponseID
	wireReq.Input = delta
	return wireReq, true
}

func customToolNames(tools []responsesToolDef) map[string]bool {
	var names map[string]bool
	for _, t := range tools {
		if t.Type == wireTypeCustom && t.Name != "" {
			if names == nil {
				names = make(map[string]bool)
			}
			names[t.Name] = true
		}
	}
	return names
}

func (s *responsesWSSession) recordWSBaselineLocked(scope responsesWSScope, caps llm.ProviderCapabilities, fullInput []jsontext.Value, customTools map[string]bool, state *responsesStreamState) {
	if state.responseID == "" || len(state.terminalItems) == 0 {
		s.clearBaselineLocked()
		return
	}
	encodedOut, err := encodeResponsesOutputBaseline(caps, customTools, state.terminalItems)
	if err != nil || len(encodedOut) == 0 {
		s.clearBaselineLocked()
		return
	}
	s.scope = scope
	s.lastInput = slices.Clone(fullInput)
	s.lastOutput = encodedOut
	s.lastResponseID = state.responseID
}

func (e *Executor) writeWSFrame(ctx context.Context, conn *websocket.Conn, payload []byte) error {
	writeCtx, cancel := context.WithTimeout(ctx, e.headerTimeout)
	defer cancel()
	return conn.Write(writeCtx, websocket.MessageText, payload)
}

func (e *Executor) dialResponsesWebSocket(ctx context.Context, target domain.ResolvedTarget, wsURL string) (*websocket.Conn, bool, error) {
	timeout := min(e.headerTimeout, responsesWSHandshakeTimeout)
	if timeout <= 0 {
		timeout = responsesWSHandshakeTimeout
	}
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	hdr := make(http.Header)
	for k, v := range openAIHeaders(target) {
		if v != "" {
			hdr.Set(k, v)
		}
	}
	hdr.Set(responsesWebSocketBetaHeader, responsesWebSocketBetaValue)

	conn, resp, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPClient: e.httpClient(target.Endpoint.IsCustomBaseURL),
		HTTPHeader: hdr,
	})
	if err != nil {
		disable := resp != nil && shouldDisableWSOnHandshakeStatus(resp.StatusCode)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, disable, err
	}
	conn.SetReadLimit(responsesWSMaxMessageBytes)
	return conn, false, nil
}

func shouldDisableWSOnHandshakeStatus(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound,
		http.StatusMethodNotAllowed, http.StatusUpgradeRequired, http.StatusNotImplemented,
		http.StatusOK:
		return true
	default:
		return false
	}
}

func isResponsesMissingContinuationError(err error) bool {
	pe, ok := errors.AsType[*llm.ProtocolError](err)
	if !ok || pe == nil || pe.OutcomeUncertain {
		return false
	}
	code := strings.ToLower(strings.TrimSpace(pe.Code))
	param := strings.ToLower(strings.TrimSpace(pe.ErrorParam))
	msg := strings.ToLower(strings.TrimSpace(pe.Message))
	if strings.Contains(code, "previous_response_not_found") || code == "invalid_previous_response_id" {
		return true
	}
	return param == "previous_response_id" || strings.Contains(msg, "previous_response_id")
}

func (e *Executor) readResponsesWSStream(
	ctx context.Context,
	conn *websocket.Conn,
	model string,
	start time.Time,
	onEvent func(llm.StreamEvent) error,
) (llm.StreamResult, *responsesStreamState, error) {
	state := newResponsesStreamState(llm.ProtocolResponses)
	var ttft time.Duration
	seenFirst := false
	progress := func() {
		if !seenFirst {
			ttft = time.Since(start)
			seenFirst = true
		}
	}
	for {
		readCtx, cancel := context.WithTimeout(ctx, e.streamIdleTimeout)
		msgType, data, err := conn.Read(readCtx)
		timedOut := err != nil && ctx.Err() == nil && errors.Is(readCtx.Err(), context.DeadlineExceeded)
		cancel()
		if err != nil {
			res := llm.StreamResult{Model: model, Usage: state.usage, TTFT: ttft, Elapsed: time.Since(start)}
			return res, state, classifyStreamFailure(ctx, llm.ProtocolResponses, err, timedOut, true)
		}
		if msgType != websocket.MessageText {
			res := llm.StreamResult{Model: model, Usage: state.usage, TTFT: ttft, Elapsed: time.Since(start)}
			return res, state, protocolViolationError(llm.ProtocolResponses, "unexpected binary websocket frame", true)
		}
		trimmed := strings.TrimSpace(string(data))
		if trimmed == "" {
			continue
		}
		handleErr := state.handleEvent(sse.Event{Data: trimmed}, progress, onEvent)
		if handleErr != nil {
			res := llm.StreamResult{Model: model, Usage: state.usage, TTFT: ttft, Elapsed: time.Since(start)}
			if errors.Is(handleErr, errStreamDone) {
				res.FinishReason = state.finishReason
				return res, state, nil
			}
			return res, state, classifyStreamFailure(ctx, llm.ProtocolResponses, handleErr, false, state.responseStarted)
		}
	}
}

func encodeResponsesOutputBaseline(caps llm.ProviderCapabilities, customTools map[string]bool, items []llm.InputItem) ([]jsontext.Value, error) {
	out := make([]jsontext.Value, 0, len(items))
	customCallIDs := make(map[string]bool)
	for _, item := range items {
		encoded, include, err := encodeOneResponsesItem(llm.ProtocolResponses, caps, item, customTools, customCallIDs)
		if err != nil {
			return nil, err
		}
		if include {
			out = append(out, encoded)
		}
	}
	return out, nil
}

func newResponsesStreamState(protocol llm.Protocol) *responsesStreamState {
	return &responsesStreamState{
		protocol:          protocol,
		callByItemID:      make(map[string]responsesCallMeta),
		callByOutputIndex: make(map[int]responsesCallMeta),
		callByCallID:      make(map[string]responsesCallMeta),
		previewSlots:      newPreviewSlotAllocator(),
		reasoningPreviews: make(map[int]*reasoningOutputPreview),
		doneByIndex:       make(map[int]llm.InputItem),
		doneRawByIndex:    make(map[int]jsontext.Value),
		seenCallIDs:       make(map[string]struct{}),
	}
}

// CompactRemoteV2 executes one OpenAI Responses remote_v2 compaction call and returns
// the encrypted compaction artifact for same-origin replay.
func (e *Executor) CompactRemoteV2(
	ctx context.Context,
	target domain.ResolvedTarget,
	req llm.StreamRequest,
) (llm.RemoteCompactionResult, error) {
	openAIReq, model, err := e.buildRemoteCompactionV2Request(target, req)
	if err != nil {
		return llm.RemoteCompactionResult{}, err
	}
	headers := openAIHeaders(target)
	headers[headerCodexBetaFeatures] = remoteCompactionV2Feature

	start := time.Now()
	resp, err := e.doJSONPost(ctx, target, responsesURL(target.Endpoint.BaseURL, "/responses"), headers, openAIReq, false)
	if err != nil {
		return llm.RemoteCompactionResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	return e.collectRemoteCompactionV2Stream(ctx, resp, model, start)
}

func (e *Executor) buildRemoteCompactionV2Request(target domain.ResolvedTarget, req llm.StreamRequest) (openAIResponsesRequest, string, error) {
	if target.Endpoint.Protocol != llm.ProtocolResponses {
		return openAIResponsesRequest{}, "", apperrProtocolUnsupportedCompact()
	}
	if err := checkStreamCapabilities(target.Capabilities, req); err != nil {
		return openAIResponsesRequest{}, "", err
	}
	normReq, err := validateAndNormalizeStreamRequest(target.Endpoint.Protocol, req)
	if err != nil {
		return openAIResponsesRequest{}, "", err
	}
	if err = e.checkTargetURL(target); err != nil {
		return openAIResponsesRequest{}, "", err
	}
	normReq.Model, err = validateNonEmptyModel(normReq.Model, target)
	if err != nil {
		return openAIResponsesRequest{}, "", err
	}
	payload, err := buildResponsesRequest(llm.ProtocolResponses, target.Capabilities, normReq)
	if err != nil {
		return openAIResponsesRequest{}, "", err
	}
	openAIReq, ok := payload.(openAIResponsesRequest)
	if !ok {
		return openAIResponsesRequest{}, "", apperrProtocolUnsupportedCompact()
	}
	trigger, err := marshalRequestJSON(map[string]string{wireKeyType: wireTypeCompactionTrigger})
	if err != nil {
		return openAIResponsesRequest{}, "", err
	}
	openAIReq.Input = append(slices.Clip(openAIReq.Input), trigger)
	return openAIReq, normReq.Model, nil
}

func (c *remoteCompactionCollector) handleEvent(ev sse.Event, progress streamProgress) error {
	if ev.Data == sseDoneToken {
		return nil
	}
	var msg responsesSSEPayload
	if err := json.Unmarshal([]byte(ev.Data), &msg); err != nil {
		return err
	}
	eventType := cmp.Or(msg.Type, ev.Type)
	if progress != nil && (eventType == wireEventOutputItemDone || eventType == wireEventResponseCompleted) {
		progress()
	}
	if isResponsesErrorPayload(eventType, msg) {
		st := &responsesStreamState{protocol: llm.ProtocolResponses, responseStarted: c.responseStarted || msg.hasOutput()}
		return st.buildStreamProtocolError(msg)
	}
	c.responseStarted = true
	return c.applyEvent(eventType, msg)
}

func (c *remoteCompactionCollector) applyEvent(eventType string, msg responsesSSEPayload) error {
	switch eventType {
	case wireEventOutputItemDone:
		var wi responsesWireItem
		if json.Unmarshal(msg.Item, &wi) == nil && wi.Type == wireTypeCompaction {
			c.compactionCount++
			if c.encrypted == "" && strings.TrimSpace(wi.EncryptedContent) != "" {
				c.compactionID = wi.ID
				c.encrypted = wi.EncryptedContent
			}
		}
	case wireEventResponseCompleted:
		if msg.Response != nil && msg.Response.Usage != nil {
			c.usage = mapResponsesUsage(msg.Response.Usage)
		}
		if msg.Error != nil {
			return protocolViolationError(llm.ProtocolResponses, terminalErrorDetail(eventType, "", msg.Error), true)
		}
		if msg.Response != nil && msg.Response.Error != nil {
			st := &responsesStreamState{protocol: llm.ProtocolResponses, responseStarted: true}
			return st.buildStreamProtocolError(msg)
		}
		c.completed = true
		return errStreamDone
	case wireEventResponseIncomplete:
		return protocolViolationError(llm.ProtocolResponses, "remote_v2 compaction ended incomplete", true)
	}
	return nil
}

func (e *Executor) collectRemoteCompactionV2Stream(
	ctx context.Context,
	resp *http.Response,
	model string,
	start time.Time,
) (llm.RemoteCompactionResult, error) {
	var c remoteCompactionCollector
	handle := func(ev sse.Event, progress streamProgress, _ func(llm.StreamEvent) error) error {
		return c.handleEvent(ev, progress)
	}
	_, done, streamErr := e.readSSEStream(ctx, llm.ProtocolResponses, resp.Body, start, &c.responseStarted, handle, nil)
	if streamErr != nil {
		return llm.RemoteCompactionResult{}, streamErr
	}
	if !done && !c.completed && c.compactionCount == 0 {
		return llm.RemoteCompactionResult{}, streamTruncatedError(llm.ProtocolResponses, "remote_v2 compaction stream ended without compaction output")
	}
	if c.compactionCount != 1 || strings.TrimSpace(c.encrypted) == "" {
		return llm.RemoteCompactionResult{}, protocolViolationError(llm.ProtocolResponses, fmt.Sprintf("remote_v2 compaction expected 1 valid compaction item, got %d", c.compactionCount), true)
	}
	return llm.RemoteCompactionResult{
		ID:               c.compactionID,
		EncryptedContent: c.encrypted,
		Model:            model,
		Usage:            c.usage,
		Elapsed:          time.Since(start),
	}, nil
}

func apperrProtocolUnsupportedCompact() error {
	return &llm.ProtocolError{
		Protocol: llm.ProtocolResponses,
		Code:     "remote_compaction_unsupported",
		Message:  "remote_v2 compaction requires OpenAI Responses protocol",
	}
}
