package client

import (
	"context"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/spi"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

type hostResolverFunc func(context.Context, uuid.UUID, llm.ProviderID) (spi.ResolvedTarget, bool, error)

func TestDecodeStoredRecordLayeredAndLegacyProjection(t *testing.T) {
	t.Parallel()

	tenantID := uuid.NewV7()
	providerID := llm.NewProviderID()

	refJSON, err := domain.MarshalCatalogReference(domain.CatalogReference{
		Version: domain.CatalogReferenceVersionLayered,
		Contributions: map[string]domain.ReferenceContribution{
			"m-active": {
				Origin:          domain.ModelOriginRemote,
				InputTokenLimit: new(int64(150000)),
				MaxOutputTokens: new(int64(8192)),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	extraJSON, err := domain.MarshalExtraModelIDs([]string{"m-extra"})
	if err != nil {
		t.Fatal(err)
	}
	overridesJSON, err := domain.MarshalModelOverrides([]llm.ModelOverrideRule{
		{
			Pattern: "m-disabled",
			Literal: true,
			Member:  llm.ModelMemberActionDisable,
		},
		{
			Pattern: "m-*",
			Set: &llm.ModelOverrideSet{
				EffectiveContextWindowPercent: new(int32(80)),
				AutoCompactionTokenLimit:      new(int64(100000)),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	rec := store.ProviderRecord{
		ID:         providerID,
		TenantID:   tenantID,
		OwnerScope: llm.OwnerScopeTenant,
		Protocol:   llm.ProtocolResponses,
		// Residual legacy model_settings must be ignored when refJSON declares version 1.
		ConfigJSON:         []byte(`{"base_url":"https://gw.example/v1","default_model":"m-active","model_settings":{"extra_model_ids":["legacy-ignored"]}}`),
		ModelsJSON:         []byte(`[{"id":"m-active","context_window":200000},{"id":"m-disabled","context_window":200000}]`),
		ModelReferenceJSON: refJSON,
		ExtraModelIDsJSON:  extraJSON,
		ModelOverridesJSON: overridesJSON,
		AuthMode:           llm.AuthModeNone,
		Enabled:            true,
	}

	cfg, proj, err := decodeStoredRecord(rec)
	if err != nil || cfg == nil || proj == nil {
		t.Fatalf("decodeStoredRecord(layered) = (%v, %v, %v)", cfg, proj, err)
	}
	if proj.ManagementState() != llm.CatalogManagementLayered || proj.AdmissionMode() != llm.CatalogAdmissionRestricted {
		t.Fatalf("unexpected projection mode/state: %q/%q", proj.ManagementState(), proj.AdmissionMode())
	}
	eff := proj.EffectiveModels()
	if len(eff) != 2 || eff[0].ID != "m-active" || eff[1].ID != "m-extra" {
		t.Fatalf("EffectiveModels = %+v, want [m-active m-extra]", eff)
	}
	if eff[0].InputTokenLimit == nil || *eff[0].InputTokenLimit != 150000 ||
		eff[0].EffectiveContextWindowPercent == nil || *eff[0].EffectiveContextWindowPercent != 80 ||
		eff[0].AutoCompactionTokenLimit == nil || *eff[0].AutoCompactionTokenLimit != 100000 {
		t.Fatalf("projected limits missing on m-active: %+v", eff[0])
	}

	// Materializing ResolvedTarget populates both Projection and cloned EffectiveModels.
	svc := New(Dependencies{AllowInsecureCustomBaseURL: true})
	target, err := svc.resolveStoredRecord(rec)
	if err != nil {
		t.Fatalf("resolveStoredRecord: %v", err)
	}
	if target.Projection == nil || len(target.Models) != 2 || target.Models[0].ID != "m-active" {
		t.Fatalf("ResolvedTarget missing Projection or EffectiveModels: proj=%v models=%+v", target.Projection != nil, target.Models)
	}
	// Mutating target.Models must not affect the projection.
	*target.Models[0].InputTokenLimit = 1
	if got := target.Projection.EffectiveModels()[0].InputTokenLimit; got == nil || *got != 150000 {
		t.Fatalf("mutating target.Models polluted Projection: %v", got)
	}

	// Legacy record without layer columns continues to decode embedded model_settings.
	legacyRec := store.ProviderRecord{
		ID:         llm.NewProviderID(),
		TenantID:   tenantID,
		OwnerScope: llm.OwnerScopeTenant,
		Protocol:   llm.ProtocolResponses,
		ConfigJSON: []byte(`{"base_url":"https://gw.example/v1","default_model":"legacy-m","model_settings":{"extra_model_ids":["legacy-extra"]}}`),
		ModelsJSON: []byte(`[{"id":"legacy-m","context_window":128000}]`),
		AuthMode:   llm.AuthModeNone,
		Enabled:    true,
	}
	_, legacyProj, err := decodeStoredRecord(legacyRec)
	if err != nil || legacyProj == nil || legacyProj.ManagementState() != llm.CatalogManagementLegacy || len(legacyProj.EffectiveModels()) != 2 {
		t.Fatalf("decodeStoredRecord(legacy) = (%v, %v)", legacyProj, err)
	}

	// Fail-closed error cases.
	disabledRec := rec
	disabledRec.Enabled = false
	_, _, err = decodeStoredRecord(disabledRec)
	requireErrCode(t, err, llm.CodeProviderDisabled)

	badRefRec := rec
	badRefRec.ModelReferenceJSON = []byte(`{"version":99}`)
	_, _, err = decodeStoredRecord(badRefRec)
	requireErrCode(t, err, llm.CodeProviderStoreFailed)

	acpRec := store.ProviderRecord{
		ID:         llm.NewProviderID(),
		TenantID:   tenantID,
		OwnerScope: llm.OwnerScopeTenant,
		Protocol:   llm.ProtocolACP,
		ConfigJSON: []byte(`{"environment_id":"env-1","command":"agy"}`),
		ModelsJSON: []byte(`null`),
		AuthMode:   llm.AuthModeNone,
		Enabled:    true,
	}
	_, _, err = decodeStoredRecord(acpRec)
	requireErrCode(t, err, llm.CodeTransportUnsupported)
}

func TestOpenCatalogWildcardOverridesDisableAndBudgetFields(t *testing.T) {
	t.Parallel()

	tenantID := uuid.NewV7()
	actorID := uuid.NewV7()
	ctx := authctxtest.WithCustomer(t.Context(), actorID, tenantID, public.PermProvidersWrite)
	respProvID := llm.NewProviderID()
	msgProvID := llm.NewProviderID()

	refJSON, err := domain.MarshalCatalogReference(domain.CatalogReference{
		Version: domain.CatalogReferenceVersionLayered,
	})
	if err != nil {
		t.Fatal(err)
	}
	extraJSON, err := domain.MarshalExtraModelIDs([]string{"known-extra"})
	if err != nil {
		t.Fatal(err)
	}
	respOverridesJSON, err := domain.MarshalModelOverrides([]llm.ModelOverrideRule{
		{
			Pattern: "vendor/*",
			Set: &llm.ModelOverrideSet{
				ContextWindow:                 new(int64(200000)),
				InputTokenLimit:               new(int64(150000)),
				MaxOutputTokens:               new(int64(1024)),
				EffectiveContextWindowPercent: new(int32(85)),
				AutoCompactionTokenLimit:      new(int64(120000)),
				SupportsTools:                 new(false),
				SupportsVision:                new(false),
				SupportsReasoning:             new(false),
				ServiceTiers:                  &[]llm.ServiceTier{llm.ServiceTierFlex},
			},
		},
		{
			Pattern: "vendor/disabled",
			Literal: true,
			Member:  llm.ModelMemberActionDisable,
		},
		{
			Pattern: "vendor/tiny",
			Literal: true,
			Set: &llm.ModelOverrideSet{
				MaxOutputTokens: new(int64(8)),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	msgOverridesJSON, err := domain.MarshalModelOverrides([]llm.ModelOverrideRule{
		{
			Pattern: "claude/*",
			Set: &llm.ModelOverrideSet{
				ContextWindow:   new(int64(200000)),
				MaxOutputTokens: new(int64(2048)),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	records := map[llm.ProviderID]store.ProviderRecord{
		respProvID: {
			ID:                 respProvID,
			TenantID:           tenantID,
			OwnerScope:         llm.OwnerScopeTenant,
			Protocol:           llm.ProtocolResponses,
			ConfigJSON:         []byte(`{"base_url":"https://open.example/v1","default_model":"vendor/default"}`),
			ModelsJSON:         []byte(`null`), // open catalog
			ModelReferenceJSON: refJSON,
			ExtraModelIDsJSON:  extraJSON,
			ModelOverridesJSON: respOverridesJSON,
			AuthMode:           llm.AuthModeNone,
			Enabled:            true,
		},
		msgProvID: {
			ID:                 msgProvID,
			TenantID:           tenantID,
			OwnerScope:         llm.OwnerScopeTenant,
			Protocol:           llm.ProtocolMessages,
			ConfigJSON:         []byte(`{"base_url":"https://anthropic.example","default_model":"claude/ad-hoc"}`),
			ModelsJSON:         []byte(`null`), // open catalog
			ModelReferenceJSON: refJSON,
			ExtraModelIDsJSON:  []byte(`[]`),
			ModelOverridesJSON: msgOverridesJSON,
			AuthMode:           llm.AuthModeNone,
			Enabled:            true,
		},
	}

	wire := &fakeStreamWire{}
	svc := newActiveCacheService(wire, nil, func(_ context.Context, _ uuid.UUID, pid llm.ProviderID) (store.ProviderRecord, error) {
		rec, ok := records[pid]
		if !ok {
			return store.ProviderRecord{}, providerNotFoundError()
		}
		return rec, nil
	})

	// 1. Open catalog default model resolves even when extra_model_ids makes EffectiveModels non-nil,
	// and Profile exposes all projected limit and capability fields with deep-clone isolation.
	boundDefault, err := svc.BindModel(ctx, tenantID, respProvID, "")
	if err != nil {
		t.Fatalf("BindModel(open default): %v", err)
	}
	prof := boundDefault.Profile()
	if prof.Model.ID != "vendor/default" ||
		prof.Model.ContextWindow == nil || *prof.Model.ContextWindow != 200000 ||
		prof.Model.InputTokenLimit == nil || *prof.Model.InputTokenLimit != 150000 ||
		prof.Model.MaxOutputTokens == nil || *prof.Model.MaxOutputTokens != 1024 ||
		prof.Model.EffectiveContextWindowPercent == nil || *prof.Model.EffectiveContextWindowPercent != 85 ||
		prof.Model.AutoCompactionTokenLimit == nil || *prof.Model.AutoCompactionTokenLimit != 120000 ||
		prof.Model.SupportsTools == nil || *prof.Model.SupportsTools ||
		prof.Model.SupportsVision == nil || *prof.Model.SupportsVision ||
		prof.Model.SupportsReasoning == nil || *prof.Model.SupportsReasoning {
		t.Fatalf("unexpected open default profile: %+v", prof.Model)
	}
	*prof.Model.InputTokenLimit = 1
	*prof.Model.EffectiveContextWindowPercent = 1
	*prof.Model.AutoCompactionTokenLimit = 1
	freshProf := boundDefault.Profile()
	if *freshProf.Model.InputTokenLimit != 150000 || *freshProf.Model.EffectiveContextWindowPercent != 85 || *freshProf.Model.AutoCompactionTokenLimit != 120000 {
		t.Fatalf("mutating Profile polluted bound model limits: %+v", freshProf.Model)
	}

	// 2. Ad-hoc model on open catalog enforces wildcard capability rules and output limit.
	badReqs := []llm.StreamRequest{
		{TenantID: tenantID, ProviderID: respProvID, Model: "vendor/ad-hoc", Tools: []llm.ToolDefinition{{Name: "calc"}}},
		{TenantID: tenantID, ProviderID: respProvID, Model: "vendor/ad-hoc", ReasoningEffort: llm.ReasoningEffortHigh},
		{TenantID: tenantID, ProviderID: respProvID, Model: "vendor/ad-hoc", ServiceTier: llm.ServiceTierPriority},
		{TenantID: tenantID, ProviderID: respProvID, Model: "vendor/ad-hoc", MaxOutputTokens: 2048},
		{
			TenantID:   tenantID,
			ProviderID: respProvID,
			Model:      "vendor/ad-hoc",
			Input: []llm.InputItem{llm.MessageItem{
				Role:  llm.RoleUser,
				Parts: []llm.ContentPart{{Type: llm.ContentPartTypeImageURL, URL: "https://example.com/a.png"}},
			}},
		},
	}
	for i, bad := range badReqs {
		_, err = svc.Stream(ctx, bad, nil)
		requireErrCode(t, err, llm.CodeProviderInvalidInput)
		if wire.callCount() != 0 {
			t.Fatalf("badReq[%d] reached wire", i)
		}
	}

	// Allowed request matching wildcard overrides succeeds and passes bound target with Projection.
	res, err := svc.Stream(ctx, llm.StreamRequest{
		TenantID:        tenantID,
		ProviderID:      respProvID,
		Model:           "vendor/ad-hoc",
		ServiceTier:     llm.ServiceTierFlex,
		MaxOutputTokens: 512,
		Input:           []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "hi"}},
	}, nil)
	if err != nil || res.Model != "vendor/ad-hoc" || wire.lastTgt.Projection == nil || wire.lastTgt.BoundModelID() != "vendor/ad-hoc" {
		t.Fatalf("allowed ad-hoc Stream = (%+v, %v), bound=%q proj=%v", res, err, wire.lastTgt.BoundModelID(), wire.lastTgt.Projection != nil)
	}

	// 3. Exact disable rule rejects BindModel, Stream, and Probe on open catalog before wire execution.
	callsBefore := wire.callCount()
	_, err = svc.BindModel(ctx, tenantID, respProvID, "vendor/disabled")
	requireErrCode(t, err, llm.CodeProviderInvalidInput)
	_, err = svc.Stream(ctx, llm.StreamRequest{TenantID: tenantID, ProviderID: respProvID, Model: "vendor/disabled"}, nil)
	requireErrCode(t, err, llm.CodeProviderInvalidInput)
	_, err = svc.Probe(ctx, llm.ProbeProviderInput{TenantID: tenantID, ProviderID: respProvID, Model: "vendor/disabled"})
	requireErrCode(t, err, llm.CodeProviderInvalidInput)
	if wire.callCount() != callsBefore {
		t.Fatalf("disabled model reached wire: %d -> %d", callsBefore, wire.callCount())
	}

	// 4. Probe consumes Projection.Resolve output cap on open catalog wildcard/literal override.
	probeRes, err := svc.Probe(ctx, llm.ProbeProviderInput{TenantID: tenantID, ProviderID: respProvID, Model: "vendor/tiny"})
	if err != nil || !probeRes.OK || probeRes.Model != "vendor/tiny" || wire.lastReq.MaxOutputTokens != 8 {
		t.Fatalf("Probe(vendor/tiny) = (%+v, maxOut=%d, err=%v)", probeRes, wire.lastReq.MaxOutputTokens, err)
	}

	// 5. Messages open catalog wildcard MaxOutputTokens clamps default 4096 budget and rejects thinking >= cap.
	if _, err = svc.Stream(ctx, llm.StreamRequest{
		TenantID:   tenantID,
		ProviderID: msgProvID,
		Input:      []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "hi"}},
	}, nil); err != nil {
		t.Fatalf("Messages open catalog clamped Stream failed: %v", err)
	}
	if wire.lastReq.MaxOutputTokens != 2048 {
		t.Fatalf("Messages clamped MaxOutputTokens = %d, want 2048", wire.lastReq.MaxOutputTokens)
	}
	_, err = svc.Stream(ctx, llm.StreamRequest{
		TenantID:             tenantID,
		ProviderID:           msgProvID,
		ThinkingBudgetTokens: 2048,
	}, nil)
	requireErrCode(t, err, llm.CodeProviderInvalidInput)
}

func TestRestrictedDisabledAndEmptyCatalogAdmission(t *testing.T) {
	t.Parallel()

	tenantID := uuid.NewV7()
	actorID := uuid.NewV7()
	ctx := authctxtest.WithCustomer(t.Context(), actorID, tenantID, public.PermProvidersWrite)
	disabledDefaultID := llm.NewProviderID()
	noDefaultID := llm.NewProviderID()
	emptyCatalogID := llm.NewProviderID()

	refJSON, err := domain.MarshalCatalogReference(domain.CatalogReference{
		Version: domain.CatalogReferenceVersionLayered,
	})
	if err != nil {
		t.Fatal(err)
	}
	disableFirstJSON, err := domain.MarshalModelOverrides([]llm.ModelOverrideRule{
		{Pattern: "m-disabled", Literal: true, Member: llm.ModelMemberActionDisable},
	})
	if err != nil {
		t.Fatal(err)
	}
	extraJSON, err := domain.MarshalExtraModelIDs([]string{"manual-1"})
	if err != nil {
		t.Fatal(err)
	}

	records := map[llm.ProviderID]store.ProviderRecord{
		disabledDefaultID: {
			ID:                 disabledDefaultID,
			TenantID:           tenantID,
			OwnerScope:         llm.OwnerScopeTenant,
			Protocol:           llm.ProtocolResponses,
			ConfigJSON:         []byte(`{"base_url":"https://restricted.example/v1","default_model":"m-disabled"}`),
			ModelsJSON:         []byte(`[{"id":"m-disabled"},{"id":"m-active"}]`),
			ModelReferenceJSON: refJSON,
			ExtraModelIDsJSON:  []byte(`[]`),
			ModelOverridesJSON: disableFirstJSON,
			AuthMode:           llm.AuthModeNone,
			Enabled:            true,
		},
		noDefaultID: {
			ID:                 noDefaultID,
			TenantID:           tenantID,
			OwnerScope:         llm.OwnerScopeTenant,
			Protocol:           llm.ProtocolResponses,
			ConfigJSON:         []byte(`{"base_url":"https://nodefault.example/v1"}`),
			ModelsJSON:         []byte(`[{"id":"m-disabled"},{"id":"m-active"}]`),
			ModelReferenceJSON: refJSON,
			ExtraModelIDsJSON:  []byte(`[]`),
			ModelOverridesJSON: disableFirstJSON,
			AuthMode:           llm.AuthModeNone,
			Enabled:            true,
		},
		emptyCatalogID: {
			ID:                 emptyCatalogID,
			TenantID:           tenantID,
			OwnerScope:         llm.OwnerScopeTenant,
			Protocol:           llm.ProtocolResponses,
			ConfigJSON:         []byte(`{"base_url":"https://empty.example/v1","default_model":"manual-1"}`),
			ModelsJSON:         []byte(`[]`),
			ModelReferenceJSON: refJSON,
			ExtraModelIDsJSON:  extraJSON,
			ModelOverridesJSON: []byte(`[]`),
			AuthMode:           llm.AuthModeNone,
			Enabled:            true,
		},
	}

	wire := &fakeStreamWire{}
	svc := newActiveCacheService(wire, nil, func(_ context.Context, _ uuid.UUID, pid llm.ProviderID) (store.ProviderRecord, error) {
		rec, ok := records[pid]
		if !ok {
			return store.ProviderRecord{}, providerNotFoundError()
		}
		return rec, nil
	})

	// 1. Restricted catalog with disabled configured default rejects default resolution,
	// while explicit active model succeeds on BindModel and Probe.
	_, err = svc.BindModel(ctx, tenantID, disabledDefaultID, "")
	requireErrCode(t, err, llm.CodeProviderInvalidInput)
	_, err = svc.Probe(ctx, llm.ProbeProviderInput{TenantID: tenantID, ProviderID: disabledDefaultID})
	requireErrCode(t, err, llm.CodeProviderInvalidInput)
	if wire.callCount() != 0 {
		t.Fatalf("disabled default reached wire: %d", wire.callCount())
	}
	if bound, bindErr := svc.BindModel(ctx, tenantID, disabledDefaultID, "m-active"); bindErr != nil || bound.Profile().Model.ID != "m-active" {
		t.Fatalf("BindModel(m-active) = (%v, %v)", bound, bindErr)
	}
	if probeRes, probeErr := svc.Probe(ctx, llm.ProbeProviderInput{TenantID: tenantID, ProviderID: disabledDefaultID, Model: "m-active"}); probeErr != nil || !probeRes.OK || probeRes.Model != "m-active" {
		t.Fatalf("Probe(m-active) = (%+v, %v)", probeRes, probeErr)
	}

	// 2. Restricted catalog without configured default skips disabled first model during Probe fallback.
	probeFallback, err := svc.Probe(ctx, llm.ProbeProviderInput{TenantID: tenantID, ProviderID: noDefaultID})
	if err != nil || !probeFallback.OK || probeFallback.Model != "m-active" {
		t.Fatalf("Probe fallback skipping disabled first model = (%+v, %v)", probeFallback, err)
	}

	// 3. Authoritative empty catalog [] rejects all models including extra_model_ids,
	// while CatalogFetcher can still resolve the connection to rediscover models.
	callsBefore := wire.callCount()
	for _, reqModel := range []string{"", "manual-1", "other"} {
		_, err = svc.BindModel(ctx, tenantID, emptyCatalogID, reqModel)
		requireErrCode(t, err, llm.CodeProviderInvalidInput)
		_, err = svc.Probe(ctx, llm.ProbeProviderInput{TenantID: tenantID, ProviderID: emptyCatalogID, Model: reqModel})
		requireErrCode(t, err, llm.CodeProviderInvalidInput)
	}
	if wire.callCount() != callsBefore {
		t.Fatalf("empty catalog reached wire: %d -> %d", callsBefore, wire.callCount())
	}
	fetcher := CatalogFetcher(svc, func(_ context.Context, target domain.ResolvedTarget) ([]llm.ModelSpec, error) {
		if target.Projection == nil || target.Projection.AdmissionMode() != llm.CatalogAdmissionEmpty || len(target.Models) != 0 {
			t.Fatalf("unexpected empty catalog target in CatalogFetcher: proj=%v models=%+v", target.Projection != nil, target.Models)
		}
		return []llm.ModelSpec{{ID: "discovered-1"}}, nil
	})
	discovered, err := fetcher(t.Context(), records[emptyCatalogID])
	if err != nil || len(discovered) != 1 || discovered[0].ID != "discovered-1" {
		t.Fatalf("CatalogFetcher on empty catalog = (%+v, %v)", discovered, err)
	}
}

func TestValidateBoundModelLimitsRejectsInvalidNewBudgetFields(t *testing.T) {
	t.Parallel()

	badSpecs := []llm.ModelSpec{
		{ID: "m", ContextWindow: new(int64(0))},
		{ID: "m", InputTokenLimit: new(int64(0))},
		{ID: "m", MaxOutputTokens: new(int64(0))},
		{ID: "m", ContextWindow: new(int64(100000)), InputTokenLimit: new(int64(120000))},
		{ID: "m", ContextWindow: new(int64(100000)), MaxOutputTokens: new(int64(120000))},
		{ID: "m", EffectiveContextWindowPercent: new(int32(0))},
		{ID: "m", EffectiveContextWindowPercent: new(int32(101))},
		{ID: "m", AutoCompactionTokenLimit: new(int64(0))},
	}
	for i, spec := range badSpecs {
		if err := validateBoundModelLimits(spec); err == nil {
			t.Fatalf("badSpecs[%d] (%+v) unexpectedly passed validateBoundModelLimits", i, spec)
		}
	}

	// Host target with valid new budget fields propagates them into ModelProfile.
	tenantID := uuid.NewV7()
	providerID := llm.NewProviderID()
	ctx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), tenantID, public.PermProvidersWrite)
	svc := New(Dependencies{
		Wire:                       &fakeStreamWire{},
		AllowInsecureCustomBaseURL: true,
		TargetResolver: hostResolverFunc(func(_ context.Context, tid uuid.UUID, pid llm.ProviderID) (spi.ResolvedTarget, bool, error) {
			return spi.ResolvedTarget{
				TenantID:   tid,
				ProviderID: pid,
				Credential: spi.NoCredential(),
				Config:     llm.ResponsesConfig{BaseURL: "https://host.example/v1", DefaultModel: "host-m"},
				Models: []llm.ModelSpec{{
					ID:                            "host-m",
					ContextWindow:                 new(int64(256000)),
					InputTokenLimit:               new(int64(200000)),
					MaxOutputTokens:               new(int64(16384)),
					EffectiveContextWindowPercent: new(int32(90)),
					AutoCompactionTokenLimit:      new(int64(180000)),
				}},
			}, true, nil
		}),
	})
	bound, err := svc.BindModel(ctx, tenantID, providerID, "")
	if err != nil {
		t.Fatalf("host BindModel: %v", err)
	}
	got := bound.Profile().Model
	if got.InputTokenLimit == nil || *got.InputTokenLimit != 200000 ||
		got.EffectiveContextWindowPercent == nil || *got.EffectiveContextWindowPercent != 90 ||
		got.AutoCompactionTokenLimit == nil || *got.AutoCompactionTokenLimit != 180000 {
		t.Fatalf("host ModelProfile missing budget fields: %+v", got)
	}
}

func (f hostResolverFunc) ResolveTarget(ctx context.Context, tenantID uuid.UUID, providerID llm.ProviderID) (spi.ResolvedTarget, bool, error) {
	return f(ctx, tenantID, providerID)
}
