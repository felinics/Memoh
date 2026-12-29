package provider

import (
	"context"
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
		FetchModels: func(context.Context, store.ProviderRecord) ([]llm.ModelSpec, error) {
			return []llm.ModelSpec{{ID: "gemini-4-neon"}}, nil
		},
		FillMetadata: func(_ context.Context, protocol llm.Protocol, source string, rows []llm.ModelSpec) (int32, error) {
			if protocol != llm.ProtocolResponses || source != "" || len(rows) != 2 || rows[1].ID != "custom" {
				t.Fatalf("unexpected reference request: %s %s %+v", protocol, source, rows)
			}
			for i := range rows {
				rows[i].ContextWindow = new(int64(1000000))
				rows[i].Effort = &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{"low", "high"}, DefaultLevel: "high"}
			}
			return 2, nil
		},
	})
	cur := store.ProviderRecord{
		Protocol: llm.ProtocolResponses, AuthMode: llm.AuthModeNone, Enabled: true,
		ConfigJSON: []byte(`{"base_url":"https://gw.example/v1","default_model":"custom","model_settings":{"extra_model_ids":["custom"],"model_overrides":[{"pattern":"*","context_window":500000}]}}`),
		ModelsJSON: []byte("null"),
	}
	catalog, err := domain.DecodeProviderCatalog(cur.Protocol, cur.ConfigJSON, cur.ModelsJSON)
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.discover(ctx, cur, &catalog); err != nil {
		t.Fatal(err)
	}
	if count, fillErr := svc.supplement(ctx, &catalog, ""); fillErr != nil || count != 2 {
		t.Fatalf("supplement: %v %v", count, fillErr)
	}
	next, _, _, err := svc.applyUpdate(cur, &catalogRefresh{extras: catalog.ExtraMetadata}, llm.UpdateProviderInput{Models: &catalog.Base})
	if err != nil {
		t.Fatal(err)
	}
	p, err := DecodeProviderView(store.ProviderView{Protocol: cur.Protocol, ConfigJSON: next.ConfigJSON, ModelsJSON: next.ModelsJSON})
	if err != nil || p.ModelSettings == nil || len(p.Models) != 2 || *p.Models[1].ContextWindow != 500000 || p.Models[0].Effort.DefaultLevel != "high" {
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
		FetchModels: func(context.Context, store.ProviderRecord) ([]llm.ModelSpec, error) {
			return nil, apperr.New(apperr.KindDependency, llm.CodeUpstreamFailed, "no models endpoint")
		},
		FillMetadata: func(context.Context, llm.Protocol, string, []llm.ModelSpec) (int32, error) {
			return 0, context.DeadlineExceeded
		},
	})
	catalog := domain.ProviderCatalog{
		Config: llm.ResponsesConfig{}, Base: []llm.ModelSpec{{ID: "existing"}},
		Settings: &llm.ModelSettings{ExtraModelIDs: []string{"manual"}, ModelOverrides: []llm.ModelOverrideRule{{
			Pattern: "manual", Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{"medium"}, DefaultLevel: "medium"},
		}}},
	}
	if err := svc.discover(t.Context(), store.ProviderRecord{}, &catalog); err != nil {
		t.Fatal(err)
	}
	if n, err := svc.supplement(t.Context(), &catalog, ""); n != 0 || err != nil {
		t.Fatalf("optional timeout: %d %v", n, err)
	}
	rows, err := catalog.Effective()
	if err != nil || len(rows) != 2 || rows[0].ID != "existing" || rows[1].Effort.DefaultLevel != "medium" {
		t.Fatalf("fallback rows: %+v %v", rows, err)
	}
	if _, err := svc.supplement(t.Context(), &catalog, "openai"); err == nil {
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
