package turncontrol

import (
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestResolveSettingsLayeredProjectionAndDisabledModelConsistency(t *testing.T) {
	t.Parallel()

	view := store.ProviderView{
		ID:                 llm.NewProviderID(),
		Protocol:           llm.ProtocolResponses,
		Enabled:            true,
		ConfigJSON:         []byte(`{"default_model":"disabled-default"}`),
		ModelsJSON:         []byte(`[{"id":"disabled-default","context_window":256000},{"id":"active-ref"},{"id":"overridden-no-tools","context_window":256000}]`),
		ModelReferenceJSON: []byte(`{"version":1,"contributions":{"active-ref":{"origin":"remote","context_window":256000,"input_token_limit":128000,"effort_levels":["low","medium"]},"extra-active":{"origin":"extra","context_window":192000}}}`),
		ExtraModelIDsJSON:  []byte(`["extra-active","extra-disabled"]`),
		ModelOverridesJSON: []byte(`[
			{"pattern":"disabled-default","literal":true,"member":"disable"},
			{"pattern":"extra-disabled","literal":true,"member":"disable"},
			{"pattern":"overridden-no-tools","set":{"supports_tools":false}},
			{"pattern":"extra-active","set":{"service_tiers":["flex"]}}
		]`),
	}

	// Implicit disabled default is rejected on initial admission.
	if _, _, err := ResolveSettingsFromView(view, ""); err == nil {
		t.Fatal("expected disabled configured default to be rejected")
	} else {
		_ = apperrtest.RequireCode(t, err, llm.CodeProviderInvalidInput)
	}

	// Explicit disabled models and override-disqualified models are rejected consistently across
	// initial admission, follow-up checks, and configuration switches.
	for _, blocked := range []string{"disabled-default", "extra-disabled", "overridden-no-tools"} {
		if _, _, err := ResolveSettingsFromView(view, blocked); err == nil {
			t.Fatalf("ResolveSettingsFromView(%q): expected rejection", blocked)
		}
		saved := domain.LlmSettingsSnapshotPayload{ProviderID: view.ID, Protocol: view.Protocol, Model: blocked}
		if err := CheckTargetFromView(saved, view); err == nil {
			t.Fatalf("CheckTargetFromView(%q): expected rejection", blocked)
		}
		if _, err := ConfigChangesFromView(saved, view, Command{Kind: CommandConfig, ReasoningEffort: llm.ReasoningEffortLow}); err == nil {
			t.Fatalf("ConfigChangesFromView(same blocked %q): expected rejection", blocked)
		}
		activeSaved := domain.LlmSettingsSnapshotPayload{ProviderID: view.ID, Protocol: view.Protocol, Model: "active-ref"}
		if _, err := ConfigChangesFromView(activeSaved, view, Command{Kind: CommandConfig, Model: blocked}); err == nil {
			t.Fatalf("ConfigChangesFromView(switch to %q): expected rejection", blocked)
		}
	}

	// Active reference-enriched model resolves with layered limits and enforces projected effort levels.
	settings, spec, err := ResolveSettingsFromView(view, "active-ref")
	if err != nil {
		t.Fatalf("ResolveSettingsFromView(active-ref): %v", err)
	}
	if settings.Model != "active-ref" || spec.ContextWindow == nil || *spec.ContextWindow != 256000 ||
		spec.InputTokenLimit == nil || *spec.InputTokenLimit != 128000 {
		t.Fatalf("unexpected projected active-ref spec: settings=%+v spec=%+v", settings, spec)
	}
	if checkErr := CheckTargetFromView(domain.LlmSettingsSnapshotPayload{
		ProviderID: view.ID, Protocol: view.Protocol, Model: "active-ref", ReasoningEffort: llm.ReasoningEffortHigh,
	}, view); checkErr == nil {
		t.Fatal("expected unsupported effort high to be rejected against projected reference levels")
	}
	if checkErr := CheckTargetFromView(domain.LlmSettingsSnapshotPayload{
		ProviderID: view.ID, Protocol: view.Protocol, Model: "active-ref", ReasoningEffort: llm.ReasoningEffortLow,
	}, view); checkErr != nil {
		t.Fatalf("expected supported effort low to pass: %v", checkErr)
	}

	// Extra active model inherits reference metadata and override service_tiers, and switching away from a disabled model succeeds.
	disabledSaved := domain.LlmSettingsSnapshotPayload{ProviderID: view.ID, Protocol: view.Protocol, Model: "disabled-default"}
	if _, tierErr := ConfigChangesFromView(disabledSaved, view, Command{
		Kind: CommandConfig, Model: "extra-active", ServiceTier: new(llm.ServiceTierPriority),
	}); tierErr == nil {
		t.Fatal("expected unsupported service tier priority on extra-active to be rejected")
	}
	changes, err := ConfigChangesFromView(disabledSaved, view, Command{
		Kind: CommandConfig, Model: "extra-active", ServiceTier: new(llm.ServiceTierFlex),
	})
	if err != nil {
		t.Fatalf("expected switch away from disabled model to extra-active with flex tier to succeed: %v", err)
	}
	if changes.Model == nil || *changes.Model != "extra-active" {
		t.Fatalf("unexpected switch changes: %+v", changes)
	}

	// HTTP catalog projection omits disabled entries and clears the disabled default.
	httpView, err := HTTPModelCatalogFromView(view)
	if err != nil {
		t.Fatalf("HTTPModelCatalogFromView: %v", err)
	}
	if httpView.DefaultModel != "" || httpView.Projection == nil ||
		httpView.Projection.Admission != llm.CatalogAdmissionRestricted ||
		httpView.Projection.ManagementState != llm.CatalogManagementLayered ||
		len(httpView.Models) != 3 || len(httpView.Projection.KnownModels) != 5 {
		t.Fatalf("unexpected HTTP catalog projection: %+v", httpView)
	}
}

func TestResolveSettingsOpenCatalogAppliesRulesToAdHocModels(t *testing.T) {
	t.Parallel()

	view := store.ProviderView{
		ID:                 llm.NewProviderID(),
		Protocol:           llm.ProtocolResponses,
		Enabled:            true,
		ConfigJSON:         []byte(`{"base_url":"https://gw.example.com/v1","default_model":"vendor/default"}`),
		ModelsJSON:         []byte(`null`),
		ModelReferenceJSON: []byte(`{"version":1}`),
		ExtraModelIDsJSON:  []byte(`["known-extra","disabled-extra"]`),
		ModelOverridesJSON: []byte(`[
			{"pattern":"vendor/*","set":{"context_window":192000,"effort_levels":["low"],"service_tiers":["flex"]}},
			{"pattern":"vendor/no-tools-*","set":{"supports_tools":false}},
			{"pattern":"vendor/blocked","literal":true,"member":"disable"},
			{"pattern":"disabled-extra","literal":true,"member":"disable"}
		]`),
	}

	for _, blocked := range []string{"vendor/blocked", "disabled-extra", "vendor/no-tools-1"} {
		if _, _, err := ResolveSettingsFromView(view, blocked); err == nil {
			t.Fatalf("ResolveSettingsFromView(open %q): expected rejection", blocked)
		}
		saved := domain.LlmSettingsSnapshotPayload{ProviderID: view.ID, Protocol: view.Protocol, Model: blocked}
		if err := CheckTargetFromView(saved, view); err == nil {
			t.Fatalf("CheckTargetFromView(open %q): expected rejection", blocked)
		}
		if _, err := ConfigChangesFromView(
			domain.LlmSettingsSnapshotPayload{ProviderID: view.ID, Protocol: view.Protocol, Model: "vendor/ad-hoc"},
			view,
			Command{Kind: CommandConfig, Model: blocked},
		); err == nil {
			t.Fatalf("ConfigChangesFromView(open switch to %q): expected rejection", blocked)
		}
	}

	// Ad-hoc custom model matching vendor/* receives projected limits, effort levels, and service tiers.
	_, spec, err := ResolveSettingsFromView(view, "vendor/ad-hoc")
	if err != nil {
		t.Fatalf("ResolveSettingsFromView(vendor/ad-hoc): %v", err)
	}
	if spec.ContextWindow == nil || *spec.ContextWindow != 192000 ||
		spec.Effort == nil || len(spec.Effort.SupportedLevels) != 1 || spec.Effort.SupportedLevels[0] != llm.ReasoningEffortLow ||
		len(spec.ServiceTiers) != 1 || spec.ServiceTiers[0] != llm.ServiceTierFlex {
		t.Fatalf("open catalog ad-hoc model did not receive wildcard overrides: %+v", spec)
	}
	if checkErr := CheckTargetFromView(domain.LlmSettingsSnapshotPayload{
		ProviderID: view.ID, Protocol: view.Protocol, Model: "vendor/ad-hoc", ReasoningEffort: llm.ReasoningEffortHigh,
	}, view); checkErr == nil {
		t.Fatal("expected wildcard effort restriction to reject high effort on ad-hoc open-catalog model")
	}
	if _, tierErr := ConfigChangesFromView(
		domain.LlmSettingsSnapshotPayload{ProviderID: view.ID, Protocol: view.Protocol, Model: "known-extra"},
		view,
		Command{Kind: CommandConfig, Model: "vendor/ad-hoc", ServiceTier: new(llm.ServiceTierPriority)},
	); tierErr == nil {
		t.Fatal("expected wildcard service_tiers restriction to reject priority tier on ad-hoc open-catalog model")
	}
	if _, okErr := ConfigChangesFromView(
		domain.LlmSettingsSnapshotPayload{ProviderID: view.ID, Protocol: view.Protocol, Model: "known-extra"},
		view,
		Command{Kind: CommandConfig, Model: "vendor/ad-hoc", ReasoningEffort: llm.ReasoningEffortLow, ServiceTier: new(llm.ServiceTierFlex)},
	); okErr != nil {
		t.Fatalf("expected matching ad-hoc open-catalog settings to succeed: %v", okErr)
	}

	httpView, err := HTTPModelCatalogFromView(view)
	if err != nil {
		t.Fatalf("HTTPModelCatalogFromView(open): %v", err)
	}
	if httpView.Models != nil || httpView.DefaultModel != "vendor/default" ||
		httpView.Projection == nil || httpView.Projection.Admission != llm.CatalogAdmissionOpen {
		t.Fatalf("unexpected open HTTP catalog projection: %+v", httpView)
	}
}

func TestResolveSettingsEmptyCatalogDeniesAllAndIgnoresExtras(t *testing.T) {
	t.Parallel()

	view := store.ProviderView{
		ID:                 llm.NewProviderID(),
		Protocol:           llm.ProtocolResponses,
		Enabled:            true,
		ConfigJSON:         []byte(`{"default_model":"manual-1"}`),
		ModelsJSON:         []byte(`[]`),
		ModelReferenceJSON: []byte(`{"version":1}`),
		ExtraModelIDsJSON:  []byte(`["manual-1"]`),
	}

	for _, model := range []string{"", "manual-1", "other"} {
		if _, _, err := ResolveSettingsFromView(view, model); err == nil {
			t.Fatalf("ResolveSettingsFromView(empty %q): expected rejection", model)
		} else {
			_ = apperrtest.RequireCode(t, err, llm.CodeProviderInvalidInput)
		}
	}
	saved := domain.LlmSettingsSnapshotPayload{ProviderID: view.ID, Protocol: view.Protocol, Model: "manual-1"}
	if err := CheckTargetFromView(saved, view); err == nil {
		t.Fatal("expected CheckTargetFromView on empty catalog to reject manual-1")
	}
	if _, err := ConfigChangesFromView(saved, view, Command{Kind: CommandConfig, Model: "manual-1"}); err == nil {
		t.Fatal("expected ConfigChangesFromView on empty catalog to reject manual-1")
	}
	httpView, err := HTTPModelCatalogFromView(view)
	if err != nil {
		t.Fatalf("HTTPModelCatalogFromView(empty): %v", err)
	}
	if httpView.Models == nil || len(httpView.Models) != 0 || httpView.DefaultModel != "" ||
		httpView.Projection == nil || httpView.Projection.Admission != llm.CatalogAdmissionEmpty {
		t.Fatalf("unexpected empty HTTP catalog projection: %+v", httpView)
	}
}

func TestResolveSettingsFailsClosedOnCorruptLayersAndDisabledProvider(t *testing.T) {
	t.Parallel()

	corrupt := store.ProviderView{
		ID:                 llm.NewProviderID(),
		Protocol:           llm.ProtocolResponses,
		Enabled:            true,
		ModelsJSON:         []byte(`[{"id":"m1"}]`),
		ModelReferenceJSON: []byte(`{"version":99}`),
	}
	if _, _, err := ResolveSettingsFromView(corrupt, "m1"); err == nil {
		t.Fatal("expected unknown reference version to fail closed")
	} else {
		_ = apperrtest.RequireError(t, err, apperr.KindInternal, llm.CodeProviderStoreFailed)
	}

	acpWithLayers := store.ProviderView{
		ID:                llm.NewProviderID(),
		Protocol:          llm.ProtocolACP,
		Enabled:           true,
		ConfigJSON:        []byte(`{"environment_id":"wks_0196f8f4f8e070008000000000000001","command":"claude"}`),
		ModelsJSON:        []byte(`null`),
		ExtraModelIDsJSON: []byte(`["m1"]`),
	}
	if _, _, err := ResolveSettingsFromView(acpWithLayers, "m1"); err == nil {
		t.Fatal("expected ACP provider with HTTP catalog layers to fail closed")
	} else {
		_ = apperrtest.RequireError(t, err, apperr.KindInternal, llm.CodeProviderStoreFailed)
	}

	disabled := store.ProviderView{
		ID:         llm.NewProviderID(),
		Protocol:   llm.ProtocolResponses,
		Enabled:    false,
		ModelsJSON: []byte(`[{"id":"m1"}]`),
	}
	if _, _, err := ResolveSettingsFromView(disabled, "m1"); err == nil {
		t.Fatal("expected disabled provider to fail")
	} else {
		_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, llm.CodeProviderDisabled)
	}
}
