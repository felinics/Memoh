package provider

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type fakeTenantTx struct{}

type fakeProviderKey struct {
	tenantID   uuid.UUID
	providerID llm.ProviderID
}

type memProviderStore struct {
	mu               sync.Mutex
	rows             map[fakeProviderKey]store.ProviderRecord
	getCalls         int
	resolutionCalls  int
	forUpdateCalls   int
	createCalls      int
	updateCalls      int
	beforeUpdateHook func(rec *store.ProviderRecord)
}

func (fakeTenantTx) WithinTenantTx(ctx context.Context, _ uuid.UUID, _ *db.TxOptions, fn func(context.Context, db.Tx) error) error {
	return fn(ctx, db.Tx{})
}

func (fakeTenantTx) WithinTenantRead(ctx context.Context, _ uuid.UUID, fn func(context.Context, db.Reader) error) error {
	return fn(ctx, nil)
}

func newMemProviderStore() *memProviderStore {
	return &memProviderStore{rows: make(map[fakeProviderKey]store.ProviderRecord)}
}

func (m *memProviderStore) CreateProvider(_ context.Context, _ db.Tx, rec store.ProviderRecord) (store.ProviderView, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createCalls++
	stored := cloneRecord(rec)
	m.rows[fakeProviderKey{tenantID: rec.TenantID, providerID: rec.ID}] = stored
	return providerRecordToView(stored), nil
}

func (m *memProviderStore) GetProvider(_ context.Context, _ db.Reader, tenantID uuid.UUID, providerID llm.ProviderID) (store.ProviderView, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.getCalls++
	rec, ok := m.rows[fakeProviderKey{tenantID: tenantID, providerID: providerID}]
	if !ok {
		return store.ProviderView{}, apperr.New(apperr.KindNotFound, llm.CodeProviderNotFound, "LLM provider not found")
	}
	return providerRecordToView(cloneRecord(rec)), nil
}

func (m *memProviderStore) GetProviderForResolution(_ context.Context, _ db.Reader, tenantID uuid.UUID, providerID llm.ProviderID) (store.ProviderRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resolutionCalls++
	rec, ok := m.rows[fakeProviderKey{tenantID: tenantID, providerID: providerID}]
	if !ok {
		return store.ProviderRecord{}, apperr.New(apperr.KindNotFound, llm.CodeProviderNotFound, "LLM provider not found")
	}
	return cloneRecord(rec), nil
}

func (m *memProviderStore) GetProviderForUpdate(_ context.Context, _ db.Tx, tenantID uuid.UUID, providerID llm.ProviderID) (store.ProviderRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.forUpdateCalls++
	key := fakeProviderKey{tenantID: tenantID, providerID: providerID}
	rec, ok := m.rows[key]
	if !ok {
		return store.ProviderRecord{}, apperr.New(apperr.KindNotFound, llm.CodeProviderNotFound, "LLM provider not found")
	}
	if m.beforeUpdateHook != nil {
		hook := m.beforeUpdateHook
		m.beforeUpdateHook = nil
		hook(&rec)
		m.rows[key] = cloneRecord(rec)
	}
	return cloneRecord(rec), nil
}

func (m *memProviderStore) UpdateProvider(_ context.Context, _ db.Tx, rec store.ProviderRecord) (store.ProviderView, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.updateCalls++
	stored := cloneRecord(rec)
	m.rows[fakeProviderKey{tenantID: rec.TenantID, providerID: rec.ID}] = stored
	return providerRecordToView(stored), nil
}

func (m *memProviderStore) TransferProviderScope(context.Context, db.Tx, uuid.UUID, llm.ProviderID, llm.OwnerScope, *uuid.UUID, time.Time) (store.ProviderView, error) {
	return store.ProviderView{}, errors.New("not implemented")
}

func (m *memProviderStore) DeleteProvider(context.Context, db.Tx, uuid.UUID, llm.ProviderID) (bool, error) {
	return false, errors.New("not implemented")
}

func (m *memProviderStore) HasActiveSessionUsingProvider(context.Context, db.Reader, uuid.UUID, llm.ProviderID, *uuid.UUID) (bool, error) {
	return false, nil
}

func (m *memProviderStore) SumProviderUsage(context.Context, db.Reader, uuid.UUID, llm.ProviderID, *uuid.UUID) (store.ProviderUsageSummary, error) {
	return store.ProviderUsageSummary{}, nil
}

func (m *memProviderStore) ListProviders(context.Context, db.Reader, store.ProviderListQuery) ([]store.ProviderView, error) {
	return nil, nil
}

func (m *memProviderStore) put(rec store.ProviderRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows[fakeProviderKey{tenantID: rec.TenantID, providerID: rec.ID}] = cloneRecord(rec)
}

func (m *memProviderStore) get(tenantID uuid.UUID, providerID llm.ProviderID) (store.ProviderRecord, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.rows[fakeProviderKey{tenantID: tenantID, providerID: providerID}]
	return cloneRecord(rec), ok
}

func requireHTTPModelCatalog(t *testing.T, raw llm.ModelCatalog) llm.HTTPModelCatalog {
	t.Helper()
	cat, ok := raw.(llm.HTTPModelCatalog)
	if !ok {
		t.Fatalf("expected HTTPModelCatalog, got %T", raw)
	}
	return cat
}

func cloneRecord(rec store.ProviderRecord) store.ProviderRecord {
	rec.ConfigJSON = bytes.Clone(rec.ConfigJSON)
	rec.ModelsJSON = bytes.Clone(rec.ModelsJSON)
	rec.ModelReferenceJSON = bytes.Clone(rec.ModelReferenceJSON)
	rec.ExtraModelIDsJSON = bytes.Clone(rec.ExtraModelIDsJSON)
	rec.ModelOverridesJSON = bytes.Clone(rec.ModelOverridesJSON)
	rec.SecretCiphertext = bytes.Clone(rec.SecretCiphertext)
	if rec.OwnerUserID != nil {
		id := *rec.OwnerUserID
		rec.OwnerUserID = &id
	}
	return rec
}

func newTestKeyring(t *testing.T) *crypto.Keyring {
	t.Helper()
	key := bytes.Repeat([]byte{0x42}, 32)
	kr, err := crypto.NewKeyring("k1", key, nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	return kr
}

func newTestService(t *testing.T, st *memProviderStore, deps Dependencies) *Service {
	t.Helper()
	deps.TenantTx = fakeTenantTx{}
	if deps.Keyring == nil {
		deps.Keyring = newTestKeyring(t)
	}
	svc := New(Options{}, deps)
	svc.store = st
	return svc
}

func adminCtx(t *testing.T, tenantID, actorID uuid.UUID) context.Context {
	t.Helper()
	return authctxtest.WithCustomer(t.Context(), actorID, tenantID, public.PermProvidersRead, public.PermProvidersWrite)
}

func TestDecodeProviderViewAndListModelsProjectionInvariants(t *testing.T) {
	t.Parallel()
	tenantID, actorID := uuid.NewV7(), uuid.NewV7()
	ctx := adminCtx(t, tenantID, actorID)
	now := time.Date(2026, 12, 31, 10, 0, 0, 123456000, time.UTC)
	st := newMemProviderStore()
	svc := newTestService(t, st, Dependencies{Now: func() time.Time { return now }})

	// 1. Open catalog with extra_model_ids must keep HTTPModelCatalog.Models nil while exposing known models in Projection.
	openID := llm.NewProviderID()
	st.put(store.ProviderRecord{
		ID:                 openID,
		TenantID:           tenantID,
		OwnerScope:         llm.OwnerScopeTenant,
		DisplayName:        "Open Gateway",
		Protocol:           llm.ProtocolResponses,
		ConfigJSON:         []byte(`{"base_url":"https://gw.example.com/v1","default_model":"ad-hoc"}`),
		ModelsJSON:         []byte(`null`),
		ModelReferenceJSON: []byte(`{"version":1,"endpoint_digest":"d1","contributions":{"extra-1":{"origin":"extra","context_window":200000}}}`),
		ExtraModelIDsJSON:  []byte(`["extra-1","disabled-extra"]`),
		ModelOverridesJSON: []byte(`[{"pattern":"disabled-extra","literal":true,"member":"disable"}]`),
		AuthMode:           llm.AuthModeNone,
		Enabled:            true,
		CreatedAt:          now,
		UpdatedAt:          now,
	})
	openView, err := st.GetProvider(ctx, nil, tenantID, openID)
	if err != nil {
		t.Fatal(err)
	}
	decodedOpen, err := DecodeProviderView(openView)
	if err != nil {
		t.Fatalf("DecodeProviderView(open): %v", err)
	}
	if decodedOpen.CatalogState != llm.CatalogManagementLayered ||
		decodedOpen.ModelSettings == nil ||
		!slices.Equal(decodedOpen.ModelSettings.ExtraModelIDs, []string{"extra-1", "disabled-extra"}) ||
		len(decodedOpen.Models) != 1 || decodedOpen.Models[0].ID != "extra-1" || *decodedOpen.Models[0].ContextWindow != 200000 {
		t.Fatalf("unexpected decoded open provider: %+v", decodedOpen)
	}
	cat, err := svc.ListModels(ctx, tenantID, openID)
	if err != nil {
		t.Fatalf("ListModels(open): %v", err)
	}
	httpCat, ok := cat.(llm.HTTPModelCatalog)
	if !ok {
		t.Fatalf("expected HTTPModelCatalog, got %T", cat)
	}
	if httpCat.Models != nil {
		t.Fatalf("open catalog with extras must keep HTTPModelCatalog.Models nil, got %+v", httpCat.Models)
	}
	if httpCat.DefaultModel != "ad-hoc" || httpCat.Projection == nil ||
		httpCat.Projection.Admission != llm.CatalogAdmissionOpen ||
		httpCat.Projection.ManagementState != llm.CatalogManagementLayered ||
		len(httpCat.Projection.KnownModels) != 2 ||
		len(httpCat.Projection.Provenance) != 2 {
		t.Fatalf("unexpected open HTTPModelCatalog projection: %+v", httpCat)
	}

	// 2. Authoritative empty catalog [] with extra_model_ids must keep empty Models [] and empty KnownModels.
	emptyID := llm.NewProviderID()
	st.put(store.ProviderRecord{
		ID:                 emptyID,
		TenantID:           tenantID,
		OwnerScope:         llm.OwnerScopeTenant,
		DisplayName:        "Empty Catalog",
		Protocol:           llm.ProtocolResponses,
		ConfigJSON:         []byte(`{"base_url":"https://gw.example.com/v1"}`),
		ModelsJSON:         []byte(`[]`),
		ModelReferenceJSON: []byte(`{"version":1}`),
		ExtraModelIDsJSON:  []byte(`["extra-1"]`),
		ModelOverridesJSON: []byte(`[]`),
		AuthMode:           llm.AuthModeNone,
		Enabled:            true,
		CreatedAt:          now,
		UpdatedAt:          now,
	})
	emptyCatRaw, err := svc.ListModels(ctx, tenantID, emptyID)
	if err != nil {
		t.Fatalf("ListModels(empty): %v", err)
	}
	emptyCat := requireHTTPModelCatalog(t, emptyCatRaw)
	if emptyCat.Models == nil || len(emptyCat.Models) != 0 ||
		emptyCat.Projection == nil || emptyCat.Projection.Admission != llm.CatalogAdmissionEmpty ||
		len(emptyCat.Projection.KnownModels) != 0 ||
		emptyCat.ModelSettings == nil || !slices.Equal(emptyCat.ModelSettings.ExtraModelIDs, []string{"extra-1"}) {
		t.Fatalf("unexpected empty catalog view: %+v", emptyCat)
	}

	// 3. Legacy provider reports CatalogManagementLegacy.
	legacyID := llm.NewProviderID()
	st.put(store.ProviderRecord{
		ID:                 legacyID,
		TenantID:           tenantID,
		OwnerScope:         llm.OwnerScopeTenant,
		DisplayName:        "Legacy Provider",
		Protocol:           llm.ProtocolResponses,
		ConfigJSON:         []byte(`{"base_url":"https://gw.example.com/v1"}`),
		ModelsJSON:         []byte(`[{"id":"m1","context_window":64000}]`),
		ModelReferenceJSON: []byte(`{}`),
		ExtraModelIDsJSON:  []byte(`[]`),
		ModelOverridesJSON: []byte(`[]`),
		AuthMode:           llm.AuthModeNone,
		Enabled:            true,
		CreatedAt:          now,
		UpdatedAt:          now,
	})
	legacyCatRaw, err := svc.ListModels(ctx, tenantID, legacyID)
	if err != nil {
		t.Fatalf("ListModels(legacy): %v", err)
	}
	legacyCat := requireHTTPModelCatalog(t, legacyCatRaw)
	if legacyCat.Projection == nil || legacyCat.Projection.ManagementState != llm.CatalogManagementLegacy ||
		legacyCat.Projection.Admission != llm.CatalogAdmissionRestricted || len(legacyCat.Models) != 1 {
		t.Fatalf("unexpected legacy catalog view: %+v", legacyCat)
	}
	legacyProvider, err := svc.GetProvider(ctx, tenantID, legacyID)
	if err != nil || legacyProvider.CatalogState != llm.CatalogManagementLegacy {
		t.Fatalf("GetProvider(legacy) = (%+v, %v)", legacyProvider, err)
	}
}

func TestCreateProviderLayeredAndACPPersistence(t *testing.T) {
	t.Parallel()
	tenantID, actorID := uuid.NewV7(), uuid.NewV7()
	ctx := adminCtx(t, tenantID, actorID)
	now := time.Date(2026, 12, 31, 10, 0, 0, 987654321, time.UTC)
	st := newMemProviderStore()
	svc := newTestService(t, st, Dependencies{Now: func() time.Time { return now }})

	// HTTP provider persists layered version 1 with clean config_json (no model_settings wrapper).
	created, err := svc.CreateProvider(ctx, llm.CreateProviderInput{
		TenantID:    tenantID,
		DisplayName: "Layered OpenAI",
		AuthMode:    llm.AuthModeNone,
		Config:      llm.ResponsesConfig{BaseURL: "https://gw.example.com/v1", DefaultModel: "ad-hoc-model"},
		ModelSettings: &llm.ModelSettings{
			ExtraModelIDs: []string{"custom-1"},
			ModelOverrides: []llm.ModelOverrideRule{
				{Pattern: "custom-1", Literal: true, Set: &llm.ModelOverrideSet{ContextWindow: new(int64(256000))}},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateProvider(HTTP): %v", err)
	}
	if created.CatalogState != llm.CatalogManagementLayered {
		t.Fatalf("CatalogState = %q, want layered", created.CatalogState)
	}
	rec, ok := st.get(tenantID, created.ID)
	if !ok {
		t.Fatal("created HTTP provider not persisted")
	}
	if string(rec.ModelReferenceJSON) != `{"version":1}` {
		t.Fatalf("ModelReferenceJSON = %s, want {\"version\":1}", rec.ModelReferenceJSON)
	}
	if string(rec.ModelsJSON) != "null" {
		t.Fatalf("ModelsJSON = %s, want null", rec.ModelsJSON)
	}
	if string(rec.ExtraModelIDsJSON) != `["custom-1"]` {
		t.Fatalf("ExtraModelIDsJSON = %s, want [\"custom-1\"]", rec.ExtraModelIDsJSON)
	}
	var cfgMap map[string]any
	if err = json.Unmarshal(rec.ConfigJSON, &cfgMap); err != nil {
		t.Fatalf("unmarshal ConfigJSON: %v", err)
	}
	if _, hasLegacySettings := cfgMap["model_settings"]; hasLegacySettings {
		t.Fatalf("layered ConfigJSON must not contain legacy model_settings: %s", rec.ConfigJSON)
	}
	if !rec.UpdatedAt.Equal(now.Truncate(time.Microsecond)) {
		t.Fatalf("UpdatedAt = %v, want microsecond-truncated %v", rec.UpdatedAt, now.Truncate(time.Microsecond))
	}

	// ACP provider persists {}, [], [] and models_json=null.
	acpProvider, err := svc.CreateProvider(ctx, llm.CreateProviderInput{
		TenantID:    tenantID,
		DisplayName: "Local ACP",
		AuthMode:    llm.AuthModeNone,
		Config:      llm.ACPConfig{EnvironmentID: "wks_1", Command: "claude"},
	})
	if err != nil {
		t.Fatalf("CreateProvider(ACP): %v", err)
	}
	if acpProvider.CatalogState != "" {
		t.Fatalf("ACP CatalogState = %q, want empty", acpProvider.CatalogState)
	}
	acpRec, _ := st.get(tenantID, acpProvider.ID)
	if string(acpRec.ModelsJSON) != "null" ||
		string(acpRec.ModelReferenceJSON) != "{}" ||
		string(acpRec.ExtraModelIDsJSON) != "[]" ||
		string(acpRec.ModelOverridesJSON) != "[]" {
		t.Fatalf("unexpected ACP persisted columns: models=%s ref=%s extras=%s overrides=%s",
			acpRec.ModelsJSON, acpRec.ModelReferenceJSON, acpRec.ExtraModelIDsJSON, acpRec.ModelOverridesJSON)
	}
}

func TestUpdateProviderCASAntiOverwriteAdmissionAndNoOp(t *testing.T) {
	t.Parallel()
	tenantID, ownerID, otherUserID := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	ownerCtx := adminCtx(t, tenantID, ownerID)
	otherCtx := adminCtx(t, tenantID, otherUserID)

	t0 := time.Date(2026, 12, 31, 11, 0, 0, 123456000, time.UTC)
	curNow := t0
	invalidations := 0
	refCalls := 0
	st := newMemProviderStore()
	svc := newTestService(t, st, Dependencies{
		Now: func() time.Time { return curNow },
		FetchModelReference: func(_ context.Context, wanted map[string]struct{}, _ string) (domain.ReferenceResult, error) {
			refCalls++
			res := make(domain.ReferenceResult)
			for id := range wanted {
				res[id] = &domain.ReferenceFields{ContextWindow: new(int64(128000))}
			}
			return res, nil
		},
		OnProviderChanged: func(context.Context, uuid.UUID, llm.ProviderID) { invalidations++ },
	})

	pid := llm.NewProviderID()
	rawRef := []byte(`{"version":1,"endpoint_digest":"d1","contributions":{"m1":{"origin":"remote","context_window":200000}}}`)
	rawExtras := []byte(`["e1"]`)
	rawOverrides := []byte(`[{"pattern":"*","set":{"max_output_tokens":4096}}]`)
	st.put(store.ProviderRecord{
		ID:                 pid,
		TenantID:           tenantID,
		OwnerScope:         llm.OwnerScopeUser,
		OwnerUserID:        &ownerID,
		DisplayName:        "Personal Layered",
		Protocol:           llm.ProtocolResponses,
		ConfigJSON:         []byte(`{"base_url":"https://gw.example.com/v1"}`),
		ModelsJSON:         []byte(`[{"id":"m1"}]`),
		ModelReferenceJSON: rawRef,
		ExtraModelIDsJSON:  rawExtras,
		ModelOverridesJSON: rawOverrides,
		AuthMode:           llm.AuthModeAPIKey,
		SecretCiphertext:   []byte("enc-1"),
		SecretHint:         "...1111",
		Enabled:            true,
		CreatedAt:          t0,
		UpdatedAt:          t0,
	})

	// 1. Permission check precedes CAS check (other user gets Forbidden, never Conflict, zero ref calls).
	staleTS := t0.Add(-time.Microsecond)
	_, _, err := svc.UpdateProvider(otherCtx, llm.UpdateProviderInput{
		TenantID:          tenantID,
		ProviderID:        pid,
		ExpectedUpdatedAt: &staleTS,
		ModelSettings:     &llm.ModelSettings{ExtraModelIDs: []string{"e1", "e2"}},
	})
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	if refCalls != 0 || st.updateCalls != 0 || invalidations != 0 {
		t.Fatalf("forbidden update leaked work: refCalls=%d updates=%d inv=%d", refCalls, st.updateCalls, invalidations)
	}

	// 2. CAS microsecond mismatch returns KindConflict and skips outbound reference fetch.
	offByOneMicro := t0.Add(time.Microsecond)
	_, _, err = svc.UpdateProvider(ownerCtx, llm.UpdateProviderInput{
		TenantID:          tenantID,
		ProviderID:        pid,
		ExpectedUpdatedAt: &offByOneMicro,
		ModelSettings:     &llm.ModelSettings{ExtraModelIDs: []string{"e1", "e2"}},
	})
	_ = apperrtest.RequireKind(t, err, apperr.KindConflict)
	if refCalls != 0 || st.updateCalls != 0 || invalidations != 0 {
		t.Fatalf("CAS mismatch mutated state: refCalls=%d updates=%d inv=%d", refCalls, st.updateCalls, invalidations)
	}

	// 3. Layered provider rejects legacy full-table Models replacement.
	_, _, err = svc.UpdateProvider(ownerCtx, llm.UpdateProviderInput{
		TenantID:          tenantID,
		ProviderID:        pid,
		ExpectedUpdatedAt: &t0,
		Models:            &[]llm.ModelSpec{{ID: "hack"}},
	})
	apperrtest.RequireViolation(t, err, "models", apperr.ViolationNotAllowed)

	// 4. Ordinary metadata edit preserves all three layered columns byte-for-byte.
	curNow = t0.Add(time.Second)
	renamed, discover, err := svc.UpdateProvider(ownerCtx, llm.UpdateProviderInput{
		TenantID:          tenantID,
		ProviderID:        pid,
		ExpectedUpdatedAt: &t0,
		DisplayName:       new("Renamed Personal"),
	})
	if err != nil || discover {
		t.Fatalf("metadata edit = (discover=%t, err=%v)", discover, err)
	}
	afterRename, _ := st.get(tenantID, pid)
	if !bytes.Equal(afterRename.ModelReferenceJSON, rawRef) ||
		!bytes.Equal(afterRename.ExtraModelIDsJSON, rawExtras) ||
		!bytes.Equal(afterRename.ModelOverridesJSON, rawOverrides) {
		t.Fatalf("metadata edit altered layered columns: ref=%s extras=%s overrides=%s",
			afterRename.ModelReferenceJSON, afterRename.ExtraModelIDsJSON, afterRename.ModelOverridesJSON)
	}
	updatesAfterRename, invAfterRename := st.updateCalls, invalidations

	// 5. No-op update does not advance UpdatedAt or emit false cache invalidation.
	curNow = curNow.Add(time.Second)
	noop, _, err := svc.UpdateProvider(ownerCtx, llm.UpdateProviderInput{
		TenantID:          tenantID,
		ProviderID:        pid,
		ExpectedUpdatedAt: &renamed.UpdatedAt,
		DisplayName:       new("Renamed Personal"),
		CatalogAdmission:  new(llm.CatalogAdmissionRestricted),
	})
	if err != nil {
		t.Fatalf("no-op update: %v", err)
	}
	if !noop.UpdatedAt.Equal(renamed.UpdatedAt) || st.updateCalls != updatesAfterRename || invalidations != invAfterRename {
		t.Fatalf("no-op update advanced version or invalidated cache: ts=%v->%v updates=%d->%d inv=%d->%d",
			renamed.UpdatedAt, noop.UpdatedAt, updatesAfterRename, st.updateCalls, invAfterRename, invalidations)
	}

	// 6. Explicit CatalogAdmission switches restricted -> open (null) -> empty ([]) -> open (null).
	curNow = curNow.Add(time.Second)
	opened, discover, err := svc.UpdateProvider(ownerCtx, llm.UpdateProviderInput{
		TenantID:          tenantID,
		ProviderID:        pid,
		ExpectedUpdatedAt: &noop.UpdatedAt,
		CatalogAdmission:  new(llm.CatalogAdmissionOpen),
	})
	if err != nil || discover {
		t.Fatalf("switch to open = (discover=%t, err=%v)", discover, err)
	}
	openRec, _ := st.get(tenantID, pid)
	if string(openRec.ModelsJSON) != "null" {
		t.Fatalf("open ModelsJSON = %s, want null", openRec.ModelsJSON)
	}
	// Switching open -> restricted without upstream models must fail.
	_, _, err = svc.UpdateProvider(ownerCtx, llm.UpdateProviderInput{
		TenantID:          tenantID,
		ProviderID:        pid,
		ExpectedUpdatedAt: &opened.UpdatedAt,
		CatalogAdmission:  new(llm.CatalogAdmissionRestricted),
	})
	apperrtest.RequireViolation(t, err, "catalog_admission", apperr.ViolationNotAllowed)

	// Switching open (null) -> empty ([]) must detect lossless null != [] diff.
	curNow = curNow.Add(time.Second)
	emptied, discover, err := svc.UpdateProvider(ownerCtx, llm.UpdateProviderInput{
		TenantID:          tenantID,
		ProviderID:        pid,
		ExpectedUpdatedAt: &opened.UpdatedAt,
		CatalogAdmission:  new(llm.CatalogAdmissionEmpty),
	})
	if err != nil || discover {
		t.Fatalf("switch to empty = (discover=%t, err=%v)", discover, err)
	}
	emptyRec, _ := st.get(tenantID, pid)
	if string(emptyRec.ModelsJSON) != "[]" || string(emptyRec.ExtraModelIDsJSON) != `["e1"]` {
		t.Fatalf("empty record = models:%s extras:%s, want [] and [\"e1\"]", emptyRec.ModelsJSON, emptyRec.ExtraModelIDsJSON)
	}

	// 7. Key rotation clears models_json to null and clears old reference contributions.
	curNow = curNow.Add(time.Second)
	_, discover, err = svc.UpdateProvider(ownerCtx, llm.UpdateProviderInput{
		TenantID:          tenantID,
		ProviderID:        pid,
		ExpectedUpdatedAt: &emptied.UpdatedAt,
		SecretUpdate:      llm.ReplaceSecret(crypto.NewBearer("sk-rotated-secret-12345678")),
	})
	if err != nil || !discover {
		t.Fatalf("key rotation = (discover=%t, err=%v)", discover, err)
	}
	rotatedRec, _ := st.get(tenantID, pid)
	if string(rotatedRec.ModelsJSON) != "null" || string(rotatedRec.ModelReferenceJSON) != `{"version":1}` {
		t.Fatalf("key rotation must clear catalog and reference: models=%s ref=%s", rotatedRec.ModelsJSON, rotatedRec.ModelReferenceJSON)
	}
}

func TestRefreshModelCatalogWhitespaceSourceAndOperationRouting(t *testing.T) {
	t.Parallel()
	tenantID, actorID := uuid.NewV7(), uuid.NewV7()
	ctx := adminCtx(t, tenantID, actorID)
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	st := newMemProviderStore()
	upstreamCalls, refCalls, invalidations := 0, 0, 0
	var lastSource string
	var lastWanted map[string]struct{}

	svc := newTestService(t, st, Dependencies{
		Now: func() time.Time { return now.Add(time.Second) },
		FetchUpstreamCatalog: func(context.Context, store.ProviderRecord) (domain.UpstreamCatalog, error) {
			upstreamCalls++
			return domain.UpstreamCatalog{Models: []llm.ModelSpec{{ID: "gpt-5"}}}, nil
		},
		FetchModelReference: func(_ context.Context, wanted map[string]struct{}, source string) (domain.ReferenceResult, error) {
			refCalls++
			lastSource = source
			lastWanted = wanted
			return domain.ReferenceResult{
				"gpt-5": {ContextWindow: new(int64(400000)), InputTokenLimit: new(int64(272000)), MaxOutputTokens: new(int64(128000))},
			}, nil
		},
		OnProviderChanged: func(context.Context, uuid.UUID, llm.ProviderID) { invalidations++ },
	})

	pid := llm.NewProviderID()
	st.put(store.ProviderRecord{
		ID:                 pid,
		TenantID:           tenantID,
		OwnerScope:         llm.OwnerScopeTenant,
		DisplayName:        "OpenAI Layered",
		Protocol:           llm.ProtocolResponses,
		ConfigJSON:         []byte(`{}`),
		ModelsJSON:         []byte(`[{"id":"gpt-5"}]`),
		ModelReferenceJSON: []byte(`{"version":1}`),
		ExtraModelIDsJSON:  []byte(`[]`),
		ModelOverridesJSON: []byte(`[]`),
		AuthMode:           llm.AuthModeAPIKey,
		SecretCiphertext:   []byte("opaque"),
		SecretHint:         "...1234",
		Enabled:            true,
		CreatedAt:          now,
		UpdatedAt:          now,
	})

	// 1. Whitespace-only ModelsDevSource fails fast with zero DB reads, zero decryption, zero network, zero writes.
	for _, raw := range []string{" ", "\t\n  "} {
		_, err := svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
			TenantID:        tenantID,
			ProviderID:      pid,
			ModelsDevSource: raw,
		})
		apperrtest.RequireViolation(t, err, "models_dev_source", apperr.ViolationInvalidFormat)
	}
	if st.getCalls != 0 || st.resolutionCalls != 0 || st.updateCalls != 0 || upstreamCalls != 0 || refCalls != 0 || invalidations != 0 {
		t.Fatalf("whitespace ModelsDevSource performed side effects: get=%d res=%d upd=%d up=%d ref=%d inv=%d",
			st.getCalls, st.resolutionCalls, st.updateCalls, upstreamCalls, refCalls, invalidations)
	}

	// 2. Conflicting Operation + ModelsDevSource is rejected without side effects.
	for _, op := range []llm.CatalogRefreshOperation{
		llm.CatalogRefreshOperationDiscover,
		llm.CatalogRefreshOperationPreviewTakeover,
		llm.CatalogRefreshOperationConfirmTakeover,
	} {
		_, err := svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
			TenantID:        tenantID,
			ProviderID:      pid,
			Operation:       op,
			ModelsDevSource: "openai",
		})
		apperrtest.RequireViolation(t, err, "models_dev_source", apperr.ViolationConflict)
	}

	// 3. Valid non-empty ModelsDevSource supplements locally without credential resolution or upstream call.
	res, err := svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID:        tenantID,
		ProviderID:      pid,
		ModelsDevSource: "  openai  ",
	})
	if err != nil {
		t.Fatalf("RefreshModelCatalog(source=openai): %v", err)
	}
	if res.Status != llm.CatalogRefreshStatusApplied || res.FilledContextWindows != 1 {
		t.Fatalf("unexpected supplement result: %+v", res)
	}
	if st.resolutionCalls != 0 || upstreamCalls != 0 || refCalls != 1 || lastSource != "openai" || len(lastWanted) != 1 || invalidations != 1 {
		t.Fatalf("supplement invariants violated: resCalls=%d up=%d ref=%d src=%q wanted=%v inv=%d",
			st.resolutionCalls, upstreamCalls, refCalls, lastSource, lastWanted, invalidations)
	}
	savedRec, _ := st.get(tenantID, pid)
	if string(savedRec.ModelsJSON) != `[{"id":"gpt-5"}]` {
		t.Fatalf("layered supplement must not rewrite models_json: %s", savedRec.ModelsJSON)
	}
	if len(res.Provider.Models) != 1 || *res.Provider.Models[0].ContextWindow != 400000 || *res.Provider.Models[0].InputTokenLimit != 272000 {
		t.Fatalf("projected supplemented model mismatch: %+v", res.Provider.Models)
	}
}

func TestDiscoverAutoSupplementFourStateReconciliation(t *testing.T) {
	t.Parallel()
	tenantID, actorID := uuid.NewV7(), uuid.NewV7()
	ctx := adminCtx(t, tenantID, actorID)
	t0 := time.Date(2026, 12, 31, 13, 0, 0, 0, time.UTC)
	curNow := t0
	st := newMemProviderStore()

	var (
		upstreamResp domain.UpstreamCatalog
		refResp      domain.ReferenceResult
		refErr       error
		refCalls     int
		lastWanted   map[string]struct{}
	)
	svc := newTestService(t, st, Dependencies{
		Now: func() time.Time { curNow = curNow.Add(time.Second); return curNow },
		FetchUpstreamCatalog: func(context.Context, store.ProviderRecord) (domain.UpstreamCatalog, error) {
			return upstreamResp, nil
		},
		FetchModelReference: func(_ context.Context, wanted map[string]struct{}, source string) (domain.ReferenceResult, error) {
			refCalls++
			if source != "" {
				t.Fatalf("auto-supplement must pass empty source, got %q", source)
			}
			lastWanted = wanted
			return refResp, refErr
		},
	})

	pid := llm.NewProviderID()
	st.put(store.ProviderRecord{
		ID:                 pid,
		TenantID:           tenantID,
		OwnerScope:         llm.OwnerScopeTenant,
		DisplayName:        "Official OpenAI",
		Protocol:           llm.ProtocolResponses,
		ConfigJSON:         []byte(`{}`),
		ModelsJSON:         []byte(`null`),
		ModelReferenceJSON: []byte(`{"version":1}`),
		ExtraModelIDsJSON:  []byte(`["extra-1"]`),
		ModelOverridesJSON: []byte(`[{"pattern":"*","context_window":999999}]`),
		AuthMode:           llm.AuthModeAPIKey,
		SecretCiphertext:   []byte("enc"),
		SecretHint:         "...1234",
		Enabled:            true,
		CreatedAt:          t0,
		UpdatedAt:          t0,
	})

	// Pass 1: Complete model excluded from wanted; incomplete remote + extra included; single reference call.
	completeSpec := llm.ModelSpec{
		ID:                "complete-m",
		DisplayName:       "Complete",
		ContextWindow:     new(int64(100000)),
		InputTokenLimit:   new(int64(80000)),
		MaxOutputTokens:   new(int64(16000)),
		SupportsTools:     new(true),
		SupportsReasoning: new(false),
		SupportsVision:    new(true),
	}
	upstreamResp = domain.UpstreamCatalog{
		Models: []llm.ModelSpec{
			completeSpec,
			{ID: "remote-a"},
			{ID: "remote-b"},
		},
	}
	refResp = domain.ReferenceResult{
		"remote-a": {ContextWindow: new(int64(200000)), MaxOutputTokens: new(int64(16384))},
		"remote-b": {ContextWindow: new(int64(128000))},
		"extra-1":  {ContextWindow: new(int64(64000))},
	}
	res1, err := svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID: tenantID, ProviderID: pid, Operation: llm.CatalogRefreshOperationDiscover,
	})
	if err != nil {
		t.Fatalf("discover pass 1: %v", err)
	}
	if refCalls != 1 || res1.Status != llm.CatalogRefreshStatusApplied || res1.FilledContextWindows != 3 {
		t.Fatalf("pass 1 = (calls=%d, status=%q, filled=%d)", refCalls, res1.Status, res1.FilledContextWindows)
	}
	if _, unwanted := lastWanted["complete-m"]; unwanted {
		t.Fatalf("complete upstream model must not enter wanted: %v", lastWanted)
	}
	if _, okA := lastWanted["remote-a"]; !okA {
		t.Fatalf("missing remote-a in wanted: %v", lastWanted)
	}
	if _, okExtra := lastWanted["extra-1"]; !okExtra {
		t.Fatalf("missing extra-1 in wanted: %v", lastWanted)
	}

	// Pass 2: Reference outage carries over same-connection/same-origin still-missing contributions,
	// while withdrawing a field newly declared by upstream.
	upstreamResp = domain.UpstreamCatalog{
		Models: []llm.ModelSpec{
			{ID: "remote-a", ContextWindow: new(int64(300000))}, // newly declared upstream
			{ID: "remote-b"},
			{ID: "extra-1"}, // origin switched extra -> remote; must NOT carry over old extra contribution
		},
	}
	refResp, refErr = nil, context.DeadlineExceeded
	res2, err := svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID: tenantID, ProviderID: pid, Operation: llm.CatalogRefreshOperationDiscover,
	})
	if err != nil {
		t.Fatalf("discover pass 2 (outage): %v", err)
	}
	if res2.FilledContextWindows != 1 { // only remote-b carried over ContextWindow
		t.Fatalf("pass 2 FilledContextWindows = %d, want 1", res2.FilledContextWindows)
	}
	rec2, _ := st.get(tenantID, pid)
	ref2, err := domain.UnmarshalCatalogReference(rec2.ModelReferenceJSON)
	if err != nil {
		t.Fatal(err)
	}
	if cA := ref2.Contributions["remote-a"]; cA.ContextWindow != nil || cA.MaxOutputTokens == nil || *cA.MaxOutputTokens != 16384 {
		t.Fatalf("remote-a must withdraw newly upstream-declared context_window and keep max_output_tokens: %+v", cA)
	}
	if cB := ref2.Contributions["remote-b"]; cB.ContextWindow == nil || *cB.ContextWindow != 128000 {
		t.Fatalf("remote-b must carry over context_window on outage: %+v", cB)
	}
	if _, leaked := ref2.Contributions["extra-1"]; leaked {
		t.Fatalf("origin switch extra -> remote must not carry over old contribution: %+v", ref2.Contributions["extra-1"])
	}

	// Pass 3: Authoritative empty upstream [] suppresses extra_model_ids and skips FetchModelReference completely.
	callsBeforeEmpty := refCalls
	upstreamResp = domain.UpstreamCatalog{Models: []llm.ModelSpec{}}
	refResp, refErr = domain.ReferenceResult{}, nil
	res3, err := svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID: tenantID, ProviderID: pid, Operation: llm.CatalogRefreshOperationDiscover,
	})
	if err != nil {
		t.Fatalf("discover pass 3 (empty): %v", err)
	}
	if refCalls != callsBeforeEmpty || res3.FilledContextWindows != 0 || res3.Provider.Models == nil || len(res3.Provider.Models) != 0 {
		t.Fatalf("empty upstream must not call reference or resurrect extras: calls=%d->%d res=%+v", callsBeforeEmpty, refCalls, res3)
	}
}

func TestLegacyFirstTakeoverFlowPreviewAndConfirm(t *testing.T) {
	t.Parallel()
	tenantID, actorID := uuid.NewV7(), uuid.NewV7()
	ctx := adminCtx(t, tenantID, actorID)
	t0 := time.Date(2026, 12, 31, 14, 0, 0, 500000000, time.UTC)
	curNow := t0
	st := newMemProviderStore()

	var (
		upstreamResp  domain.UpstreamCatalog
		refResp       domain.ReferenceResult
		refCalls      int
		invalidations int
	)
	svc := newTestService(t, st, Dependencies{
		Now: func() time.Time { curNow = curNow.Add(time.Second); return curNow },
		FetchUpstreamCatalog: func(context.Context, store.ProviderRecord) (domain.UpstreamCatalog, error) {
			return upstreamResp, nil
		},
		FetchModelReference: func(_ context.Context, _ map[string]struct{}, _ string) (domain.ReferenceResult, error) {
			refCalls++
			return refResp, nil
		},
		OnProviderChanged: func(context.Context, uuid.UUID, llm.ProviderID) { invalidations++ },
	})

	pid := llm.NewProviderID()
	st.put(store.ProviderRecord{
		ID:                 pid,
		TenantID:           tenantID,
		OwnerScope:         llm.OwnerScopeTenant,
		DisplayName:        "Legacy Gateway",
		Protocol:           llm.ProtocolResponses,
		ConfigJSON:         []byte(`{"base_url":"https://gw.example.com/v1","default_model":"manual-in-base","model_settings":{"extra_model_ids":["legacy-extra"],"model_overrides":[{"pattern":"gpt-5","max_output_tokens":8192}]}}`),
		ModelsJSON:         []byte(`[{"id":"gpt-5","context_window":999999},{"id":"manual-in-base","context_window":64000}]`),
		ModelReferenceJSON: []byte(`{}`),
		ExtraModelIDsJSON:  []byte(`[]`),
		ModelOverridesJSON: []byte(`[]`),
		AuthMode:           llm.AuthModeNone,
		Enabled:            true,
		CreatedAt:          t0,
		UpdatedAt:          t0,
	})

	upstreamResp = domain.UpstreamCatalog{
		Models: []llm.ModelSpec{
			{ID: "gpt-5", ContextWindow: new(int64(400000)), MaxOutputTokens: new(int64(16384))},
			{ID: "gpt-5-mini"},
		},
	}
	refResp = domain.ReferenceResult{
		"gpt-5-mini":     {ContextWindow: new(int64(400000))},
		"manual-in-base": {ContextWindow: new(int64(128000))},
	}

	// 1. DISCOVER on legacy provider with manual data returns TAKEOVER_REQUIRED + Preview without writing or invalidating.
	discRes, err := svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID: tenantID, ProviderID: pid, Operation: llm.CatalogRefreshOperationDiscover,
	})
	if err != nil {
		t.Fatalf("DISCOVER(legacy): %v", err)
	}
	if discRes.Status != llm.CatalogRefreshStatusTakeoverRequired || discRes.Preview == nil {
		t.Fatalf("expected TAKEOVER_REQUIRED + preview, got %+v", discRes)
	}
	if st.updateCalls != 0 || invalidations != 0 {
		t.Fatalf("TAKEOVER_REQUIRED must not write or invalidate: updates=%d inv=%d", st.updateCalls, invalidations)
	}
	prev := discRes.Preview
	if prev.PreviewToken == "" ||
		!prev.ExpectedUpdatedAt.Equal(t0) ||
		!slices.Equal(prev.RemovedModelIDs, []string{"legacy-extra", "manual-in-base"}) ||
		!slices.Equal(prev.AddedModelIDs, []string{"gpt-5-mini"}) ||
		!slices.Equal(prev.ChangedModelIDs, []string{"gpt-5"}) ||
		!slices.Equal(prev.LegacyManualModelIDs, []string{"legacy-extra", "manual-in-base"}) ||
		!prev.DefaultModelChanged {
		t.Fatalf("unexpected takeover preview: %+v", prev)
	}

	// 2. PREVIEW_TAKEOVER returns PREVIEW_READY with identical deterministic PreviewToken and zero writes.
	previewRes, err := svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID: tenantID, ProviderID: pid, Operation: llm.CatalogRefreshOperationPreviewTakeover,
	})
	if err != nil {
		t.Fatalf("PREVIEW_TAKEOVER: %v", err)
	}
	if previewRes.Status != llm.CatalogRefreshStatusPreviewReady || previewRes.Preview == nil ||
		previewRes.Preview.PreviewToken != prev.PreviewToken || st.updateCalls != 0 || invalidations != 0 {
		t.Fatalf("unexpected PREVIEW_TAKEOVER result: %+v updates=%d inv=%d", previewRes, st.updateCalls, invalidations)
	}

	// 3. CONFIRM_TAKEOVER rejects stale ExpectedUpdatedAt and mismatched PreviewToken (including candidate drift).
	staleTS := t0.Add(-time.Microsecond)
	_, err = svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID:          tenantID,
		ProviderID:        pid,
		Operation:         llm.CatalogRefreshOperationConfirmTakeover,
		ExpectedUpdatedAt: &staleTS,
		Confirmation:      &llm.CatalogTakeoverConfirmation{PreviewToken: prev.PreviewToken},
	})
	_ = apperrtest.RequireKind(t, err, apperr.KindConflict)

	// Upstream candidate changes -> PreviewToken invalidated -> requires re-preview.
	upstreamResp.Models = append(upstreamResp.Models, llm.ModelSpec{ID: "drifted-model"})
	_, err = svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID:          tenantID,
		ProviderID:        pid,
		Operation:         llm.CatalogRefreshOperationConfirmTakeover,
		ExpectedUpdatedAt: &prev.ExpectedUpdatedAt,
		Confirmation:      &llm.CatalogTakeoverConfirmation{PreviewToken: prev.PreviewToken},
	})
	_ = apperrtest.RequireKind(t, err, apperr.KindConflict)
	upstreamResp.Models = upstreamResp.Models[:2] // restore reviewed candidate

	// Concurrent mutation inside commit tx triggers CAS conflict with zero writes or invalidations.
	st.beforeUpdateHook = func(rec *store.ProviderRecord) {
		rec.UpdatedAt = rec.UpdatedAt.Add(time.Microsecond)
	}
	_, err = svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID:          tenantID,
		ProviderID:        pid,
		Operation:         llm.CatalogRefreshOperationConfirmTakeover,
		ExpectedUpdatedAt: &prev.ExpectedUpdatedAt,
		Confirmation:      &llm.CatalogTakeoverConfirmation{PreviewToken: prev.PreviewToken},
	})
	_ = apperrtest.RequireKind(t, err, apperr.KindConflict)
	if st.updateCalls != 0 || invalidations != 0 {
		t.Fatalf("failed CONFIRM_TAKEOVER mutated state: updates=%d inv=%d", st.updateCalls, invalidations)
	}

	// Re-preview after the concurrent timestamp bump, then confirm takeover atomically.
	rePreview, err := svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID: tenantID, ProviderID: pid, Operation: llm.CatalogRefreshOperationPreviewTakeover,
	})
	if err != nil {
		t.Fatalf("re-preview: %v", err)
	}
	callsBeforeConfirm := refCalls
	confirmed, err := svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID:          tenantID,
		ProviderID:        pid,
		Operation:         llm.CatalogRefreshOperationConfirmTakeover,
		ExpectedUpdatedAt: &rePreview.Preview.ExpectedUpdatedAt,
		Confirmation: &llm.CatalogTakeoverConfirmation{
			PreviewToken:  rePreview.Preview.PreviewToken,
			ExtraModelIDs: []string{"manual-in-base"},
			ModelOverrides: []llm.ModelOverrideRule{
				{Pattern: "gpt-5", Literal: true, Set: &llm.ModelOverrideSet{MaxOutputTokens: new(int64(8192))}},
			},
		},
	})
	if err != nil {
		t.Fatalf("CONFIRM_TAKEOVER: %v", err)
	}
	if refCalls-callsBeforeConfirm != 1 {
		t.Fatalf("CONFIRM_TAKEOVER must make at most one reference call, got %d", refCalls-callsBeforeConfirm)
	}
	if confirmed.Status != llm.CatalogRefreshStatusApplied ||
		confirmed.Provider.CatalogState != llm.CatalogManagementLayered ||
		confirmed.FilledContextWindows != 2 ||
		st.updateCalls != 1 || invalidations != 1 {
		t.Fatalf("unexpected confirm result: %+v updates=%d inv=%d", confirmed, st.updateCalls, invalidations)
	}
	// Verify all 5 persisted columns: clean config_json (no model_settings), version 1 ref, independent extras/overrides.
	savedRec, _ := st.get(tenantID, pid)
	var savedCfg map[string]any
	if err = json.Unmarshal(savedRec.ConfigJSON, &savedCfg); err != nil {
		t.Fatalf("unmarshal saved ConfigJSON: %v", err)
	}
	if _, leaked := savedCfg["model_settings"]; leaked {
		t.Fatalf("CONFIRM_TAKEOVER must strip legacy model_settings from config_json: %s", savedRec.ConfigJSON)
	}
	if savedCfg["default_model"] != "manual-in-base" {
		t.Fatalf("preserved manual default_model lost: %s", savedRec.ConfigJSON)
	}
	savedRef, err := domain.UnmarshalCatalogReference(savedRec.ModelReferenceJSON)
	if err != nil || savedRef.Version != domain.CatalogReferenceVersionLayered {
		t.Fatalf("saved model_reference_json = (%+v, %v), want version 1", savedRef, err)
	}
	if string(savedRec.ExtraModelIDsJSON) != `["manual-in-base"]` {
		t.Fatalf("ExtraModelIDsJSON = %s", savedRec.ExtraModelIDsJSON)
	}
	if len(confirmed.Provider.Models) != 3 {
		t.Fatalf("expected 3 projected models after takeover, got %+v", confirmed.Provider.Models)
	}

	// 4. Already-layered provider rejects PREVIEW_TAKEOVER and CONFIRM_TAKEOVER.
	_, err = svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID: tenantID, ProviderID: pid, Operation: llm.CatalogRefreshOperationPreviewTakeover,
	})
	_ = apperrtest.RequireKind(t, err, apperr.KindPrecondition)
}

func TestLegacyWithoutManualDataDiscoversDirectlyToLayered(t *testing.T) {
	t.Parallel()
	tenantID, actorID := uuid.NewV7(), uuid.NewV7()
	ctx := adminCtx(t, tenantID, actorID)
	t0 := time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC)
	st := newMemProviderStore()
	invalidations := 0
	svc := newTestService(t, st, Dependencies{
		Now: func() time.Time { return t0.Add(time.Second) },
		FetchUpstreamCatalog: func(context.Context, store.ProviderRecord) (domain.UpstreamCatalog, error) {
			return domain.UpstreamCatalog{Models: []llm.ModelSpec{{ID: "gpt-5"}}}, nil
		},
		FetchModelReference: func(context.Context, map[string]struct{}, string) (domain.ReferenceResult, error) {
			return domain.ReferenceResult{"gpt-5": {ContextWindow: new(int64(400000))}}, nil
		},
		OnProviderChanged: func(context.Context, uuid.UUID, llm.ProviderID) { invalidations++ },
	})
	pid := llm.NewProviderID()
	st.put(store.ProviderRecord{
		ID:                 pid,
		TenantID:           tenantID,
		OwnerScope:         llm.OwnerScopeTenant,
		DisplayName:        "Clean Legacy",
		Protocol:           llm.ProtocolResponses,
		ConfigJSON:         []byte(`{"base_url":"https://gw.example.com/v1"}`),
		ModelsJSON:         []byte(`null`),
		ModelReferenceJSON: []byte(`{}`),
		ExtraModelIDsJSON:  []byte(`[]`),
		ModelOverridesJSON: []byte(`[]`),
		AuthMode:           llm.AuthModeNone,
		Enabled:            true,
		CreatedAt:          t0,
		UpdatedAt:          t0,
	})

	res, err := svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID: tenantID, ProviderID: pid, Operation: llm.CatalogRefreshOperationDiscover,
	})
	if err != nil {
		t.Fatalf("DISCOVER(clean legacy): %v", err)
	}
	if res.Status != llm.CatalogRefreshStatusApplied || res.Provider.CatalogState != llm.CatalogManagementLayered ||
		res.FilledContextWindows != 1 || invalidations != 1 {
		t.Fatalf("unexpected direct upgrade result: %+v inv=%d", res, invalidations)
	}
}

func TestTakeoverAdmissionModesReferenceDriftAndSettingsOnlyLegacy(t *testing.T) {
	t.Parallel()
	tenantID, actorID := uuid.NewV7(), uuid.NewV7()
	ctx := adminCtx(t, tenantID, actorID)
	t0 := time.Date(2026, 12, 31, 16, 0, 0, 0, time.UTC)
	curNow := t0
	st := newMemProviderStore()

	var (
		upstreamResp domain.UpstreamCatalog
		refResp      domain.ReferenceResult
	)
	svc := newTestService(t, st, Dependencies{
		Now: func() time.Time { curNow = curNow.Add(time.Second); return curNow },
		FetchUpstreamCatalog: func(context.Context, store.ProviderRecord) (domain.UpstreamCatalog, error) {
			return upstreamResp, nil
		},
		FetchModelReference: func(context.Context, map[string]struct{}, string) (domain.ReferenceResult, error) {
			return refResp, nil
		},
	})

	// 1. Legacy provider with models_json=null but non-empty config_json.model_settings still triggers TAKEOVER_REQUIRED.
	openLegacyID := llm.NewProviderID()
	st.put(store.ProviderRecord{
		ID:                 openLegacyID,
		TenantID:           tenantID,
		OwnerScope:         llm.OwnerScopeTenant,
		DisplayName:        "Legacy Settings Only",
		Protocol:           llm.ProtocolResponses,
		ConfigJSON:         []byte(`{"base_url":"https://gw.example.com/v1","default_model":"manual-only","model_settings":{"extra_model_ids":["manual-only"]}}`),
		ModelsJSON:         []byte(`null`),
		ModelReferenceJSON: []byte(`{}`),
		ExtraModelIDsJSON:  []byte(`[]`),
		ModelOverridesJSON: []byte(`[]`),
		AuthMode:           llm.AuthModeNone,
		Enabled:            true,
		CreatedAt:          t0,
		UpdatedAt:          t0,
	})
	upstreamResp = domain.UpstreamCatalog{Models: []llm.ModelSpec{{ID: "gpt-5"}}}
	refResp = domain.ReferenceResult{
		"gpt-5":       {ContextWindow: new(int64(400000))},
		"manual-only": {ContextWindow: new(int64(128000))},
	}
	discRes, err := svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID: tenantID, ProviderID: openLegacyID, Operation: llm.CatalogRefreshOperationDiscover,
	})
	if err != nil || discRes.Status != llm.CatalogRefreshStatusTakeoverRequired || discRes.Preview == nil {
		t.Fatalf("settings-only legacy DISCOVER = (%+v, %v), want takeover_required", discRes, err)
	}
	if !discRes.Preview.DefaultModelChanged || !slices.Equal(discRes.Preview.LegacyManualModelIDs, []string{"manual-only"}) {
		t.Fatalf("unexpected settings-only preview: %+v", discRes.Preview)
	}

	// Reference candidate drift between preview and confirm invalidates PreviewToken.
	refResp["gpt-5"] = &domain.ReferenceFields{ContextWindow: new(int64(500000))}
	_, err = svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID:          tenantID,
		ProviderID:        openLegacyID,
		Operation:         llm.CatalogRefreshOperationConfirmTakeover,
		ExpectedUpdatedAt: &discRes.Preview.ExpectedUpdatedAt,
		Confirmation:      &llm.CatalogTakeoverConfirmation{PreviewToken: discRes.Preview.PreviewToken},
	})
	_ = apperrtest.RequireKind(t, err, apperr.KindConflict)

	// Restore reference and confirm takeover with AdmissionMode=open preserving manual-only.
	refResp["gpt-5"] = &domain.ReferenceFields{ContextWindow: new(int64(400000))}
	openConfirm, err := svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID:          tenantID,
		ProviderID:        openLegacyID,
		Operation:         llm.CatalogRefreshOperationConfirmTakeover,
		ExpectedUpdatedAt: &discRes.Preview.ExpectedUpdatedAt,
		Confirmation: &llm.CatalogTakeoverConfirmation{
			PreviewToken:  discRes.Preview.PreviewToken,
			ExtraModelIDs: []string{"manual-only"},
			AdmissionMode: llm.CatalogAdmissionOpen,
		},
	})
	if err != nil || openConfirm.Status != llm.CatalogRefreshStatusApplied || openConfirm.FilledContextWindows != 1 {
		t.Fatalf("CONFIRM_TAKEOVER(open) = (%+v, %v)", openConfirm, err)
	}
	openRec, _ := st.get(tenantID, openLegacyID)
	if string(openRec.ModelsJSON) != "null" || string(openRec.ExtraModelIDsJSON) != `["manual-only"]` {
		t.Fatalf("open takeover columns = models:%s extras:%s", openRec.ModelsJSON, openRec.ExtraModelIDsJSON)
	}
	catRaw, err := svc.ListModels(ctx, tenantID, openLegacyID)
	if err != nil {
		t.Fatal(err)
	}
	httpCat := requireHTTPModelCatalog(t, catRaw)
	if httpCat.Models != nil || httpCat.Projection == nil || httpCat.Projection.Admission != llm.CatalogAdmissionOpen ||
		len(httpCat.Projection.KnownModels) != 1 || *httpCat.Projection.KnownModels[0].ContextWindow != 128000 {
		t.Fatalf("open takeover ListModels = %+v", httpCat)
	}

	// 2. Confirm takeover with AdmissionMode=empty retires default_model and keeps extra_model_ids stored;
	// AdmissionMode=restricted fails when upstream returns empty [].
	emptyLegacyID := llm.NewProviderID()
	st.put(store.ProviderRecord{
		ID:                 emptyLegacyID,
		TenantID:           tenantID,
		OwnerScope:         llm.OwnerScopeTenant,
		DisplayName:        "Legacy To Empty",
		Protocol:           llm.ProtocolResponses,
		ConfigJSON:         []byte(`{"base_url":"https://gw.example.com/v1","default_model":"old-m"}`),
		ModelsJSON:         []byte(`[{"id":"old-m"}]`),
		ModelReferenceJSON: []byte(`{}`),
		ExtraModelIDsJSON:  []byte(`[]`),
		ModelOverridesJSON: []byte(`[]`),
		AuthMode:           llm.AuthModeNone,
		Enabled:            true,
		CreatedAt:          t0,
		UpdatedAt:          t0,
	})
	upstreamResp = domain.UpstreamCatalog{Models: []llm.ModelSpec{}}
	prevEmpty, err := svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID: tenantID, ProviderID: emptyLegacyID, Operation: llm.CatalogRefreshOperationPreviewTakeover,
	})
	if err != nil {
		t.Fatalf("PREVIEW_TAKEOVER(empty upstream): %v", err)
	}
	_, err = svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID:          tenantID,
		ProviderID:        emptyLegacyID,
		Operation:         llm.CatalogRefreshOperationConfirmTakeover,
		ExpectedUpdatedAt: &prevEmpty.Preview.ExpectedUpdatedAt,
		Confirmation: &llm.CatalogTakeoverConfirmation{
			PreviewToken:  prevEmpty.Preview.PreviewToken,
			AdmissionMode: llm.CatalogAdmissionRestricted,
		},
	})
	apperrtest.RequireViolation(t, err, "confirmation.admission_mode", apperr.ViolationNotAllowed)

	emptyConfirm, err := svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID:          tenantID,
		ProviderID:        emptyLegacyID,
		Operation:         llm.CatalogRefreshOperationConfirmTakeover,
		ExpectedUpdatedAt: &prevEmpty.Preview.ExpectedUpdatedAt,
		Confirmation: &llm.CatalogTakeoverConfirmation{
			PreviewToken:  prevEmpty.Preview.PreviewToken,
			ExtraModelIDs: []string{"kept-for-later"},
			AdmissionMode: llm.CatalogAdmissionEmpty,
		},
	})
	if err != nil || emptyConfirm.Status != llm.CatalogRefreshStatusApplied {
		t.Fatalf("CONFIRM_TAKEOVER(empty) = (%+v, %v)", emptyConfirm, err)
	}
	emptyRec, _ := st.get(tenantID, emptyLegacyID)
	if string(emptyRec.ModelsJSON) != "[]" || string(emptyRec.ExtraModelIDsJSON) != `["kept-for-later"]` {
		t.Fatalf("empty takeover columns = models:%s extras:%s", emptyRec.ModelsJSON, emptyRec.ExtraModelIDsJSON)
	}
	cfg, ok := emptyConfirm.Provider.Config.(llm.ResponsesConfig)
	if !ok {
		t.Fatalf("expected ResponsesConfig, got %T", emptyConfirm.Provider.Config)
	}
	if cfg.DefaultModel != "" {
		t.Fatalf("empty takeover must retire stale default_model, got %q", cfg.DefaultModel)
	}
}

func TestSupplementPreservesPresenceLegacyStateAndErrors(t *testing.T) {
	t.Parallel()
	tenantID, actorID := uuid.NewV7(), uuid.NewV7()
	ctx := adminCtx(t, tenantID, actorID)
	t0 := time.Date(2026, 12, 31, 17, 0, 0, 0, time.UTC)
	st := newMemProviderStore()

	var (
		refResp domain.ReferenceResult
		refErr  error
		sources []string
	)
	svc := newTestService(t, st, Dependencies{
		Now: func() time.Time { return t0.Add(time.Second) },
		FetchModelReference: func(_ context.Context, _ map[string]struct{}, source string) (domain.ReferenceResult, error) {
			sources = append(sources, source)
			return refResp, refErr
		},
	})

	// 1. Layered supplement preserves recorded effort presence and propagates reference errors.
	layeredID := llm.NewProviderID()
	st.put(store.ProviderRecord{
		ID:                 layeredID,
		TenantID:           tenantID,
		OwnerScope:         llm.OwnerScopeTenant,
		DisplayName:        "DeepSeek Layered",
		Protocol:           llm.ProtocolDeepSeekResponses,
		ConfigJSON:         []byte(`{}`),
		ModelsJSON:         []byte(`[{"id":"ds-m"}]`),
		ModelReferenceJSON: []byte(`{"version":1,"presence":{"ds-m":{"levels_declared":true}}}`),
		ExtraModelIDsJSON:  []byte(`[]`),
		ModelOverridesJSON: []byte(`[]`),
		AuthMode:           llm.AuthModeAPIKey,
		SecretCiphertext:   []byte("enc"),
		SecretHint:         "...1234",
		Enabled:            true,
		CreatedAt:          t0,
		UpdatedAt:          t0,
	})
	levels := []string{"low", "high"}
	refResp = domain.ReferenceResult{
		"ds-m": {ContextWindow: new(int64(128000)), EffortLevels: &levels, DefaultEffort: new("high")},
	}
	res, err := svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID: tenantID, ProviderID: layeredID, Operation: llm.CatalogRefreshOperationSupplement,
	})
	if err != nil || res.Status != llm.CatalogRefreshStatusApplied || res.FilledContextWindows != 1 {
		t.Fatalf("layered supplement = (%+v, %v)", res, err)
	}
	if st.resolutionCalls != 0 || len(sources) != 1 || sources[0] != "" {
		t.Fatalf("expected credential-free empty-source supplement: resCalls=%d sources=%v", st.resolutionCalls, sources)
	}
	if res.Provider.Models[0].Effort != nil {
		t.Fatalf("supplement must preserve recorded levels_declared presence and avoid backfilling effort: %+v", res.Provider.Models[0])
	}
	refErr = apperr.New(apperr.KindDependency, llm.CodeUpstreamFailed, "reference failed")
	if _, err = svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID: tenantID, ProviderID: layeredID, Operation: llm.CatalogRefreshOperationSupplement,
	}); err == nil {
		t.Fatal("explicit supplement must propagate reference fetch errors")
	}

	// 2. Legacy supplement keeps legacy state and fills only missing fields.
	refErr = nil
	legacyID := llm.NewProviderID()
	st.put(store.ProviderRecord{
		ID:                 legacyID,
		TenantID:           tenantID,
		OwnerScope:         llm.OwnerScopeTenant,
		DisplayName:        "Legacy Fill",
		Protocol:           llm.ProtocolResponses,
		ConfigJSON:         []byte(`{"base_url":"https://gw.example.com/v1","model_settings":{"extra_model_ids":["extra-1"]}}`),
		ModelsJSON:         []byte(`[{"id":"m-existing","context_window":99999},{"id":"m-missing"}]`),
		ModelReferenceJSON: []byte(`{}`),
		ExtraModelIDsJSON:  []byte(`[]`),
		ModelOverridesJSON: []byte(`[]`),
		AuthMode:           llm.AuthModeNone,
		Enabled:            true,
		CreatedAt:          t0,
		UpdatedAt:          t0,
	})
	refResp = domain.ReferenceResult{
		"m-existing": {ContextWindow: new(int64(400000)), MaxOutputTokens: new(int64(16384))},
		"m-missing":  {ContextWindow: new(int64(200000))},
		"extra-1":    {ContextWindow: new(int64(64000))},
	}
	legRes, err := svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID: tenantID, ProviderID: legacyID, ModelsDevSource: "openai",
	})
	if err != nil || legRes.Status != llm.CatalogRefreshStatusApplied || legRes.FilledContextWindows != 2 {
		t.Fatalf("legacy supplement = (%+v, %v)", legRes, err)
	}
	if legRes.Provider.CatalogState != llm.CatalogManagementLegacy {
		t.Fatalf("legacy supplement must not silently migrate to layered: %q", legRes.Provider.CatalogState)
	}
	legRec, _ := st.get(tenantID, legacyID)
	if string(legRec.ModelReferenceJSON) != "{}" {
		t.Fatalf("legacy supplement wrote model_reference_json: %s", legRec.ModelReferenceJSON)
	}
	if *legRes.Provider.Models[0].ContextWindow != 99999 || *legRes.Provider.Models[0].MaxOutputTokens != 16384 ||
		*legRes.Provider.Models[1].ContextWindow != 200000 || *legRes.Provider.Models[2].ContextWindow != 64000 {
		t.Fatalf("legacy supplement unexpected models: %+v", legRes.Provider.Models)
	}
}

func TestUpdateProviderLayeredExtraMergeAndPruning(t *testing.T) {
	t.Parallel()
	tenantID, actorID := uuid.NewV7(), uuid.NewV7()
	ctx := adminCtx(t, tenantID, actorID)
	t0 := time.Date(2026, 12, 31, 18, 0, 0, 0, time.UTC)
	curNow := t0
	st := newMemProviderStore()

	var fetched []map[string]struct{}
	svc := newTestService(t, st, Dependencies{
		Now: func() time.Time { curNow = curNow.Add(time.Second); return curNow },
		FetchModelReference: func(_ context.Context, wanted map[string]struct{}, _ string) (domain.ReferenceResult, error) {
			cp := make(map[string]struct{}, len(wanted))
			for k := range wanted {
				cp[k] = struct{}{}
			}
			fetched = append(fetched, cp)
			return domain.ReferenceResult{
				"e2": {ContextWindow: new(int64(300000))},
			}, nil
		},
	})
	ep, err := domain.ResolveEndpoint(llm.ResponsesConfig{})
	if err != nil {
		t.Fatal(err)
	}
	initialRef, err := domain.MarshalCatalogReference(domain.CatalogReference{
		Version:        domain.CatalogReferenceVersionLayered,
		EndpointDigest: ep.EndpointDigest(),
		Contributions: map[string]domain.ReferenceContribution{
			"m1": {Origin: domain.ModelOriginRemote, ContextWindow: new(int64(200000))},
			"e1": {Origin: domain.ModelOriginExtra, ContextWindow: new(int64(100000))},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pid := llm.NewProviderID()
	st.put(store.ProviderRecord{
		ID:                 pid,
		TenantID:           tenantID,
		OwnerScope:         llm.OwnerScopeTenant,
		DisplayName:        "Layered Extras",
		Protocol:           llm.ProtocolResponses,
		ConfigJSON:         []byte(`{}`),
		ModelsJSON:         []byte(`[{"id":"m1"}]`),
		ModelReferenceJSON: initialRef,
		ExtraModelIDsJSON:  []byte(`["e1"]`),
		ModelOverridesJSON: []byte(`[]`),
		AuthMode:           llm.AuthModeAPIKey,
		SecretCiphertext:   []byte("enc"),
		SecretHint:         "...1234",
		Enabled:            true,
		CreatedAt:          t0,
		UpdatedAt:          t0,
	})

	// Adding e2 fetches only e2 while preserving m1 and e1 contributions.
	p1, _, err := svc.UpdateProvider(ctx, llm.UpdateProviderInput{
		TenantID:          tenantID,
		ProviderID:        pid,
		ExpectedUpdatedAt: &t0,
		ModelSettings:     &llm.ModelSettings{ExtraModelIDs: []string{"e1", "e2"}},
	})
	if err != nil {
		t.Fatalf("add e2: %v", err)
	}
	if len(fetched) != 1 || len(fetched[0]) != 1 {
		t.Fatalf("expected single fetch for e2 only, got %+v", fetched)
	}
	if _, ok := fetched[0]["e2"]; !ok {
		t.Fatalf("expected e2 in wanted, got %+v", fetched[0])
	}
	if len(p1.Models) != 3 || *p1.Models[0].ContextWindow != 200000 || *p1.Models[1].ContextWindow != 100000 || *p1.Models[2].ContextWindow != 300000 {
		t.Fatalf("unexpected models after adding e2: %+v", p1.Models)
	}

	// Removing e1 performs zero fetches and prunes e1 contribution while keeping m1 and e2.
	p2, _, err := svc.UpdateProvider(ctx, llm.UpdateProviderInput{
		TenantID:          tenantID,
		ProviderID:        pid,
		ExpectedUpdatedAt: &p1.UpdatedAt,
		ModelSettings:     &llm.ModelSettings{ExtraModelIDs: []string{"e2"}},
	})
	if err != nil {
		t.Fatalf("remove e1: %v", err)
	}
	if len(fetched) != 1 {
		t.Fatalf("removing extra must not fetch reference, got %d fetches", len(fetched))
	}
	rec2, _ := st.get(tenantID, pid)
	ref2, err := domain.UnmarshalCatalogReference(rec2.ModelReferenceJSON)
	if err != nil {
		t.Fatal(err)
	}
	if _, stale := ref2.Contributions["e1"]; stale {
		t.Fatalf("removed extra e1 must be pruned from model_reference_json: %+v", ref2.Contributions)
	}
	if len(p2.Models) != 2 || *p2.Models[0].ContextWindow != 200000 || *p2.Models[1].ContextWindow != 300000 {
		t.Fatalf("unexpected models after removing e1: %+v", p2.Models)
	}
}

func TestRefreshInputValidationMatrix(t *testing.T) {
	t.Parallel()
	tenantID, actorID := uuid.NewV7(), uuid.NewV7()
	ctx := adminCtx(t, tenantID, actorID)
	st := newMemProviderStore()
	svc := newTestService(t, st, Dependencies{
		FetchUpstreamCatalog: func(context.Context, store.ProviderRecord) (domain.UpstreamCatalog, error) {
			return domain.UpstreamCatalog{}, nil
		},
		FetchModelReference: func(context.Context, map[string]struct{}, string) (domain.ReferenceResult, error) {
			return domain.ReferenceResult{}, nil
		},
	})
	pid := llm.NewProviderID()
	now := time.Now().UTC().Truncate(time.Microsecond)
	zero := time.Time{}

	cases := []struct {
		name      string
		in        llm.RefreshModelCatalogInput
		field     string
		violation string
	}{
		{
			name:      "invalid operation enum",
			in:        llm.RefreshModelCatalogInput{TenantID: tenantID, ProviderID: pid, Operation: "unknown"},
			field:     "operation",
			violation: apperr.ViolationInvalidEnum,
		},
		{
			name:      "control chars in models_dev_source",
			in:        llm.RefreshModelCatalogInput{TenantID: tenantID, ProviderID: pid, ModelsDevSource: "openai\n"},
			field:     "models_dev_source",
			violation: apperr.ViolationInvalidFormat,
		},
		{
			name:      "confirmation with discover rejected",
			in:        llm.RefreshModelCatalogInput{TenantID: tenantID, ProviderID: pid, Operation: llm.CatalogRefreshOperationDiscover, Confirmation: &llm.CatalogTakeoverConfirmation{PreviewToken: "t"}},
			field:     "confirmation",
			violation: apperr.ViolationNotAllowed,
		},
		{
			name:      "confirm_takeover missing confirmation",
			in:        llm.RefreshModelCatalogInput{TenantID: tenantID, ProviderID: pid, Operation: llm.CatalogRefreshOperationConfirmTakeover, ExpectedUpdatedAt: &now},
			field:     "confirmation",
			violation: apperr.ViolationRequired,
		},
		{
			name:      "confirm_takeover empty preview token",
			in:        llm.RefreshModelCatalogInput{TenantID: tenantID, ProviderID: pid, Operation: llm.CatalogRefreshOperationConfirmTakeover, ExpectedUpdatedAt: &now, Confirmation: &llm.CatalogTakeoverConfirmation{PreviewToken: "  "}},
			field:     "confirmation.preview_token",
			violation: apperr.ViolationRequired,
		},
		{
			name:      "confirm_takeover missing expected_updated_at",
			in:        llm.RefreshModelCatalogInput{TenantID: tenantID, ProviderID: pid, Operation: llm.CatalogRefreshOperationConfirmTakeover, Confirmation: &llm.CatalogTakeoverConfirmation{PreviewToken: "tkv1:abc"}},
			field:     "expected_updated_at",
			violation: apperr.ViolationRequired,
		},
		{
			name:      "confirm_takeover zero expected_updated_at",
			in:        llm.RefreshModelCatalogInput{TenantID: tenantID, ProviderID: pid, Operation: llm.CatalogRefreshOperationConfirmTakeover, ExpectedUpdatedAt: &zero, Confirmation: &llm.CatalogTakeoverConfirmation{PreviewToken: "tkv1:abc"}},
			field:     "expected_updated_at",
			violation: apperr.ViolationInvalidFormat,
		},
		{
			name:      "confirm_takeover invalid admission_mode",
			in:        llm.RefreshModelCatalogInput{TenantID: tenantID, ProviderID: pid, Operation: llm.CatalogRefreshOperationConfirmTakeover, ExpectedUpdatedAt: &now, Confirmation: &llm.CatalogTakeoverConfirmation{PreviewToken: "tkv1:abc", AdmissionMode: "bogus"}},
			field:     "confirmation.admission_mode",
			violation: apperr.ViolationInvalidEnum,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.RefreshModelCatalog(ctx, tc.in)
			apperrtest.RequireViolation(t, err, tc.field, tc.violation)
		})
	}
	if st.getCalls != 0 || st.resolutionCalls != 0 || st.updateCalls != 0 {
		t.Fatalf("validation failures must not touch store: get=%d res=%d upd=%d", st.getCalls, st.resolutionCalls, st.updateCalls)
	}
}
