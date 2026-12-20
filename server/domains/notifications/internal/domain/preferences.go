// Package domain contains pure personal inbox and 4NF notification preference
// aggregate roots, registries, and invariants with zero SQL, HTTP, or Protobuf dependencies.
package domain

import (
	"maps"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	notifspi "github.com/felinics/memoh/v2/server/domains/notifications/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	// MaxPreferencePatches bounds the number of 4NF cell patches accepted in one UpdatePreferences request.
	MaxPreferencePatches = 64
)

// PreferenceCell identifies a single 4NF (category, channel) cell at a scope.
type PreferenceCell struct {
	Category public.Category
	Channel  public.Channel
}

// PreferencePatchPlan separates atomic 4NF row upserts and deletes.
type PreferencePatchPlan struct {
	Upserts []public.ChannelPreferenceEntry
	Deletes []PreferenceCell
}

// UserPreferences is the aggregate root governing a user's 4NF per-(scope, category, channel) preferences
// with dynamic channel registration and tenant -> global -> category-default inheritance.
type UserPreferences struct {
	UserID        uuid.UUID
	ScopeTenantID *uuid.UUID
	Categories    *notifspi.CategoryRegistry
	Channels      *notifspi.ChannelRegistry
	GlobalEntries map[PreferenceCell]public.ChannelPreferenceEntry
	ScopeEntries  map[PreferenceCell]public.ChannelPreferenceEntry
}

type validatedPatch struct {
	catSpec        notifspi.CategorySpec
	chSpec         notifspi.PreferenceChannel
	enabled        bool
	resetToDefault bool
}

// BuiltinCategorySpecs returns the neutral OSS notification categories registered by default.
func BuiltinCategorySpecs() []notifspi.CategorySpec {
	return []notifspi.CategorySpec{
		{Category: public.CategorySecurity, OptOutPolicy: public.OptOutRequired},
		{Category: public.CategoryServiceMandatory, OptOutPolicy: public.OptOutRequired},
		{Category: public.CategoryAccount, OptOutPolicy: public.OptOutConfigurable},
		{Category: public.CategoryTenant, OptOutPolicy: public.OptOutConfigurable},
		{Category: public.CategorySystem, OptOutPolicy: public.OptOutConfigurable},
		{Category: public.CategoryOperational, OptOutPolicy: public.OptOutConfigurable},
	}
}

// BuiltinPreferenceChannels returns the neutral OSS preference channels registered by default.
func BuiltinPreferenceChannels() []notifspi.PreferenceChannel {
	return []notifspi.PreferenceChannel{
		{
			Channel:        public.ChannelInApp,
			DefaultEnabled: true,
		},
	}
}

// NewCategoryRegistry constructs a CategoryRegistry preloaded with built-in OSS categories and optional SPI extensions.
func NewCategoryRegistry(extra ...notifspi.CategorySpec) (*notifspi.CategoryRegistry, error) {
	reg, err := notifspi.NewCategoryRegistry(BuiltinCategorySpecs()...)
	if err != nil {
		return nil, err
	}
	for _, spec := range extra {
		if err := reg.Register(spec); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

// MustDefaultCategoryRegistry constructs the built-in OSS CategoryRegistry or panics if misconfigured.
func MustDefaultCategoryRegistry() *notifspi.CategoryRegistry {
	reg, err := NewCategoryRegistry()
	if err != nil {
		panic(err)
	}
	return reg
}

// NewChannelRegistry constructs a ChannelRegistry preloaded with built-in OSS channels and optional SPI extensions.
func NewChannelRegistry(extra ...notifspi.PreferenceChannel) (*notifspi.ChannelRegistry, error) {
	reg, err := notifspi.NewChannelRegistry(BuiltinPreferenceChannels()...)
	if err != nil {
		return nil, err
	}
	for _, ch := range extra {
		if err := reg.Register(ch); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

// MustDefaultChannelRegistry constructs the built-in OSS ChannelRegistry or panics if misconfigured.
func MustDefaultChannelRegistry() *notifspi.ChannelRegistry {
	reg, err := NewChannelRegistry()
	if err != nil {
		panic(err)
	}
	return reg
}

// NewUserPreferences rehydrates a 4NF UserPreferences aggregate from global and optional tenant-scoped rows.
func NewUserPreferences(
	userID uuid.UUID,
	scopeTenantID *uuid.UUID,
	categories *notifspi.CategoryRegistry,
	channels *notifspi.ChannelRegistry,
	persisted []public.ChannelPreferenceEntry,
) (*UserPreferences, error) {
	if userID == uuid.Nil() {
		return nil, apperr.FieldError(public.CodeInvalidInput, "user_id is required", "user_id", apperr.ViolationRequired, "user_id is required")
	}
	if categories == nil {
		categories = MustDefaultCategoryRegistry()
	}
	if channels == nil {
		channels = MustDefaultChannelRegistry()
	}
	normTenant := NormalizeOptionalUUID(scopeTenantID)

	globalMap, scopeMap := partitionEntries(persisted, normTenant)
	if normTenant == nil {
		scopeMap = maps.Clone(globalMap)
	}

	return &UserPreferences{
		UserID:        userID,
		ScopeTenantID: normTenant,
		Categories:    categories,
		Channels:      channels,
		GlobalEntries: globalMap,
		ScopeEntries:  scopeMap,
	}, nil
}

// Views returns effective preferences for every registered category and registered channel in deterministic order.
func (p *UserPreferences) Views() []public.CategoryPreferenceView {
	catSpecs := p.Categories.List()
	chSpecs := p.Channels.List()
	out := make([]public.CategoryPreferenceView, 0, len(catSpecs))
	for _, catSpec := range catSpecs {
		views := make([]public.ChannelPreferenceView, 0, len(chSpecs))
		for _, chSpec := range chSpecs {
			views = append(views, p.resolveChannelView(catSpec, chSpec))
		}
		out = append(out, public.CategoryPreferenceView{
			Category:      catSpec.Category,
			OptOutPolicy:  catSpec.OptOutPolicy,
			ScopeTenantID: NormalizeOptionalUUID(p.ScopeTenantID),
			Channels:      views,
		})
	}
	return out
}

// EffectiveChannel resolves the current effective toggle for a single (category, channel) cell.
func (p *UserPreferences) EffectiveChannel(catSpec notifspi.CategorySpec, chSpec notifspi.PreferenceChannel) bool {
	return p.resolveChannelView(catSpec, chSpec).Enabled
}

// ApplyPatches validates and applies atomic 4NF per-(category, channel) patches without touching sibling channels.
func (p *UserPreferences) ApplyPatches(patches []public.ChannelPreferencePatch, now time.Time) (PreferencePatchPlan, error) {
	if len(patches) > MaxPreferencePatches {
		return PreferencePatchPlan{}, apperr.FieldErrorWithParams(
			public.CodeInvalidInput,
			"too many preference patches",
			"patches",
			apperr.ViolationMaxItems,
			"must not exceed maximum number of preference patches",
			map[string]string{"max": strconv.Itoa(MaxPreferencePatches)},
		)
	}
	validated, err := p.validatePatches(patches)
	if err != nil {
		return PreferencePatchPlan{}, err
	}

	ts := now.UTC()
	var plan PreferencePatchPlan
	for _, vp := range validated {
		cell := PreferenceCell{Category: vp.catSpec.Category, Channel: vp.chSpec.Channel}
		if vp.resetToDefault {
			delete(p.ScopeEntries, cell)
			if p.ScopeTenantID == nil {
				delete(p.GlobalEntries, cell)
			}
			plan.Deletes = append(plan.Deletes, cell)
			continue
		}

		entry := public.ChannelPreferenceEntry{
			ID:            uuid.NewV7(),
			UserID:        p.UserID,
			ScopeTenantID: NormalizeOptionalUUID(p.ScopeTenantID),
			Category:      vp.catSpec.Category,
			Channel:       vp.chSpec.Channel,
			Enabled:       vp.enabled,
			UpdatedAt:     ts,
		}
		p.ScopeEntries[cell] = entry
		if p.ScopeTenantID == nil {
			p.GlobalEntries[cell] = entry
		}
		plan.Upserts = append(plan.Upserts, entry)
	}
	return plan, nil
}

// ComputeResetCells returns the 4NF preference cells removed at p.ScopeTenantID
// (all configurable categories when category is nil, or one configurable category when non-nil).
func (p *UserPreferences) ComputeResetCells(category *public.Category) []PreferenceCell {
	catSpecs := p.Categories.List()
	chSpecs := p.Channels.List()
	var cells []PreferenceCell
	for _, catSpec := range catSpecs {
		if category != nil && catSpec.Category != *category {
			continue
		}
		if catSpec.OptOutPolicy == public.OptOutRequired {
			continue
		}
		for _, chSpec := range chSpecs {
			cell := PreferenceCell{Category: catSpec.Category, Channel: chSpec.Channel}
			if _, existed := p.ScopeEntries[cell]; !existed {
				continue
			}
			delete(p.ScopeEntries, cell)
			if p.ScopeTenantID == nil {
				delete(p.GlobalEntries, cell)
			}
			cells = append(cells, cell)
		}
	}
	return cells
}

func (p *UserPreferences) validatePatches(patches []public.ChannelPreferencePatch) ([]validatedPatch, error) {
	seen := make(map[PreferenceCell]struct{}, len(patches))
	out := make([]validatedPatch, 0, len(patches))
	for i, raw := range patches {
		vp, err := p.validateSinglePatch(i, raw)
		if err != nil {
			return nil, err
		}
		cell := PreferenceCell{Category: vp.catSpec.Category, Channel: vp.chSpec.Channel}
		if _, dup := seen[cell]; dup {
			return nil, apperr.FieldError(
				public.CodeInvalidInput,
				"duplicate category and channel in preference patches",
				"patches["+strconv.Itoa(i)+"]",
				apperr.ViolationDuplicate,
				"duplicate category and channel in preference patches",
			)
		}
		seen[cell] = struct{}{}
		out = append(out, vp)
	}
	return out, nil
}

func (p *UserPreferences) validateSinglePatch(idx int, patch public.ChannelPreferencePatch) (validatedPatch, error) {
	prefix := "patches[" + strconv.Itoa(idx) + "]"
	catSpec, err := p.validatePatchCategory(prefix, patch.Category)
	if err != nil {
		return validatedPatch{}, err
	}
	chSpec, err := p.validatePatchChannel(prefix, patch.Channel)
	if err != nil {
		return validatedPatch{}, err
	}
	if (patch.Enabled == nil) == (!patch.ResetToDefault) {
		code := apperr.ViolationRequired
		if patch.Enabled != nil && patch.ResetToDefault {
			code = apperr.ViolationConflict
		}
		return validatedPatch{}, apperr.FieldError(
			public.CodeInvalidInput,
			"preference patch must specify either enabled or reset_to_default",
			prefix+".action",
			code,
			"must specify either enabled or reset_to_default",
		)
	}
	vp := validatedPatch{
		catSpec:        catSpec,
		chSpec:         chSpec,
		resetToDefault: patch.ResetToDefault,
	}
	if patch.Enabled != nil {
		vp.enabled = *patch.Enabled
	}
	return vp, nil
}

func (p *UserPreferences) validatePatchCategory(prefix string, raw public.Category) (notifspi.CategorySpec, error) {
	cat := public.Category(strings.ToUpper(strings.TrimSpace(string(raw))))
	catSpec, ok := p.Categories.Lookup(cat)
	if !ok {
		code := apperr.ViolationNotAllowed
		if cat == "" {
			code = apperr.ViolationRequired
		}
		return notifspi.CategorySpec{}, apperr.FieldError(
			public.CodeInvalidInput,
			"unsupported notification preference category",
			prefix+".category",
			code,
			"must be a supported notification preference category",
		)
	}
	if catSpec.OptOutPolicy == public.OptOutRequired {
		return notifspi.CategorySpec{}, apperr.FieldError(
			public.CodeMandatoryCategory,
			"required notification categories cannot be modified",
			prefix+".category",
			apperr.ViolationNotAllowed,
			"required notification categories cannot be modified",
		)
	}
	return catSpec, nil
}

func (p *UserPreferences) validatePatchChannel(prefix string, raw public.Channel) (notifspi.PreferenceChannel, error) {
	ch := public.Channel(strings.ToLower(strings.TrimSpace(string(raw))))
	chSpec, ok := p.Channels.Lookup(ch)
	if !ok {
		code := apperr.ViolationNotAllowed
		if ch == "" {
			code = apperr.ViolationRequired
		}
		return notifspi.PreferenceChannel{}, apperr.FieldError(
			public.CodeInvalidInput,
			"unsupported notification preference channel",
			prefix+".channel",
			code,
			"must be a supported notification preference channel",
		)
	}
	return chSpec, nil
}

func (p *UserPreferences) resolveChannelView(catSpec notifspi.CategorySpec, chSpec notifspi.PreferenceChannel) public.ChannelPreferenceView {
	defaultEnabled := catSpec.DefaultChannelEnabled(chSpec)
	if catSpec.OptOutPolicy == public.OptOutRequired {
		return public.ChannelPreferenceView{
			Channel:        chSpec.Channel,
			Enabled:        true,
			DefaultEnabled: true,
			Inherited:      true,
		}
	}
	cell := PreferenceCell{Category: catSpec.Category, Channel: chSpec.Channel}
	if p.ScopeTenantID != nil {
		if tenantEntry, ok := p.ScopeEntries[cell]; ok {
			ts := tenantEntry.UpdatedAt
			return public.ChannelPreferenceView{
				Channel:        chSpec.Channel,
				Enabled:        tenantEntry.Enabled,
				DefaultEnabled: defaultEnabled,
				Inherited:      false,
				UpdatedAt:      &ts,
			}
		}
		if globalEntry, ok := p.GlobalEntries[cell]; ok {
			ts := globalEntry.UpdatedAt
			return public.ChannelPreferenceView{
				Channel:        chSpec.Channel,
				Enabled:        globalEntry.Enabled,
				DefaultEnabled: defaultEnabled,
				Inherited:      true,
				UpdatedAt:      &ts,
			}
		}
	} else if globalEntry, ok := p.GlobalEntries[cell]; ok {
		ts := globalEntry.UpdatedAt
		return public.ChannelPreferenceView{
			Channel:        chSpec.Channel,
			Enabled:        globalEntry.Enabled,
			DefaultEnabled: defaultEnabled,
			Inherited:      false,
			UpdatedAt:      &ts,
		}
	}
	return public.ChannelPreferenceView{
		Channel:        chSpec.Channel,
		Enabled:        defaultEnabled,
		DefaultEnabled: defaultEnabled,
		Inherited:      true,
	}
}

func partitionEntries(
	persisted []public.ChannelPreferenceEntry,
	scopeTenantID *uuid.UUID,
) (map[PreferenceCell]public.ChannelPreferenceEntry, map[PreferenceCell]public.ChannelPreferenceEntry) {
	globalMap := make(map[PreferenceCell]public.ChannelPreferenceEntry)
	scopeMap := make(map[PreferenceCell]public.ChannelPreferenceEntry)
	for _, entry := range persisted {
		cp := entry
		cp.ScopeTenantID = NormalizeOptionalUUID(entry.ScopeTenantID)
		cell := PreferenceCell{Category: cp.Category, Channel: cp.Channel}
		if cp.ScopeTenantID == nil {
			globalMap[cell] = cp
			continue
		}
		if scopeTenantID != nil && *cp.ScopeTenantID == *scopeTenantID {
			scopeMap[cell] = cp
		}
	}
	return globalMap, scopeMap
}
