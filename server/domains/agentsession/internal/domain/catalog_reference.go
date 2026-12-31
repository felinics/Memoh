package domain

import (
	"bytes"
	"encoding/json/v2"
	"maps"
	"slices"
	"strings"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	// CatalogReferenceVersionLegacy marks an unmigrated or empty model_reference_json sentinel.
	CatalogReferenceVersionLegacy = 0
	// CatalogReferenceVersionLayered marks the versioned layered reference schema.
	CatalogReferenceVersionLayered = 1

	// ModelOriginRemote identifies a model returned by upstream discovery.
	ModelOriginRemote ModelOrigin = "remote"
	// ModelOriginExtra identifies a model configured only in extra_model_ids.
	ModelOriginExtra ModelOrigin = "extra"
)

var (
	fullResponsesEffortLevels = []llm.ReasoningEffort{
		llm.ReasoningEffortNone,
		llm.ReasoningEffortMinimal,
		llm.ReasoningEffortLow,
		llm.ReasoningEffortMedium,
		llm.ReasoningEffortHigh,
		llm.ReasoningEffortXHigh,
		llm.ReasoningEffortMax,
	}
	fullChatEffortLevels = []llm.ReasoningEffort{
		llm.ReasoningEffortNone,
		llm.ReasoningEffortMinimal,
		llm.ReasoningEffortLow,
		llm.ReasoningEffortMedium,
		llm.ReasoningEffortHigh,
		llm.ReasoningEffortXHigh,
	}
	fullDeepSeekEffortLevels = []llm.ReasoningEffort{
		llm.ReasoningEffortMinimal,
		llm.ReasoningEffortLow,
		llm.ReasoningEffortMedium,
		llm.ReasoningEffortHigh,
		llm.ReasoningEffortXHigh,
		llm.ReasoningEffortMax,
	}
	fullGeminiEffortLevels = []llm.ReasoningEffort{
		llm.ReasoningEffortMinimal,
		llm.ReasoningEffortLow,
		llm.ReasoningEffortMedium,
		llm.ReasoningEffortHigh,
	}
)

// ModelOrigin distinguishes upstream-discovered models from manually configured extra models.
type ModelOrigin string

// EffortPresence records whether upstream explicitly declared reasoning effort levels or default,
// separating omitted effort metadata from explicitly empty or protocol-filtered lists.
type EffortPresence struct {
	LevelsDeclared  bool `json:"levels_declared,omitzero"`
	DefaultDeclared bool `json:"default_declared,omitzero"`
}

// UpstreamCatalog pairs upstream-discovered models with their raw effort presence flags.
type UpstreamCatalog struct {
	Models   []llm.ModelSpec
	Presence map[string]EffortPresence
}

// ReferenceFields carries raw field values looked up from an external reference catalog
// before protocol boundary settlement and proxy safety filtering.
type ReferenceFields struct {
	DisplayName       *string
	ContextWindow     *int64
	InputTokenLimit   *int64
	MaxOutputTokens   *int64
	SupportsTools     *bool
	SupportsReasoning *bool
	SupportsVision    *bool
	EffortLevels      *[]string
	DefaultEffort     *string
}

// ReferenceResult maps exact model IDs to four-state lookup outcomes:
//   - external lookup err != nil: whole-fetch failure
//   - ok && val == nil: per-row or fallback-group failure
//   - !ok: authoritative miss
//   - ok && val != nil: hit with raw reference fields
type ReferenceResult map[string]*ReferenceFields

// ReferenceContribution stores protocol-settled reference fields contributed for one model.
// Raw upstream payloads, credentials, and HTTP headers are never persisted here.
type ReferenceContribution struct {
	Origin            ModelOrigin           `json:"origin,omitzero"`
	DisplayName       *string               `json:"display_name,omitzero"`
	ContextWindow     *int64                `json:"context_window,omitzero"`
	InputTokenLimit   *int64                `json:"input_token_limit,omitzero"`
	MaxOutputTokens   *int64                `json:"max_output_tokens,omitzero"`
	SupportsTools     *bool                 `json:"supports_tools,omitzero"`
	SupportsReasoning *bool                 `json:"supports_reasoning,omitzero"`
	SupportsVision    *bool                 `json:"supports_vision,omitzero"`
	EffortLevels      []llm.ReasoningEffort `json:"effort_levels,omitzero"`
	DefaultEffort     llm.ReasoningEffort   `json:"default_effort,omitzero"`
}

// CatalogReference is the controlled versioned object persisted to model_reference_json.
// Version 0 (or "{}") is the legacy sentinel; Version 1 is the layered schema.
type CatalogReference struct {
	Version        int                              `json:"version,omitzero"`
	EndpointDigest string                           `json:"endpoint_digest,omitzero"`
	Presence       map[string]EffortPresence        `json:"presence,omitzero"`
	Contributions  map[string]ReferenceContribution `json:"contributions,omitzero"`
}

// ReconcileReferenceInput supplies the current connection identity, upstream catalog,
// extra model IDs, previous persisted reference state, and four-state reference lookup outcome.
type ReconcileReferenceInput struct {
	Endpoint      ResolvedEndpoint
	Upstream      UpstreamCatalog
	ExtraModelIDs []string
	Previous      CatalogReference
	Result        ReferenceResult
	Err           error
}

// MarshalCatalogReference encodes ref into JSONB bytes for model_reference_json.
// Version 0 encodes as "{}" (the legacy sentinel); Version 1 encodes the layered object.
func MarshalCatalogReference(ref CatalogReference) ([]byte, error) {
	if err := validateCatalogReferenceSchema(ref); err != nil {
		return nil, err
	}
	if ref.Version == CatalogReferenceVersionLegacy {
		return []byte("{}"), nil
	}
	raw, err := json.Marshal(ref)
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, llm.CodeProviderStoreFailed, "failed to encode provider model reference")
	}
	return raw, nil
}

// UnmarshalCatalogReference strictly decodes model_reference_json bytes.
// Empty input or "{}" decodes as Version 0 (legacy). Unknown fields, non-object JSON,
// and unsupported versions fail closed.
func UnmarshalCatalogReference(raw []byte) (CatalogReference, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return CatalogReference{}, nil
	}
	if trimmed[0] != '{' {
		return CatalogReference{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "invalid stored provider model reference")
	}
	var ref CatalogReference
	if err := json.Unmarshal(trimmed, &ref, json.RejectUnknownMembers(true)); err != nil {
		return CatalogReference{}, apperr.Wrap(err, apperr.KindInternal, llm.CodeProviderStoreFailed, "invalid stored provider model reference")
	}
	if err := validateCatalogReferenceSchema(ref); err != nil {
		return CatalogReference{}, err
	}
	return ref, nil
}

// ReconcileReference computes the next versioned CatalogReference from upstream models,
// extra model IDs, previous online reference state, and a four-state external lookup result.
// Input values are never mutated.
func ReconcileReference(in ReconcileReferenceInput) CatalogReference {
	protocol := in.Endpoint.Protocol
	if !protocol.Valid() || protocol == llm.ProtocolACP {
		return CatalogReference{}
	}
	digest := in.Endpoint.EndpointDigest()
	canCarryOver := in.Previous.Version == CatalogReferenceVersionLayered &&
		digest != "" &&
		in.Previous.EndpointDigest != "" &&
		in.Previous.EndpointDigest == digest

	next := CatalogReference{
		Version:        CatalogReferenceVersionLayered,
		EndpointDigest: digest,
	}
	remoteSeen := make(map[string]struct{}, len(in.Upstream.Models))
	for _, rawSpec := range in.Upstream.Models {
		id := strings.TrimSpace(rawSpec.ID)
		if id == "" {
			continue
		}
		remoteSeen[id] = struct{}{}
		recorded, hasRecorded := in.Upstream.Presence[id]
		presence := effectiveUpstreamPresence(rawSpec, recorded, hasRecorded)
		if presence.LevelsDeclared || presence.DefaultDeclared {
			if next.Presence == nil {
				next.Presence = make(map[string]EffortPresence)
			}
			next.Presence[id] = presence
		}
		reconcileOneReference(&next, in, id, ModelOriginRemote, rawSpec, presence, canCarryOver)
	}
	for _, rawID := range in.ExtraModelIDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		if _, isRemote := remoteSeen[id]; isRemote {
			continue
		}
		reconcileOneReference(&next, in, id, ModelOriginExtra, llm.ModelSpec{ID: id}, EffortPresence{}, canCarryOver)
	}
	return next
}

// Valid reports whether o is empty, "remote", or "extra".
func (o ModelOrigin) Valid() bool {
	return o == "" || o == ModelOriginRemote || o == ModelOriginExtra
}

// Clone returns a deep copy of f with isolated pointer and slice storage.
func (f ReferenceFields) Clone() ReferenceFields {
	var effortLevels *[]string
	if f.EffortLevels != nil {
		cloned := slices.Clone(*f.EffortLevels)
		effortLevels = &cloned
	}
	return ReferenceFields{
		DisplayName:       cloneOptionalString(f.DisplayName),
		ContextWindow:     cloneOptionalInt64(f.ContextWindow),
		InputTokenLimit:   cloneOptionalInt64(f.InputTokenLimit),
		MaxOutputTokens:   cloneOptionalInt64(f.MaxOutputTokens),
		SupportsTools:     cloneOptionalBool(f.SupportsTools),
		SupportsReasoning: cloneOptionalBool(f.SupportsReasoning),
		SupportsVision:    cloneOptionalBool(f.SupportsVision),
		EffortLevels:      effortLevels,
		DefaultEffort:     cloneOptionalString(f.DefaultEffort),
	}
}

// Clone returns a deep copy of c with isolated pointer and slice storage.
func (c ReferenceContribution) Clone() ReferenceContribution {
	return ReferenceContribution{
		Origin:            c.Origin,
		DisplayName:       cloneOptionalString(c.DisplayName),
		ContextWindow:     cloneOptionalInt64(c.ContextWindow),
		InputTokenLimit:   cloneOptionalInt64(c.InputTokenLimit),
		MaxOutputTokens:   cloneOptionalInt64(c.MaxOutputTokens),
		SupportsTools:     cloneOptionalBool(c.SupportsTools),
		SupportsReasoning: cloneOptionalBool(c.SupportsReasoning),
		SupportsVision:    cloneOptionalBool(c.SupportsVision),
		EffortLevels:      slices.Clone(c.EffortLevels),
		DefaultEffort:     c.DefaultEffort,
	}
}

// IsEmpty reports whether c contributes no metadata fields.
func (c ReferenceContribution) IsEmpty() bool {
	return c.DisplayName == nil &&
		c.ContextWindow == nil &&
		c.InputTokenLimit == nil &&
		c.MaxOutputTokens == nil &&
		c.SupportsTools == nil &&
		c.SupportsReasoning == nil &&
		c.SupportsVision == nil &&
		len(c.EffortLevels) == 0 &&
		c.DefaultEffort == ""
}

// Clone returns a deep copy of r with isolated map and field storage.
func (r CatalogReference) Clone() CatalogReference {
	out := CatalogReference{
		Version:        r.Version,
		EndpointDigest: r.EndpointDigest,
		Presence:       maps.Clone(r.Presence),
	}
	if len(r.Contributions) > 0 {
		out.Contributions = make(map[string]ReferenceContribution, len(r.Contributions))
		for id, contrib := range r.Contributions {
			out.Contributions[id] = contrib.Clone()
		}
	}
	return out
}

// FilledContextWindows counts models whose missing context window is supplied by r.
func (r CatalogReference) FilledContextWindows() int32 {
	var count int32
	for _, contrib := range r.Contributions {
		if contrib.ContextWindow != nil {
			count++
		}
	}
	return count
}

func reconcileOneReference(
	next *CatalogReference,
	in ReconcileReferenceInput,
	id string,
	origin ModelOrigin,
	upstreamSpec llm.ModelSpec,
	presence EffortPresence,
	canCarryOver bool,
) {
	var contrib ReferenceContribution
	switch {
	case in.Err != nil:
		contrib = carryOverReference(in, id, origin, upstreamSpec, presence, canCarryOver)
	default:
		rawFields, ok := in.Result[id]
		switch {
		case !ok:
			return
		case rawFields == nil:
			contrib = carryOverReference(in, id, origin, upstreamSpec, presence, canCarryOver)
		default:
			contrib = settleReferenceFields(
				in.Endpoint.Protocol,
				in.Endpoint.IsCustomBaseURL,
				origin,
				upstreamSpec,
				presence,
				*rawFields,
				true,
			)
		}
	}
	if contrib.IsEmpty() {
		return
	}
	if next.Contributions == nil {
		next.Contributions = make(map[string]ReferenceContribution)
	}
	next.Contributions[id] = contrib
}

func carryOverReference(
	in ReconcileReferenceInput,
	id string,
	origin ModelOrigin,
	upstreamSpec llm.ModelSpec,
	presence EffortPresence,
	canCarryOver bool,
) ReferenceContribution {
	if !canCarryOver {
		return ReferenceContribution{}
	}
	prev, ok := in.Previous.Contributions[id]
	if !ok || prev.Origin == "" || prev.Origin != origin {
		return ReferenceContribution{}
	}
	return settleReferenceFields(
		in.Endpoint.Protocol,
		in.Endpoint.IsCustomBaseURL,
		origin,
		upstreamSpec,
		presence,
		contributionToReferenceFields(prev),
		false,
	)
}

func contributionToReferenceFields(c ReferenceContribution) ReferenceFields {
	out := ReferenceFields{
		DisplayName:       cloneOptionalString(c.DisplayName),
		ContextWindow:     cloneOptionalInt64(c.ContextWindow),
		InputTokenLimit:   cloneOptionalInt64(c.InputTokenLimit),
		MaxOutputTokens:   cloneOptionalInt64(c.MaxOutputTokens),
		SupportsTools:     cloneOptionalBool(c.SupportsTools),
		SupportsReasoning: cloneOptionalBool(c.SupportsReasoning),
		SupportsVision:    cloneOptionalBool(c.SupportsVision),
	}
	if len(c.EffortLevels) > 0 {
		levels := make([]string, len(c.EffortLevels))
		for i, level := range c.EffortLevels {
			levels[i] = string(level)
		}
		out.EffortLevels = &levels
	}
	if c.DefaultEffort != "" {
		def := string(c.DefaultEffort)
		out.DefaultEffort = &def
	}
	return out
}

func settleReferenceFields(
	protocol llm.Protocol,
	isCustomProxy bool,
	origin ModelOrigin,
	upstream llm.ModelSpec,
	presence EffortPresence,
	raw ReferenceFields,
	deriveDefault bool,
) ReferenceContribution {
	out := ReferenceContribution{Origin: origin}
	settleReferenceDisplayName(&out, upstream, raw)
	settleReferenceLimits(&out, upstream, raw)
	settleReferenceCapabilities(&out, isCustomProxy, upstream, raw)
	settleReferenceEffort(&out, protocol, isCustomProxy, upstream, presence, raw, deriveDefault)
	return out
}

func settleReferenceDisplayName(out *ReferenceContribution, upstream llm.ModelSpec, raw ReferenceFields) {
	if strings.TrimSpace(upstream.DisplayName) != "" || raw.DisplayName == nil {
		return
	}
	name, err := validateOptionalDisplayName(*raw.DisplayName, "models.display_name")
	if err == nil && name != "" {
		out.DisplayName = &name
	}
}

func settleReferenceLimits(out *ReferenceContribution, upstream llm.ModelSpec, raw ReferenceFields) {
	settleReferenceContextWindow(out, upstream, raw.ContextWindow)
	effectiveCtx := upstream.ContextWindow
	if effectiveCtx == nil {
		effectiveCtx = out.ContextWindow
	}
	if upstream.InputTokenLimit == nil && validBoundedLimit(raw.InputTokenLimit, effectiveCtx, true) {
		out.InputTokenLimit = new(*raw.InputTokenLimit)
	}
	if upstream.MaxOutputTokens == nil && validBoundedLimit(raw.MaxOutputTokens, effectiveCtx, false) {
		out.MaxOutputTokens = new(*raw.MaxOutputTokens)
	}
}

func settleReferenceContextWindow(out *ReferenceContribution, upstream llm.ModelSpec, rawCtx *int64) {
	if upstream.ContextWindow != nil || rawCtx == nil || !validReferenceWindow(*rawCtx) {
		return
	}
	if upstream.InputTokenLimit != nil && *rawCtx < *upstream.InputTokenLimit {
		return
	}
	if upstream.MaxOutputTokens != nil && *rawCtx < *upstream.MaxOutputTokens {
		return
	}
	out.ContextWindow = new(*rawCtx)
}

func validBoundedLimit(val, upper *int64, checkWindowCap bool) bool {
	if val == nil || *val <= 0 {
		return false
	}
	if checkWindowCap && *val > maxSafeContextWindow {
		return false
	}
	return upper == nil || *val <= *upper
}

func settleReferenceCapabilities(out *ReferenceContribution, isCustomProxy bool, upstream llm.ModelSpec, raw ReferenceFields) {
	if upstream.SupportsTools == nil && raw.SupportsTools != nil && (!isCustomProxy || *raw.SupportsTools) {
		out.SupportsTools = new(*raw.SupportsTools)
	}
	if upstream.SupportsReasoning == nil && raw.SupportsReasoning != nil && (!isCustomProxy || *raw.SupportsReasoning) {
		out.SupportsReasoning = new(*raw.SupportsReasoning)
	}
	if upstream.SupportsVision == nil && raw.SupportsVision != nil && (!isCustomProxy || *raw.SupportsVision) {
		out.SupportsVision = new(*raw.SupportsVision)
	}
}

func settleReferenceEffort(
	out *ReferenceContribution,
	protocol llm.Protocol,
	isCustomProxy bool,
	upstream llm.ModelSpec,
	presence EffortPresence,
	raw ReferenceFields,
	deriveDefault bool,
) {
	if protocol == llm.ProtocolMessages || protocol == llm.ProtocolACP {
		return
	}
	if upstream.SupportsReasoning != nil && !*upstream.SupportsReasoning {
		return
	}
	if out.SupportsReasoning != nil && !*out.SupportsReasoning {
		return
	}
	if !presence.LevelsDeclared {
		settleReferenceEffortLevels(out, protocol, isCustomProxy, upstream, presence, raw, deriveDefault)
		return
	}
	if !presence.DefaultDeclared && raw.DefaultEffort != nil && upstream.Effort != nil && len(upstream.Effort.SupportedLevels) > 0 {
		cand := normalizeReferenceEffortLevel(protocol, *raw.DefaultEffort)
		if cand != "" && effortListContains(protocol, upstream.Effort.SupportedLevels, cand) {
			out.DefaultEffort = cand
		}
	}
}

func settleReferenceEffortLevels(
	out *ReferenceContribution,
	protocol llm.Protocol,
	isCustomProxy bool,
	upstream llm.ModelSpec,
	presence EffortPresence,
	raw ReferenceFields,
	deriveDefault bool,
) {
	if raw.EffortLevels == nil {
		return
	}
	levels := normalizeReferenceEffortSlice(protocol, *raw.EffortLevels)
	if len(levels) == 0 {
		return
	}
	if isCustomProxy && isRestrictiveReferenceEffort(protocol, levels) {
		return
	}
	if presence.DefaultDeclared && upstream.Effort != nil && upstream.Effort.DefaultLevel != "" &&
		!effortListContains(protocol, levels, upstream.Effort.DefaultLevel) {
		return
	}
	out.EffortLevels = levels
	if presence.DefaultDeclared {
		return
	}
	out.DefaultEffort = resolveReferenceDefaultEffort(protocol, levels, raw.DefaultEffort, deriveDefault)
}

func resolveReferenceDefaultEffort(
	protocol llm.Protocol,
	levels []llm.ReasoningEffort,
	rawDefault *string,
	deriveDefault bool,
) llm.ReasoningEffort {
	if rawDefault != nil {
		cand := normalizeReferenceEffortLevel(protocol, *rawDefault)
		if cand != "" && slices.Contains(levels, cand) {
			return cand
		}
		if protocol == llm.ProtocolDeepSeekResponses {
			return defaultReferenceEffort(protocol, levels)
		}
		return ""
	}
	if !deriveDefault {
		return ""
	}
	return defaultReferenceEffort(protocol, levels)
}

func normalizeReferenceEffortSlice(protocol llm.Protocol, raw []string) []llm.ReasoningEffort {
	out := make([]llm.ReasoningEffort, 0, len(raw))
	for _, item := range raw {
		level := normalizeReferenceEffortLevel(protocol, item)
		if level != "" && !slices.Contains(out, level) {
			out = append(out, level)
		}
	}
	return out
}

// normalizeReferenceEffortLevel applies protocol hard boundaries to raw reference strings.
// Responses maps "ultra" to "max" and never treats "disabled" as "auto".
func normalizeReferenceEffortLevel(protocol llm.Protocol, raw string) llm.ReasoningEffort {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "disabled" {
		return ""
	}
	level := llm.ReasoningEffort(trimmed)
	if protocol == llm.ProtocolResponses && level == "ultra" {
		level = llm.ReasoningEffortMax
	}
	return catalogEffortLevel(protocol, level)
}

func isRestrictiveReferenceEffort(protocol llm.Protocol, levels []llm.ReasoningEffort) bool {
	required := fullProtocolEffortLevels(protocol)
	if len(required) == 0 {
		return true
	}
	for _, req := range required {
		if !slices.Contains(levels, req) {
			return true
		}
	}
	return false
}

func fullProtocolEffortLevels(protocol llm.Protocol) []llm.ReasoningEffort {
	switch protocol {
	case llm.ProtocolResponses:
		return fullResponsesEffortLevels
	case llm.ProtocolChatCompletions:
		return fullChatEffortLevels
	case llm.ProtocolDeepSeekResponses:
		return fullDeepSeekEffortLevels
	case llm.ProtocolGeminiInteractions:
		return fullGeminiEffortLevels
	default:
		return nil
	}
}

func defaultReferenceEffort(protocol llm.Protocol, levels []llm.ReasoningEffort) llm.ReasoningEffort {
	if len(levels) == 0 {
		return ""
	}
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
	default:
		return ""
	}
}

func effectiveUpstreamPresence(spec llm.ModelSpec, recorded EffortPresence, hasRecorded bool) EffortPresence {
	if hasRecorded {
		return recorded
	}
	if spec.Effort != nil {
		if spec.Effort.SupportedLevels != nil {
			recorded.LevelsDeclared = true
		}
		if strings.TrimSpace(string(spec.Effort.DefaultLevel)) != "" {
			recorded.DefaultDeclared = true
		}
	}
	return recorded
}

func validateCatalogReferenceSchema(ref CatalogReference) error {
	switch ref.Version {
	case CatalogReferenceVersionLegacy:
		if ref.EndpointDigest != "" || len(ref.Presence) > 0 || len(ref.Contributions) > 0 {
			return apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "legacy model reference sentinel must be empty")
		}
		return nil
	case CatalogReferenceVersionLayered:
		for id, contrib := range ref.Contributions {
			if strings.TrimSpace(id) == "" || !contrib.Origin.Valid() {
				return apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "invalid stored model reference contribution")
			}
		}
		return nil
	default:
		return apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "unsupported provider model reference version")
	}
}

func validReferenceWindow(v int64) bool {
	return v > 0 && v <= maxSafeContextWindow
}

func cloneOptionalString(v *string) *string {
	if v == nil {
		return nil
	}
	return new(*v)
}
