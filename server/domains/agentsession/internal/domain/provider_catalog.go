package domain

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
	"strings"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// ProviderCatalog keeps the unoverridden discovery snapshot separate from
// layered reference metadata, built-in fallbacks, and configured membership.
// Removing an override never requires another fetch.
type ProviderCatalog struct {
	Config        llm.ProtocolConfig
	Base          []llm.ModelSpec
	Settings      *llm.ModelSettings
	ExtraMetadata []llm.ModelSpec
	Reference     CatalogReference
	Builtin       map[string]ReferenceFields
	Legacy        bool
}

// Keep the original protocol fields at the top level of config_json. Only
// configured IDs without an upstream row need separate reference metadata.
type storedSettings struct {
	llm.ModelSettings
	ExtraMetadata []llm.ModelSpec `json:"extra_model_metadata,omitempty"`
}

// DecodeProviderCatalog reads provider JSON columns from the same provider version.
// Callers may pass (protocol, config, models) for legacy two-column decoding or
// (protocol, config, models, ref, extraIDs, overrides) to decode all layered columns.
func DecodeProviderCatalog(protocol llm.Protocol, config, models []byte, layers ...[]byte) (ProviderCatalog, error) {
	switch len(layers) {
	case 0:
		return DecodeProviderCatalogLayers(protocol, config, models, nil, nil, nil)
	case 3:
		return DecodeProviderCatalogLayers(protocol, config, models, layers[0], layers[1], layers[2])
	default:
		return ProviderCatalog{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "expected zero or three catalog layer payloads")
	}
}

// DecodeProviderCatalogLayers reads all provider catalog columns from the same provider version.
// An empty or "{}" ref column selects legacy mode; version 1 selects layered mode where the
// three dedicated columns are authoritative. Unknown versions or malformed JSON fail closed.
func DecodeProviderCatalogLayers(
	protocol llm.Protocol,
	config, models, refJSON, extraIDsJSON, overridesJSON []byte,
) (ProviderCatalog, error) {
	if !protocol.Valid() {
		return ProviderCatalog{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "unknown stored provider protocol")
	}
	ref, err := UnmarshalCatalogReference(refJSON)
	if err != nil {
		return ProviderCatalog{}, err
	}
	extraIDs, err := UnmarshalExtraModelIDs(extraIDsJSON)
	if err != nil {
		return ProviderCatalog{}, err
	}
	overrides, err := UnmarshalModelOverrides(overridesJSON)
	if err != nil {
		return ProviderCatalog{}, err
	}
	if protocol == llm.ProtocolACP {
		return decodeACPCatalog(config, models, ref, extraIDs, overrides)
	}
	if ref.Version == CatalogReferenceVersionLayered {
		return decodeLayeredHTTPCatalog(protocol, config, models, ref, extraIDs, overrides)
	}
	return decodeLegacyHTTPCatalog(protocol, config, models, ref)
}

// MarshalExtraModelIDs encodes extra_model_ids_json, preserving "[]" for empty lists.
func MarshalExtraModelIDs(ids []string) ([]byte, error) {
	if len(ids) == 0 {
		return []byte("[]"), nil
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, llm.CodeProviderStoreFailed, "failed to encode extra model IDs")
	}
	return raw, nil
}

// UnmarshalExtraModelIDs strictly decodes extra_model_ids_json as a JSON string array.
func UnmarshalExtraModelIDs(raw []byte) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if trimmed[0] != '[' {
		return nil, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "invalid stored extra model IDs")
	}
	var ids []string
	if err := json.Unmarshal(trimmed, &ids); err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, llm.CodeProviderStoreFailed, "invalid stored extra model IDs")
	}
	return ids, nil
}

// MarshalModelOverrides encodes model_overrides_json, preserving "[]" for empty lists.
func MarshalModelOverrides(rules []llm.ModelOverrideRule) ([]byte, error) {
	if len(rules) == 0 {
		return []byte("[]"), nil
	}
	raw, err := json.Marshal(rules)
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, llm.CodeProviderStoreFailed, "failed to encode model override rules")
	}
	return raw, nil
}

// UnmarshalModelOverrides strictly decodes model_overrides_json as a JSON rule array.
func UnmarshalModelOverrides(raw []byte) ([]llm.ModelOverrideRule, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if trimmed[0] != '[' {
		return nil, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "invalid stored model override rules")
	}
	var rules []llm.ModelOverrideRule
	if err := json.Unmarshal(trimmed, &rules, json.RejectUnknownMembers(true)); err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, llm.CodeProviderStoreFailed, "invalid stored model override rules")
	}
	return rules, nil
}

func decodeACPCatalog(
	config, models []byte,
	ref CatalogReference,
	extraIDs []string,
	overrides []llm.ModelOverrideRule,
) (ProviderCatalog, error) {
	if ref.Version != CatalogReferenceVersionLegacy || len(extraIDs) > 0 || len(overrides) > 0 {
		return ProviderCatalog{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "ACP providers must not persist HTTP catalog layers")
	}
	cfg, err := UnmarshalProtocolConfig(llm.ProtocolACP, config)
	if err != nil {
		return ProviderCatalog{}, err
	}
	base, err := UnmarshalModels(models)
	if err != nil {
		return ProviderCatalog{}, err
	}
	return ProviderCatalog{Config: cfg, Base: base, Legacy: true}, nil
}

func decodeLegacyHTTPCatalog(
	protocol llm.Protocol,
	config, models []byte,
	ref CatalogReference,
) (ProviderCatalog, error) {
	catalog, restConfig, err := splitModelSettings(protocol, config)
	if err != nil {
		return ProviderCatalog{}, apperr.Wrap(err, apperr.KindInternal, llm.CodeProviderStoreFailed, "invalid stored model settings")
	}
	cfg, err := UnmarshalProtocolConfig(protocol, restConfig)
	if err != nil {
		return ProviderCatalog{}, err
	}
	base, err := UnmarshalModels(models)
	if err != nil {
		return ProviderCatalog{}, err
	}
	catalog.Config = cfg
	catalog.Base = base
	catalog.Reference = ref
	catalog.Legacy = true
	return catalog, nil
}

func decodeLayeredHTTPCatalog(
	protocol llm.Protocol,
	config, models []byte,
	ref CatalogReference,
	extraIDs []string,
	overrides []llm.ModelOverrideRule,
) (ProviderCatalog, error) {
	restConfig, err := stripLegacyModelSettings(config)
	if err != nil {
		return ProviderCatalog{}, apperr.Wrap(err, apperr.KindInternal, llm.CodeProviderStoreFailed, "invalid stored provider config")
	}
	cfg, err := UnmarshalProtocolConfig(protocol, restConfig)
	if err != nil {
		return ProviderCatalog{}, err
	}
	base, err := UnmarshalModels(models)
	if err != nil {
		return ProviderCatalog{}, err
	}
	var settings *llm.ModelSettings
	if len(extraIDs) > 0 || len(overrides) > 0 {
		settings = &llm.ModelSettings{
			ExtraModelIDs:  extraIDs,
			ModelOverrides: overrides,
		}
	}
	return ProviderCatalog{
		Config:    cfg,
		Base:      base,
		Settings:  settings,
		Reference: ref,
		Legacy:    false,
	}, nil
}

func stripLegacyModelSettings(config []byte) ([]byte, error) {
	if len(bytes.TrimSpace(config)) == 0 {
		return config, nil
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(config, &fields); err != nil {
		return nil, err
	}
	if _, ok := fields["model_settings"]; !ok {
		return config, nil
	}
	delete(fields, "model_settings")
	return json.Marshal(fields)
}

func splitModelSettings(protocol llm.Protocol, config []byte) (ProviderCatalog, []byte, error) {
	if protocol == llm.ProtocolACP || len(config) == 0 {
		return ProviderCatalog{}, config, nil
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(config, &fields); err != nil {
		return ProviderCatalog{}, nil, err
	}
	raw, ok := fields["model_settings"]
	if !ok {
		return ProviderCatalog{}, config, nil
	}
	var settings storedSettings
	if err := json.Unmarshal(raw, &settings, json.RejectUnknownMembers(true)); err != nil {
		return ProviderCatalog{}, nil, err
	}
	delete(fields, "model_settings")
	rest, err := json.Marshal(fields)
	return ProviderCatalog{Settings: &settings.ModelSettings, ExtraMetadata: settings.ExtraMetadata}, rest, err
}

// MarshalConfig saves only reference rows still owned by configured IDs.
func (c ProviderCatalog) MarshalConfig() ([]byte, error) {
	raw, err := MarshalProtocolConfig(c.Config)
	if err != nil || c.Settings == nil || (len(c.Settings.ExtraModelIDs) == 0 && len(c.Settings.ModelOverrides) == 0) {
		return raw, err
	}
	rows := c.WithExtras()
	var fields map[string]jsontext.Value
	if err = json.Unmarshal(raw, &fields); err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, llm.CodeProviderStoreFailed, "invalid protocol settings")
	}
	fields["model_settings"], err = json.Marshal(storedSettings{ModelSettings: *c.Settings, ExtraMetadata: rows[len(c.Base):]})
	if err == nil {
		raw, err = json.Marshal(fields)
	}
	if err != nil {
		return nil, apperr.Wrap(err, apperr.KindInternal, llm.CodeProviderStoreFailed, "failed to encode provider settings")
	}
	return raw, nil
}

// MarshalLayeredConfig encodes pure protocol configuration without embedding model_settings.
func (c ProviderCatalog) MarshalLayeredConfig() ([]byte, error) {
	return MarshalProtocolConfig(c.Config)
}

// WithExtras supplies the ordered rows eligible for anonymous supplementation.
// A reference can neither grant membership nor replace a discovered row.
func (c ProviderCatalog) WithExtras() []llm.ModelSpec {
	if c.Settings == nil || len(c.Settings.ExtraModelIDs) == 0 {
		return c.Base
	}
	rows := slices.Clip(c.Base)
	known := make(map[string]llm.ModelSpec, len(c.Base)+len(c.ExtraMetadata))
	for _, row := range c.ExtraMetadata {
		known[row.ID] = row
	}
	for _, row := range c.Base {
		known[strings.TrimSpace(row.ID)] = llm.ModelSpec{}
	}
	for _, id := range c.Settings.ExtraModelIDs {
		row, found := known[id]
		if found && row.ID == "" {
			continue
		}
		row.ID = id
		rows = append(rows, row)
	}
	return rows
}

// Effective resolves exactly the same candidate list for selection and dispatch.
func (c ProviderCatalog) Effective() ([]llm.ModelSpec, error) {
	if !c.Legacy && c.Reference.Version == CatalogReferenceVersionLayered {
		proj, err := ProjectCatalog(c)
		if err != nil {
			return nil, err
		}
		return proj.EffectiveModels(), nil
	}
	return applyModelSettings(c.Config.Protocol(), c)
}
