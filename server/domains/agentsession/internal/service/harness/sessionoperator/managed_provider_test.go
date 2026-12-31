package sessionoperator

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/provider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

type providerReads struct {
	*provider.Service
	saved llm.Provider
	list  llm.ListProvidersParams
	gets  int
	lists int
	err   error
}

type probeFunc func(context.Context, llm.ProbeProviderInput) (llm.ProbeResult, error)

func (s *providerReads) ListProviders(_ context.Context, in llm.ListProvidersParams) (llm.ProviderPage, error) {
	s.list = in
	return llm.ProviderPage{Items: []llm.Provider{s.saved}, NextPageToken: "next", PrevPageToken: "prev"}, s.err
}

func (s *providerReads) GetProvider(_ context.Context, tenant uuid.UUID, id llm.ProviderID) (llm.Provider, error) {
	s.gets++
	if tenant != s.saved.TenantID || id != s.saved.ID {
		return llm.Provider{}, errors.New("wrong provider")
	}
	return s.saved, s.err
}

func (s *providerReads) ListModels(_ context.Context, tenant uuid.UUID, id llm.ProviderID) (llm.ModelCatalog, error) {
	s.lists++
	if tenant != s.saved.TenantID || id != s.saved.ID {
		return nil, errors.New("wrong catalog")
	}
	return domain.ListModels(s.saved)
}

func (f probeFunc) Probe(ctx context.Context, in llm.ProbeProviderInput) (llm.ProbeResult, error) {
	return f(ctx, in)
}

func providerExecution(grant authctx.Permission) (op.ManagedAskCaller, authctx.AuthContext) {
	exec := workspace.NewExecutionID()
	caller := op.ManagedAskCaller{
		TenantID: uuid.NewV7(), ActorID: uuid.NewV7(), ExecutionID: exec.String(),
		SessionID: public.NewSessionID().String(), WorkspaceID: workspace.NewWorkspaceID().String(),
	}
	ac := authctxtest.Machine(exec.UUID(), caller.TenantID, authctx.CredentialMachine, grant)
	ac.CredentialID = "tool:" + caller.ExecutionID
	return caller, ac
}

func TestManagedProviderReadProjection(t *testing.T) {
	t.Parallel()
	caller, ac := providerExecution(public.PermProvidersRead)
	ctx := authctx.WithContext(t.Context(), ac)
	id := llm.NewProviderID()
	reads := &providerReads{saved: llm.Provider{
		ID: id, TenantID: caller.TenantID, DisplayName: "private", HasSecret: true, SecretHint: "private-hint",
		Config: llm.MessagesConfig{
			BaseURL: "https://private.example", DefaultModel: "private-model",
			APIVersion: "private-version", BetaHeaders: []string{"private-header"},
		},
		Models: []llm.ModelSpec{{ID: "private-model"}},
	}}
	s := new(Operator).WithManagedProviders(reads)
	req := op.ManagedRequest{Path: "provider list", Protocol: "messages", Enabled: new(false), Limit: 7, PageToken: "cursor"}
	data, err := s.managedProvider(ctx, caller, req)
	want := `{"id":"` + id.String() + `","display_name":"private","protocol":"messages","default_model":"private-model","enabled":false}`
	if err != nil || string(data) != `{"items":[`+want+`],"next_page_token":"next","prev_page_token":"prev"}` {
		t.Fatalf("list: %s, %v", data, err)
	}
	for _, secret := range []string{"private-hint", "private.example", "private-version", "private-header"} {
		if strings.Contains(string(data), secret) {
			t.Fatalf("provider list leaked secret/endpoint detail %q: %s", secret, data)
		}
	}
	if in := reads.list; in.TenantID != caller.TenantID || in.Protocol != llm.ProtocolMessages ||
		in.Enabled == nil || *in.Enabled || in.PageSize != 7 || in.PageToken != "cursor" {
		t.Fatalf("lost provider filters: %+v", in)
	}
	req = op.ManagedRequest{Path: "provider get", Provider: id.String()}
	data, err = s.managedProvider(ctx, caller, req)
	if err != nil || string(data) != want || reads.gets != 1 || reads.lists != 0 {
		t.Fatalf("get: %s, %v", data, err)
	}
	reads.err = apperr.Wrap(errors.New("private cause"), apperr.KindNotFound, "private.code", "private detail").WithField("header", "private")
	data, err = s.managedProvider(ctx, caller, req)
	failure := apperrtest.RequireError(t, err, apperr.KindNotFound, llm.CodeProviderNotFound)
	if data != nil || len(failure.Fields) != 0 || errors.Unwrap(failure) != nil || strings.Contains(failure.Message, "private") {
		t.Fatal("provider error exposed a partial reply or private details")
	}
	req.Provider = "invalid-id"
	data, err = s.managedProvider(ctx, caller, req)
	_ = apperrtest.RequireCode(t, err, llm.CodeProviderInvalidInput)
	if data != nil || reads.gets != 2 {
		t.Fatal("invalid provider ID reached the service")
	}
}

func TestManagedModelCatalogExposesModelIDsWithoutSecrets(t *testing.T) {
	t.Parallel()
	caller, ac := providerExecution(public.PermProvidersRead)
	id := llm.NewProviderID()
	reads := &providerReads{saved: llm.Provider{ID: id, TenantID: caller.TenantID}}
	s := new(Operator).WithManagedProviders(reads)
	req := op.ManagedRequest{Path: "provider models list", Provider: id.String()}
	http := `{"kind":"http","provider_id":"` + id.String() + `",`
	check := func(want string) {
		t.Helper()
		before := reads.lists
		data, err := s.managedProvider(authctx.WithContext(t.Context(), ac), caller, req)
		if err != nil || string(data) != want || reads.lists != before+1 || reads.gets != 0 {
			t.Fatalf("catalog: %s, %v", data, err)
		}
	}
	reads.saved.Config = llm.ResponsesConfig{DefaultModel: "gpt-5"}
	check(http + `"default_model":"gpt-5","custom_models_allowed":true,"model_count":0,"models":null}`)
	reads.saved.Models = []llm.ModelSpec{}
	check(http + `"default_model":"gpt-5","custom_models_allowed":false,"model_count":0,"models":[]}`)
	reads.saved.Models = []llm.ModelSpec{
		{
			ID: "gpt-5-mini", DisplayName: "GPT-5 Mini", ContextWindow: new(int64(256000)), SupportsTools: new(false),
			Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortLow}}, ServiceTiers: []llm.ServiceTier{llm.ServiceTierFlex},
		},
		{ID: "gpt-5", SupportsReasoning: new(true), SupportsVision: new(false)},
	}
	check(http + `"default_model":"gpt-5","custom_models_allowed":false,"model_count":2,"models":[{"id":"gpt-5-mini","display_name":"GPT-5 Mini","is_default":false,"context_window":256000,"supports_tools":false,"effort":{"supported_levels":["low"]},"service_tiers":["flex"]},{"id":"gpt-5","is_default":true,"supports_reasoning":true,"supports_vision":false}]}`)
	reads.saved.Models = nil
	config := llm.ACPConfig{Command: "private-command", Args: []string{"private"}, DefaultConfigOverrides: map[string]string{"model": "private"}}
	reads.saved.Config = config
	check(`{"kind":"acp","provider_id":"` + id.String() + `","default_model":"private","model_option":null}`)
	config.CachedConfigOptions = []llm.ACPConfigOption{{
		ID: "model", CurrentValue: "sonnet", Name: "Model", Category: "model",
		Choices: []llm.ACPConfigChoice{{Value: "sonnet", Name: "Sonnet", Description: "Fast"}},
	}}
	reads.saved.Config = config
	check(`{"kind":"acp","provider_id":"` + id.String() + `","default_model":"private","model_option":{"id":"model","name":"Model","current_value":"sonnet","choice_count":1,"choices":[{"value":"sonnet","name":"Sonnet","description":"Fast"}]}}`)
}

func TestManagedModelCatalogBoundsTerminalReply(t *testing.T) {
	t.Parallel()
	models := make([]llm.ModelSpec, managedModelLimit+1)
	for i := range models {
		models[i] = llm.ModelSpec{SupportsTools: new(false), SupportsReasoning: new(false), SupportsVision: new(false)}
	}
	data, err := managedModelCatalog(llm.NewProviderID(), llm.HTTPModelCatalog{Models: models})
	var page struct {
		Count     int                   `json:"model_count"`
		Models    []managedModelSupport `json:"models"`
		Truncated bool                  `json:"truncated"`
	}
	if err != nil || len(data) >= 64<<10 || json.Unmarshal(data, &page) != nil ||
		page.Count != len(models) || len(page.Models) != managedModelLimit || !page.Truncated {
		t.Fatalf("unbounded or silently truncated catalog: %d bytes, %v", len(data), err)
	}
}

func TestManagedModelCatalogReflectsFullProjection(t *testing.T) {
	t.Parallel()

	id := llm.NewProviderID()
	restrictedView := store.ProviderView{
		ID:                 id,
		Protocol:           llm.ProtocolResponses,
		Enabled:            true,
		ConfigJSON:         []byte(`{"default_model":"disabled-default"}`),
		ModelsJSON:         []byte(`[{"id":"disabled-default","context_window":256000},{"id":"active-m","context_window":256000}]`),
		ModelReferenceJSON: []byte(`{"version":1,"contributions":{"active-m":{"origin":"remote","input_token_limit":128000}}}`),
		ExtraModelIDsJSON:  []byte(`["extra-m"]`),
		ModelOverridesJSON: []byte(`[
			{"pattern":"disabled-default","literal":true,"member":"disable"},
			{"pattern":"extra-m","set":{"context_window":192000,"effective_context_window_percent":85,"auto_compaction_token_limit":150000}}
		]`),
	}
	httpCatalog, err := turncontrol.HTTPModelCatalogFromView(restrictedView)
	if err != nil {
		t.Fatalf("HTTPModelCatalogFromView(restricted): %v", err)
	}
	data, err := managedModelCatalog(id, httpCatalog)
	if err != nil {
		t.Fatalf("managedModelCatalog(restricted): %v", err)
	}
	wantRestricted := `{"kind":"http","provider_id":"` + id.String() + `","custom_models_allowed":false,"model_count":2,"models":[{"id":"active-m","is_default":false,"context_window":256000,"input_token_limit":128000},{"id":"extra-m","is_default":false,"context_window":192000,"effective_context_window_percent":85,"auto_compaction_token_limit":150000}]}`
	if string(data) != wantRestricted {
		t.Fatalf("restricted catalog mismatch:\n got: %s\nwant: %s", data, wantRestricted)
	}

	emptyView := store.ProviderView{
		ID:                 id,
		Protocol:           llm.ProtocolResponses,
		Enabled:            true,
		ConfigJSON:         []byte(`{"default_model":"manual-1"}`),
		ModelsJSON:         []byte(`[]`),
		ModelReferenceJSON: []byte(`{"version":1}`),
		ExtraModelIDsJSON:  []byte(`["manual-1"]`),
	}
	emptyCatalog, err := turncontrol.HTTPModelCatalogFromView(emptyView)
	if err != nil {
		t.Fatalf("HTTPModelCatalogFromView(empty): %v", err)
	}
	emptyData, err := managedModelCatalog(id, emptyCatalog)
	if err != nil {
		t.Fatalf("managedModelCatalog(empty): %v", err)
	}
	wantEmpty := `{"kind":"http","provider_id":"` + id.String() + `","custom_models_allowed":false,"model_count":0,"models":[]}`
	if string(emptyData) != wantEmpty {
		t.Fatalf("empty catalog mismatch:\n got: %s\nwant: %s", emptyData, wantEmpty)
	}

	openView := store.ProviderView{
		ID:                 id,
		Protocol:           llm.ProtocolResponses,
		Enabled:            true,
		ConfigJSON:         []byte(`{"default_model":"disabled-default"}`),
		ModelsJSON:         []byte(`null`),
		ModelReferenceJSON: []byte(`{"version":1}`),
		ExtraModelIDsJSON:  []byte(`["known-extra"]`),
		ModelOverridesJSON: []byte(`[{"pattern":"disabled-default","literal":true,"member":"disable"}]`),
	}
	openCatalog, err := turncontrol.HTTPModelCatalogFromView(openView)
	if err != nil {
		t.Fatalf("HTTPModelCatalogFromView(open): %v", err)
	}
	openData, err := managedModelCatalog(id, openCatalog)
	if err != nil {
		t.Fatalf("managedModelCatalog(open): %v", err)
	}
	wantOpen := `{"kind":"http","provider_id":"` + id.String() + `","custom_models_allowed":true,"model_count":0,"models":null}`
	if string(openData) != wantOpen {
		t.Fatalf("open catalog mismatch:\n got: %s\nwant: %s", openData, wantOpen)
	}
}

func TestManagedProviderRequiresMatchingExecutionAndGrant(t *testing.T) {
	t.Parallel()
	const read, write = public.PermProvidersRead, public.PermProvidersWrite
	caller, ac := providerExecution(read)
	s := new(Operator)
	for _, path := range []string{"provider list", "provider get", "provider models list", "provider test"} {
		grant, wrong := read, write
		if path == "provider test" {
			grant, wrong = write, read
		}
		ac.Permissions = []authctx.Permission{grant}
		if !managedToolCredential(authctx.WithContext(t.Context(), ac), caller, path) {
			t.Fatalf("%s rejected its own grant", path)
		}
		otherTenant, otherExecution, suspended := ac, ac, ac
		otherTenant.TenantID, otherExecution.ActorID, suspended.TenantSuspended = uuid.NewV7(), uuid.NewV7(), true
		tool, wrongGrant, unrelated := ac, ac, ac
		tool.Permissions = []authctx.Permission{workspace.PermTool}
		wrongGrant.Permissions = []authctx.Permission{wrong}
		unrelated.CredentialID = "tool:" + workspace.NewExecutionID().String()
		for _, principal := range []authctx.AuthContext{
			{},
			otherTenant, otherExecution, suspended, tool, wrongGrant, unrelated,
			authctxtest.Customer(ac.ActorID, ac.TenantID, grant),
			authctxtest.Machine(ac.ActorID, ac.TenantID, authctx.CredentialPAT, grant),
		} {
			data, err := s.ManagedCommand(authctx.WithContext(t.Context(), principal), caller, op.ManagedRequest{Path: path})
			_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeForbidden)
			if data != nil {
				t.Fatalf("%s returned data without a matching grant", path)
			}
		}
	}
}

func TestManagedProviderProbeIsSingleShot(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		caller, ac := providerExecution(public.PermProvidersWrite)
		id := llm.NewProviderID()
		ctx := authctx.WithContext(t.Context(), ac)
		req := op.ManagedRequest{Path: "provider test", Provider: id.String()}
		for _, tc := range []struct {
			model   string
			success bool
			timeout bool
			err     error
			want    string
		}{
			{success: true, want: "true"},
			{model: "known-override", want: "false"},
			{err: errors.New("private failure")},
			{err: apperr.Wrap(&llm.ProtocolError{OutcomeUncertain: true}, apperr.KindPrecondition, "private.code", "private detail")},
			{timeout: true},
		} {
			req.Model = tc.model
			calls := 0
			probe := probeFunc(func(work context.Context, in llm.ProbeProviderInput) (llm.ProbeResult, error) {
				calls++
				principal, _ := authctx.FromContext(work)
				if principal.IsCustomerActor() || principal.ActorID != ac.ActorID || principal.CredentialID != ac.CredentialID ||
					!slices.Equal(principal.Permissions, ac.Permissions) || in.TenantID != caller.TenantID || in.ProviderID != id || in.Model != tc.model {
					t.Fatal("probe changed the execution principal, target or model")
				}
				if deadline, ok := work.Deadline(); !ok || time.Until(deadline) > 5*time.Second {
					t.Fatal("unbounded probe")
				}
				if tc.timeout {
					<-work.Done()
				}
				return llm.ProbeResult{OK: tc.success, Model: "private-model", Message: "private-response", TTFT: time.Second}, tc.err
			})
			s := new(Operator).WithManagedProviders(provider.New(provider.Options{}, provider.Dependencies{Prober: probe}))
			data, err := s.managedProvider(ctx, caller, req)
			if calls != 1 {
				t.Fatalf("probe sent %d times", calls)
			}
			if tc.want == "" {
				failure := apperrtest.RequireCode(t, err, op.CodeManagedAskOutcomeUnknown)
				if data != nil || failure.Retryable || errors.Unwrap(failure) != nil || strings.Contains(failure.Message, "private") {
					t.Fatal("uncertain probe exposed evidence or invited replay")
				}
			} else if err != nil || string(data) != `{"provider_id":"`+id.String()+`","ok":`+tc.want+`}` {
				t.Fatalf("probe: %s, %v", data, err)
			}
		}
	})
}
