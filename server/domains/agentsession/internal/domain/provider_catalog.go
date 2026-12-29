package domain

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
	"strings"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// ProviderCatalog keeps the unoverridden discovery snapshot separate from
// configured membership. Removing an override never requires another fetch.
type ProviderCatalog struct {
	Config        llm.ProtocolConfig
	Base          []llm.ModelSpec
	Settings      *llm.ModelSettings
	ExtraMetadata []llm.ModelSpec
}

// Keep the original protocol fields at the top level of config_json. Only
// configured IDs without an upstream row need separate reference metadata.
type storedSettings struct {
	llm.ModelSettings
	ExtraMetadata []llm.ModelSpec `json:"extra_model_metadata,omitempty"`
}

// DecodeProviderCatalog reads both JSON columns from the same provider version.
func DecodeProviderCatalog(protocol llm.Protocol, config, models []byte) (ProviderCatalog, error) {
	catalog, config, err := splitModelSettings(protocol, config)
	if err != nil {
		return ProviderCatalog{}, apperr.Wrap(err, apperr.KindInternal, llm.CodeProviderStoreFailed, "invalid stored model settings")
	}
	cfg, err := UnmarshalProtocolConfig(protocol, config)
	if err != nil {
		return ProviderCatalog{}, err
	}
	base, err := UnmarshalModels(models)
	if err != nil {
		return ProviderCatalog{}, err
	}
	catalog.Config, catalog.Base = cfg, base
	return catalog, nil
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
	return applyModelSettings(c.Config.Protocol(), c)
}
