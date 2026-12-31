package wire

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// Bound the whole discovery operation, not the number of models a user may
// choose from. A limit violation must never look like a complete catalog.
const (
	maxCatalogPages               = 128
	maxCatalogBytes               = 32 << 20
	maxCatalogCursorBytes         = 8 << 10
	modelsDevCatalogURL           = "https://models.dev/api.json"
	defaultMetadataCatalogTimeout = 15 * time.Second
	maxEffectiveContextPercent    = 100
	catalogLimitOutputKey         = "output"
)

var defaultMetadataPartitions = []string{modelsDevVendorOpenAI, modelsDevVendorGoogle, modelsDevVendorAnthropic, modelsDevVendorDeepSeek}

type modelCatalog struct {
	target    domain.ResolvedTarget
	remaining int64
	models    []llm.ModelSpec
	presence  map[string]domain.EffortPresence
	indexByID map[string]int
}

// A JSON decoder may accept a complete document returned alongside a read
// error. Keep the first failure and never fetch another chunk after it.
type catalogReader struct {
	io.LimitedReader
	err error
}

// The external catalog is not a provider protocol. Keep transport diagnostics
// available to errors.Is/As without exposing them in the error message.
type windowCatalogError struct {
	message string
	cause   error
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

type catalogModelLimits struct {
	windows []*int64
	inputs  []*int64
	outputs []*int64
}

type catalogCapability struct {
	Supported *bool `json:"supported"`
}

type modelMetadataEntry struct {
	valid           bool
	contextWindow   *int64
	maxOutputTokens *int64
	efforts         []llm.ReasoningEffort
}

type metadataCatalog struct {
	protocol    llm.Protocol
	partitions  []string
	wanted      map[string]struct{}
	preferInput bool
	parseEffort bool
	models      map[string]map[string]modelMetadataEntry
}

// The normalized effort and service tier fields are not a shared wire format.
// Decode them only for the protocols that advertise them.
type catalogModelFields struct {
	llm.ModelSpec
	RawEffort                        jsontext.Value `json:"effort"`
	RawServiceTiers                  jsontext.Value `json:"service_tiers"`
	RawEffectiveContextWindowPercent jsontext.Value `json:"effective_context_window_percent"`
	RawAutoCompactionTokenLimit      jsontext.Value `json:"auto_compaction_token_limit"`
}

// Messages gateways can serve the same data[] catalog as Responses and Chat.
// Keep native fields authoritative when both representations are present.
type catalogDataModel struct {
	catalogModelFields
	Name                string         `json:"name"`
	MaxContextWindow    *int64         `json:"max_context_window"`
	ContextLength       *int64         `json:"context_length"`
	RawContext          jsontext.Value `json:"context"`
	RawWindow           jsontext.Value `json:"window"`
	SupportedParameters []string       `json:"supported_parameters"`
	TopProvider         struct {
		MaxCompletionTokens *int64 `json:"max_completion_tokens"`
	} `json:"top_provider"`
	Architecture struct {
		InputModalities []string `json:"input_modalities"`
	} `json:"architecture"`
}

// FetchModelCatalog reads the upstream model list without selecting a model
// or making an inference request. A successful empty catalog is non-nil.
func (e *Executor) FetchModelCatalog(parent context.Context, target domain.ResolvedTarget) ([]llm.ModelSpec, error) {
	upstream, err := e.FetchUpstreamCatalog(parent, target)
	if err != nil {
		return nil, err
	}
	return upstream.Models, nil
}

// FetchUpstreamCatalog reads the upstream model list together with raw effort
// declaration presence captured before protocol normalization and filtering.
// A successful empty catalog has a non-nil Models slice.
func (e *Executor) FetchUpstreamCatalog(parent context.Context, target domain.ResolvedTarget) (domain.UpstreamCatalog, error) {
	if target.Capabilities.Transport != llm.TransportHTTP {
		return domain.UpstreamCatalog{}, apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "provider does not execute over HTTP")
	}
	if err := e.checkTargetURL(target); err != nil {
		return domain.UpstreamCatalog{}, err
	}
	ctx, cancel := context.WithTimeout(parent, e.requestTimeout)
	defer cancel()
	baseReq, err := modelCatalogRequest(ctx, target)
	if err != nil {
		return domain.UpstreamCatalog{}, err
	}
	catalog := modelCatalog{
		target: target, remaining: maxCatalogBytes,
		models: []llm.ModelSpec{}, presence: make(map[string]domain.EffortPresence), indexByID: make(map[string]int),
	}
	cursors := make(map[string]bool)
	req := baseReq
	for range maxCatalogPages {
		param, cursor, pageErr := e.fetchCatalogPage(parent, req, &catalog)
		if pageErr != nil {
			return domain.UpstreamCatalog{}, pageErr
		}
		if param == "" {
			return domain.UpstreamCatalog{Models: catalog.models, Presence: catalog.presence}, nil
		}
		if len(cursor) > maxCatalogCursorBytes || strings.TrimSpace(cursor) == "" || cursors[cursor] || catalog.containsKey(cursor) {
			return domain.UpstreamCatalog{}, protocolViolationError(target.Endpoint.Protocol, "invalid or repeated model catalog cursor", false)
		}
		cursors[cursor] = true
		// Keep the original URL and only the current cursor, even if its parameter changes.
		req = baseReq.Clone(ctx)
		query := req.URL.Query()
		query.Set(param, cursor)
		req.URL.RawQuery = query.Encode()
	}
	return domain.UpstreamCatalog{}, protocolViolationError(target.Endpoint.Protocol, "model catalog page limit exceeded", false)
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

func (e *Executor) fetchCatalogPage(parent context.Context, req *http.Request, catalog *modelCatalog) (string, string, error) {
	ep := catalog.target.Endpoint
	resp, err := e.httpClient(ep.IsCustomBaseURL).Do(req)
	if err != nil {
		return "", "", &llm.ProtocolError{
			Protocol: ep.Protocol, Message: "model catalog request failed", Retryable: true,
			Err: errors.Join(err, req.Context().Err(), parent.Err()),
		}
	}
	body := newIdleTimeoutReader(resp.Body, e.streamIdleTimeout)
	resp.Body = body
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", "", &llm.ProtocolError{
			Protocol: ep.Protocol, StatusCode: resp.StatusCode,
			Message: "upstream rejected model catalog request", Retryable: isRetryableStatus(resp.StatusCode),
			Err: errors.Join(req.Context().Err(), parent.Err()),
		}
	}
	if !completeCatalogResponse(resp) {
		pe := protocolViolationError(ep.Protocol, "incomplete model catalog response", false)
		pe.Err = errors.Join(req.Context().Err(), parent.Err())
		return "", "", pe
	}
	return catalog.readPage(parent, req.Context(), body)
}

func (r *catalogReader) Read(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	n, err := r.LimitedReader.Read(p)
	// A wrapped or joined EOF can carry another transport failure.
	_, joined := err.(interface{ Unwrap() []error })
	if err != nil && (joined || errors.Unwrap(err) != nil || !errors.Is(err, io.EOF)) {
		r.err = err
	}
	return n, err
}

func decodeCatalog(parent, ctx context.Context, body *idleTimeoutReader, limit int64, dst any) (int64, error, error) {
	reader := new(catalogReader)
	reader.R, reader.N = body, limit+1
	decodeErr := json.UnmarshalRead(reader, dst)
	if body.timedOut.Load() {
		reader.err = errors.Join(reader.err, context.DeadlineExceeded)
	}
	return reader.N - 1, errors.Join(reader.err, ctx.Err(), parent.Err()), decodeErr
}

func (catalog *modelCatalog) readPage(parent, ctx context.Context, body *idleTimeoutReader) (string, string, error) {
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
	remaining, readErr, err := decodeCatalog(parent, ctx, body, catalog.remaining, &page)
	catalog.remaining = remaining
	switch {
	case errors.Is(readErr, context.Canceled), domain.IsTimeout(readErr):
		return "", "", &llm.ProtocolError{Protocol: ep.Protocol, Message: "model catalog read interrupted", Err: readErr}
	case catalog.remaining < 0:
		pe := protocolViolationError(ep.Protocol, "model catalog response size limit exceeded", false)
		pe.Err = readErr
		return "", "", pe
	case readErr != nil || err != nil || page.Data.present == page.Models.present || page.Error != nil:
		// Require exactly one recognized array, including an explicit empty array.
		// Neither decoder errors nor HTTP errors may carry upstream text.
		pe := protocolViolationError(ep.Protocol, "invalid model catalog response", false)
		pe.Err = readErr
		return "", "", pe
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

func (rows *catalogRows) addModel(spec llm.ModelSpec, presence domain.EffortPresence, candidate bool, limits catalogModelLimits) error {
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
		spec.ContextWindow, spec.InputTokenLimit, spec.MaxOutputTokens = nil, nil, nil
		i = len(catalog.models)
		catalog.indexByID[id] = i
		catalog.models = append(catalog.models, spec)
		if presence.LevelsDeclared || presence.DefaultDeclared {
			catalog.presence[id] = presence
		}
	}
	// Resolve aliases against the retained limits, including those from earlier pages.
	first := &catalog.models[i]
	if first.ContextWindow == nil {
		first.ContextWindow = firstCatalogLimit(limits.windows, maxCatalogLimit(first.InputTokenLimit, first.MaxOutputTokens), nil)
	}
	if first.InputTokenLimit == nil {
		first.InputTokenLimit = firstCatalogLimit(limits.inputs, nil, first.ContextWindow)
	}
	if first.MaxOutputTokens == nil {
		first.MaxOutputTokens = firstCatalogLimit(limits.outputs, nil, first.ContextWindow)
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

func maxCatalogLimit(a, b *int64) *int64 {
	switch {
	case a == nil:
		return b
	case b == nil || *a >= *b:
		return a
	default:
		return b
	}
}

func optionalPositiveInt64(raw jsontext.Value) *int64 {
	if len(raw) == 0 || raw.Kind() != '0' {
		return nil
	}
	val, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || val <= 0 {
		return nil
	}
	return new(val)
}

// FillContextWindows supplements a saved catalog's missing context windows in place.
// The configured provider key and model IDs are exact local lookups, never request parameters.
func (e *Executor) FillContextWindows(ctx context.Context, source string, models []llm.ModelSpec) (int32, error) {
	if source == "" {
		return 0, nil
	}
	return e.fillExternalMetadata(ctx, "", source, models, false)
}

// FillModelMetadata supplements missing context windows, max output limits, and reasoning
// effort menus in place from models.dev without overwriting upstream values.
// An empty source searches the protocol's primary partition before openai, google, anthropic,
// and deepseek; an explicit source restricts lookup to that exact partition.
// It returns the number of context windows filled.
func (e *Executor) FillModelMetadata(ctx context.Context, protocol llm.Protocol, source string, models []llm.ModelSpec) (int32, error) {
	if protocol == llm.ProtocolACP {
		return 0, nil
	}
	if !protocol.Valid() {
		return 0, apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "provider has no HTTP model catalog")
	}
	return e.fillExternalMetadata(ctx, protocol, strings.TrimSpace(source), models, true)
}

func (e *Executor) fillExternalMetadata(
	ctx context.Context,
	protocol llm.Protocol,
	source string,
	models []llm.ModelSpec,
	fillAll bool,
) (int32, error) {
	wanted := collectWantedModels(protocol, models, fillAll)
	if len(wanted) == 0 {
		return 0, nil
	}
	catalog := metadataCatalog{
		protocol:    protocol,
		partitions:  resolveMetadataPartitions(protocol, source),
		wanted:      wanted,
		preferInput: fillAll && (protocol == llm.ProtocolResponses || protocol == llm.ProtocolChatCompletions),
		parseEffort: fillAll && protocol != llm.ProtocolMessages,
		models:      make(map[string]map[string]modelMetadataEntry),
	}
	if err := e.fetchExternalCatalog(ctx, &catalog); err != nil {
		return 0, err
	}
	var filled int32
	for i := range models {
		entry := lookupMetadataEntry(&catalog, models[i].ID)
		if !entry.valid {
			continue
		}
		filled += applyModelMetadata(protocol, &models[i], entry, fillAll)
	}
	return filled, nil
}

func collectWantedModels(protocol llm.Protocol, models []llm.ModelSpec, fillAll bool) map[string]struct{} {
	wanted := make(map[string]struct{})
	for _, m := range models {
		if m.ID == "" {
			continue
		}
		if m.ContextWindow == nil || (fillAll && (m.MaxOutputTokens == nil || canFillModelEffort(protocol, m))) {
			wanted[m.ID] = struct{}{}
		}
	}
	return wanted
}

func canFillModelEffort(protocol llm.Protocol, m llm.ModelSpec) bool {
	return protocol != "" &&
		protocol != llm.ProtocolMessages &&
		protocol != llm.ProtocolACP &&
		m.Effort == nil &&
		(m.SupportsReasoning == nil || *m.SupportsReasoning)
}

func resolveMetadataPartitions(protocol llm.Protocol, source string) []string {
	if source != "" {
		return []string{source}
	}
	primary := primaryMetadataPartition(protocol)
	if primary == "" {
		return nil
	}
	out := make([]string, 0, len(defaultMetadataPartitions))
	out = append(out, primary)
	for _, partition := range defaultMetadataPartitions {
		if partition != primary {
			out = append(out, partition)
		}
	}
	return out
}

func primaryMetadataPartition(protocol llm.Protocol) string {
	switch protocol {
	case llm.ProtocolResponses, llm.ProtocolChatCompletions:
		return modelsDevVendorOpenAI
	case llm.ProtocolGeminiInteractions:
		return modelsDevVendorGoogle
	case llm.ProtocolMessages:
		return modelsDevVendorAnthropic
	case llm.ProtocolDeepSeekResponses:
		return modelsDevVendorDeepSeek
	default:
		return ""
	}
}

func lookupMetadataEntry(catalog *metadataCatalog, id string) modelMetadataEntry {
	for _, partition := range catalog.partitions {
		if entry, ok := catalog.models[partition][id]; ok {
			return entry
		}
	}
	return modelMetadataEntry{}
}

func applyModelMetadata(protocol llm.Protocol, m *llm.ModelSpec, entry modelMetadataEntry, fillAll bool) int32 {
	var filled int32
	if m.ContextWindow == nil && firstCatalogLimit([]*int64{entry.contextWindow}, m.MaxOutputTokens, nil) != nil {
		m.ContextWindow = new(*entry.contextWindow)
		filled = 1
	}
	if !fillAll {
		return filled
	}
	if m.MaxOutputTokens == nil && firstCatalogLimit([]*int64{entry.maxOutputTokens}, nil, m.ContextWindow) != nil {
		m.MaxOutputTokens = new(*entry.maxOutputTokens)
	}
	if !canFillModelEffort(protocol, *m) || len(entry.efforts) == 0 {
		return filled
	}
	effort := &llm.ModelEffort{SupportedLevels: slices.Clone(entry.efforts)}
	domain.NormalizeModelEffort(protocol, effort)
	if len(effort.SupportedLevels) == 0 {
		return filled
	}
	effort.DefaultLevel = defaultReferenceEffort(protocol, effort.SupportedLevels)
	m.Effort = effort
	if m.SupportsReasoning == nil {
		m.SupportsReasoning = new(true)
	}
	return filled
}

func defaultReferenceEffort(protocol llm.Protocol, levels []llm.ReasoningEffort) llm.ReasoningEffort {
	switch protocol {
	case llm.ProtocolResponses, llm.ProtocolChatCompletions:
		if slices.Contains(levels, llm.ReasoningEffortMedium) {
			return llm.ReasoningEffortMedium
		}
		return levels[0]
	case llm.ProtocolDeepSeekResponses:
		if slices.Contains(levels, llm.ReasoningEffortHigh) {
			return llm.ReasoningEffortHigh
		}
		return levels[0]
	case llm.ProtocolGeminiInteractions:
		return ""
	default:
		return ""
	}
}

func (e *windowCatalogError) Error() string { return e.message }
func (e *windowCatalogError) Unwrap() error { return e.cause }

func (e *Executor) metadataCatalogTimeouts() (time.Duration, time.Duration) {
	timeout := defaultMetadataCatalogTimeout
	if e.requestTimeout > 0 && e.requestTimeout < timeout {
		timeout = e.requestTimeout
	}
	idleTimeout := timeout
	if e.streamIdleTimeout > 0 && e.streamIdleTimeout < idleTimeout {
		idleTimeout = e.streamIdleTimeout
	}
	return timeout, idleTimeout
}

func (e *Executor) newExternalCatalogRequest(parent context.Context) (context.Context, context.CancelFunc, *http.Request, *http.Client, time.Duration, error) {
	timeout, idleTimeout := e.metadataCatalogTimeouts()
	ctx, cancel := context.WithTimeout(parent, timeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsDevCatalogURL, nil)
	if err != nil {
		cancel()
		return nil, nil, nil, nil, 0, errors.New("invalid context window catalog request")
	}
	req.Header.Set("Accept", "application/json")
	// Keep the fixed external transport, but never use cookies, follow a
	// redirect, or inherit a long inference timeout even with an injected client.
	client := *e.httpClient(false)
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if client.Timeout <= 0 || client.Timeout > timeout {
		client.Timeout = timeout
	}
	return ctx, cancel, req, &client, idleTimeout, nil
}

func (e *Executor) fetchExternalCatalog(parent context.Context, dst any) error {
	ctx, cancel, req, client, idleTimeout, err := e.newExternalCatalogRequest(parent)
	if err != nil {
		return err
	}
	defer cancel()
	resp, err := client.Do(req)
	if err != nil {
		return &windowCatalogError{"context window catalog request failed", errors.Join(err, ctx.Err(), parent.Err())}
	}
	body := newIdleTimeoutReader(resp.Body, idleTimeout)
	resp.Body = body
	defer func() { _ = resp.Body.Close() }()
	if !completeCatalogResponse(resp) {
		return &windowCatalogError{"context window catalog request rejected", errors.Join(ctx.Err(), parent.Err())}
	}
	if resp.ContentLength > maxCatalogBytes {
		return &windowCatalogError{"context window catalog response size limit exceeded", errors.Join(ctx.Err(), parent.Err())}
	}
	return decodeExternalCatalog(parent, ctx, body, dst)
}

func decodeExternalCatalog(parent, ctx context.Context, body *idleTimeoutReader, dst any) error {
	remaining, readErr, err := decodeCatalog(parent, ctx, body, maxCatalogBytes, dst)
	switch {
	case errors.Is(readErr, context.Canceled), domain.IsTimeout(readErr):
		return &windowCatalogError{"context window catalog read interrupted", readErr}
	case remaining < 0:
		return &windowCatalogError{"context window catalog response size limit exceeded", readErr}
	case readErr != nil || err != nil:
		return &windowCatalogError{"invalid context window catalog response", readErr}
	}
	return nil
}

// UnmarshalJSONFrom validates the whole JSON object for syntax and duplicate keys
// while materializing only wanted models from selected partitions.
func (catalog *metadataCatalog) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if start, err := dec.ReadToken(); err != nil || start.Kind() != '{' {
		return errors.New("expected context window catalog object")
	}
	for dec.PeekKind() != '}' {
		name, err := dec.ReadToken()
		if err != nil {
			return err
		}
		if slices.Contains(catalog.partitions, name.String()) {
			err = catalog.readPartition(dec, name.String())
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

func (catalog *metadataCatalog) readPartition(dec *jsontext.Decoder, partition string) error {
	var seenModels bool
	ok, err := decodeMetadataObject(dec, func(key string) error {
		if key != "models" {
			return dec.SkipValue()
		}
		seenModels = true
		return catalog.readModels(dec, partition)
	})
	if err != nil {
		return err
	}
	if !ok || !seenModels {
		return errors.New("invalid context window catalog partition")
	}
	return nil
}

func (catalog *metadataCatalog) readModels(dec *jsontext.Decoder, partition string) error {
	entries := make(map[string]modelMetadataEntry)
	ok, err := decodeMetadataObject(dec, func(modelID string) error {
		if _, need := catalog.wanted[modelID]; !need {
			return dec.SkipValue()
		}
		entry, rowErr := readMetadataRow(dec, catalog.protocol, catalog.preferInput, catalog.parseEffort)
		if rowErr != nil {
			return rowErr
		}
		entries[modelID] = entry
		return nil
	})
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("invalid context window catalog models object")
	}
	catalog.models[partition] = entries
	return nil
}

func readMetadataRow(dec *jsontext.Decoder, protocol llm.Protocol, preferInput, parseEffort bool) (modelMetadataEntry, error) {
	valid := true
	var input, contextVal, output *int64
	var efforts []llm.ReasoningEffort
	var hasEffortOption bool
	ok, err := decodeMetadataObject(dec, func(key string) error {
		switch key {
		case "limit":
			return readMetadataLimits(dec, preferInput, &input, &contextVal, &output, &valid)
		case "reasoning_options":
			if !parseEffort {
				return dec.SkipValue()
			}
			return readMetadataReasoningOptions(dec, protocol, &efforts, &hasEffortOption, &valid)
		default:
			return dec.SkipValue()
		}
	})
	if err != nil {
		return modelMetadataEntry{}, err
	}
	if !ok || !valid {
		return modelMetadataEntry{}, nil
	}
	window := contextVal
	if preferInput && input != nil {
		window = input
	}
	return modelMetadataEntry{
		valid:           true,
		contextWindow:   window,
		maxOutputTokens: output,
		efforts:         efforts,
	}, nil
}

func readMetadataLimits(dec *jsontext.Decoder, preferInput bool, input, contextVal, output **int64, valid *bool) error {
	ok, err := decodeMetadataObject(dec, func(key string) error {
		switch key {
		case wireKeyCustomInput:
			if !preferInput {
				return dec.SkipValue()
			}
			return readPositiveLimitField(dec, true, input, valid)
		case "context":
			return readPositiveLimitField(dec, true, contextVal, valid)
		case catalogLimitOutputKey:
			return readPositiveLimitField(dec, false, output, valid)
		default:
			return dec.SkipValue()
		}
	})
	if err != nil {
		return err
	}
	if !ok {
		*valid = false
	}
	return nil
}

func readPositiveLimitField(dec *jsontext.Decoder, isWindow bool, dst **int64, valid *bool) error {
	val, ok, err := decodePositiveInt64(dec, isWindow)
	if err != nil {
		return err
	}
	if !ok {
		*valid = false
		return nil
	}
	*dst = new(val)
	return nil
}

func readMetadataReasoningOptions(
	dec *jsontext.Decoder,
	protocol llm.Protocol,
	efforts *[]llm.ReasoningEffort,
	hasEffortOption *bool,
	valid *bool,
) error {
	if dec.PeekKind() != '[' {
		*valid = false
		return dec.SkipValue()
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	for dec.PeekKind() != ']' {
		if err := readMetadataReasoningOption(dec, protocol, efforts, hasEffortOption, valid); err != nil {
			return err
		}
	}
	_, err := dec.ReadToken()
	return err
}

func readMetadataReasoningOption(
	dec *jsontext.Decoder,
	protocol llm.Protocol,
	efforts *[]llm.ReasoningEffort,
	hasEffortOption *bool,
	valid *bool,
) error {
	var optType string
	var typeSeen bool
	validValues := true
	var levels []llm.ReasoningEffort
	ok, err := decodeMetadataObject(dec, func(key string) error {
		switch key {
		case "type":
			if dec.PeekKind() != '"' {
				*valid = false
				return dec.SkipValue()
			}
			tok, tokErr := dec.ReadToken()
			if tokErr != nil {
				return tokErr
			}
			optType, typeSeen = tok.String(), true
			return nil
		case "values":
			// The type field may follow values; ignore values shape for other option types.
			if typeSeen && optType != "effort" {
				return dec.SkipValue()
			}
			return readMetadataEffortValues(dec, protocol, &levels, &validValues)
		default:
			return dec.SkipValue()
		}
	})
	if err != nil {
		return err
	}
	if !ok {
		*valid = false
		return nil
	}
	if optType == "effort" {
		if *hasEffortOption || !validValues {
			*valid = false
		}
		*hasEffortOption = true
		*efforts = levels
	}
	return nil
}

func readMetadataEffortValues(dec *jsontext.Decoder, protocol llm.Protocol, levels *[]llm.ReasoningEffort, validValues *bool) error {
	if dec.PeekKind() != '[' {
		*validValues = false
		return dec.SkipValue()
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	for dec.PeekKind() != ']' {
		if dec.PeekKind() != '"' {
			*validValues = false
			if err := dec.SkipValue(); err != nil {
				return err
			}
			continue
		}
		tok, err := dec.ReadToken()
		if err != nil {
			return err
		}
		raw := llm.ReasoningEffort(tok.String())
		if protocol == llm.ProtocolResponses {
			raw = openAIReasoningLevel(raw)
		}
		*levels = append(*levels, raw)
	}
	_, err := dec.ReadToken()
	return err
}

func decodeMetadataObject(dec *jsontext.Decoder, visit func(key string) error) (bool, error) {
	if dec.PeekKind() != '{' {
		return false, dec.SkipValue()
	}
	if _, err := dec.ReadToken(); err != nil {
		return false, err
	}
	for dec.PeekKind() != '}' {
		tok, err := dec.ReadToken()
		if err != nil {
			return false, err
		}
		if err := visit(tok.String()); err != nil {
			return false, err
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return false, err
	}
	return true, nil
}

func decodePositiveInt64(dec *jsontext.Decoder, isWindow bool) (int64, bool, error) {
	if dec.PeekKind() != '0' {
		return 0, false, dec.SkipValue()
	}
	tok, err := dec.ReadToken()
	if err != nil {
		return 0, false, err
	}
	if val, parseErr := strconv.ParseInt(tok.String(), 10, 64); parseErr == nil && val > 0 && (!isWindow || val <= math.MaxInt64/maxEffectiveContextPercent) {
		return val, true, nil
	}
	return 0, false, nil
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
	if protocol == llm.ProtocolGeminiInteractions {
		return rows.readGeminiModel(dec)
	}
	var data catalogDataModel
	var presence domain.EffortPresence
	var maxInputTokens, maxTokens *int64
	switch protocol {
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
		m.SupportsTools = cmp.Or(m.Capabilities.ToolUse.Supported, m.SupportsTools)
		m.SupportsReasoning = cmp.Or(m.Capabilities.Thinking.Supported, m.SupportsReasoning)
		m.SupportsVision = cmp.Or(m.Capabilities.ImageInput.Supported, m.SupportsVision)
		data = m.catalogDataModel
		maxInputTokens, maxTokens = m.MaxInputTokens, m.MaxTokens
	default:
		var err error
		data, presence, err = readOpenAIModel(dec, protocol)
		if err != nil {
			return err
		}
		domain.NormalizeModelEffort(protocol, data.Effort)
	}
	return rows.addModel(data.spec(), presence, true, catalogModelLimits{
		windows: []*int64{
			data.ContextWindow, data.MaxContextWindow, data.ContextLength,
			optionalPositiveInt64(data.RawContext), optionalPositiveInt64(data.RawWindow),
		},
		inputs:  []*int64{maxInputTokens, data.InputTokenLimit},
		outputs: []*int64{maxTokens, data.MaxOutputTokens, data.TopProvider.MaxCompletionTokens},
	})
}

func (rows *catalogRows) readGeminiModel(dec *jsontext.Decoder) error {
	var m struct {
		catalogModelFields
		Name             string   `json:"name"`
		Label            string   `json:"displayName"`
		GeminiInputLimit *int64   `json:"inputTokenLimit"`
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
	return rows.addModel(m.ModelSpec, domain.EffortPresence{}, isGeminiInteractionCandidate(m.Methods), catalogModelLimits{
		windows: []*int64{m.ContextWindow},
		inputs:  []*int64{m.GeminiInputLimit, m.InputTokenLimit},
		outputs: []*int64{m.OutputTokenLimit, m.MaxOutputTokens},
	})
}

func readOpenAIModel(dec *jsontext.Decoder, protocol llm.Protocol) (catalogDataModel, domain.EffortPresence, error) {
	if protocol == llm.ProtocolResponses {
		return readOpenAIResponsesModel(dec)
	}
	var m catalogDataModel
	if err := json.UnmarshalDecode(dec, &m); err != nil {
		return catalogDataModel{}, domain.EffortPresence{}, err
	}
	var presence domain.EffortPresence
	if protocol == llm.ProtocolDeepSeekResponses {
		var err error
		presence, err = decodeEmbeddedEffort(m.RawEffort, protocol, &m.Effort)
		if err != nil {
			return catalogDataModel{}, domain.EffortPresence{}, err
		}
	}
	return m, presence, nil
}

func readOpenAIResponsesModel(dec *jsontext.Decoder) (catalogDataModel, domain.EffortPresence, error) {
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
		return catalogDataModel{}, domain.EffortPresence{}, err
	}
	m.ID = cmp.Or(m.ID, m.Slug)
	var presence domain.EffortPresence
	if m.Levels != nil || m.DefaultLevel != "" {
		presence = domain.EffortPresence{
			LevelsDeclared:  m.Levels != nil,
			DefaultDeclared: strings.TrimSpace(string(m.DefaultLevel)) != "",
		}
		m.Effort = &llm.ModelEffort{DefaultLevel: openAIReasoningLevel(m.DefaultLevel)}
		if m.Levels != nil {
			m.Effort.SupportedLevels = make([]llm.ReasoningEffort, 0, len(m.Levels))
			for _, preset := range m.Levels {
				m.Effort.SupportedLevels = append(m.Effort.SupportedLevels, openAIReasoningLevel(preset.Effort))
			}
		} else if m.DefaultLevel != "" {
			// A default can fill in an omitted list, but not an explicitly empty one.
			m.Effort.SupportedLevels = []llm.ReasoningEffort{m.Effort.DefaultLevel}
		}
	} else {
		var err error
		presence, err = decodeEmbeddedEffort(m.RawEffort, llm.ProtocolResponses, &m.Effort)
		if err != nil {
			return catalogDataModel{}, domain.EffortPresence{}, err
		}
	}
	for _, tier := range m.Tiers {
		if tier.ID.IsExplicit() && !slices.Contains(m.ServiceTiers, tier.ID) {
			m.ServiceTiers = append(m.ServiceTiers, tier.ID)
		}
	}
	return m.catalogDataModel, presence, nil
}

func decodeEmbeddedEffort(raw jsontext.Value, protocol llm.Protocol, dst **llm.ModelEffort) (domain.EffortPresence, error) {
	if len(raw) == 0 || raw.Kind() == 'n' {
		return domain.EffortPresence{}, nil
	}
	var probe struct {
		SupportedLevels jsontext.Value      `json:"supported_levels"`
		DefaultLevel    llm.ReasoningEffort `json:"default_level"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return domain.EffortPresence{}, errors.New("invalid model effort")
	}
	presence := domain.EffortPresence{
		LevelsDeclared:  len(probe.SupportedLevels) > 0,
		DefaultDeclared: strings.TrimSpace(string(probe.DefaultLevel)) != "",
	}
	effort := &llm.ModelEffort{DefaultLevel: probe.DefaultLevel}
	if len(probe.SupportedLevels) > 0 {
		if probe.SupportedLevels.Kind() == 'n' {
			return domain.EffortPresence{}, errors.New("invalid model effort")
		}
		if err := json.Unmarshal(probe.SupportedLevels, &effort.SupportedLevels); err != nil {
			return domain.EffortPresence{}, errors.New("invalid model effort")
		}
	} else if effort.DefaultLevel != "" {
		effort.SupportedLevels = []llm.ReasoningEffort{effort.DefaultLevel}
	}
	if protocol == llm.ProtocolResponses {
		effort.DefaultLevel = openAIReasoningLevel(effort.DefaultLevel)
		for i, level := range effort.SupportedLevels {
			effort.SupportedLevels[i] = openAIReasoningLevel(level)
		}
	}
	*dst = effort
	return presence, nil
}

// Persistent is a distinct level, not a request to use the model default.
func openAIReasoningLevel(level llm.ReasoningEffort) llm.ReasoningEffort {
	if level == "ultra" {
		return llm.ReasoningEffortMax
	}
	return level
}

func (m *catalogDataModel) spec() llm.ModelSpec {
	m.DisplayName = cmp.Or(m.DisplayName, m.Name)
	if m.SupportsTools == nil && slices.Contains(m.SupportedParameters, "tools") {
		m.SupportsTools = new(true)
	}
	if m.SupportsReasoning == nil && ((m.Effort != nil && len(m.Effort.SupportedLevels) > 0) ||
		slices.Contains(m.SupportedParameters, "reasoning")) {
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
