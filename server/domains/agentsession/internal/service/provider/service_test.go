package provider

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

func TestDirectProviderAuthorization(t *testing.T) {
	t.Parallel()
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	id := llm.NewProviderID()
	svc := New(Options{}, Dependencies{})
	var api llm.Service = svc
	const read, write = public.PermProvidersRead, public.PermProvidersWrite

	// Only authorized calls may reach input validation or the unconfigured store.
	for _, op := range []struct {
		name    string
		grant   authctx.Permission
		allowed string
		call    func(context.Context) error
	}{
		{"get", read, llm.CodeProviderStoreFailed, func(ctx context.Context) error {
			_, err := api.GetProvider(ctx, tenant, id)
			return err
		}},
		{"list", read, llm.CodeProviderInvalidInput, func(ctx context.Context) error {
			_, err := api.ListProviders(ctx, llm.ListProvidersParams{TenantID: tenant, Protocol: "invalid"})
			return err
		}},
		{"models", read, llm.CodeProviderStoreFailed, func(ctx context.Context) error {
			_, err := api.ListModels(ctx, tenant, id)
			return err
		}},
		{"create", write, llm.CodeProviderInvalidInput, func(ctx context.Context) error {
			_, err := api.CreateProvider(ctx, llm.CreateProviderInput{TenantID: tenant})
			return err
		}},
		{"update", write, llm.CodeProviderStoreFailed, func(ctx context.Context) error {
			_, _, err := api.UpdateProvider(ctx, llm.UpdateProviderInput{TenantID: tenant, ProviderID: id})
			return err
		}},
		{"update with discovery", write, llm.CodeProviderStoreFailed, func(ctx context.Context) error {
			_, _, err := svc.UpdateProvider(ctx, llm.UpdateProviderInput{
				TenantID: tenant, ProviderID: id, Config: llm.ResponsesConfig{BaseURL: "https://new.example/v1"},
			})
			return err
		}},
		{"delete", write, llm.CodeProviderStoreFailed, func(ctx context.Context) error {
			return api.DeleteProvider(ctx, tenant, id)
		}},
		{"probe", write, llm.CodeProviderStoreFailed, func(ctx context.Context) error {
			_, err := api.ProbeProvider(ctx, llm.ProbeProviderInput{TenantID: tenant, ProviderID: id})
			return err
		}},
		{"refresh", write, llm.CodeProviderStoreFailed, func(ctx context.Context) error {
			_, err := api.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{TenantID: tenant, ProviderID: id})
			return err
		}},
		{"fill windows", write, llm.CodeProviderStoreFailed, func(ctx context.Context) error {
			_, err := api.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{TenantID: tenant, ProviderID: id, ModelsDevSource: "openai"})
			return err
		}},
		{"transfer scope", write, llm.CodeProviderStoreFailed, func(ctx context.Context) error {
			_, err := api.TransferProviderScope(ctx, llm.TransferProviderScopeInput{TenantID: tenant, ProviderID: id, TargetScope: llm.OwnerScopeUser})
			return err
		}},
		{"acp usage", read, llm.CodeProviderStoreFailed, func(ctx context.Context) error {
			_, err := api.GetACPClientUsage(ctx, llm.GetACPClientUsageInput{TenantID: tenant, ProviderID: id})
			return err
		}},
	} {
		t.Run(op.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			other := read
			if op.grant == read {
				other = write
			}
			_ = apperrtest.RequireCode(t, op.call(ctx), authctx.CodeUnauthenticated)
			_ = apperrtest.RequireCode(t, op.call(authctxtest.WithCustomer(ctx, actor, tenant, other)), authctx.CodeForbidden)
			_ = apperrtest.RequireCode(t, op.call(authctxtest.WithCustomer(ctx, actor, uuid.NewV7(), op.grant)), authctx.CodeForbidden)
			_ = apperrtest.RequireCode(t, op.call(authctxtest.WithCustomer(ctx, actor, tenant, op.grant)), op.allowed)
			_ = apperrtest.RequireCode(t, op.call(authctxtest.WithMachine(ctx, actor, tenant, authctx.CredentialTenantAPIKey, op.grant)), op.allowed)
		})
	}
}

func TestPartialUpdateValidatesInheritedModelsWithoutRewritingValidJSON(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	svc := New(Options{}, Dependencies{Now: func() time.Time { return now }})
	cur := store.ProviderRecord{
		ID:               llm.NewProviderID(),
		TenantID:         uuid.NewV7(),
		DisplayName:      "Corrupted",
		Protocol:         llm.ProtocolResponses,
		ConfigJSON:       []byte(`{}`),
		ModelsJSON:       []byte(`[{"id":"gpt-5"},{"id":"gpt-5"}]`),
		AuthMode:         llm.AuthModeAPIKey,
		SecretCiphertext: []byte("opaque"),
		SecretHint:       "...1234",
		Enabled:          true,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	rejected, _, _, err := svc.applyUpdate(cur, nil, llm.UpdateProviderInput{
		TenantID:    cur.TenantID,
		ProviderID:  cur.ID,
		DisplayName: new("Renamed"),
	})
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != llm.CodeProviderInvalidInput || !rejected.ID.IsZero() {
		t.Fatalf("corrupted inherited models_json: want %s and no record to save, got %v, id=%v", llm.CodeProviderInvalidInput, err, rejected.ID)
	}

	rawModels := []byte(`[ { "id": "gpt-5" } ]`)
	cur.DisplayName = "Valid"
	cur.ConfigJSON = []byte(`{"default_model":"gpt-5"}`)
	cur.ModelsJSON = bytes.Clone(rawModels)
	updated, _, models, err := svc.applyUpdate(cur, nil, llm.UpdateProviderInput{
		TenantID:    cur.TenantID,
		ProviderID:  cur.ID,
		DisplayName: new("Renamed Valid"),
	})
	if err != nil {
		t.Fatalf("valid partial update failed: %v", err)
	}
	if updated.DisplayName != "Renamed Valid" || len(models) != 1 || models[0].ID != "gpt-5" {
		t.Fatalf("unexpected updated display name %q or models %+v", updated.DisplayName, models)
	}
	if !bytes.Equal(updated.ModelsJSON, rawModels) {
		t.Fatalf("omitted Models must not rewrite models_json bytes: got %q want %q", updated.ModelsJSON, rawModels)
	}
}

func TestUpdateProviderImmutableACPEnvironmentAndCacheReset(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	svc := New(Options{}, Dependencies{Now: func() time.Time { return now }})
	cur := store.ProviderRecord{
		ID:          llm.NewProviderID(),
		TenantID:    uuid.NewV7(),
		DisplayName: "Local ACP",
		Protocol:    llm.ProtocolACP,
		ConfigJSON:  []byte(`{"environment_id":"env-mac","command":"agy"}`),
		ModelsJSON:  []byte(`[]`),
		AuthMode:    llm.AuthModeNone,
		Enabled:     true,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	rejected, _, _, err := svc.applyUpdate(cur, nil, llm.UpdateProviderInput{
		TenantID:   cur.TenantID,
		ProviderID: cur.ID,
		Config:     llm.ACPConfig{EnvironmentID: "env-other", Command: "agy"},
	})
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != llm.CodeProviderInvalidInput || !rejected.ID.IsZero() {
		t.Fatalf("immutable ACP environment_id: want %s and no record to save, got %v, id=%v", llm.CodeProviderInvalidInput, err, rejected.ID)
	}

	updated, cfg, _, err := svc.applyUpdate(cur, nil, llm.UpdateProviderInput{
		TenantID:   cur.TenantID,
		ProviderID: cur.ID,
		Config: llm.ACPConfig{
			EnvironmentID: "env-mac",
			Command:       "agy-v2",
			CachedConfigOptions: []llm.ACPConfigOption{
				{
					ID:           "model",
					Name:         "Model",
					Category:     "model",
					CurrentValue: "gemini-4-neon",
					Choices:      []llm.ACPConfigChoice{{Value: "gemini-4-neon", Name: "Neon"}},
				},
			},
		},
	})
	if err != nil || updated.ID != cur.ID {
		t.Fatalf("valid ACP update = (id=%v, err=%v)", updated.ID, err)
	}
	acpCfg, ok := cfg.(llm.ACPConfig)
	if !ok || acpCfg.Command != "agy-v2" || len(acpCfg.CachedConfigOptions) != 0 {
		t.Fatalf("unexpected updated ACP config: %#v", cfg)
	}
}

func TestOwnershipValidationAndTenantAPIKeyBoundary(t *testing.T) {
	t.Parallel()
	tenant := uuid.NewV7()
	userA := uuid.NewV7()
	userB := uuid.NewV7()
	ctxA := authctxtest.WithCustomer(t.Context(), userA, tenant, public.PermProvidersRead, public.PermProvidersWrite)
	ctxB := authctxtest.WithCustomer(t.Context(), userB, tenant, public.PermProvidersRead, public.PermProvidersWrite)
	ctxReadOnly := authctxtest.WithCustomer(t.Context(), userA, tenant, public.PermProvidersRead)
	ctxAPIKey := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialTenantAPIKey,
		ActorID:        uuid.NewV7(),
		TenantID:       tenant,
		Permissions:    []authctx.Permission{public.PermProvidersRead, public.PermProvidersWrite},
	})

	scope, ownerID, err := resolveCreateOwnership(ctxA, llm.OwnerScopeUser, uuid.Nil())
	if err != nil || scope != llm.OwnerScopeUser || ownerID == nil || *ownerID != userA {
		t.Fatalf("resolveCreateOwnership(user) = (%q, %v, %v)", scope, ownerID, err)
	}
	if _, _, keyErr := resolveCreateOwnership(ctxAPIKey, llm.OwnerScopeUser, uuid.Nil()); keyErr == nil {
		t.Fatal("expected tenant API key creating user-scoped provider to be rejected")
	}
	if !canModifyProvider(ctxA, llm.OwnerScopeUser, &userA) {
		t.Fatal("expected owner userA to modify their own user-scoped provider")
	}
	if canModifyProvider(ctxB, llm.OwnerScopeUser, &userA) {
		t.Fatal("expected userB not to modify userA's user-scoped provider")
	}
	if canModifyProvider(ctxReadOnly, llm.OwnerScopeUser, &userA) {
		t.Fatal("expected read-only userA not to modify provider without write permission")
	}
	if canModifyProvider(ctxAPIKey, llm.OwnerScopeUser, &userA) {
		t.Fatal("expected tenant API key not to modify userA's user-scoped provider")
	}
	if !canModifyProvider(ctxAPIKey, llm.OwnerScopeTenant, nil) {
		t.Fatal("expected tenant API key with write permission to modify tenant-scoped provider")
	}
	// ListACPEnvironments enforces read permission and returns empty slice when directory is unset.
	svc := New(Options{}, Dependencies{})
	if _, envErr := svc.ListACPEnvironments(authctxtest.WithCustomer(t.Context(), userA, tenant), tenant); envErr == nil {
		t.Fatal("expected ListACPEnvironments without read permission to fail")
	}
	envs, envErr := svc.ListACPEnvironments(ctxReadOnly, tenant)
	if envErr != nil || len(envs) != 0 {
		t.Fatalf("ListACPEnvironments with read permission = (%+v, %v), want empty slice", envs, envErr)
	}
}

func TestACPUpdatePreservesAndClearsProbeMetadata(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Microsecond)
	svc := New(Options{}, Dependencies{Now: func() time.Time { return now.Add(time.Second) }})
	cur := store.ProviderRecord{
		ID:          llm.NewProviderID(),
		TenantID:    uuid.NewV7(),
		OwnerScope:  llm.OwnerScopeTenant,
		DisplayName: "Local ACP",
		Protocol:    llm.ProtocolACP,
		ConfigJSON: []byte(`{
			"environment_id":"wks_1",
			"command":"claude",
			"args":["--acp"],
			"cached_config_options":[{"id":"model","name":"Model","type":"select","current_value":"sonnet","choices":[{"value":"sonnet","name":"Sonnet"}]}],
			"probed_capabilities":{"protocol_version":1,"supports_resume_session":true,"supports_compact":true},
			"last_probe":{"status":"healthy","latency_ms":42,"working_directory":"."}
		}`),
		ModelsJSON: []byte(`null`),
		AuthMode:   llm.AuthModeNone,
		Enabled:    true,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	// Same launch key keeps probed capabilities and last probe metadata.
	_, cfgSame, _, err := svc.applyUpdate(cur, nil, llm.UpdateProviderInput{
		TenantID: cur.TenantID, ProviderID: cur.ID,
		Config: llm.ACPConfig{
			EnvironmentID:          "wks_1",
			Command:                "claude",
			Args:                   []string{"--acp"},
			DefaultConfigOverrides: map[string]string{"model": "sonnet"},
		},
	})
	if err != nil {
		t.Fatalf("same-launch-key update: %v", err)
	}
	sameACP, ok := cfgSame.(llm.ACPConfig)
	if !ok || sameACP.ProbedCapabilities == nil || !sameACP.ProbedCapabilities.SupportsResumeSession || sameACP.LastProbe == nil || sameACP.LastProbe.Status != llm.ACPProbeHealthHealthy {
		t.Fatalf("expected probed metadata preserved on same launch key: %+v", sameACP)
	}
	// Changing args clears cached options, capabilities, and probe status.
	_, cfgChanged, _, err := svc.applyUpdate(cur, nil, llm.UpdateProviderInput{
		TenantID: cur.TenantID, ProviderID: cur.ID,
		Config: llm.ACPConfig{
			EnvironmentID: "wks_1",
			Command:       "claude",
			Args:          []string{"--acp", "--verbose"},
		},
	})
	if err != nil {
		t.Fatalf("changed-args update: %v", err)
	}
	changedACP, ok := cfgChanged.(llm.ACPConfig)
	if !ok || len(changedACP.CachedConfigOptions) != 0 || changedACP.ProbedCapabilities != nil || changedACP.LastProbe != nil {
		t.Fatalf("expected probed metadata cleared when launch args change: %+v", changedACP)
	}
}

func TestACPEnvironmentRechecksPrivateAccess(t *testing.T) {
	t.Parallel()
	id := workspace.NewWorkspaceID()
	visible := true
	svc := Service{checkWorkspaceBinding: func(_ context.Context, got workspace.WorkspaceID) error {
		if !visible || got != id {
			return workspace.ErrNotFound()
		}
		return nil
	}}
	cfg := llm.ACPConfig{EnvironmentID: id.String()}
	if err := svc.checkEnvironment(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	visible = false
	if err := svc.checkEnvironment(t.Context(), cfg); err == nil {
		t.Fatal("reused old access to a private workspace")
	}
}
