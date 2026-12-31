package domain

import (
	"maps"
	"slices"
	"strings"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

type candidateModel struct {
	spec     llm.ModelSpec
	origin   ModelOrigin
	presence EffortPresence
}

// CatalogProjection is the immutable result of projecting a ProviderCatalog through
// upstream declarations, manual extras, reference and built-in fallbacks, ordered
// override rules, and protocol hard constraints.
type CatalogProjection struct {
	endpoint          ResolvedEndpoint
	admission         llm.CatalogAdmissionMode
	managementState   llm.CatalogManagementState
	configuredDefault string
	effectiveDefault  string
	legacy            bool
	settings          *llm.ModelSettings
	reference         CatalogReference
	legacyExtras      map[string]llm.ModelSpec
	builtin           map[string]ReferenceFields
	knownModels       []llm.ModelSpec
	effectiveModels   []llm.ModelSpec
	activeByID        map[string]llm.ModelSpec
	disabledIDs       map[string]struct{}
	provenance        []llm.ModelFieldProvenance
}

// ProjectCatalog purely derives the effective catalog view, runtime resolver state,
// and field-level provenance from c without I/O, clocks, or mutating any inputs.
func ProjectCatalog(c ProviderCatalog) (CatalogProjection, error) {
	cfg, ok := llm.CanonicalProtocolConfig(c.Config)
	if !ok {
		return CatalogProjection{}, apperr.FieldError(llm.CodeProviderInvalidInput, "protocol_config is required", "protocol_config", apperr.ViolationRequired, "protocol_config is required")
	}
	ep, err := ResolveEndpoint(cfg)
	if err != nil {
		return CatalogProjection{}, err
	}
	if err = ValidateModelSettings(ep.Protocol, c.Settings); err != nil {
		return CatalogProjection{}, err
	}
	if err = validateCatalogReferenceSchema(c.Reference); err != nil {
		return CatalogProjection{}, err
	}
	proj := initCatalogProjection(ep, c)
	candidates, err := buildProjectionCandidates(proj, c)
	if err != nil {
		return CatalogProjection{}, err
	}
	if err = populateProjectedModels(&proj, candidates); err != nil {
		return CatalogProjection{}, err
	}
	proj.effectiveDefault = resolveEffectiveDefault(proj)
	return proj, nil
}

// Resolve selects the effective ModelSpec for requested (or the configured default when empty),
// enforcing admission mode, disable rules, and matching override rules including on open catalogs.
func (p CatalogProjection) Resolve(requested string) (llm.ModelSpec, error) {
	if !p.admission.Valid() {
		return llm.ModelSpec{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "catalog projection is not initialized")
	}
	model, err := ValidateModelName(requested, "model")
	if err != nil {
		return llm.ModelSpec{}, err
	}
	if model == "" {
		model, err = ValidateModelName(p.configuredDefault, "model")
		if err != nil {
			return llm.ModelSpec{}, err
		}
	}
	if model == "" {
		return llm.ModelSpec{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"model is required when provider has no default_model",
			"model",
			apperr.ViolationRequired,
			"model is required",
		)
	}
	return p.resolveAdmittedModel(model)
}

// HTTPView returns the HTTP model catalog selection view backed by this projection.
// Open catalogs keep Models nil while exposing known candidates and provenance in Projection.
func (p CatalogProjection) HTTPView() llm.HTTPModelCatalog {
	info := p.ProjectionInfo()
	var models []llm.ModelSpec
	if p.admission != llm.CatalogAdmissionOpen {
		models = p.EffectiveModels()
	}
	return llm.HTTPModelCatalog{
		ModelSettings: p.settings.Clone(),
		DefaultModel:  p.effectiveDefault,
		Models:        models,
		Projection:    &info,
	}
}

// EffectiveModels returns a deep-cloned slice of active (non-disabled) projected models.
func (p CatalogProjection) EffectiveModels() []llm.ModelSpec {
	if p.effectiveModels == nil {
		return nil
	}
	return cloneModelSpecs(p.effectiveModels)
}

// IsDisabled reports whether modelID is excluded by an exact disable override rule.
func (p CatalogProjection) IsDisabled(modelID string) bool {
	if modelID == "" || len(p.disabledIDs) == 0 {
		return false
	}
	_, ok := p.disabledIDs[modelID]
	return ok
}

// ManagementState reports whether the projected catalog is managed in legacy or layered mode.
func (p CatalogProjection) ManagementState() llm.CatalogManagementState {
	return p.managementState
}

// AdmissionMode reports how runtime selection admits model IDs for this catalog.
func (p CatalogProjection) AdmissionMode() llm.CatalogAdmissionMode {
	return p.admission
}

// ProjectionInfo returns a deep-cloned snapshot of admission mode, management state,
// known models (including disabled entries), and field-level provenance.
func (p CatalogProjection) ProjectionInfo() llm.CatalogProjectionInfo {
	return llm.CatalogProjectionInfo{
		Admission:       p.admission,
		ManagementState: p.managementState,
		KnownModels:     cloneModelSpecs(p.knownModels),
		Provenance:      cloneProvenanceSlice(p.provenance),
	}
}

// DefaultModel returns the projected active default model ID, or "" when none is active.
func (p CatalogProjection) DefaultModel() string {
	return p.effectiveDefault
}

func (p CatalogProjection) resolveAdmittedModel(model string) (llm.ModelSpec, error) {
	switch p.admission {
	case llm.CatalogAdmissionEmpty:
		return llm.ModelSpec{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"model is not in provider model catalog",
			"model",
			apperr.ViolationNotAllowed,
			"provider model catalog is empty",
		)
	case llm.CatalogAdmissionRestricted:
		if p.IsDisabled(model) {
			return llm.ModelSpec{}, disabledModelError()
		}
		if spec, ok := p.activeByID[model]; ok {
			return spec.Clone(), nil
		}
		return llm.ModelSpec{}, apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"model is not in provider model catalog",
			"model",
			apperr.ViolationNotAllowed,
			"model must match an entry in provider models",
		)
	default:
		return p.resolveOpenModel(model)
	}
}

func (p CatalogProjection) resolveOpenModel(model string) (llm.ModelSpec, error) {
	if p.IsDisabled(model) {
		return llm.ModelSpec{}, disabledModelError()
	}
	if spec, ok := p.activeByID[model]; ok {
		return spec.Clone(), nil
	}
	projected, _, disabled, err := p.projectCandidate(candidateModel{
		spec:   llm.ModelSpec{ID: model},
		origin: ModelOriginExtra,
	})
	if err != nil {
		return llm.ModelSpec{}, err
	}
	if disabled {
		return llm.ModelSpec{}, disabledModelError()
	}
	return projected.Clone(), nil
}

func (p CatalogProjection) projectCandidate(cand candidateModel) (llm.ModelSpec, map[string]llm.ModelFieldSource, bool, error) {
	st := newProjectedModelState(cand.spec, initialUpstreamProvenance(cand.spec, cand.origin))
	presence := cand.presence
	p.fillReferenceLayer(&st, cand.origin, &presence)
	p.fillBuiltinLayer(&st, cand.origin, &presence)
	if p.settings != nil && len(p.settings.ModelOverrides) > 0 {
		if err := st.applyRules(p.endpoint.Protocol, p.settings.ModelOverrides); err != nil {
			return llm.ModelSpec{}, nil, false, err
		}
	}
	if st.spec.SupportsReasoning == nil &&
		!st.cleared[llm.ModelOverrideClearSupportsReasoning] &&
		st.spec.Effort != nil && len(st.spec.Effort.SupportedLevels) > 0 {
		st.spec.SupportsReasoning = new(true)
		st.provenance[string(llm.ModelOverrideClearSupportsReasoning)] = llm.ModelFieldSourceBuiltin
	}
	if err := finalizeProjectedSpec(p.endpoint.Protocol, &st.spec); err != nil {
		return llm.ModelSpec{}, nil, false, err
	}
	return st.spec, st.provenance, st.disabled, nil
}

func (p CatalogProjection) fillReferenceLayer(st *projectedModelState, origin ModelOrigin, presence *EffortPresence) {
	raw, ok := p.lookupReferenceFields(st.spec.ID, origin)
	if !ok {
		return
	}
	isCustomProxy := p.endpoint.IsCustomBaseURL && !p.legacy
	settled := settleReferenceFields(
		p.endpoint.Protocol,
		isCustomProxy,
		origin,
		st.spec,
		*presence,
		raw,
		false,
	)
	applySettledLayer(st, settled, llm.ModelFieldSourceReference, presence)
}

func (p CatalogProjection) fillBuiltinLayer(st *projectedModelState, origin ModelOrigin, presence *EffortPresence) {
	if len(p.builtin) == 0 {
		return
	}
	raw, ok := p.builtin[st.spec.ID]
	if !ok {
		return
	}
	settled := settleReferenceFields(
		p.endpoint.Protocol,
		p.endpoint.IsCustomBaseURL,
		origin,
		st.spec,
		*presence,
		raw,
		true,
	)
	applySettledLayer(st, settled, llm.ModelFieldSourceBuiltin, presence)
}

func (p CatalogProjection) lookupReferenceFields(id string, origin ModelOrigin) (ReferenceFields, bool) {
	if p.legacy {
		if origin != ModelOriginExtra {
			return ReferenceFields{}, false
		}
		meta, ok := p.legacyExtras[id]
		if !ok {
			return ReferenceFields{}, false
		}
		return modelSpecToReferenceFields(meta), true
	}
	contrib, ok := p.reference.Contributions[id]
	if !ok {
		return ReferenceFields{}, false
	}
	return contributionToReferenceFields(contrib), true
}

func initCatalogProjection(ep ResolvedEndpoint, c ProviderCatalog) CatalogProjection {
	admission := classifyAdmissionMode(c.Base)
	state := llm.CatalogManagementLayered
	if c.Legacy {
		state = llm.CatalogManagementLegacy
	}
	proj := CatalogProjection{
		endpoint:          ep,
		admission:         admission,
		managementState:   state,
		configuredDefault: ep.DefaultModel,
		legacy:            c.Legacy,
		settings:          c.Settings.Clone(),
		reference:         c.Reference.Clone(),
		builtin:           cloneReferenceFieldsMap(c.Builtin),
		activeByID:        make(map[string]llm.ModelSpec),
		disabledIDs:       collectDisabledModelIDs(c.Settings),
	}
	if c.Legacy && len(c.ExtraMetadata) > 0 {
		proj.legacyExtras = make(map[string]llm.ModelSpec, len(c.ExtraMetadata))
		for _, row := range c.ExtraMetadata {
			id := strings.TrimSpace(row.ID)
			if id != "" {
				proj.legacyExtras[id] = row.Clone()
			}
		}
	}
	return proj
}

func classifyAdmissionMode(base []llm.ModelSpec) llm.CatalogAdmissionMode {
	if base == nil {
		return llm.CatalogAdmissionOpen
	}
	if len(base) == 0 {
		return llm.CatalogAdmissionEmpty
	}
	return llm.CatalogAdmissionRestricted
}

func collectDisabledModelIDs(settings *llm.ModelSettings) map[string]struct{} {
	if settings == nil {
		return nil
	}
	var disabled map[string]struct{}
	for _, rule := range settings.ModelOverrides {
		if rule.Member != llm.ModelMemberActionDisable {
			continue
		}
		if disabled == nil {
			disabled = make(map[string]struct{})
		}
		disabled[rule.Pattern] = struct{}{}
	}
	return disabled
}

func buildProjectionCandidates(proj CatalogProjection, c ProviderCatalog) ([]candidateModel, error) {
	if proj.admission == llm.CatalogAdmissionEmpty {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(c.Base))
	candidates := make([]candidateModel, 0, len(c.Base))
	for _, rawSpec := range c.Base {
		cand, err := normalizeUpstreamCandidate(proj.endpoint.Protocol, rawSpec, seen, proj.reference, proj.legacy)
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, cand)
	}
	if proj.settings == nil {
		return candidates, nil
	}
	for _, id := range proj.settings.ExtraModelIDs {
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		candidates = append(candidates, candidateModel{
			spec:   llm.ModelSpec{ID: id},
			origin: ModelOriginExtra,
		})
	}
	return candidates, nil
}

func normalizeUpstreamCandidate(
	protocol llm.Protocol,
	rawSpec llm.ModelSpec,
	seen map[string]struct{},
	ref CatalogReference,
	legacy bool,
) (candidateModel, error) {
	norm, err := normalizeOneModelSpec(rawSpec, seen)
	if err != nil {
		return candidateModel{}, err
	}
	var recorded EffortPresence
	var hasRecorded bool
	if !legacy {
		recorded, hasRecorded = ref.Presence[norm.ID]
	}
	presence := effectiveUpstreamPresence(norm, recorded, hasRecorded)
	if protocol == llm.ProtocolMessages {
		norm.Effort = nil
	} else {
		NormalizeModelEffort(protocol, norm.Effort)
		if norm.Effort != nil && norm.Effort.SupportedLevels == nil && norm.Effort.DefaultLevel == "" {
			norm.Effort = nil
		}
	}
	norm.ServiceTiers = normalizeServiceTiers(protocol, norm.ServiceTiers)
	return candidateModel{
		spec:     norm,
		origin:   ModelOriginRemote,
		presence: presence,
	}, nil
}

func populateProjectedModels(proj *CatalogProjection, candidates []candidateModel) error {
	if proj.admission == llm.CatalogAdmissionEmpty {
		proj.effectiveModels = []llm.ModelSpec{}
		return nil
	}
	if proj.admission == llm.CatalogAdmissionRestricted {
		proj.effectiveModels = make([]llm.ModelSpec, 0, len(candidates))
	}
	if len(candidates) > 0 {
		proj.knownModels = make([]llm.ModelSpec, 0, len(candidates))
		proj.provenance = make([]llm.ModelFieldProvenance, 0, len(candidates))
	}
	for _, cand := range candidates {
		spec, fields, disabled, err := proj.projectCandidate(cand)
		if err != nil {
			return err
		}
		proj.knownModels = append(proj.knownModels, spec)
		proj.provenance = append(proj.provenance, llm.ModelFieldProvenance{
			ModelID: spec.ID,
			Fields:  maps.Clone(fields),
		})
		if !disabled {
			proj.effectiveModels = append(proj.effectiveModels, spec)
			proj.activeByID[spec.ID] = spec
		}
	}
	return nil
}

func resolveEffectiveDefault(proj CatalogProjection) string {
	if proj.configuredDefault == "" {
		return ""
	}
	switch proj.admission {
	case llm.CatalogAdmissionEmpty:
		return ""
	case llm.CatalogAdmissionRestricted:
		if _, ok := proj.activeByID[proj.configuredDefault]; ok {
			return proj.configuredDefault
		}
		return ""
	default:
		if proj.IsDisabled(proj.configuredDefault) {
			return ""
		}
		return proj.configuredDefault
	}
}

func initialUpstreamProvenance(spec llm.ModelSpec, origin ModelOrigin) map[string]llm.ModelFieldSource {
	fields := make(map[string]llm.ModelFieldSource)
	if origin != ModelOriginRemote {
		return fields
	}
	src := llm.ModelFieldSourceUpstream
	recordScalarProvenance(fields, spec, src)
	if spec.Effort != nil {
		if spec.Effort.SupportedLevels != nil {
			fields[string(llm.ModelOverrideClearEffortLevels)] = src
		}
		if spec.Effort.DefaultLevel != "" {
			fields[string(llm.ModelOverrideClearDefaultEffort)] = src
		}
	}
	if len(spec.ServiceTiers) > 0 {
		fields[string(llm.ModelOverrideClearServiceTiers)] = src
	}
	return fields
}

func recordScalarProvenance(fields map[string]llm.ModelFieldSource, spec llm.ModelSpec, src llm.ModelFieldSource) {
	if spec.DisplayName != "" {
		fields[string(llm.ModelOverrideClearDisplayName)] = src
	}
	if spec.ContextWindow != nil {
		fields[string(llm.ModelOverrideClearContextWindow)] = src
	}
	if spec.InputTokenLimit != nil {
		fields[string(llm.ModelOverrideClearInputTokenLimit)] = src
	}
	if spec.MaxOutputTokens != nil {
		fields[string(llm.ModelOverrideClearMaxOutputTokens)] = src
	}
	if spec.EffectiveContextWindowPercent != nil {
		fields[string(llm.ModelOverrideClearEffectiveContextWindowPercent)] = src
	}
	if spec.AutoCompactionTokenLimit != nil {
		fields[string(llm.ModelOverrideClearAutoCompactionTokenLimit)] = src
	}
	if spec.SupportsTools != nil {
		fields[string(llm.ModelOverrideClearSupportsTools)] = src
	}
	if spec.SupportsReasoning != nil {
		fields[string(llm.ModelOverrideClearSupportsReasoning)] = src
	}
	if spec.SupportsVision != nil {
		fields[string(llm.ModelOverrideClearSupportsVision)] = src
	}
}

func applySettledLayer(
	st *projectedModelState,
	settled ReferenceContribution,
	source llm.ModelFieldSource,
	presence *EffortPresence,
) {
	applySettledScalars(st, settled, source)
	applySettledEffort(st, settled, source, presence)
}

func applySettledScalars(st *projectedModelState, settled ReferenceContribution, source llm.ModelFieldSource) {
	if st.spec.DisplayName == "" && settled.DisplayName != nil {
		st.spec.DisplayName = *settled.DisplayName
		st.provenance[string(llm.ModelOverrideClearDisplayName)] = source
	}
	if st.spec.ContextWindow == nil && settled.ContextWindow != nil {
		st.spec.ContextWindow = cloneOptionalInt64(settled.ContextWindow)
		st.provenance[string(llm.ModelOverrideClearContextWindow)] = source
	}
	if st.spec.InputTokenLimit == nil && settled.InputTokenLimit != nil {
		st.spec.InputTokenLimit = cloneOptionalInt64(settled.InputTokenLimit)
		st.provenance[string(llm.ModelOverrideClearInputTokenLimit)] = source
	}
	if st.spec.MaxOutputTokens == nil && settled.MaxOutputTokens != nil {
		st.spec.MaxOutputTokens = cloneOptionalInt64(settled.MaxOutputTokens)
		st.provenance[string(llm.ModelOverrideClearMaxOutputTokens)] = source
	}
	if st.spec.SupportsTools == nil && settled.SupportsTools != nil {
		st.spec.SupportsTools = cloneOptionalBool(settled.SupportsTools)
		st.provenance[string(llm.ModelOverrideClearSupportsTools)] = source
	}
	if st.spec.SupportsReasoning == nil && settled.SupportsReasoning != nil {
		st.spec.SupportsReasoning = cloneOptionalBool(settled.SupportsReasoning)
		st.provenance[string(llm.ModelOverrideClearSupportsReasoning)] = source
	}
	if st.spec.SupportsVision == nil && settled.SupportsVision != nil {
		st.spec.SupportsVision = cloneOptionalBool(settled.SupportsVision)
		st.provenance[string(llm.ModelOverrideClearSupportsVision)] = source
	}
}

func applySettledEffort(
	st *projectedModelState,
	settled ReferenceContribution,
	source llm.ModelFieldSource,
	presence *EffortPresence,
) {
	if len(settled.EffortLevels) > 0 && !presence.LevelsDeclared {
		var existingDefault llm.ReasoningEffort
		if st.spec.Effort != nil {
			existingDefault = st.spec.Effort.DefaultLevel
		}
		st.spec.Effort = &llm.ModelEffort{
			SupportedLevels: slices.Clone(settled.EffortLevels),
			DefaultLevel:    existingDefault,
		}
		st.provenance[string(llm.ModelOverrideClearEffortLevels)] = source
		presence.LevelsDeclared = true
	}
	if settled.DefaultEffort != "" && !presence.DefaultDeclared && st.spec.Effort != nil && len(st.spec.Effort.SupportedLevels) > 0 {
		st.spec.Effort.DefaultLevel = settled.DefaultEffort
		st.provenance[string(llm.ModelOverrideClearDefaultEffort)] = source
		presence.DefaultDeclared = true
	}
}

func finalizeProjectedSpec(protocol llm.Protocol, spec *llm.ModelSpec) error {
	if err := validateModelSpecLimits(*spec, "models"); err != nil {
		return err
	}
	if protocol == llm.ProtocolMessages {
		spec.Effort = nil
	} else {
		NormalizeModelEffort(protocol, spec.Effort)
		if spec.Effort != nil && spec.Effort.SupportedLevels == nil && spec.Effort.DefaultLevel == "" {
			spec.Effort = nil
		}
	}
	spec.ServiceTiers = normalizeServiceTiers(protocol, spec.ServiceTiers)
	return nil
}

func modelSpecToReferenceFields(spec llm.ModelSpec) ReferenceFields {
	var displayName *string
	if trimmed := strings.TrimSpace(spec.DisplayName); trimmed != "" {
		displayName = &trimmed
	}
	var effortLevels *[]string
	var defaultEffort *string
	if spec.Effort != nil {
		if len(spec.Effort.SupportedLevels) > 0 {
			levels := make([]string, len(spec.Effort.SupportedLevels))
			for i, l := range spec.Effort.SupportedLevels {
				levels[i] = string(l)
			}
			effortLevels = &levels
		}
		if spec.Effort.DefaultLevel != "" {
			def := string(spec.Effort.DefaultLevel)
			defaultEffort = &def
		}
	}
	return ReferenceFields{
		DisplayName:       displayName,
		ContextWindow:     cloneOptionalInt64(spec.ContextWindow),
		InputTokenLimit:   cloneOptionalInt64(spec.InputTokenLimit),
		MaxOutputTokens:   cloneOptionalInt64(spec.MaxOutputTokens),
		SupportsTools:     cloneOptionalBool(spec.SupportsTools),
		SupportsReasoning: cloneOptionalBool(spec.SupportsReasoning),
		SupportsVision:    cloneOptionalBool(spec.SupportsVision),
		EffortLevels:      effortLevels,
		DefaultEffort:     defaultEffort,
	}
}

func disabledModelError() error {
	return apperr.FieldError(
		llm.CodeProviderInvalidInput,
		"model is disabled in provider catalog",
		"model",
		apperr.ViolationNotAllowed,
		"model is disabled by provider override rules",
	)
}

func cloneModelSpecs(in []llm.ModelSpec) []llm.ModelSpec {
	if in == nil {
		return nil
	}
	out := make([]llm.ModelSpec, len(in))
	for i, spec := range in {
		out[i] = spec.Clone()
	}
	return out
}

func cloneProvenanceSlice(in []llm.ModelFieldProvenance) []llm.ModelFieldProvenance {
	if in == nil {
		return nil
	}
	out := make([]llm.ModelFieldProvenance, len(in))
	for i, entry := range in {
		out[i] = entry.Clone()
	}
	return out
}

func cloneReferenceFieldsMap(in map[string]ReferenceFields) map[string]ReferenceFields {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]ReferenceFields, len(in))
	for id, fields := range in {
		out[id] = fields.Clone()
	}
	return out
}
