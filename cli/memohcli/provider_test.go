package memohcli_test

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	llmrequestsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1/llmrequestsv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

type fakeProviderViewServer struct {
	llmrequestsv1connect.UnimplementedLlmProviderServiceHandler
	providers map[string]*llmrequestsv1.LlmProvider
	listItems []*llmrequestsv1.LlmProvider
	nextPage  string
	catalogs  map[string]*llmrequestsv1.GetModelCatalogResponse
	refreshes map[string]*llmrequestsv1.RefreshModelCatalogResponse
}

func (s *fakeProviderViewServer) GetProvider(_ context.Context, req *llmrequestsv1.GetProviderRequest) (*llmrequestsv1.GetProviderResponse, error) {
	p, ok := s.providers[req.GetProviderId()]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "provider not found")
	}
	return &llmrequestsv1.GetProviderResponse{Provider: p}, nil
}

func (s *fakeProviderViewServer) ListProviders(_ context.Context, _ *llmrequestsv1.ListProvidersRequest) (*llmrequestsv1.ListProvidersResponse, error) {
	return &llmrequestsv1.ListProvidersResponse{
		Items:         s.listItems,
		NextPageToken: s.nextPage,
	}, nil
}

func (s *fakeProviderViewServer) GetModelCatalog(_ context.Context, req *llmrequestsv1.GetModelCatalogRequest) (*llmrequestsv1.GetModelCatalogResponse, error) {
	cat, ok := s.catalogs[req.GetProviderId()]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "provider not found")
	}
	return cat, nil
}

func (s *fakeProviderViewServer) RefreshModelCatalog(_ context.Context, req *llmrequestsv1.RefreshModelCatalogRequest) (*llmrequestsv1.RefreshModelCatalogResponse, error) {
	if resp, ok := s.refreshes[req.GetProviderId()]; ok {
		return resp, nil
	}
	p, ok := s.providers[req.GetProviderId()]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "provider not found")
	}
	return &llmrequestsv1.RefreshModelCatalogResponse{Provider: p, FilledContextWindows: 1}, nil
}

func newProviderViewServer(t *testing.T, svc *fakeProviderViewServer) *httptest.Server {
	t.Helper()
	cs := connect.NewServer()
	llmrequestsv1connect.RegisterLlmProviderServiceHandler(cs, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestProviderViewsExposeModelSettings(t *testing.T) {
	t.Parallel()

	settings := &llmrequestsv1.ModelSettings{
		ExtraModelIds: []string{"vendor/alpha", "vendor/beta"},
		ModelOverrides: []*llmrequestsv1.ModelOverrideRule{
			{
				Pattern:         "vendor/*",
				ContextWindow:   new(int64(256000)),
				MaxOutputTokens: new(int64(0)),
				Effort: &llmrequestsv1.ModelEffort{
					SupportedLevels: []string{"low", "high"},
					DefaultLevel:    "high",
				},
				ServiceTiers: []string{"priority", "flex"},
			},
			{
				Pattern: "vendor/beta",
				Effort:  &llmrequestsv1.ModelEffort{},
			},
		},
	}
	full := &llmrequestsv1.LlmProvider{
		Id:            "llmp_full",
		DisplayName:   "Full",
		Enabled:       true,
		ModelSettings: settings,
		Models:        []*llmrequestsv1.ModelSpec{{Id: "vendor/alpha", ContextWindow: new(int64(256000))}},
	}
	empty := &llmrequestsv1.LlmProvider{
		Id:            "llmp_empty",
		DisplayName:   "Empty",
		Enabled:       true,
		ModelSettings: &llmrequestsv1.ModelSettings{},
	}
	omitted := &llmrequestsv1.LlmProvider{
		Id:          "llmp_nil",
		DisplayName: "Nil",
		Enabled:     true,
	}
	svc := &fakeProviderViewServer{
		providers: map[string]*llmrequestsv1.LlmProvider{
			full.GetId():    full,
			empty.GetId():   empty,
			omitted.GetId(): omitted,
		},
		listItems: []*llmrequestsv1.LlmProvider{full, empty, omitted},
		nextPage:  "next-tok",
		catalogs: map[string]*llmrequestsv1.GetModelCatalogResponse{
			full.GetId(): {
				Catalog: &llmrequestsv1.GetModelCatalogResponse_Http_{
					Http: &llmrequestsv1.GetModelCatalogResponse_Http{
						DefaultModel:  "vendor/alpha",
						Catalog:       &llmrequestsv1.ModelCatalog{Models: full.GetModels()},
						ModelSettings: settings,
					},
				},
			},
			empty.GetId(): {
				Catalog: &llmrequestsv1.GetModelCatalogResponse_Http_{
					Http: &llmrequestsv1.GetModelCatalogResponse_Http{
						ModelSettings: &llmrequestsv1.ModelSettings{},
					},
				},
			},
			"llmp_acp": {
				Catalog: &llmrequestsv1.GetModelCatalogResponse_Acp_{
					Acp: &llmrequestsv1.GetModelCatalogResponse_Acp{
						DefaultModel: "acp-default",
					},
				},
			},
		},
	}
	srv := newProviderViewServer(t, svc)
	run := func(args ...string) (string, string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		app := memohcli.NewApp()
		app.Stdout = &stdout
		app.Stderr = &stderr
		app.Getenv = func(k string) string {
			switch k {
			case runtime.EnvNoProfile:
				return "1"
			case runtime.EnvServer:
				return srv.URL
			case runtime.EnvToken:
				return "mc_pat_test"
			case runtime.EnvTeam:
				return "tnt_test"
			default:
				return ""
			}
		}
		if code := app.Run(t.Context(), args); code != clikit.ExitOK {
			t.Fatalf("%v exit=%d stderr=%s", args, code, stderr.String())
		}
		return stdout.String(), stderr.String()
	}

	// JSON output preserves exact model_settings payloads including empty vs omitted.
	out, _ := run("provider", "get", "llmp_full", "--json")
	var getDoc map[string]any
	if err := json.Unmarshal([]byte(out), &getDoc); err != nil {
		t.Fatalf("unmarshal provider get: %v\n%s", err, out)
	}
	providerObj, _ := getDoc["provider"].(map[string]any)
	msObj, ok := providerObj["model_settings"].(map[string]any)
	if !ok || msObj["extra_model_ids"] == nil || msObj["model_overrides"] == nil {
		t.Fatalf("provider get JSON missing model_settings: %s", out)
	}
	out, _ = run("provider", "get", "llmp_empty", "--json")
	if !strings.Contains(out, `"model_settings": {}`) {
		t.Fatalf("provider get empty model_settings JSON = %s", out)
	}
	out, _ = run("provider", "get", "llmp_nil", "--json")
	if strings.Contains(out, `"model_settings"`) {
		t.Fatalf("provider get omitted model_settings unexpectedly present: %s", out)
	}

	// Table output renders rule contents instead of "{...}" and shows "{}" for explicit empty settings.
	out, _ = run("provider", "get", "llmp_full")
	for _, want := range []string{
		"provider.model_settings.extra_model_ids",
		"vendor/alpha,vendor/beta",
		"vendor/* (context_window=256000, max_output_tokens=0, effort={supported=low/high, default=high}, service_tiers=priority/flex); vendor/beta (effort={})",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("provider get table missing %q:\n%s", want, out)
		}
	}
	out, _ = run("provider", "get", "llmp_empty")
	if !strings.Contains(out, "provider.model_settings") || !strings.Contains(out, "{}") {
		t.Fatalf("provider get empty table missing empty marker:\n%s", out)
	}

	// --fields works for both JSON and table projections.
	out, _ = run("provider", "get", "llmp_full", "--fields", "provider.model_settings")
	if !strings.Contains(out, "vendor/alpha") || strings.Contains(out, "provider.display_name") {
		t.Fatalf("provider get --fields table output unexpected:\n%s", out)
	}

	// provider list renders table with formatted overrides, empty marker, and pagination token on stderr.
	out, errOut := run("provider", "list")
	for _, want := range []string{"vendor/alpha,vendor/beta", "vendor/* (context_window=256000", "MODEL_SETTINGS", "{}"} {
		if !strings.Contains(out, want) {
			t.Fatalf("provider list table missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(errOut, "next_page_token: next-tok") {
		t.Fatalf("provider list stderr missing pagination token: %q", errOut)
	}

	// provider models list renders HTTP model_settings in JSON and table, and keeps ACP clean.
	out, _ = run("provider", "models", "list", "llmp_full", "--json")
	if !strings.Contains(out, `"model_settings"`) || !strings.Contains(out, `"service_tiers"`) {
		t.Fatalf("provider models list HTTP JSON missing model_settings:\n%s", out)
	}
	out, _ = run("provider", "models", "list", "llmp_full")
	if !strings.Contains(out, "http.model_settings.model_overrides") || !strings.Contains(out, "context_window=256000") {
		t.Fatalf("provider models list HTTP table missing formatted rules:\n%s", out)
	}
	out, _ = run("provider", "models", "list", "llmp_empty")
	if !strings.Contains(out, "http.model_settings") || !strings.Contains(out, "{}") {
		t.Fatalf("provider models list empty HTTP table missing empty marker:\n%s", out)
	}
	out, _ = run("provider", "models", "list", "llmp_acp", "--json")
	if strings.Contains(out, "model_settings") {
		t.Fatalf("provider models list ACP unexpectedly included model_settings:\n%s", out)
	}

	// provider models refresh table output also formats model_settings.
	out, _ = run("provider", "models", "refresh", "llmp_full")
	if !strings.Contains(out, "provider.model_settings.model_overrides") || !strings.Contains(out, "max_output_tokens=0") {
		t.Fatalf("provider models refresh table missing formatted rules:\n%s", out)
	}
}

func TestProviderViewsFormatExtendedOverridesAndInputTokenLimit(t *testing.T) {
	t.Parallel()

	extendedSettings := &llmrequestsv1.ModelSettings{
		ExtraModelIds: []string{"vendor/exact*id"},
		ModelOverrides: []*llmrequestsv1.ModelOverrideRule{
			{
				Pattern: "vendor/exact*id",
				Literal: true,
				Set: &llmrequestsv1.ModelOverrideSet{
					ContextWindow:                 new(int64(400000)),
					InputTokenLimit:               new(int64(272000)),
					MaxOutputTokens:               new(int64(128000)),
					EffectiveContextWindowPercent: new(int32(90)),
					AutoCompactionTokenLimit:      new(int64(200000)),
					DisplayName:                   new("Exact Model"),
					SupportsTools:                 new(false),
					SupportsReasoning:             new(true),
					SupportsVision:                new(false),
					EffortLevels:                  &llmrequestsv1.EffortLevels{},
					DefaultEffort:                 new(""),
					ServiceTiers:                  &llmrequestsv1.ServiceTierList{Values: []string{"priority"}},
				},
				Clear: []llmrequestsv1.ModelOverrideClearField{
					llmrequestsv1.ModelOverrideClearField_MODEL_OVERRIDE_CLEAR_FIELD_INPUT_TOKEN_LIMIT,
					llmrequestsv1.ModelOverrideClearField_MODEL_OVERRIDE_CLEAR_FIELD_SERVICE_TIERS,
				},
				Member: llmrequestsv1.ModelMemberAction_MODEL_MEMBER_ACTION_DISABLE,
			},
			{
				Pattern: "vendor/empty-set",
				Set:     &llmrequestsv1.ModelOverrideSet{},
			},
			{
				Pattern: "vendor/tiers-clear",
				Set: &llmrequestsv1.ModelOverrideSet{
					EffortLevels:  &llmrequestsv1.EffortLevels{Values: []string{"low", "high"}},
					DefaultEffort: new("high"),
					ServiceTiers:  &llmrequestsv1.ServiceTierList{},
				},
			},
		},
	}
	models := []*llmrequestsv1.ModelSpec{
		{
			Id:                            "gpt-5",
			DisplayName:                   "GPT-5",
			ContextWindow:                 new(int64(400000)),
			InputTokenLimit:               new(int64(272000)),
			MaxOutputTokens:               new(int64(128000)),
			EffectiveContextWindowPercent: new(int32(85)),
			AutoCompactionTokenLimit:      new(int64(220000)),
			SupportsTools:                 new(false),
		},
	}
	layered := &llmrequestsv1.LlmProvider{
		Id:              "llmp_layered",
		DisplayName:     "Layered",
		Enabled:         true,
		HasModelCatalog: true,
		CatalogState:    llmrequestsv1.CatalogManagementState_CATALOG_MANAGEMENT_STATE_LAYERED,
		Models:          models,
		ModelSettings:   extendedSettings,
	}
	svc := &fakeProviderViewServer{
		providers: map[string]*llmrequestsv1.LlmProvider{layered.GetId(): layered},
		listItems: []*llmrequestsv1.LlmProvider{layered},
		catalogs: map[string]*llmrequestsv1.GetModelCatalogResponse{
			layered.GetId(): {
				Catalog: &llmrequestsv1.GetModelCatalogResponse_Http_{
					Http: &llmrequestsv1.GetModelCatalogResponse_Http{
						DefaultModel:  "gpt-5",
						Catalog:       &llmrequestsv1.ModelCatalog{Models: models},
						ModelSettings: extendedSettings,
						Projection: &llmrequestsv1.CatalogProjectionInfo{
							Admission:       llmrequestsv1.CatalogAdmissionMode_CATALOG_ADMISSION_MODE_RESTRICTED,
							ManagementState: llmrequestsv1.CatalogManagementState_CATALOG_MANAGEMENT_STATE_LAYERED,
							KnownModels:     models,
							Provenance: []*llmrequestsv1.ModelFieldProvenance{
								{
									ModelId: "gpt-5",
									Fields: map[string]llmrequestsv1.ModelFieldSource{
										"context_window":    llmrequestsv1.ModelFieldSource_MODEL_FIELD_SOURCE_UPSTREAM,
										"input_token_limit": llmrequestsv1.ModelFieldSource_MODEL_FIELD_SOURCE_REFERENCE,
									},
								},
							},
						},
					},
				},
			},
		},
		refreshes: map[string]*llmrequestsv1.RefreshModelCatalogResponse{
			layered.GetId(): {
				Provider:             layered,
				FilledContextWindows: 1,
				Status:               llmrequestsv1.CatalogRefreshStatus_CATALOG_REFRESH_STATUS_PREVIEW_READY,
				Preview: &llmrequestsv1.CatalogTakeoverPreview{
					PreviewToken:        "tok_1",
					AddedModelIds:       []string{"gpt-5"},
					DefaultModelChanged: true,
				},
			},
		},
	}
	srv := newProviderViewServer(t, svc)
	run := func(args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		app := memohcli.NewApp()
		app.Stdout = &stdout
		app.Stderr = &stderr
		app.Getenv = func(k string) string {
			switch k {
			case runtime.EnvNoProfile:
				return "1"
			case runtime.EnvServer:
				return srv.URL
			case runtime.EnvToken:
				return "mc_pat_test"
			case runtime.EnvTeam:
				return "tnt_test"
			default:
				return ""
			}
		}
		if code := app.Run(t.Context(), args); code != clikit.ExitOK {
			t.Fatalf("%v exit=%d stderr=%s", args, code, stderr.String())
		}
		return stdout.String()
	}

	wantRule := `vendor/exact*id (literal=true, set={context_window=400000, input_token_limit=272000, max_output_tokens=128000, effective_context_window_percent=90, auto_compaction_token_limit=200000, display_name="Exact Model", supports_tools=false, supports_reasoning=true, supports_vision=false, effort_levels=[], default_effort="", service_tiers=priority}, clear=input_token_limit/service_tiers, member=disable)`
	wantModel := `gpt-5 (display_name="GPT-5", context_window=400000, input_token_limit=272000, max_output_tokens=128000, effective_context_window_percent=85, auto_compaction_token_limit=220000, supports_tools=false)`

	// provider get formats extended override rules, model input_token_limit, and catalog_state.
	out := run("provider", "get", "llmp_layered")
	for _, want := range []string{
		wantRule,
		"vendor/empty-set (set={})",
		"vendor/tiers-clear (set={effort_levels=low/high, default_effort=high, service_tiers=[]})",
		wantModel,
		"LAYERED",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("provider get table missing %q:\n%s", want, out)
		}
	}

	// provider list formats models and extended model_overrides columns.
	out = run("provider", "list")
	for _, want := range []string{"input_token_limit=272000", "literal=true", "member=disable", "clear=input_token_limit/service_tiers"} {
		if !strings.Contains(out, want) {
			t.Fatalf("provider list table missing %q:\n%s", want, out)
		}
	}

	// provider models list renders models, projection metadata, provenance, and extended override rules.
	out = run("provider", "models", "list", "llmp_layered")
	for _, want := range []string{
		"http.catalog.models",
		wantModel,
		"http.projection.admission",
		"RESTRICTED",
		"http.projection.management_state",
		"LAYERED",
		"http.projection.known_models",
		"gpt-5 (context_window=upstream, input_token_limit=reference)",
		wantRule,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("provider models list table missing %q:\n%s", want, out)
		}
	}

	// provider models refresh renders status, preview fields, models, and extended override rules.
	out = run("provider", "models", "refresh", "llmp_layered")
	for _, want := range []string{"PREVIEW_READY", "tok_1", wantModel, wantRule} {
		if !strings.Contains(out, want) {
			t.Fatalf("provider models refresh table missing %q:\n%s", want, out)
		}
	}

	// JSON output preserves exact proto field values.
	out = run("provider", "models", "list", "llmp_layered", "--json")
	for _, want := range []string{`"input_token_limit": "272000"`, `"literal": true`, `"MODEL_MEMBER_ACTION_DISABLE"`, `"CATALOG_ADMISSION_MODE_RESTRICTED"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("provider models list JSON missing %q:\n%s", want, out)
		}
	}
}
