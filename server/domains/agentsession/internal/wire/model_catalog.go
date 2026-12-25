package wire

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// Bound the whole discovery operation, not the number of models a user may
// choose from. A limit violation must never look like a complete catalog.
const (
	maxCatalogPages       = 128
	maxCatalogBytes       = 32 << 20
	maxCatalogCursorBytes = 8 << 10
)

type modelCatalog struct {
	target    domain.ResolvedTarget
	remaining int64
	models    []llm.ModelSpec
	indexByID map[string]int
}

type catalogPage struct {
	Data          catalogRows `json:"data"`
	Models        catalogRows `json:"models"`
	Error         *struct{}   `json:"error"`
	HasMore       bool        `json:"has_more"`
	LastID        string      `json:"last_id"`
	NextCursor    string      `json:"next_cursor"`
	NextPageToken string      `json:"nextPageToken"`
}

type catalogRows struct {
	catalog *modelCatalog
	present bool
	lastID  string
}

type catalogCapability struct {
	Supported *bool `json:"supported"`
}

type contextWindowEntry struct {
	Limit struct {
		Context *int64 `json:"context"`
	} `json:"limit"`
}

type contextWindowCatalog struct {
	source   string
	selected struct {
		Models map[string]contextWindowEntry `json:"models"`
	}
}

// The normalized effort and service tier fields are not a shared wire format.
// Decode them only for the protocols that advertise them.
type catalogModelFields struct {
	llm.ModelSpec
	RawEffort       jsontext.Value `json:"effort"`
	RawServiceTiers jsontext.Value `json:"service_tiers"`
}

// Messages gateways can serve the same data[] catalog as Responses and Chat.
// Keep native fields authoritative when both representations are present.
type catalogDataModel struct {
	catalogModelFields
	Name                string   `json:"name"`
	ContextLength       *int64   `json:"context_length"`
	SupportedParameters []string `json:"supported_parameters"`
	TopProvider         struct {
		MaxCompletionTokens *int64 `json:"max_completion_tokens"`
	} `json:"top_provider"`
	Architecture struct {
		InputModalities []string `json:"input_modalities"`
	} `json:"architecture"`
}

// FetchModelCatalog reads the upstream model list without selecting a model
// or making an inference request. A successful empty catalog is non-nil.
func (e *Executor) FetchModelCatalog(ctx context.Context, target domain.ResolvedTarget) ([]llm.ModelSpec, error) {
	if target.Capabilities.Transport != llm.TransportHTTP {
		return nil, apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "provider does not execute over HTTP")
	}
	if err := e.checkTargetURL(target); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, e.requestTimeout)
	defer cancel()
	baseReq, err := modelCatalogRequest(ctx, target)
	if err != nil {
		return nil, err
	}
	catalog := modelCatalog{
		target: target, remaining: maxCatalogBytes,
		models: []llm.ModelSpec{}, indexByID: make(map[string]int),
	}
	cursors := make(map[string]bool)
	req := baseReq
	for range maxCatalogPages {
		param, cursor, err := e.fetchCatalogPage(req, &catalog)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			return nil, err
		}
		if param == "" {
			return catalog.models, nil
		}
		if len(cursor) > maxCatalogCursorBytes || strings.TrimSpace(cursor) == "" || cursors[cursor] || catalog.containsKey(cursor) {
			return nil, protocolViolationError(target.Endpoint.Protocol, "invalid or repeated model catalog cursor", false)
		}
		cursors[cursor] = true
		// Keep the original URL and only the current cursor, even if its parameter changes.
		req = baseReq.Clone(ctx)
		query := req.URL.Query()
		query.Set(param, cursor)
		req.URL.RawQuery = query.Encode()
	}
	return nil, protocolViolationError(target.Endpoint.Protocol, "model catalog page limit exceeded", false)
}

func modelCatalogRequest(ctx context.Context, target domain.ResolvedTarget) (*http.Request, error) {
	var endpoint string
	var headers map[string]string
	switch target.Endpoint.Protocol {
	case llm.ProtocolResponses, llm.ProtocolDeepSeekResponses, llm.ProtocolChatCompletions:
		endpoint = responsesURL(target.Endpoint.BaseURL, "/models")
		headers = openAIHeaders(target)
	case llm.ProtocolMessages:
		// Let the endpoint choose its page size. Unpaged catalogs need not
		// accept a limit, and Messages advertises the next page via has_more.
		endpoint = joinVersionedPath(target.Endpoint.BaseURL, "/v1", "/models")
		headers = anthropicHeaders(target)
	case llm.ProtocolGeminiInteractions:
		endpoint = joinVersionedPath(target.Endpoint.BaseURL, "/v1beta", "/models?pageSize=1000")
		headers = geminiHeaders(target)
	default:
		return nil, apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "provider has no HTTP model catalog")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "invalid model catalog URL", "base_url", apperr.ViolationInvalidFormat, "invalid provider base URL")
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	return req, nil
}

// A byte range can itself contain valid JSON but cannot replace a catalog.
func completeCatalogResponse(resp *http.Response) bool {
	return resp.StatusCode == http.StatusOK && len(resp.Header.Values("Content-Range")) == 0
}

func (e *Executor) fetchCatalogPage(req *http.Request, catalog *modelCatalog) (string, string, error) {
	ep := catalog.target.Endpoint
	resp, err := e.httpClient(ep.IsCustomBaseURL).Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "", "", context.DeadlineExceeded
		}
		return "", "", &llm.ProtocolError{Protocol: ep.Protocol, Message: "model catalog request failed", Retryable: true}
	}
	body := newIdleTimeoutReader(resp.Body, e.streamIdleTimeout)
	resp.Body = body
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", "", &llm.ProtocolError{
			Protocol: ep.Protocol, StatusCode: resp.StatusCode,
			Message: "upstream rejected model catalog request", Retryable: isRetryableStatus(resp.StatusCode),
		}
	}
	if !completeCatalogResponse(resp) {
		return "", "", protocolViolationError(ep.Protocol, "incomplete model catalog response", false)
	}
	return catalog.readPage(body)
}

func (catalog *modelCatalog) readPage(body *idleTimeoutReader) (string, string, error) {
	ep := catalog.target.Endpoint
	var page catalogPage
	switch ep.Protocol {
	case llm.ProtocolGeminiInteractions:
		page.Models.catalog = catalog
	case llm.ProtocolResponses:
		// Native Responses catalogs use models[].slug; /v1/models uses data[].id.
		page.Models.catalog, page.Data.catalog = catalog, catalog
	default:
		page.Data.catalog = catalog
	}
	reader := &io.LimitedReader{R: body, N: catalog.remaining + 1}
	err := json.UnmarshalRead(reader, &page)
	catalog.remaining = reader.N - 1
	switch {
	case body.timedOut.Load():
		return "", "", context.DeadlineExceeded
	case catalog.remaining < 0:
		return "", "", protocolViolationError(ep.Protocol, "model catalog response size limit exceeded", false)
	case err != nil || page.Data.present == page.Models.present || page.Error != nil:
		// Require exactly one recognized array, including an explicit empty array.
		// Neither decoder errors nor HTTP errors may carry upstream text.
		return "", "", protocolViolationError(ep.Protocol, "invalid model catalog response", false)
	}
	param, cursor := page.nextCursor(ep.Protocol)
	return param, cursor, nil
}

func (page *catalogPage) nextCursor(protocol llm.Protocol) (string, string) {
	switch protocol {
	case llm.ProtocolACP:
		// ACP discovers models through the device, not an HTTP catalog.
		return "", ""
	case llm.ProtocolGeminiInteractions:
		if page.NextPageToken != "" {
			return "pageToken", page.NextPageToken
		}
		return "", ""
	case llm.ProtocolMessages:
		if page.HasMore {
			return "after_id", page.LastID
		}
		// Messages gateways may supply next_cursor instead of has_more.
		fallthrough
	case llm.ProtocolResponses, llm.ProtocolDeepSeekResponses, llm.ProtocolChatCompletions:
		if page.NextCursor != "" {
			return "cursor", page.NextCursor
		}
		if page.HasMore {
			return "after", cmp.Or(page.LastID, page.Data.lastID, page.Models.lastID)
		}
	}
	return "", ""
}

// Decode one entry at a time so large pages don't retain a second copy of
// the directory or allocate a full model record for every duplicate.
func (rows *catalogRows) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	catalog := rows.catalog
	if catalog == nil {
		return dec.SkipValue()
	}
	if start, err := dec.ReadToken(); err != nil || start.Kind() != '[' {
		return errors.New("expected model array")
	}
	rows.present = true
	for dec.PeekKind() != ']' {
		if err := rows.readModel(dec); err != nil {
			return err
		}
	}
	_, err := dec.ReadToken()
	return err
}

func (rows *catalogRows) addModel(spec llm.ModelSpec, candidate bool, windows, outputs []*int64) error {
	id, err := domain.ValidateModelName(spec.ID, "models.id")
	if err != nil || id == "" {
		return errors.New("invalid model catalog ID")
	}
	rows.lastID = id
	if !candidate {
		return nil
	}
	catalog := rows.catalog
	spec.ID = id
	if catalog.echoesKey(spec) {
		return errors.New("invalid model metadata")
	}
	i, exists := catalog.indexByID[id]
	if !exists {
		if spec.DisplayName != "" {
			spec.DisplayName, _ = domain.ValidateDisplayName(spec.DisplayName)
		}
		spec.ContextWindow, spec.MaxOutputTokens = nil, nil
		i = len(catalog.models)
		catalog.indexByID[id] = i
		catalog.models = append(catalog.models, spec)
	}
	// Resolve aliases against the retained limits, including those from earlier pages.
	first := &catalog.models[i]
	if first.ContextWindow == nil {
		first.ContextWindow = firstCatalogLimit(windows, first.MaxOutputTokens, nil)
	}
	if first.MaxOutputTokens == nil {
		first.MaxOutputTokens = firstCatalogLimit(outputs, nil, first.ContextWindow)
	}
	return nil
}

func firstCatalogLimit(values []*int64, lower, upper *int64) *int64 {
	for _, v := range values {
		if v != nil && *v > 0 && (lower == nil || *v >= *lower) && (upper == nil || *v <= *upper) {
			return v
		}
	}
	return nil
}

// FillContextWindows supplements a saved catalog in place. The configured
// provider key and model IDs are exact local lookups, never request parameters.
func (e *Executor) FillContextWindows(ctx context.Context, source string, models []llm.ModelSpec) (int32, error) {
	missing := func(m llm.ModelSpec) bool { return m.ContextWindow == nil && m.ID != "" }
	if source == "" || !slices.ContainsFunc(models, missing) {
		return 0, nil
	}
	entries, err := e.fetchContextWindows(ctx, source)
	if err != nil {
		return 0, err
	}
	var filled int32
	for i := range models {
		m := &models[i]
		if !missing(*m) {
			continue
		}
		window := entries[m.ID].Limit.Context
		if firstCatalogLimit([]*int64{window}, m.MaxOutputTokens, nil) != nil {
			m.ContextWindow = window
			filled++
		}
	}
	return filled, nil
}

func (e *Executor) fetchContextWindows(ctx context.Context, source string) (map[string]contextWindowEntry, error) {
	ctx, cancel := context.WithTimeout(ctx, e.requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://models.dev/api.json", nil)
	if err != nil {
		return nil, errors.New("invalid context window catalog request")
	}
	req.Header.Set("Accept", "application/json")
	// Keep the fixed external transport, but never use cookies or follow a
	// redirect even when the executor has an injected client.
	client := *e.httpClient(false)
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, context.DeadlineExceeded
		}
		return nil, errors.New("context window catalog request failed")
	}
	body := newIdleTimeoutReader(resp.Body, e.streamIdleTimeout)
	resp.Body = body
	defer func() { _ = resp.Body.Close() }()
	if !completeCatalogResponse(resp) {
		return nil, errors.New("context window catalog request rejected")
	}
	return readContextWindows(ctx, body, source)
}

func readContextWindows(ctx context.Context, body *idleTimeoutReader, source string) (map[string]contextWindowEntry, error) {
	catalog := contextWindowCatalog{source: source}
	reader := &io.LimitedReader{R: body, N: maxCatalogBytes + 1}
	err := json.UnmarshalRead(reader, &catalog)
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case body.timedOut.Load():
		return nil, context.DeadlineExceeded
	case reader.N == 0:
		return nil, errors.New("context window catalog response size limit exceeded")
	case err != nil:
		return nil, errors.New("invalid context window catalog response")
	}
	return catalog.selected.Models, nil
}

// UnmarshalJSONFrom checks the whole object for malformed or duplicate entries
// but builds the model map only for the requested source.
func (catalog *contextWindowCatalog) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if start, err := dec.ReadToken(); err != nil || start.Kind() != '{' {
		return errors.New("expected context window catalog object")
	}
	for dec.PeekKind() != '}' {
		name, err := dec.ReadToken()
		if err != nil {
			return err
		}
		if name.String() == catalog.source {
			err = json.UnmarshalDecode(dec, &catalog.selected)
		} else {
			err = dec.SkipValue()
		}
		if err != nil {
			return err
		}
	}
	_, err := dec.ReadToken()
	return err
}

func (catalog *modelCatalog) containsKey(value string) bool {
	key, ok := catalog.target.Credential.APIKey()
	if !ok {
		return false
	}
	secret := key.Reveal()
	// Short proxy tokens can occur naturally inside a model ID or cursor.
	// Still reject a verbatim credential or Authorization header value.
	if len(secret) < 8 {
		value = strings.TrimSpace(value)
		return value == secret || value == "Bearer "+secret
	}
	return strings.Contains(value, secret)
}

func (catalog *modelCatalog) echoesKey(spec llm.ModelSpec) bool {
	if catalog.containsKey(spec.ID) || catalog.containsKey(spec.DisplayName) {
		return true
	}
	for _, tier := range spec.ServiceTiers {
		if catalog.containsKey(string(tier)) {
			return true
		}
	}
	if spec.Effort == nil {
		return false
	}
	for _, level := range spec.Effort.SupportedLevels {
		if catalog.containsKey(string(level)) {
			return true
		}
	}
	return catalog.containsKey(string(spec.Effort.DefaultLevel))
}

func (rows *catalogRows) readModel(dec *jsontext.Decoder) error {
	protocol := rows.catalog.target.Endpoint.Protocol
	var data catalogDataModel
	var maxInputTokens, maxTokens *int64
	switch protocol {
	case llm.ProtocolGeminiInteractions:
		var m struct {
			catalogModelFields
			Name             string   `json:"name"`
			Label            string   `json:"displayName"`
			InputTokenLimit  *int64   `json:"inputTokenLimit"`
			OutputTokenLimit *int64   `json:"outputTokenLimit"`
			Thinking         *bool    `json:"thinking"`
			Methods          []string `json:"supportedGenerationMethods"`
		}
		if err := json.UnmarshalDecode(dec, &m); err != nil {
			return err
		}
		m.ID = strings.TrimPrefix(strings.TrimSpace(m.Name), "models/")
		m.DisplayName = cmp.Or(m.Label, m.DisplayName)
		m.SupportsReasoning = cmp.Or(m.Thinking, m.SupportsReasoning)
		return rows.addModel(m.ModelSpec, isGeminiInteractionCandidate(m.Methods),
			[]*int64{m.InputTokenLimit, m.ContextWindow},
			[]*int64{m.OutputTokenLimit, m.MaxOutputTokens})
	case llm.ProtocolMessages:
		var m struct {
			catalogDataModel
			MaxInputTokens *int64 `json:"max_input_tokens"`
			MaxTokens      *int64 `json:"max_tokens"`
			Capabilities   struct {
				ToolUse    catalogCapability `json:"tool_use"`
				Thinking   catalogCapability `json:"thinking"`
				ImageInput catalogCapability `json:"image_input"`
			} `json:"capabilities"`
		}
		if err := json.UnmarshalDecode(dec, &m); err != nil {
			return err
		}
		m.SupportsTools = cmp.Or(m.SupportsTools, m.Capabilities.ToolUse.Supported)
		m.SupportsReasoning = cmp.Or(m.SupportsReasoning, m.Capabilities.Thinking.Supported)
		m.SupportsVision = cmp.Or(m.SupportsVision, m.Capabilities.ImageInput.Supported)
		data = m.catalogDataModel
		maxInputTokens, maxTokens = m.MaxInputTokens, m.MaxTokens
	default:
		var err error
		data, err = readOpenAIModel(dec, protocol)
		if err != nil {
			return err
		}
	}
	return rows.addModel(data.spec(), true,
		[]*int64{data.ContextWindow, maxInputTokens, data.ContextLength},
		[]*int64{data.MaxOutputTokens, maxTokens, data.TopProvider.MaxCompletionTokens})
}

func readOpenAIModel(dec *jsontext.Decoder, protocol llm.Protocol) (catalogDataModel, error) {
	if protocol == llm.ProtocolResponses {
		return readOpenAIResponsesModel(dec)
	}
	var m catalogDataModel
	if err := json.UnmarshalDecode(dec, &m); err != nil {
		return catalogDataModel{}, err
	}
	if protocol == llm.ProtocolDeepSeekResponses && len(m.RawEffort) != 0 {
		// JSON null, like an omitted effort, leaves the pointer nil.
		if err := json.Unmarshal(m.RawEffort, &m.Effort); err != nil {
			return catalogDataModel{}, errors.New("invalid model effort")
		}
		m.filterEffort(llm.ReasoningEffort.IsDeepSeekLevel)
	}
	return m, nil
}

func readOpenAIResponsesModel(dec *jsontext.Decoder) (catalogDataModel, error) {
	var m struct {
		catalogDataModel
		Slug         string              `json:"slug"`
		DefaultLevel llm.ReasoningEffort `json:"default_reasoning_level"`
		Levels       []struct {
			Effort llm.ReasoningEffort `json:"effort"`
		} `json:"supported_reasoning_levels"`
		Tiers []struct {
			ID llm.ServiceTier `json:"id"`
		} `json:"service_tiers"`
	}
	if err := json.UnmarshalDecode(dec, &m); err != nil {
		return catalogDataModel{}, err
	}
	m.ID = cmp.Or(m.ID, m.Slug)
	if m.Levels != nil || m.DefaultLevel != "" {
		m.Effort = &llm.ModelEffort{DefaultLevel: openAIReasoningLevel(m.DefaultLevel)}
		for _, preset := range m.Levels {
			m.Effort.SupportedLevels = append(m.Effort.SupportedLevels, openAIReasoningLevel(preset.Effort))
		}
		// A default can fill in an omitted list, but not an explicitly empty one.
		if m.Levels == nil && m.DefaultLevel != "" {
			m.Effort.SupportedLevels = []llm.ReasoningEffort{m.Effort.DefaultLevel}
		}
		m.filterEffort(llm.ReasoningEffort.IsValid)
	}
	for _, tier := range m.Tiers {
		if tier.ID.IsExplicit() && !slices.Contains(m.ServiceTiers, tier.ID) {
			m.ServiceTiers = append(m.ServiceTiers, tier.ID)
		}
	}
	return m.catalogDataModel, nil
}

// Persistent is a distinct level, not a request to use the model default.
func openAIReasoningLevel(level llm.ReasoningEffort) llm.ReasoningEffort {
	if level == "ultra" {
		return llm.ReasoningEffortMax
	}
	return level
}

func (m *catalogDataModel) filterEffort(valid func(llm.ReasoningEffort) bool) {
	if m.Effort == nil {
		return
	}
	levels := m.Effort.SupportedLevels[:0]
	for _, level := range m.Effort.SupportedLevels {
		if valid(level) && !slices.Contains(levels, level) {
			levels = append(levels, level)
		}
	}
	m.Effort.SupportedLevels = levels
	if !slices.Contains(levels, m.Effort.DefaultLevel) {
		m.Effort.DefaultLevel = ""
	}
	if m.SupportsReasoning == nil && len(levels) != 0 {
		m.SupportsReasoning = new(true)
	}
}

func (m *catalogDataModel) spec() llm.ModelSpec {
	m.DisplayName = cmp.Or(m.DisplayName, m.Name)
	if m.SupportsTools == nil && slices.Contains(m.SupportedParameters, "tools") {
		m.SupportsTools = new(true)
	}
	if m.SupportsReasoning == nil && slices.Contains(m.SupportedParameters, "reasoning") {
		m.SupportsReasoning = new(true)
	}
	if m.SupportsVision == nil && slices.Contains(m.Architecture.InputModalities, "image") {
		m.SupportsVision = new(true)
	}
	return m.ModelSpec
}

// Google can list a generative model without naming createInteraction. These
// methods identify candidates, not a routing choice or proof of tool support.
func isGeminiInteractionCandidate(methods []string) bool {
	return methods == nil || slices.Contains(methods, "createInteraction") ||
		slices.Contains(methods, "generateContent") || slices.Contains(methods, "streamGenerateContent")
}
