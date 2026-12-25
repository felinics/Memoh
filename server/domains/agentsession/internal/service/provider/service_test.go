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
	rejected, _, _, err := svc.applyUpdate(cur, llm.UpdateProviderInput{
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
	updated, _, models, err := svc.applyUpdate(cur, llm.UpdateProviderInput{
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
	rejected, _, _, err := svc.applyUpdate(cur, llm.UpdateProviderInput{
		TenantID:   cur.TenantID,
		ProviderID: cur.ID,
		Config:     llm.ACPConfig{EnvironmentID: "env-other", Command: "agy"},
	})
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != llm.CodeProviderInvalidInput || !rejected.ID.IsZero() {
		t.Fatalf("immutable ACP environment_id: want %s and no record to save, got %v, id=%v", llm.CodeProviderInvalidInput, err, rejected.ID)
	}

	updated, cfg, _, err := svc.applyUpdate(cur, llm.UpdateProviderInput{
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
