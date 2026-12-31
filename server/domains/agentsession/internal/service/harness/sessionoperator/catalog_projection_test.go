package sessionoperator

import (
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func layeredRestrictedProviderView() store.ProviderView {
	return store.ProviderView{
		ID:                 llm.NewProviderID(),
		Protocol:           llm.ProtocolResponses,
		Enabled:            true,
		ConfigJSON:         []byte(`{"default_model":"model-disabled"}`),
		ModelsJSON:         []byte(`[{"id":"model-disabled","context_window":256000},{"id":"model-active","context_window":256000}]`),
		ModelReferenceJSON: []byte(`{"version":1,"contributions":{"model-active":{"origin":"remote","effort_levels":["low","medium"]}}}`),
		ExtraModelIDsJSON:  []byte(`["model-extra-disabled","model-extra-active"]`),
		ModelOverridesJSON: []byte(`[
			{"pattern":"model-disabled","literal":true,"member":"disable"},
			{"pattern":"model-extra-disabled","literal":true,"member":"disable"},
			{"pattern":"model-extra-active","set":{"context_window":192000,"input_token_limit":96000,"service_tiers":["flex"]}}
		]`),
	}
}

func layeredOpenProviderView() store.ProviderView {
	return store.ProviderView{
		ID:                 llm.NewProviderID(),
		Protocol:           llm.ProtocolResponses,
		Enabled:            true,
		ConfigJSON:         []byte(`{"base_url":"https://gw.example.com/v1"}`),
		ModelsJSON:         []byte(`null`),
		ModelReferenceJSON: []byte(`{"version":1}`),
		ExtraModelIDsJSON:  []byte(`["extra-disabled","extra-active"]`),
		ModelOverridesJSON: []byte(`[
			{"pattern":"vendor/*","set":{"context_window":192000,"effort_levels":["low"],"service_tiers":["flex"]}},
			{"pattern":"vendor/no-tools-*","set":{"supports_tools":false}},
			{"pattern":"vendor/blocked","literal":true,"member":"disable"},
			{"pattern":"extra-disabled","literal":true,"member":"disable"}
		]`),
	}
}

func TestSessionAdmissionSwitchSubagentAndProbeRejectSameDisabledModelConsistently(t *testing.T) {
	t.Parallel()

	view := layeredRestrictedProviderView()
	otherView := layeredRestrictedProviderView()
	otherView.ID = llm.NewProviderID()

	svc := new(Operator)
	tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	session := domain.Session{ID: public.NewSessionID(), TenantID: tenant, TurnClock: 1}

	for _, disabledModel := range []string{"model-disabled", "model-extra-disabled"} {
		// 1. New session admission rejects disabled model.
		firstCmd, err := newSubmission(uuid.NewV7().String(), 0, &op.InputCommand{
			Text: "hello", ProviderID: view.ID, Model: disabledModel,
		})
		if err != nil {
			t.Fatal(err)
		}
		if prepErr := svc.prepareFirstFromView(view, actor, conv, &firstCmd); prepErr == nil {
			t.Fatalf("new session admitted disabled model %q", disabledModel)
		} else {
			_ = apperrtest.RequireCode(t, prepErr, llm.CodeProviderInvalidInput)
		}

		// 2. Existing session follow-up input rejects saved disabled model.
		followCmd, err := newSubmission(uuid.NewV7().String(), 1, &op.InputCommand{Text: "continue"})
		if err != nil {
			t.Fatal(err)
		}
		adm := store.ExistingSessionAdmission{
			Session:     session,
			HasSettings: true,
			Settings:    domain.LlmSettingsSnapshotPayload{ProviderID: view.ID, Protocol: view.Protocol, Model: disabledModel},
			HasProvider: true,
			Provider:    view,
		}
		if followErr := svc.prepareExistingFromAdmission(t.Context(), tenant, actor, adm, "", &followCmd); followErr == nil {
			t.Fatalf("existing session admitted follow-up on disabled model %q", disabledModel)
		} else {
			_ = apperrtest.RequireCode(t, followErr, llm.CodeProviderInvalidInput)
		}

		// 3. Model switch on same provider rejects disabled target and rejects tuning-only patch while saved model is disabled.
		activeAdm := adm
		activeAdm.Settings.Model = "model-active"
		if cfgErr := svc.prepareConfigCommand(t.Context(), tenant, actor, activeAdm, turncontrol.Command{
			Kind: turncontrol.CommandConfig, Model: disabledModel,
		}); cfgErr == nil {
			t.Fatalf("config switch admitted disabled target %q", disabledModel)
		} else {
			_ = apperrtest.RequireCode(t, cfgErr, llm.CodeProviderInvalidInput)
		}
		if cfgErr := svc.prepareConfigCommand(t.Context(), tenant, actor, adm, turncontrol.Command{
			Kind: turncontrol.CommandConfig, ReasoningEffort: llm.ReasoningEffortLow,
		}); cfgErr == nil {
			t.Fatalf("config tuning patch admitted saved disabled model %q", disabledModel)
		}

		// 4. Subagent spawn rejects inheriting or explicitly selecting the disabled model.
		if _, _, subErr := resolveSubagentSettingsFromView(adm.Settings, view, op.SpawnSubagentRequest{
			Name: "worker", Text: "run task",
		}); subErr == nil {
			t.Fatalf("subagent inherited disabled model %q", disabledModel)
		} else {
			_ = apperrtest.RequireCode(t, subErr, llm.CodeProviderInvalidInput)
		}
		if _, _, subErr := resolveSubagentSettingsFromView(activeAdm.Settings, view, op.SpawnSubagentRequest{
			Name: "worker", Text: "run task", Model: disabledModel,
		}); subErr == nil {
			t.Fatalf("subagent switched to disabled model %q", disabledModel)
		} else {
			_ = apperrtest.RequireCode(t, subErr, llm.CodeProviderInvalidInput)
		}

		// 5. Managed probe rejects the same disabled model.
		if _, probeErr := resolveManagedProbeModelFromView(view, disabledModel); probeErr == nil {
			t.Fatalf("managed probe admitted disabled model %q", disabledModel)
		} else {
			_ = apperrtest.RequireCode(t, probeErr, llm.CodeProviderInvalidInput)
		}

		// 6. Managed status context window lookup hides disabled models.
		if win := modelContextWindowFromView(view, disabledModel); win != nil {
			t.Fatalf("context window exposed disabled model %q: %d", disabledModel, *win)
		}
	}

	// Implicit configured default (which is disabled) is also rejected consistently across new session,
	// cross-provider switch, cross-provider subagent rebind, and managed probe.
	defaultCmd, err := newSubmission(uuid.NewV7().String(), 0, &op.InputCommand{Text: "hello", ProviderID: view.ID})
	if err != nil {
		t.Fatal(err)
	}
	if defErr := svc.prepareFirstFromView(view, actor, conv, &defaultCmd); defErr == nil {
		t.Fatal("new session admitted disabled default model")
	}
	rebindAdm := store.ExistingSessionAdmission{
		Session:     session,
		HasSettings: true,
		Settings:    domain.LlmSettingsSnapshotPayload{ProviderID: view.ID, Protocol: view.Protocol, Model: "model-active"},
		HasProvider: true,
		Provider:    otherView,
	}
	if rebindErr := svc.prepareConfigCommand(t.Context(), tenant, actor, rebindAdm, turncontrol.Command{
		Kind: turncontrol.CommandConfig, ProviderID: otherView.ID,
	}); rebindErr == nil {
		t.Fatal("cross-provider switch admitted target provider's disabled default model")
	}
	if _, _, subErr := resolveSubagentSettingsFromView(rebindAdm.Settings, otherView, op.SpawnSubagentRequest{
		Name: "worker", Text: "run task", ProviderID: otherView.ID,
	}); subErr == nil {
		t.Fatal("subagent rebind admitted target provider's disabled default model")
	}
	if _, probeErr := resolveManagedProbeModelFromView(view, ""); probeErr == nil {
		t.Fatal("managed probe admitted disabled configured default model")
	}

	// Latest effective facts are enforced on active models across switch, subagent inheritance, and rebind.
	parentActive := domain.LlmSettingsSnapshotPayload{
		ProviderID: view.ID, Protocol: view.Protocol, Model: "model-active", ReasoningEffort: llm.ReasoningEffortHigh,
	}
	if _, _, subErr := resolveSubagentSettingsFromView(parentActive, view, op.SpawnSubagentRequest{
		Name: "worker", Text: "run task",
	}); subErr == nil {
		t.Fatal("subagent inherited unsupported reasoning effort high against projected reference levels")
	}
	if got, _, subErr := resolveSubagentSettingsFromView(parentActive, view, op.SpawnSubagentRequest{
		Name: "worker", Text: "run task", ReasoningEffort: new(llm.ReasoningEffortLow),
	}); subErr != nil || got.Model != "model-active" || got.ReasoningEffort != llm.ReasoningEffortLow {
		t.Fatalf("subagent with supported effort low failed: (%+v, %v)", got, subErr)
	}
	// Subagent rebinding away from a parent whose model is now disabled succeeds on another provider's active model.
	parentDisabled := domain.LlmSettingsSnapshotPayload{ProviderID: view.ID, Protocol: view.Protocol, Model: "model-disabled"}
	if _, _, subErr := resolveSubagentSettingsFromView(parentDisabled, otherView, op.SpawnSubagentRequest{
		Name: "worker", Text: "run task", ProviderID: otherView.ID, Model: "model-extra-active", ServiceTier: new(llm.ServiceTierPriority),
	}); subErr == nil {
		t.Fatal("subagent rebind accepted unsupported service tier priority on target provider")
	}
	if got, _, subErr := resolveSubagentSettingsFromView(parentDisabled, otherView, op.SpawnSubagentRequest{
		Name: "worker", Text: "run task", ProviderID: otherView.ID, Model: "model-extra-active", ServiceTier: new(llm.ServiceTierFlex),
	}); subErr != nil || got.ProviderID != otherView.ID || got.Model != "model-extra-active" || got.ServiceTier != llm.ServiceTierFlex {
		t.Fatalf("subagent rebind to active model failed: (%+v, %v)", got, subErr)
	}
	// Config switch away from a saved disabled model to an active model succeeds.
	disabledAdm := store.ExistingSessionAdmission{
		Session:     session,
		HasSettings: true,
		Settings:    parentDisabled,
		HasProvider: true,
		Provider:    view,
	}
	if switchErr := svc.prepareConfigCommand(t.Context(), tenant, actor, disabledAdm, turncontrol.Command{
		Kind: turncontrol.CommandConfig, Model: "model-extra-active", ServiceTier: new(llm.ServiceTierFlex),
	}); switchErr != nil {
		t.Fatalf("config switch away from disabled model failed: %v", switchErr)
	}
}

func TestSessionOperatorOpenCatalogRulesApplyToAdHocCustomModels(t *testing.T) {
	t.Parallel()

	view := layeredOpenProviderView()
	svc := new(Operator)
	tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	session := domain.Session{ID: public.NewSessionID(), TenantID: tenant, TurnClock: 1}

	// Ad-hoc blocked and non-tool models are rejected on open catalogs across all entry points.
	for _, blocked := range []string{"vendor/blocked", "vendor/no-tools-1", "extra-disabled"} {
		firstCmd, err := newSubmission(uuid.NewV7().String(), 0, &op.InputCommand{
			Text: "hello", ProviderID: view.ID, Model: blocked,
		})
		if err != nil {
			t.Fatal(err)
		}
		if prepErr := svc.prepareFirstFromView(view, actor, conv, &firstCmd); prepErr == nil {
			t.Fatalf("open catalog new session admitted %q", blocked)
		}
		followCmd, err := newSubmission(uuid.NewV7().String(), 1, &op.InputCommand{Text: "continue"})
		if err != nil {
			t.Fatal(err)
		}
		adm := store.ExistingSessionAdmission{
			Session:     session,
			HasSettings: true,
			Settings:    domain.LlmSettingsSnapshotPayload{ProviderID: view.ID, Protocol: view.Protocol, Model: blocked},
			HasProvider: true,
			Provider:    view,
		}
		if followErr := svc.prepareExistingFromAdmission(t.Context(), tenant, actor, adm, "", &followCmd); followErr == nil {
			t.Fatalf("open catalog follow-up admitted %q", blocked)
		}
		if cfgErr := svc.prepareConfigCommand(t.Context(), tenant, actor, store.ExistingSessionAdmission{
			Session:     session,
			HasSettings: true,
			Settings:    domain.LlmSettingsSnapshotPayload{ProviderID: view.ID, Protocol: view.Protocol, Model: "extra-active"},
			HasProvider: true,
			Provider:    view,
		}, turncontrol.Command{Kind: turncontrol.CommandConfig, Model: blocked}); cfgErr == nil {
			t.Fatalf("open catalog switch admitted %q", blocked)
		}
		if _, _, subErr := resolveSubagentSettingsFromView(
			domain.LlmSettingsSnapshotPayload{ProviderID: view.ID, Protocol: view.Protocol, Model: "extra-active"},
			view,
			op.SpawnSubagentRequest{Name: "worker", Text: "run", Model: blocked},
		); subErr == nil {
			t.Fatalf("open catalog subagent admitted %q", blocked)
		}
	}

	// Managed probe rejects disabled ad-hoc/extra models, skips disabled extra on fallback, and admits valid ad-hoc IDs.
	if _, err := resolveManagedProbeModelFromView(view, "vendor/blocked"); err == nil {
		t.Fatal("open catalog managed probe admitted disabled ad-hoc model")
	}
	if _, err := resolveManagedProbeModelFromView(view, "extra-disabled"); err == nil {
		t.Fatal("open catalog managed probe admitted disabled extra model")
	}
	if got, err := resolveManagedProbeModelFromView(view, ""); err != nil || got != "extra-active" {
		t.Fatalf("open catalog managed probe fallback = (%q, %v), want (extra-active, nil)", got, err)
	}
	if got, err := resolveManagedProbeModelFromView(view, "vendor/ad-hoc"); err != nil || got != "vendor/ad-hoc" {
		t.Fatalf("open catalog managed probe ad-hoc = (%q, %v), want (vendor/ad-hoc, nil)", got, err)
	}

	// Wildcard override constraints on open catalogs are enforced for ad-hoc model IDs.
	badEffortCmd, err := newSubmission(uuid.NewV7().String(), 0, &op.InputCommand{
		Text: "hello", ProviderID: view.ID, Model: "vendor/ad-hoc", ReasoningEffort: new(llm.ReasoningEffortHigh),
	})
	if err != nil {
		t.Fatal(err)
	}
	if prepErr := svc.prepareFirstFromView(view, actor, conv, &badEffortCmd); prepErr == nil {
		t.Fatal("open catalog new session ignored wildcard effort_levels on ad-hoc ID")
	}
	goodFirstCmd, err := newSubmission(uuid.NewV7().String(), 0, &op.InputCommand{
		Text: "hello", ProviderID: view.ID, Model: "vendor/ad-hoc",
		ReasoningEffort: new(llm.ReasoningEffortLow), ServiceTier: new(llm.ServiceTierFlex),
	})
	if err != nil {
		t.Fatal(err)
	}
	if prepErr := svc.prepareFirstFromView(view, actor, conv, &goodFirstCmd); prepErr != nil {
		t.Fatalf("open catalog new session with valid ad-hoc tuning failed: %v", prepErr)
	}
	if _, _, subErr := resolveSubagentSettingsFromView(
		domain.LlmSettingsSnapshotPayload{ProviderID: view.ID, Protocol: view.Protocol, Model: "extra-active"},
		view,
		op.SpawnSubagentRequest{Name: "worker", Text: "run", Model: "vendor/ad-hoc", ServiceTier: new(llm.ServiceTierPriority)},
	); subErr == nil {
		t.Fatal("open catalog subagent ignored wildcard service_tiers on ad-hoc ID")
	}
	if got, _, subErr := resolveSubagentSettingsFromView(
		domain.LlmSettingsSnapshotPayload{ProviderID: view.ID, Protocol: view.Protocol, Model: "extra-active"},
		view,
		op.SpawnSubagentRequest{Name: "worker", Text: "run", Model: "vendor/ad-hoc", ReasoningEffort: new(llm.ReasoningEffortLow), ServiceTier: new(llm.ServiceTierFlex)},
	); subErr != nil || got.Model != "vendor/ad-hoc" {
		t.Fatalf("open catalog subagent with valid ad-hoc tuning failed: (%+v, %v)", got, subErr)
	}

	// Context window lookup resolves wildcard overrides for ad-hoc open-catalog IDs and hides disabled IDs.
	if win := modelContextWindowFromView(view, "vendor/ad-hoc"); win == nil || *win != 192000 {
		t.Fatalf("open catalog context window for vendor/ad-hoc = %v, want 192000", win)
	}
	if win := modelContextWindowFromView(view, "vendor/blocked"); win != nil {
		t.Fatalf("open catalog context window exposed disabled model: %d", *win)
	}
}

func TestManagedProbeFallbackSkipsDisabledAndRespectsEmptyCatalog(t *testing.T) {
	t.Parallel()

	// No default model: fallback skips leading disabled model and selects first active projected model.
	noDefault := store.ProviderView{
		ID:                 llm.NewProviderID(),
		Protocol:           llm.ProtocolResponses,
		Enabled:            true,
		ConfigJSON:         []byte(`{}`),
		ModelsJSON:         []byte(`[{"id":"first-disabled"},{"id":"second-active"}]`),
		ModelReferenceJSON: []byte(`{"version":1}`),
		ModelOverridesJSON: []byte(`[{"pattern":"first-disabled","literal":true,"member":"disable"}]`),
	}
	if got, err := resolveManagedProbeModelFromView(noDefault, ""); err != nil || got != "second-active" {
		t.Fatalf("probe fallback = (%q, %v), want (second-active, nil)", got, err)
	}

	// All models disabled: fallback must not select a disabled model.
	allDisabled := noDefault
	allDisabled.ModelsJSON = []byte(`[{"id":"first-disabled"}]`)
	if _, err := resolveManagedProbeModelFromView(allDisabled, ""); err == nil {
		t.Fatal("expected probe fallback to fail when all models are disabled")
	}

	// Empty catalog denies every model and never resurrects extra_model_ids.
	emptyCatalog := store.ProviderView{
		ID:                 llm.NewProviderID(),
		Protocol:           llm.ProtocolResponses,
		Enabled:            true,
		ConfigJSON:         []byte(`{}`),
		ModelsJSON:         []byte(`[]`),
		ModelReferenceJSON: []byte(`{"version":1}`),
		ExtraModelIDsJSON:  []byte(`["manual-1"]`),
	}
	for _, model := range []string{"", "manual-1"} {
		if _, err := resolveManagedProbeModelFromView(emptyCatalog, model); err == nil {
			t.Fatalf("empty catalog probe admitted %q", model)
		}
	}

	// DeepSeek fallback skips disabled entries and prefers a model accepting default effort.
	deepseekView := store.ProviderView{
		ID:                 llm.NewProviderID(),
		Protocol:           llm.ProtocolDeepSeekResponses,
		Enabled:            true,
		ConfigJSON:         []byte(`{}`),
		ModelsJSON:         []byte(`[{"id":"ds-disabled","effort":{"supported_levels":["medium"],"default_level":"medium"}},{"id":"ds-strict","effort":{"supported_levels":["high"]}},{"id":"ds-default","effort":{"supported_levels":["medium","high"],"default_level":"medium"}}]`),
		ModelReferenceJSON: []byte(`{"version":1}`),
		ModelOverridesJSON: []byte(`[{"pattern":"ds-disabled","literal":true,"member":"disable"}]`),
	}
	if got, err := resolveManagedProbeModelFromView(deepseekView, ""); err != nil || got != "ds-default" {
		t.Fatalf("deepseek probe fallback = (%q, %v), want (ds-default, nil)", got, err)
	}
}
