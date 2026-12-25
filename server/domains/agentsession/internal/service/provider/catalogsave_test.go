package provider

import (
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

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
			updated, _, models, err := New(Options{}, Dependencies{}).applyUpdate(cur, tc.input)
			if err != nil {
				t.Fatal(err)
			}
			if string(updated.ModelsJSON) != tc.want || (models == nil) != (tc.want == "null") || updated.discoverModels != tc.discover {
				t.Fatalf("catalog = %s (absent: %t), discover = %t; want %s, %t", updated.ModelsJSON, models == nil, updated.discoverModels, tc.want, tc.discover)
			}
		})
	}
}
