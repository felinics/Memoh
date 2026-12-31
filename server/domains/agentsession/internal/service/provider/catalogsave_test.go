package provider

import (
	"context"
	"maps"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func TestSparseCatalogRefreshAndOverrideRemoval(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	svc := New(Options{}, Dependencies{
		FetchUpstreamCatalog: func(context.Context, store.ProviderRecord) (domain.UpstreamCatalog, error) {
			return domain.UpstreamCatalog{Models: []llm.ModelSpec{{ID: "gemini-4-neon"}}}, nil
		},
		FetchModelReference: func(_ context.Context, wanted map[string]struct{}, source string) (domain.ReferenceResult, error) {
			if source != "" || len(wanted) != 2 {
				t.Fatalf("unexpected reference request: source=%q wanted=%v", source, wanted)
			}
			if _, ok := wanted["gemini-4-neon"]; !ok {
				t.Fatalf("missing gemini-4-neon in wanted: %v", wanted)
			}
			if _, ok := wanted["custom"]; !ok {
				t.Fatalf("missing custom in wanted: %v", wanted)
			}
			allLevels := []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}
			return domain.ReferenceResult{
				"gemini-4-neon": {ContextWindow: new(int64(1000000)), EffortLevels: &allLevels, DefaultEffort: new("high")},
				"custom":        {ContextWindow: new(int64(1000000)), EffortLevels: &allLevels, DefaultEffort: new("high")},
			}, nil
		},
	})
	cur := store.ProviderRecord{
		Protocol: llm.ProtocolResponses, AuthMode: llm.AuthModeNone, Enabled: true,
		ConfigJSON:         []byte(`{"base_url":"https://gw.example/v1","default_model":"custom"}`),
		ModelsJSON:         []byte("null"),
		ModelReferenceJSON: []byte(`{"version":1}`),
		ExtraModelIDsJSON:  []byte(`["custom"]`),
		ModelOverridesJSON: []byte(`[{"pattern":"*","context_window":500000}]`),
	}
	catalog, err := decodeProviderRecordCatalog(cur)
	if err != nil {
		t.Fatal(err)
	}
	upstream, err := svc.discoverUpstream(ctx, cur, catalog, true)
	if err != nil {
		t.Fatal(err)
	}
	ep, err := domain.ResolveEndpoint(catalog.Config)
	if err != nil {
		t.Fatal(err)
	}
	nextRef, err := svc.reconcileReferenceBestEffort(ctx, ep, upstream, catalog.Settings.ExtraModelIDs, catalog.Reference)
	if err != nil || nextRef.FilledContextWindows() != 2 {
		t.Fatalf("reconcile: filled=%d err=%v", nextRef.FilledContextWindows(), err)
	}
	next, _, _, err := svc.applyUpdate(cur, &catalogRefresh{allowBaseWrite: true, upgradeToLayered: true, reference: &nextRef}, llm.UpdateProviderInput{Models: &upstream.Models})
	if err != nil {
		t.Fatal(err)
	}
	p, err := DecodeProviderView(providerRecordToView(next.ProviderRecord))
	if err != nil || p.CatalogState != llm.CatalogManagementLayered || p.ModelSettings == nil || len(p.Models) != 2 || *p.Models[1].ContextWindow != 500000 || p.Models[0].Effort.DefaultLevel != "high" {
		t.Fatalf("saved provider: %+v %v", p, err)
	}
	withoutRules, _, models, err := svc.applyUpdate(next.ProviderRecord, nil, llm.UpdateProviderInput{ModelSettings: &llm.ModelSettings{ExtraModelIDs: []string{"custom"}}})
	if err != nil || len(models) != 2 || *models[0].ContextWindow != 1000000 || *models[1].ContextWindow != 1000000 {
		t.Fatalf("restore unoverridden rows: %+v %v", models, err)
	}
	_, cfg, models, err := svc.applyUpdate(withoutRules.ProviderRecord, nil, llm.UpdateProviderInput{ModelSettings: &llm.ModelSettings{}})
	responses, ok := cfg.(llm.ResponsesConfig)
	if err != nil || !ok || len(models) != 1 || models[0].ID != "gemini-4-neon" || responses.DefaultModel != "" {
		t.Fatalf("removed extra: %+v %+v %v", cfg, models, err)
	}
}

func TestCatalogTimeoutKeepsDiscoveredAndManualRows(t *testing.T) {
	t.Parallel()
	svc := New(Options{}, Dependencies{
		FetchUpstreamCatalog: func(context.Context, store.ProviderRecord) (domain.UpstreamCatalog, error) {
			return domain.UpstreamCatalog{}, apperr.New(apperr.KindDependency, llm.CodeUpstreamFailed, "no models endpoint")
		},
		FetchModelReference: func(context.Context, map[string]struct{}, string) (domain.ReferenceResult, error) {
			return nil, context.DeadlineExceeded
		},
	})
	catalog := domain.ProviderCatalog{
		Config: llm.ResponsesConfig{}, Base: []llm.ModelSpec{{ID: "existing"}},
		Settings: &llm.ModelSettings{ExtraModelIDs: []string{"manual"}, ModelOverrides: []llm.ModelOverrideRule{{
			Pattern: "manual", Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{"medium"}, DefaultLevel: "medium"},
		}}},
		Reference: domain.CatalogReference{Version: domain.CatalogReferenceVersionLayered},
	}
	upstream, err := svc.discoverUpstream(t.Context(), store.ProviderRecord{}, catalog, true)
	if err != nil {
		t.Fatal(err)
	}
	ep, err := domain.ResolveEndpoint(catalog.Config)
	if err != nil {
		t.Fatal(err)
	}
	nextRef, err := svc.reconcileReferenceBestEffort(t.Context(), ep, upstream, catalog.Settings.ExtraModelIDs, catalog.Reference)
	if nextRef.FilledContextWindows() != 0 || err != nil {
		t.Fatalf("optional timeout: %d %v", nextRef.FilledContextWindows(), err)
	}
	catalog.Base = upstream.Models
	catalog.Reference = nextRef
	rows, err := catalog.Effective()
	if err != nil || len(rows) != 2 || rows[0].ID != "existing" || rows[1].Effort.DefaultLevel != "medium" {
		t.Fatalf("fallback rows: %+v %v", rows, err)
	}
	wanted := maps.Clone(map[string]struct{}{"existing": {}, "manual": {}})
	if _, err := svc.fetchReferenceOnce(t.Context(), wanted, "openai", true); err == nil {
		t.Fatal("explicit reference query hid its failure")
	}
}

func TestCatalogSaveDiscovery(t *testing.T) {
	t.Parallel()

	const filled = `[{"id":"one","context_window":8192}]`
	other := llm.ResponsesConfig{BaseURL: "https://other.example.com/v1"}
	for _, tc := range []struct {
		name     string
		enabled  bool
		catalog  string
		input    llm.UpdateProviderInput
		want     string
		discover bool
	}{
		{"equivalent URL keeps filled windows", true, filled, llm.UpdateProviderInput{
			Config: llm.ResponsesConfig{BaseURL: "https://current.example.com/v1/"},
		}, filled, false},
		{"stale form replaces the current connection", true, filled, llm.UpdateProviderInput{Config: other}, "null", true},
		{"new endpoint without prior catalog", true, "null", llm.UpdateProviderInput{Config: other}, "null", true},
		{"rename without catalog", true, "null", llm.UpdateProviderInput{DisplayName: new("Renamed")}, "null", false},
		{"rename with empty catalog", true, "[]", llm.UpdateProviderInput{DisplayName: new("Renamed")}, "[]", false},
		{"enable once", false, filled, llm.UpdateProviderInput{Enabled: new(true)}, filled, true},
		{"already enabled", true, filled, llm.UpdateProviderInput{Enabled: new(true)}, filled, false},
		{"disabled connection change", false, filled, llm.UpdateProviderInput{Config: other}, "null", false},
		{"credentials removed", true, filled, llm.UpdateProviderInput{
			AuthMode: new(llm.AuthModeNone), SecretUpdate: llm.ClearSecret(),
		}, "null", true},
		{"explicit empty catalog overrides discovery", false, filled, llm.UpdateProviderInput{
			Config: other, Enabled: new(true), Models: &[]llm.ModelSpec{},
		}, "[]", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cur := store.ProviderRecord{
				Protocol: llm.ProtocolResponses, Enabled: tc.enabled,
				AuthMode: llm.AuthModeAPIKey, SecretCiphertext: []byte{1},
				ConfigJSON: []byte(`{"base_url":"https://current.example.com/v1"}`), ModelsJSON: []byte(tc.catalog),
			}
			updated, _, models, err := New(Options{}, Dependencies{}).applyUpdate(cur, nil, tc.input)
			if err != nil {
				t.Fatal(err)
			}
			if string(updated.ModelsJSON) != tc.want || (models == nil) != (tc.want == "null") || updated.discoverModels != tc.discover {
				t.Fatalf("catalog = %s (absent: %t), discover = %t; want %s, %t", updated.ModelsJSON, models == nil, updated.discoverModels, tc.want, tc.discover)
			}
		})
	}
}
