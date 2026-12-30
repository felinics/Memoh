package integration_test

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/wire"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const externalDocument = "https://media.example/document.pdf"

type migrationTarget struct {
	name                 string
	providerID           llm.ProviderID
	protocol             llm.Protocol
	model                string
	baseURL              string
	systemForDeveloper   bool
	thinkingBudgetTokens int
	contextWindow        int64
	supportsVision       bool
	effort               *llm.ModelEffort
	caps                 llm.ProviderCapabilities
	stateful             bool
}

type capturedWireRequest struct {
	path string
	body []byte
}

type wireDoc struct {
	Store    *bool            `json:"store"`
	PrevID   jsontext.Value   `json:"previous_interaction_id"`
	Input    []jsontext.Value `json:"input"`
	Messages []jsontext.Value `json:"messages"`
	Thinking *struct {
		BudgetTokens int `json:"budget_tokens"`
	} `json:"thinking"`
}

type wirePart struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	Signature string `json:"signature"`
	File      *struct {
		Data string `json:"file_data"`
		Name string `json:"filename"`
	} `json:"file"`
}

type wireElem struct {
	Role    string         `json:"role"`
	Content jsontext.Value `json:"content"`
	raw     jsontext.Value
	parts   []wirePart
	text    string
}

type migrationRig struct {
	t        *testing.T
	pool     db.TenantTransactor
	store    *store.Store
	server   *httptest.Server
	executor *wire.Executor
	mu       sync.Mutex
	requests []capturedWireRequest
}

type migrationResolver struct {
	rig     *migrationRig
	targets map[llm.ProviderID]migrationTarget
	bindErr error
}

type migrationBound struct {
	resolver *migrationResolver
	target   migrationTarget
}

func newMigrationRig(t *testing.T) *migrationRig {
	t.Helper()
	_, pools, st := openTestEnv(t)
	rig := &migrationRig{t: t, pool: pools.App, store: st}
	rig.server = httptest.NewServer(http.HandlerFunc(rig.serveSSE))
	t.Cleanup(rig.server.Close)
	rig.executor = wire.NewExecutor(wire.Options{HTTPClient: rig.server.Client(), AllowInsecureCustomBaseURL: true})
	return rig
}

func (r *migrationRig) serveSSE(w http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		r.t.Errorf("read wire body: %v", err)
	}
	r.mu.Lock()
	r.requests = append(r.requests, capturedWireRequest{path: req.URL.Path, body: body})
	r.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	switch req.URL.Path {
	case "/v1/responses":
		_, _ = fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_mig\"}}\n\nevent: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_mig\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_mig\",\"status\":\"completed\"}}\n\n")
	case "/v1/chat/completions":
		_, _ = fmt.Fprint(w, "data: {\"id\":\"chat_mig\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	case "/v1/messages":
		_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"ok\"}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	case "/v1beta/interactions":
		_, _ = fmt.Fprint(w, "event: interaction.created\ndata: {\"event_type\":\"interaction.created\",\"interaction\":{\"id\":\"int_mig\"}}\n\nevent: step.start\ndata: {\"event_type\":\"step.start\",\"index\":0,\"step\":{\"type\":\"model_output\",\"content\":[{\"type\":\"text\",\"text\":\"ok\"}]}}\n\nevent: step.stop\ndata: {\"event_type\":\"step.stop\",\"index\":0}\n\nevent: interaction.completed\ndata: {\"event_type\":\"interaction.completed\",\"interaction\":{\"id\":\"int_mig\",\"status\":\"completed\"}}\n\n")
	default:
		http.NotFound(w, req)
	}
}

func (r *migrationRig) clearRequests() {
	r.mu.Lock()
	r.requests = nil
	r.mu.Unlock()
}

func (r *migrationRig) captured() []capturedWireRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.requests)
}

func (r *migrationRig) allTargets() ([]migrationTarget, map[string]migrationTarget) {
	apiBase := r.server.URL + "/v1"
	mk := func(name string, proto llm.Protocol, model string, caps llm.ProviderCapabilities) migrationTarget {
		base := apiBase
		if proto == llm.ProtocolMessages || proto == llm.ProtocolGeminiInteractions {
			base = r.server.URL
		}
		return migrationTarget{name: name, providerID: llm.NewProviderID(), protocol: proto, model: model, baseURL: base, contextWindow: 256000, supportsVision: true, caps: caps}
	}
	openai := mk("openai", llm.ProtocolResponses, "gpt-5.4", llm.CapabilitiesFor(llm.ResponsesConfig{}))
	openai.contextWindow = 1000000
	deepseek := mk("deepseek", llm.ProtocolDeepSeekResponses, "deepseek-reasoner", llm.CapabilitiesFor(llm.DeepSeekResponses("deepseek-reasoner")))
	deepseek.supportsVision = false
	deepseek.effort = &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh}, DefaultLevel: llm.ReasoningEffortHigh}
	chatDev := mk("chat_dev", llm.ProtocolChatCompletions, "chat-dev", llm.CapabilitiesFor(llm.ChatCompletionsConfig{BaseURL: apiBase}))
	chatSys := mk("chat_sys", llm.ProtocolChatCompletions, "chat-sys", llm.CapabilitiesFor(llm.ChatCompletionsConfig{BaseURL: apiBase, SystemForDeveloper: true}))
	chatSys.systemForDeveloper = true
	anthropic := mk("anthropic", llm.ProtocolMessages, "claude-sonnet", llm.CapabilitiesFor(llm.MessagesConfig{}))
	anthropic.thinkingBudgetTokens = 4096
	gemini := mk("gemini", llm.ProtocolGeminiInteractions, "gemini-2.5-flash", llm.CapabilitiesFor(llm.GeminiInteractionsConfig{}))
	gemini.stateful = true
	list := []migrationTarget{openai, deepseek, chatDev, chatSys, anthropic, gemini}
	byName := make(map[string]migrationTarget, len(list))
	for _, mt := range list {
		byName[mt.name] = mt
	}
	return list, byName
}

func (mt migrationTarget) endpoint() domain.ResolvedEndpoint {
	return domain.ResolvedEndpoint{Protocol: mt.protocol, BaseURL: mt.baseURL, IsCustomBaseURL: true, DefaultModel: mt.model}
}

func (mt migrationTarget) profile() llm.ModelProfile {
	return llm.ModelProfile{
		Protocol: mt.protocol, Stateful: mt.stateful, EndpointDigest: mt.endpoint().EndpointDigest(),
		Model:        llm.ModelSpec{ID: mt.model, ContextWindow: new(mt.contextWindow), SupportsTools: new(true), SupportsReasoning: new(true), SupportsVision: new(mt.supportsVision), Effort: mt.effort},
		Capabilities: mt.caps, Compaction: llm.CompactionStrategy{Mode: llm.CompactionStrategyAuto},
	}
}

func (mt migrationTarget) requestLog() domain.ProviderRequestLogPayload {
	return domain.ProviderRequestLogPayload{ProviderID: mt.providerID, Protocol: mt.protocol, Model: mt.model, EndpointDigest: mt.endpoint().EndpointDigest()}
}

func (mt migrationTarget) changes() domain.SettingsChanges {
	ch := domain.SettingsChanges{Provider: &domain.ProviderSelection{ID: mt.providerID, Protocol: mt.protocol}, Model: new(mt.model)}
	if mt.thinkingBudgetTokens > 0 {
		ch.ThinkingBudgetTokens = new(mt.thinkingBudgetTokens)
	}
	return ch
}

func (r *migrationRig) resolver(targets ...migrationTarget) *migrationResolver {
	byID := make(map[llm.ProviderID]migrationTarget, len(targets))
	for _, mt := range targets {
		byID[mt.providerID] = mt
	}
	return &migrationResolver{rig: r, targets: byID}
}

func (m *migrationResolver) BindModel(_ context.Context, _ uuid.UUID, providerID llm.ProviderID, model string) (llm.BoundModel, error) {
	if m.bindErr != nil {
		return nil, m.bindErr
	}
	if mt, ok := m.targets[providerID]; ok && mt.model == model {
		return migrationBound{resolver: m, target: mt}, nil
	}
	return nil, fmt.Errorf("unexpected bind %s %q", providerID, model)
}

func (b migrationBound) Profile() llm.ModelProfile { return b.target.profile() }

func (b migrationBound) Stream(ctx context.Context, req llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error) {
	return b.resolver.rig.executor.Stream(ctx, domain.ResolvedTarget{
		ProviderID: b.target.providerID, Credential: spi.NoCredential(), Capabilities: b.target.caps, Endpoint: b.target.endpoint(),
	}, req, onEvent)
}

func (r *migrationRig) seedSession(initial migrationTarget, opening ...domain.CommitPayload) *providerPGSession {
	r.t.Helper()
	sess := &providerPGSession{
		t: r.t, pool: r.pool, store: r.store, tenantID: uuid.NewV7(), sessionID: public.NewSessionID(),
		settings: domain.LlmSettingsSnapshotPayload{
			ProviderID: initial.providerID, Protocol: initial.protocol, Model: initial.model, ThinkingBudgetTokens: initial.thinkingBudgetTokens,
			Cwd: &domain.WorkspaceCwd{EnvironmentID: "env_local", Path: "/workspace"},
		},
		caps: initial.caps, lastIdx: 1,
	}
	sess.seed(opening...)
	return sess
}

func (r *migrationRig) openMachine(s *providerPGSession, resolver llm.ModelResolver, resolveMedia func(context.Context, uuid.UUID, []string) (map[string]string, error)) domain.AgentStateMachine {
	r.t.Helper()
	m, err := statemachine.New(domain.ProviderTurn{
		TenantID: s.tenantID, SessionID: s.sessionID, Fence: s.fence,
		Tools:        []llm.ToolDefinition{{Name: "lookup", Parameters: jsontext.Value(`{"type":"object"}`)}},
		ResolveMedia: resolveMedia,
	}, r.pool, r.store, resolver, nil)
	if err != nil {
		r.t.Fatalf("open state machine: %v", err)
	}
	return m
}

func (r *migrationRig) requestAfterReopen(t *testing.T, s *providerPGSession, resolver llm.ModelResolver, resolveMedia func(context.Context, uuid.UUID, []string) (map[string]string, error)) (domain.AgentState, capturedWireRequest) {
	t.Helper()
	r.clearRequests()
	s.lastIdx = s.snapshot().Session.HeadCommitIndex
	state, _ := s.readGroup(r.openMachine(s, resolver, resolveMedia).RequestLLM(t.Context(), nil))
	reqs := r.captured()
	if len(reqs) != 1 {
		t.Fatalf("one successful turn dispatched %d requests", len(reqs))
	}
	return state, reqs[0]
}

func (r *migrationRig) assertAtomicReject(t *testing.T, s *providerPGSession, before observedTurn, idx int64, err error, wantCode string) {
	t.Helper()
	requirePrecondition(t, err, wantCode)
	assertUnchanged(t, before, s.snapshot())
	if idx != 0 || len(r.captured()) != 0 {
		t.Fatalf("rejected switch committed or dispatched: idx=%d reqs=%d", idx, len(r.captured()))
	}
}

func appendClosedAnswer(s *providerPGSession, src migrationTarget, text string) {
	s.t.Helper()
	s.appendParts(domain.AssistantFinalPayload{Parts: userInput(text).Parts}, domain.CompletedSuccessPayload{}, src.requestLog())
}

func appendMigrationToolTurn(s *providerPGSession, src migrationTarget, callID, argsTok, resTok string, withSignedThinking bool) {
	s.t.Helper()
	call := domain.PendingToolCall{InstanceID: domain.NewToolInstanceID(), CallID: callID, Name: "lookup", Arguments: jsontext.Value(`{"q":"` + argsTok + `"}`)}
	var lead domain.CommitPayload = domain.AssistantCommentaryPayload{Parts: userInput("checking").Parts}
	if withSignedThinking && src.protocol == llm.ProtocolMessages {
		lead = domain.ReasoningPayload{Protocol: src.protocol, VisibleText: "plan", Signature: "sig_valid"}
	}
	s.appendParts(lead, domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}, src.requestLog())
	if err := s.pool.WithinTenantTx(s.t.Context(), s.tenantID, nil, func(ctx context.Context, tx db.Tx) error {
		_, err := s.store.CompleteToolCall(ctx, tx, store.CompleteToolCallParams{TenantID: s.tenantID, SessionID: s.sessionID, Fence: s.fence, ExpectedCall: call, Result: domain.ToolResult{Output: jsontext.Value(`"` + resTok + `"`)}})
		return err
	}); err != nil {
		s.t.Fatal(err)
	}
}

func decodeWire(t *testing.T, raw string) (wireDoc, []wireElem) {
	t.Helper()
	var doc wireDoc
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("invalid outbound JSON: %v", err)
	}
	rawElems := slices.Concat(doc.Input, doc.Messages)
	elems := make([]wireElem, len(rawElems))
	for i, r := range rawElems {
		el := &elems[i]
		if err := json.Unmarshal(r, el); err != nil {
			t.Fatalf("invalid wire item %d: %v", i, err)
		}
		el.raw = r
		switch el.Content.Kind() {
		case '"':
			if err := json.Unmarshal(el.Content, &el.text); err != nil {
				t.Fatal(err)
			}
		case '[':
			if err := json.Unmarshal(el.Content, &el.parts); err != nil {
				t.Fatal(err)
			}
		default:
		}
	}
	return doc, elems
}

func assertValidWirePayload(t *testing.T, dst migrationTarget, req capturedWireRequest) string {
	t.Helper()
	raw := string(req.body)
	doc, elems := decodeWire(t, raw)
	switch dst.protocol {
	case llm.ProtocolResponses, llm.ProtocolDeepSeekResponses:
		if req.path != "/v1/responses" || len(doc.Input) == 0 {
			t.Fatalf("%s: invalid responses request on %s: %s", dst.name, req.path, raw)
		}
		if dst.protocol == llm.ProtocolResponses && (doc.Store == nil || *doc.Store) {
			t.Fatalf("%s: responses request must set store=false: %s", dst.name, raw)
		}
		if dst.protocol == llm.ProtocolDeepSeekResponses && (strings.Contains(raw, `"encrypted_content"`) || strings.Contains(raw, `"input_file"`) || strings.Contains(raw, `"signature"`)) {
			t.Fatalf("%s: forbidden field in DeepSeek request: %s", dst.name, raw)
		}
	case llm.ProtocolChatCompletions:
		if req.path != "/v1/chat/completions" || len(doc.Messages) == 0 {
			t.Fatalf("%s: invalid chat request on %s: %s", dst.name, req.path, raw)
		}
		if dst.systemForDeveloper && slices.ContainsFunc(elems, func(e wireElem) bool { return e.Role == "developer" }) {
			t.Fatalf("%s: developer role leaked with SystemForDeveloper=true: %s", dst.name, raw)
		}
	case llm.ProtocolMessages:
		if req.path != "/v1/messages" || len(doc.Messages) == 0 || elems[0].Role != "user" {
			t.Fatalf("%s: invalid messages request on %s: %s", dst.name, req.path, raw)
		}
		if dst.thinkingBudgetTokens > 0 {
			if doc.Thinking == nil || doc.Thinking.BudgetTokens != dst.thinkingBudgetTokens {
				t.Fatalf("%s: missing thinking budget: %s", dst.name, raw)
			}
			turnSigned := false
			for _, el := range elems {
				if el.Role == "user" {
					if slices.ContainsFunc(el.parts, func(p wirePart) bool { return p.Type != "tool_result" }) {
						turnSigned = false
					}
					continue
				}
				isThink := func(p wirePart) bool { return p.Type == "thinking" || p.Type == "redacted_thinking" }
				if first := slices.IndexFunc(el.parts, func(p wirePart) bool { return !isThink(p) }); first >= 0 && slices.ContainsFunc(el.parts[first:], isThink) {
					t.Fatalf("%s: thinking block outside assistant prefix: %s", dst.name, raw)
				}
				if len(el.parts) > 0 && (el.parts[0].Type == "redacted_thinking" || (el.parts[0].Type == "thinking" && el.parts[0].Signature != "")) {
					turnSigned = true
				}
				if !turnSigned && slices.ContainsFunc(el.parts, func(p wirePart) bool { return p.Type == "tool_use" }) {
					t.Fatalf("%s: bare tool_use without turn-leading signed thinking: %s", dst.name, raw)
				}
			}
		}
	case llm.ProtocolGeminiInteractions:
		if req.path != "/v1beta/interactions" || len(doc.PrevID) != 0 {
			t.Fatalf("%s: invalid interactions request on %s: %s", dst.name, req.path, raw)
		}
	default:
		t.Fatalf("%s: unexpected wire protocol %s", dst.name, dst.protocol)
	}
	return raw
}

func requireOrderedMarkers(t *testing.T, raw string, markers ...string) {
	t.Helper()
	last := -1
	for _, m := range markers {
		if c := strings.Count(raw, m); c != 1 {
			t.Fatalf("marker %q count = %d, want 1 in %s", m, c, raw)
		}
		if pos := strings.Index(raw, m); pos <= last {
			t.Fatalf("marker %q out of order (%d <= %d) in %s", m, pos, last, raw)
		} else {
			last = pos
		}
	}
}

func requireToolExchange(t *testing.T, raw, prefix, callID, argsTok, resTok string) {
	t.Helper()
	if c := strings.Count(raw, callID); c != 2 {
		t.Fatalf("callID %q count = %d, want 2 in %s", callID, c, raw)
	}
	// Match identities to enclosing events rather than object member order.
	requireOrderedMarkers(t, raw, prefix, argsTok, resTok)
	_, elems := decodeWire(t, raw)
	var pair []string
	for _, el := range elems {
		if strings.Contains(string(el.raw), callID) {
			pair = append(pair, string(el.raw))
		}
	}
	if len(pair) != 2 || !strings.Contains(pair[0], argsTok) || !strings.Contains(pair[1], resTok) {
		t.Fatalf("unpaired tool exchange %q: %s", callID, raw)
	}
}

func extractWireContent(t *testing.T, raw string) ([]wirePart, string) {
	t.Helper()
	_, elems := decodeWire(t, raw)
	var media []wirePart
	var b strings.Builder
	for _, el := range elems {
		b.WriteString(el.text)
		for _, p := range el.parts {
			switch p.Type {
			case "image", "input_image", "image_url", "file", "input_file", "document", "audio", "video":
				media = append(media, p)
			default:
				b.WriteString(p.Text)
			}
		}
		b.WriteByte('\n')
	}
	return media, b.String()
}

func assertOmittedMedia(t *testing.T, raw, kind string, expectedOmitted int, forbidden ...string) {
	t.Helper()
	media, content := extractWireContent(t, raw)
	if len(media) != 0 {
		t.Fatalf("omitted %s kept structured media part(s) %v: %s", kind, media, raw)
	}
	for _, tok := range forbidden {
		if strings.Contains(raw, tok) {
			t.Fatalf("omitted %s leaked %q: %s", kind, tok, raw)
		}
	}
	markers := make([]string, 0, expectedOmitted+2)
	markers = append(markers, "media_q_tok")
	for i := range expectedOmitted {
		markers = append(markers, fmt.Sprintf("media_end_%d", i))
	}
	markers = append(markers, "media_a_tok")
	requireOrderedMarkers(t, content, markers...)
	for i := range expectedOmitted {
		_, rest, _ := strings.Cut(content, markers[i])
		gap, _, _ := strings.Cut(rest, markers[i+1])
		// Quoted history wraps literal source markers with ASCII quotes, so
		// strip quotes and whitespace before checking the replacement gap.
		if strings.Trim(gap, " \t\r\n\"'") == "" {
			t.Fatalf("empty or missing %s placeholder between %s and %s: %q", kind, markers[i], markers[i+1], content)
		}
	}
}

func TestProviderMigrationAllProtocolPairs(t *testing.T) {
	rig := newMigrationRig(t)
	targets, _ := rig.allTargets()
	resolver := rig.resolver(targets...)
	for _, src := range targets {
		for _, dst := range targets {
			if src.name == dst.name {
				continue
			}
			for _, mode := range []string{"closed-turn", "mid-turn-tool"} {
				t.Run(src.name+"_to_"+dst.name+"/"+mode, func(t *testing.T) {
					s := rig.seedSession(src, userInput("q0_tok"))
					s.t = t
					if mode == "closed-turn" {
						appendClosedAnswer(s, src, "a0_tok")
						s.appendParts(userInput("q1_tok"))
					} else {
						appendMigrationToolTurn(s, src, "cid_tok", "arg_tok", "res_tok", src.protocol == llm.ProtocolMessages)
					}
					if _, err := rig.openMachine(s, resolver, nil).Configure(t.Context(), dst.changes(), new(true)); err != nil {
						t.Fatalf("configure %s -> %s (%s): %v", src.name, dst.name, mode, err)
					}
					state, req := rig.requestAfterReopen(t, s, resolver, nil)
					if state.Stage != domain.StateStageCompletedSuccess {
						t.Fatalf("unexpected stage %s", state.Stage)
					}
					raw := assertValidWirePayload(t, dst, req)
					if mode == "closed-turn" {
						requireOrderedMarkers(t, raw, "q0_tok", "a0_tok", "q1_tok")
					} else {
						requireToolExchange(t, raw, "q0_tok", "cid_tok", "arg_tok", "res_tok")
					}
				})
			}
		}
	}
}

func TestProviderMigrationMultiHopChain(t *testing.T) {
	rig := newMigrationRig(t)
	targets, byName := rig.allTargets()
	resolver := rig.resolver(targets...)
	chain := []string{"openai", "anthropic", "gemini", "chat_sys", "deepseek", "chat_dev", "openai", "gemini"}
	s := rig.seedSession(byName[chain[0]], userInput("hop-0-q"))
	appendClosedAnswer(s, byName[chain[0]], "hop-0-a")
	markers := []string{"hop-0-q", "hop-0-a"}
	for i := 1; i < len(chain); i++ {
		dst := byName[chain[i]]
		q := fmt.Sprintf("hop-%d-q", i)
		s.appendParts(userInput(q))
		markers = append(markers, q)
		if _, err := rig.openMachine(s, resolver, nil).Configure(t.Context(), dst.changes(), new(true)); err != nil {
			t.Fatalf("hop %d (%s): %v", i, dst.name, err)
		}
		if i == 3 {
			if _, err := rig.openMachine(s, resolver, nil).Compact(t.Context(), new(true)); err != nil {
				t.Fatalf("hop %d compact: %v", i, err)
			}
		}
		if state, req := rig.requestAfterReopen(t, s, resolver, nil); state.Stage != domain.StateStageCompletedSuccess {
			t.Fatalf("hop %d (%s): stage=%s", i, dst.name, state.Stage)
		} else {
			requireOrderedMarkers(t, assertValidWirePayload(t, dst, req), markers...)
		}
	}
}

func canReplayPart(dst migrationTarget, part domain.MessagePart, external bool) bool {
	if part.Type == domain.MessagePartTypeImage {
		return dst.supportsVision
	}
	if part.Type != domain.MessagePartTypeFile {
		return true
	}
	if strings.HasPrefix(part.MIMEType, "audio/") || strings.HasPrefix(part.MIMEType, "video/") {
		return dst.protocol == llm.ProtocolGeminiInteractions
	}
	return dst.protocol != llm.ProtocolDeepSeekResponses && (dst.protocol != llm.ProtocolChatCompletions || !external)
}

func documentQuestion() domain.UserMessagePayload {
	q := userInput("Read this document")
	q.Parts = append(q.Parts, domain.MessagePart{
		Type: domain.MessagePartTypeFile, Name: "document.pdf", MIMEType: "application/pdf", StorageKey: "private-key",
	})
	return q
}

func documentTurn(s *providerPGSession, value string, calls *int) domain.ProviderTurn {
	return domain.ProviderTurn{
		TenantID: s.tenantID, SessionID: s.sessionID, Fence: s.fence,
		ResolveMedia: func(_ context.Context, tenant uuid.UUID, keys []string) (map[string]string, error) {
			if tenant != s.tenantID || !slices.Equal(keys, []string{"private-key"}) {
				s.t.Fatalf("unexpected media lookup: %s %v", tenant, keys)
			}
			*calls++
			return map[string]string{"private-key": value}, nil
		},
	}
}

func TestProviderMigrationMultimodalCompatibility(t *testing.T) {
	const (
		extPDF    = "https://files.example/report.pdf"
		inlinePDF = "data:application/pdf;base64,JVBERi0xLjQK"
		signedPNG = "https://media.example/signed.png"
	)
	img := func(url, key string) domain.MessagePart {
		return domain.MessagePart{Type: domain.MessagePartTypeImage, URL: url, StorageKey: key, MIMEType: "image/png"}
	}
	file := func(name, mime, key, url string, meta jsontext.Value) domain.MessagePart {
		return domain.MessagePart{Type: domain.MessagePartTypeFile, Name: name, MIMEType: mime, StorageKey: key, URL: url, Metadata: meta}
	}
	meta := func(kind string) jsontext.Value {
		raw, err := json.Marshal(map[string]string{"media_type": kind})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	specs := []struct {
		name, src, dst, resolved string
		parts                    []domain.MessagePart
	}{
		{"image_deepseek", "openai", "deepseek", signedPNG, []domain.MessagePart{img("https://media.example/a.png", ""), img("", "img-key")}},
		{"pdf_ext_chat", "openai", "chat_dev", "", []domain.MessagePart{file("doc.pdf", "application/pdf", "", extPDF, nil)}},
		{"pdf_key_ext_chat", "gemini", "chat_dev", extPDF, []domain.MessagePart{file("stored.pdf", "application/pdf", "pdf-key", inlinePDF, nil)}},
		{"pdf_key_inline_chat", "gemini", "chat_dev", inlinePDF, []domain.MessagePart{file("stored.pdf", "application/pdf", "pdf-key", extPDF, nil)}},
		{"pdf_inline_deepseek", "openai", "deepseek", "", []domain.MessagePart{file("doc.pdf", "application/pdf", "", inlinePDF, nil)}},
		{"audio_non_gemini", "gemini", "openai", "", []domain.MessagePart{file("clip.mp3", "audio/mpeg", "", "https://media.example/clip.mp3", meta("audio"))}},
		{"video_non_gemini", "gemini", "anthropic", "", []domain.MessagePart{file("clip.mp4", "video/mp4", "", "https://media.example/clip.mp4", meta("video"))}},
	}
	rig := newMigrationRig(t)
	targets, byName := rig.allTargets()
	for _, sc := range specs {
		for _, closed := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/closed=%t", sc.name, closed), func(t *testing.T) {
				resolver, src, dst := rig.resolver(targets...), byName[sc.src], byName[sc.dst]
				question := userInput("media_q_tok")
				markers := []string{"media_q_tok"}
				var forbidden, expectedKeys []string
				preSupported, postSupported := true, true
				for i, part := range sc.parts {
					end := fmt.Sprintf("media_end_%d", i)
					question.Parts = append(question.Parts, part, domain.MessagePart{Type: domain.MessagePartTypeText, Text: end})
					markers = append(markers, end)
					preExt := part.StorageKey == "" && strings.HasPrefix(part.URL, "https://")
					if !canReplayPart(dst, part, preExt) {
						preSupported = false
					}
					resolvedURL := part.URL
					if part.StorageKey != "" {
						resolvedURL = sc.resolved
						expectedKeys = append(expectedKeys, part.StorageKey)
					}
					if !canReplayPart(dst, part, strings.HasPrefix(resolvedURL, "https://")) {
						postSupported = false
					}
					for _, tok := range []string{part.StorageKey, part.URL, part.Name, part.MIMEType, resolvedURL} {
						if tok != "" {
							forbidden = append(forbidden, tok)
						}
					}
				}
				slices.Sort(expectedKeys)
				expectedKeys = slices.Compact(expectedKeys)
				var (
					s        *providerPGSession
					cursorID string
				)
				if !closed && src.protocol == llm.ProtocolGeminiInteractions && len(expectedKeys) > 0 {
					s = rig.seedSession(src, userInput("media_prior_tok"))
					s.t = t
					if state, _ := rig.requestAfterReopen(t, s, resolver, nil); state.Stage != domain.StateStageCompletedSuccess {
						t.Fatalf("initial Gemini turn stage = %s", state.Stage)
					}
					cursor, ok := s.snapshot().Continuation.Payload.(domain.ContinuationGeminiPayload)
					if !ok || cursor.InteractionID == "" {
						t.Fatal("missing initial Gemini continuation")
					}
					cursorID = cursor.InteractionID
					forbidden = append(forbidden, cursorID)
					markers = slices.Insert(markers, 0, "media_prior_tok")
					s.appendParts(question)
				} else {
					s = rig.seedSession(src, question)
					s.t = t
				}
				if closed {
					appendClosedAnswer(s, src, "media_a_tok")
					markers = append(markers, "media_a_tok")
				}
				calls := 0
				var resolveMedia func(context.Context, uuid.UUID, []string) (map[string]string, error)
				if sc.resolved != "" {
					resolveMedia = func(_ context.Context, tenant uuid.UUID, keys []string) (map[string]string, error) {
						if tenant != s.tenantID || !slices.Equal(keys, expectedKeys) {
							t.Fatalf("unexpected media lookup: tenant=%s keys=%v want=%v", tenant, keys, expectedKeys)
						}
						calls++
						out := make(map[string]string, len(keys))
						for _, k := range keys {
							out[k] = sc.resolved
						}
						return out, nil
					}
				}
				rig.clearRequests()
				before := s.snapshot()
				idx, err := rig.openMachine(s, resolver, resolveMedia).Configure(t.Context(), dst.changes(), new(true))
				if preSupported && len(expectedKeys) > 0 && (calls == 0 || (postSupported && calls != 1)) {
					t.Fatalf("configuration media lookups = %d (pre=%t post=%t)", calls, preSupported, postSupported)
				}
				if !closed && !postSupported {
					rig.assertAtomicReject(t, s, before, idx, err, public.CodeInvalidInput)
					return
				}
				if err != nil {
					t.Fatalf("switch failed (closed=%t post=%t): %v", closed, postSupported, err)
				}
				if cursorID != "" {
					_, group := s.readGroup(idx, err)
					if _, ok := group[domain.CommitTypeContinuation].(domain.ContinuationInvalidPayload); !ok || group[domain.CommitTypeSnapshotLlmSettings] == nil || group[domain.CommitTypeResume] == nil || idx != before.Session.HeadCommitIndex+1 {
						t.Fatal("switch must retire the cursor and resume in the same settings commit")
					}
				}
				cfgCalls := calls
				state, req := rig.requestAfterReopen(t, s, resolver, resolveMedia)
				if state.Stage != domain.StateStageCompletedSuccess {
					t.Fatalf("cold replay did not settle: %s", state.Stage)
				}
				if closed && !preSupported && calls != 0 {
					t.Fatalf("expected zero ResolveMedia calls for pre-omitted media, got %d", calls)
				}
				if postSupported && len(expectedKeys) > 0 && calls != cfgCalls+1 {
					t.Fatalf("cold-reopen media lookups = %d->%d, want +1", cfgCalls, calls)
				}
				raw := assertValidWirePayload(t, dst, req)
				if postSupported {
					media, content := extractWireContent(t, raw)
					if len(media) != len(sc.parts) || media[0].Type != string(sc.parts[0].Type) || media[0].File == nil ||
						media[0].File.Data != sc.resolved || media[0].File.Name != sc.parts[0].Name || strings.Count(raw, sc.resolved) != 1 ||
						strings.Contains(raw, sc.parts[0].StorageKey) || (cursorID != "" && strings.Contains(raw, cursorID)) ||
						(sc.parts[0].URL != "" && sc.parts[0].URL != sc.resolved && strings.Contains(raw, sc.parts[0].URL)) {
						t.Fatalf("allowed media invalid (parts=%v): %s", media, raw)
					}
					requireOrderedMarkers(t, content, markers...)
					return
				}
				assertOmittedMedia(t, raw, string(sc.parts[0].Type), len(sc.parts), forbidden...)
			})
		}
	}
	t.Run("vision_drift_chat", func(t *testing.T) {
		resolver, src, dst := rig.resolver(targets...), byName["openai"], byName["chat_dev"]
		part := img("", "drift-key")
		q := userInput("media_q_tok")
		q.Parts = append(q.Parts, part, domain.MessagePart{Type: domain.MessagePartTypeText, Text: "media_end_0"})
		s := rig.seedSession(src, q)
		s.t = t
		appendClosedAnswer(s, src, "media_a_tok")
		calls := 0
		resolveMedia := func(_ context.Context, _ uuid.UUID, keys []string) (map[string]string, error) {
			calls++
			if !slices.Equal(keys, []string{part.StorageKey}) {
				t.Fatalf("unexpected resolution keys %v", keys)
			}
			return map[string]string{part.StorageKey: signedPNG}, nil
		}
		if _, err := rig.openMachine(s, resolver, resolveMedia).Configure(t.Context(), dst.changes(), new(true)); err != nil {
			t.Fatalf("configure before drift: %v", err)
		}
		s.appendParts(userInput("after_drift_tok"))
		if _, err := rig.openMachine(s, resolver, resolveMedia).Compact(t.Context(), new(true)); err != nil {
			t.Fatalf("compact before drift: %v", err)
		}
		drifted := dst
		drifted.supportsVision = false
		resolver.targets[dst.providerID], calls = drifted, 0
		_, req := rig.requestAfterReopen(t, s, resolver, resolveMedia)
		if !canReplayPart(drifted, part, false) && calls != 0 {
			t.Fatalf("expected zero ResolveMedia calls after drift, got %d", calls)
		}
		raw := assertValidWirePayload(t, drifted, req)
		assertOmittedMedia(t, raw, string(part.Type), 1, part.StorageKey, part.MIMEType, signedPNG)
		if strings.Count(raw, "after_drift_tok") != 1 {
			t.Fatalf("post-drift input missing: %s", raw)
		}
	})
}

func TestProviderMigrationThinkingAndCiphertext(t *testing.T) {
	rig := newMigrationRig(t)
	targets, byName := rig.allTargets()
	off, on := byName["anthropic"], byName["anthropic"]
	off.thinkingBudgetTokens, on.thinkingBudgetTokens = 0, 4096
	for _, tc := range []struct {
		name                    string
		commentary, signedFirst bool
		steps                   int
	}{
		{"anthropic/unsigned_toggle", false, false, 1},
		{"anthropic/signed", false, true, 1},
		{"anthropic/signed_chain", false, true, 2},
		{"anthropic/commentary_resumed_signed", true, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver, src, native := rig.resolver(on), off, tc.signedFirst && !tc.commentary
			if native {
				src = on
			}
			s := rig.seedSession(src, userInput("q_tok"))
			s.t = t
			if tc.commentary {
				s.appendParts(domain.AssistantCommentaryPayload{Parts: userInput("note_tok").Parts}, domain.CompletedFailurePayload{Kind: domain.FailureKindFailed, AbortReason: domain.AbortReasonUpstreamFailed, Message: "boom"}, src.requestLog())
				if _, err := rig.openMachine(s, resolver, nil).Configure(t.Context(), domain.SettingsChanges{ThinkingBudgetTokens: new(4096)}, new(true)); err != nil {
					t.Fatalf("toggle thinking: %v", err)
				}
				s.appendParts(domain.ResumePayload{})
			}
			for i := range tc.steps {
				appendMigrationToolTurn(s, on, fmt.Sprintf("cid_%d", i), fmt.Sprintf("arg_%d", i), fmt.Sprintf("res_%d", i), tc.signedFirst && i == 0)
			}
			if !tc.signedFirst && !tc.commentary {
				if _, err := rig.openMachine(s, resolver, nil).Configure(t.Context(), domain.SettingsChanges{ThinkingBudgetTokens: new(4096)}, new(true)); err != nil {
					t.Fatalf("toggle thinking: %v", err)
				}
			}
			_, req := rig.requestAfterReopen(t, s, resolver, nil)
			raw := assertValidWirePayload(t, on, req)
			want := 0
			if native {
				want = tc.steps
			}
			if strings.Count(raw, `"type":"tool_use"`) != want || strings.Count(raw, `"type":"tool_result"`) != want || strings.Contains(raw, `"type":"thinking"`) != native {
				t.Fatalf("native block mismatch (want=%d): %s", want, raw)
			}
			prefix := "q_tok"
			if tc.commentary {
				requireOrderedMarkers(t, raw, "q_tok", "note_tok")
				prefix = "note_tok"
			}
			for i := range tc.steps {
				requireToolExchange(t, raw, prefix, fmt.Sprintf("cid_%d", i), fmt.Sprintf("arg_%d", i), fmt.Sprintf("res_%d", i))
				prefix = fmt.Sprintf("res_%d", i)
			}
		})
	}
	t.Run("deepseek/default_effort_and_native_tool", func(t *testing.T) {
		ds, resolver := byName["deepseek"], rig.resolver(targets...)
		s := rig.seedSession(ds, userInput("q_tok"))
		s.t = t
		appendMigrationToolTurn(s, ds, "call_00_ET_1", "arg_tok", "res_tok", false)
		_, req := rig.requestAfterReopen(t, s, resolver, nil)
		raw := assertValidWirePayload(t, ds, req)
		var parsed struct {
			Reasoning struct {
				Effort string `json:"effort"`
			} `json:"reasoning"`
		}
		if err := json.Unmarshal(req.body, &parsed); err != nil || parsed.Reasoning.Effort != string(ds.effort.DefaultLevel) ||
			strings.Count(raw, `"function_call"`) != 1 || strings.Count(raw, `"function_call_output"`) != 1 {
			t.Fatalf("DeepSeek effort/tool mismatch: %q %v %s", parsed.Reasoning.Effort, err, raw)
		}
		requireToolExchange(t, raw, "q_tok", "call_00_ET_1", "arg_tok", "res_tok")
	})
	t.Run("openai/rejected_ciphertext_roundtrip", func(t *testing.T) {
		openai, ds, resolver := byName["openai"], byName["deepseek"], rig.resolver(targets...)
		s := rig.seedSession(openai, userInput("q_tok"))
		reasonIdx := s.appendParts(domain.ReasoningPayload{Protocol: openai.protocol, VisibleText: "sum", EncryptedContent: "secret_cipher"}, domain.AssistantFinalPayload{Parts: userInput("a_tok").Parts}, domain.CompletedSuccessPayload{}, openai.requestLog())
		s.appendParts(domain.ContinuationInvalidPayload{PortableThrough: reasonIdx, Reason: "rejected ciphertext"})
		s.appendParts(userInput("after_tok"))
		for _, dst := range []migrationTarget{ds, openai} {
			if _, err := rig.openMachine(s, resolver, nil).Configure(t.Context(), dst.changes(), new(true)); err != nil {
				t.Fatalf("switch to %s: %v", dst.name, err)
			}
		}
		_, req := rig.requestAfterReopen(t, s, resolver, nil)
		if raw := assertValidWirePayload(t, openai, req); strings.Contains(raw, "secret_cipher") || strings.Contains(raw, `"encrypted_content"`) {
			t.Fatalf("rejected ciphertext resurrected: %s", raw)
		} else {
			requireOrderedMarkers(t, raw, "q_tok", "a_tok", "after_tok")
		}
	})
}

func TestProviderMigrationWindowShrinkAndAtomicity(t *testing.T) {
	rig := newMigrationRig(t)
	targets, byName := rig.allTargets()
	src, dst, resolver := byName["openai"], byName["deepseek"], rig.resolver(targets...)
	t.Run("trim_closed", func(t *testing.T) {
		s := rig.seedSession(src, userInput("continue_tok"))
		appendClosedAnswer(s, src, strings.Repeat("archived detail ", 80000))
		s.appendParts(userInput("active_tok"))
		if _, err := rig.openMachine(s, resolver, nil).Configure(t.Context(), dst.changes(), new(true)); err != nil {
			t.Fatalf("shrink switch failed: %v", err)
		}
		_, req := rig.requestAfterReopen(t, s, resolver, nil)
		if raw := assertValidWirePayload(t, dst, req); strings.Contains(raw, "archived detail") || strings.Count(raw, "active_tok") != 1 {
			t.Fatal("oversized closed history not trimmed or active altered")
		}
	})
	t.Run("drop_anchor_keep_active", func(t *testing.T) {
		s := rig.seedSession(src, userInput("anchor_head_"+strings.Repeat("k", 200000)+"_anchor_tail"))
		appendClosedAnswer(s, src, "done_tok")
		s.appendParts(userInput("active_head_" + strings.Repeat("w", 700000) + "_active_tail"))
		if _, err := rig.openMachine(s, resolver, nil).Configure(t.Context(), dst.changes(), new(true)); err != nil {
			t.Fatalf("anchor drop switch failed: %v", err)
		}
		_, req := rig.requestAfterReopen(t, s, resolver, nil)
		raw := assertValidWirePayload(t, dst, req)
		if strings.Contains(raw, "anchor_head_") || strings.Contains(raw, "_anchor_tail") || strings.Contains(raw, strings.Repeat("k", 32)) {
			t.Fatal("delivered anchor K was not dropped")
		}
		requireOrderedMarkers(t, raw, "active_head_", "_active_tail")
	})
	for _, tc := range []struct {
		name, active, wantCode string
		bindErr                error
	}{
		{"reject_oversized_active", strings.Repeat("x", 900000), llm.CodeContextWindowExceeded, nil},
		{"reject_unreachable_target", "live_tok", llm.CodeProviderDisabled, apperr.New(apperr.KindPrecondition, llm.CodeProviderDisabled, "target unreachable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := rig.seedSession(src, userInput("old_tok"))
			s.t = t
			appendClosedAnswer(s, src, "done_tok")
			calls := 0
			target := dst
			var resolveMedia func(context.Context, uuid.UUID, []string) (map[string]string, error)
			if tc.bindErr == nil {
				// Keep the file admissible until resolution so only capacity can reject it.
				target = byName["chat_dev"]
				q := documentQuestion()
				q.Parts[0].Text = tc.active
				s.appendParts(q)
				resolveMedia = documentTurn(s, externalDocument, &calls).ResolveMedia
			} else {
				s.appendParts(userInput(tc.active))
			}
			res := rig.resolver(targets...)
			res.bindErr = tc.bindErr
			rig.clearRequests()
			before := s.snapshot()
			idx, err := rig.openMachine(s, res, resolveMedia).Configure(t.Context(), target.changes(), new(true))
			rig.assertAtomicReject(t, s, before, idx, err, tc.wantCode)
			if calls != 0 {
				t.Fatalf("expected zero ResolveMedia calls, got %d", calls)
			}
		})
	}
}

func TestProviderMigrationLegacyCheckpoints(t *testing.T) {
	rig := newMigrationRig(t)
	targets, byName := rig.allTargets()
	src, resolver := targets[0], rig.resolver(targets...)
	q1Raw, err := domain.EncodeInputItem(llm.MessageItem{Role: llm.RoleUser, Text: "legacy question"})
	if err != nil {
		t.Fatal(err)
	}
	for _, cp := range []struct {
		name, dst string
		payload   domain.CommitPayload
		markers   []string
	}{
		{"summary", "anthropic", domain.CompactionSummaryPayload{Summary: "prior summary", RetainedItems: []jsontext.Value{q1Raw}, PendingItems: 1}, []string{"prior summary", "legacy question"}},
		{"repair", "gemini", domain.CompactionSwitchRepairPayload{Protocol: src.protocol, HasSummary: true, Items: []jsontext.Value{jsontext.Value(`{"message":{"role":"user","text":"repair summary"}}`), q1Raw}, PendingItems: 1}, []string{"repair summary", "legacy question"}},
		{"prune", "deepseek", domain.CompactionSwitchPrunePayload{Protocol: src.protocol, Items: []jsontext.Value{q1Raw}, PendingItems: 1}, []string{"legacy question"}},
	} {
		dst := byName[cp.dst]
		t.Run(cp.name+"/"+dst.name, func(t *testing.T) {
			s := rig.seedSession(src, userInput("legacy question"))
			s.t = t
			s.appendParts(cp.payload)
			if _, err := rig.openMachine(s, resolver, nil).Configure(t.Context(), dst.changes(), new(true)); err != nil {
				t.Fatalf("configure %s -> %s: %v", cp.name, dst.name, err)
			}
			_, req := rig.requestAfterReopen(t, s, resolver, nil)
			requireOrderedMarkers(t, assertValidWirePayload(t, dst, req), cp.markers...)
			s.appendParts(userInput("after migration"))
			cIdx, err := rig.openMachine(s, resolver, nil).Compact(t.Context(), new(true))
			if err != nil {
				t.Fatalf("compact %s -> %s: %v", cp.name, dst.name, err)
			}
			rawPoint := encoded(t, s.localPoint(cIdx, true, ""))
			for _, tok := range []string{"legacy question", "after migration"} {
				if c := strings.Count(rawPoint, tok); c != 1 {
					t.Fatalf("post-compact marker %q count = %d, want 1", tok, c)
				}
			}
		})
	}
}
