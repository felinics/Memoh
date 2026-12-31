package integration_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	llmrequestsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1/llmrequestsv1connect"
	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	clientservice "github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/client"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const (
	testSecretKeyV1 = "2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"
	testSecretKeyV2 = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
)

type recordingMeteringHook struct {
	mu           sync.Mutex
	events       []spi.UsageEvent
	panicOnEvent bool
}

// Count the actual provider statements, including tenant reads batched with scope setup.
type providerQueryCounts struct {
	resolutions int
	updates     int
}

type unownedTarget struct{}

type proxyCatalogTransport struct {
	offline bool
}

type bindingWire struct {
	request llm.StreamRequest
}

func (h *recordingMeteringHook) RecordUsage(_ context.Context, ev spi.UsageEvent) {
	h.mu.Lock()
	h.events = append(h.events, ev)
	shouldPanic := h.panicOnEvent
	h.mu.Unlock()
	if shouldPanic {
		panic("simulated metering hook failure")
	}
}

func (h *recordingMeteringHook) snapshot() []spi.UsageEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]spi.UsageEvent, len(h.events))
	copy(out, h.events)
	return out
}

func TestLLMProvidersPGSecurityRLSConnectRPCAndKeyRotation(t *testing.T) {
	dbtest.RequirePostgres(t)
	testDB := sharedCluster.NewDatabase(t)
	rolePools := testDB.OpenRolePools(t)
	upstream := newMockResponsesProbeServer(t, nil)

	cursorKR, err := crypto.NewKeyringFromSecret("v1", testSecretKeyV1, nil)
	if err != nil {
		t.Fatalf("NewKeyringFromSecret(cursor): %v", err)
	}
	sealer, err := pagination.NewSealer(cursorKR)
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}

	var tick atomic.Int64
	baseTime := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	nextClock := func() time.Time {
		return baseTime.Add(time.Duration(tick.Add(1)) * time.Second)
	}

	metering := &recordingMeteringHook{}
	cfgV1 := agentsession.DefaultConfig()
	cfgV1.SecretEncryptionKeyID = "v1"
	cfgV1.SecretEncryptionKey = config.NewSecret(testSecretKeyV1)
	cfgV1.AllowInsecureCustomBaseURL = true

	modV1 := agentsession.New(cfgV1, agentsession.Dependencies{
		Pool:         rolePools.App,
		CursorSealer: sealer,
		HTTPClient:   upstream.Client(),
		Now:          nextClock,
		Extension:    spi.Extension{Metering: metering},
	})

	tenantA := uuid.NewV7()
	tenantB := uuid.NewV7()
	rpcURL, rpcClient := mountProviderServiceTestServer(t, modV1)
	cli := llmrequestsv1connect.NewLlmProviderServiceClient(rpckit.NewClient(rpcClient, rpcURL))

	ctxA := withTestTenantHeader(t.Context(), tenantA)
	ctxB := withTestTenantHeader(t.Context(), tenantB)

	// 1. Create provider in Tenant A with explicit 1:N model catalog and verify response never contains raw secret.
	const initialRawKey = "sk-live-secret-value-9876"
	createResp, err := cli.CreateProvider(ctxA, &llmrequestsv1.CreateProviderRequest{
		DisplayName: "Responses Primary",
		ProtocolConfig: &llmrequestsv1.CreateProviderRequest_Responses{
			Responses: &llmrequestsv1.ResponsesProviderConfig{
				BaseUrl:      upstream.URL + "/v1",
				DefaultModel: "gpt-5.2",
			},
		},
		Models: []*llmrequestsv1.ModelSpec{
			{
				Id:                "gpt-5.2",
				DisplayName:       "GPT 5.2",
				ContextWindow:     new(int64(200000)),
				MaxOutputTokens:   new(int64(16384)),
				SupportsTools:     new(true),
				SupportsReasoning: new(true),
			},
		},
		ApiKey: initialRawKey,
	})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	pA := createResp.GetProvider()
	if pA.GetResponses() == nil ||
		!pA.GetHasSecret() || pA.GetSecretHint() != "...9876" || strings.Contains(pA.String(), initialRawKey) ||
		pA.GetAuthMode() != llmrequestsv1.AuthMode_AUTH_MODE_API_KEY ||
		len(pA.GetModels()) != 1 || pA.GetModels()[0].GetId() != "gpt-5.2" ||
		pA.GetModels()[0].GetContextWindow() != 200000 ||
		pA.GetCapabilities().GetSupportsContinuation() ||
		pA.GetCapabilities().GetSupportsStore() || !pA.GetCapabilities().GetSupportsEncryptedReasoning() ||
		!pA.GetCapabilities().GetSupportsDeveloperRole() {
		t.Fatalf("unexpected created provider projection: %+v", pA)
	}

	// 2. Verify FORCE RLS across tenants via ConnectRPC.
	if _, getErr := cli.GetProvider(ctxB, &llmrequestsv1.GetProviderRequest{ProviderId: pA.GetId()}); connect.CodeOf(getErr) != connect.CodeNotFound {
		t.Fatalf("cross-tenant GetProvider code = %v, want NotFound (%v)", connect.CodeOf(getErr), getErr)
	}
	listB, err := cli.ListProviders(ctxB, &llmrequestsv1.ListProvidersRequest{PageSize: 10})
	if err != nil || len(listB.GetItems()) != 0 {
		t.Fatalf("cross-tenant ListProviders = (%d, %v), want empty", len(listB.GetItems()), err)
	}

	// 3. Verify 6-role DB privilege matrix (app_tenant, worker, admin_ro, system_ro, admin_rw, migrator below).
	verifyProviderRolePrivileges(t, testDB, rolePools, cfgV1, tenantA, tenantB, pA.GetId(), initialRawKey)

	// 4. Verify UpdateProvider semantics (omit preserves, tenant-scoped unique display_name, protocol immutable, conflict rejected).
	verifyUpdateSemantics(ctxA, t, tenantB, cli, pA.GetId(), upstream.URL+"/v1")

	// 5. ProbeProvider succeeds and invokes UsageMeteringHook cleanly even when hook panics;
	// truncated SSE stream fails ProbeProvider cleanly with stream_truncated.
	metering.panicOnEvent = true
	probeResp, err := cli.ProbeProvider(ctxA, &llmrequestsv1.ProbeProviderRequest{ProviderId: pA.GetId()})
	if err != nil || !probeResp.GetOk() || probeResp.GetModel() != "gpt-5.2" {
		t.Fatalf("ProbeProvider failed: resp=%+v err=%v", probeResp, err)
	}
	if len(metering.snapshot()) == 0 || metering.snapshot()[0].Operation != spi.OperationProbe {
		t.Fatalf("expected recorded probe usage event, got %+v", metering.snapshot())
	}

	truncProv, err := cli.CreateProvider(ctxA, &llmrequestsv1.CreateProviderRequest{
		DisplayName: "Truncated Upstream",
		ProtocolConfig: &llmrequestsv1.CreateProviderRequest_Responses{
			Responses: &llmrequestsv1.ResponsesProviderConfig{
				BaseUrl:      upstream.URL + "/trunc",
				DefaultModel: "gpt-5.2",
			},
		},
		ApiKey: initialRawKey,
	})
	if err != nil {
		t.Fatalf("CreateProvider(truncated): %v", err)
	}
	truncProbe, err := cli.ProbeProvider(ctxA, &llmrequestsv1.ProbeProviderRequest{ProviderId: truncProv.GetProvider().GetId()})
	if err != nil || truncProbe.GetOk() || !strings.Contains(truncProbe.GetMessage(), "stream_truncated") {
		t.Fatalf("expected truncated ProbeProvider to return ok=false with stream_truncated, got resp=%+v err=%v", truncProbe, err)
	}
	// Compare full durations because the RPC rounds sub-millisecond observations down to zero.
	truncID, err := llm.ParseProviderID(truncProv.GetProvider().GetId())
	if err != nil {
		t.Fatal(err)
	}
	admin := modelAdmin(t.Context(), tenantA)
	before := len(metering.snapshot())
	failed, err := modV1.Providers().ProbeProvider(admin, llm.ProbeProviderInput{TenantID: tenantA, ProviderID: truncID})
	if evs := metering.snapshot()[before:]; err != nil || failed.OK || len(evs) != 1 || evs[0].TTFT <= 0 || failed.TTFT != evs[0].TTFT {
		t.Fatalf("truncated probe should retain the observed TTFT: result=%+v err=%v events=%+v", failed, err, evs)
	}
	if _, delErr := cli.DeleteProvider(ctxA, &llmrequestsv1.DeleteProviderRequest{ProviderId: truncProv.GetProvider().GetId()}); delErr != nil {
		t.Fatalf("DeleteProvider(truncated): %v", delErr)
	}

	// 6. The same recorder observes probes and streams, including caller errors.
	providerID, err := llm.ParseProviderID(pA.GetId())
	if err != nil {
		t.Fatalf("ParseProviderID: %v", err)
	}
	before = len(metering.snapshot())
	boundSmall, bindErr := modV1.Client().BindModel(admin, tenantA, providerID, "")
	if bindErr != nil || boundSmall == nil || len(metering.snapshot()) != before {
		t.Fatalf("small default model should be eligible for execution without metering: (%+v, %v)", boundSmall, bindErr)
	}
	model := pA.GetModels()[0]
	if _, err = cli.UpdateProvider(ctxA, &llmrequestsv1.UpdateProviderRequest{
		ProviderId: pA.GetId(),
		ModelSettings: &llmrequestsv1.ModelSettings{
			ModelOverrides: []*llmrequestsv1.ModelOverrideRule{{
				Pattern: model.GetId(),
				Literal: true,
				Set:     &llmrequestsv1.ModelOverrideSet{ContextWindow: new(int64(256000))},
			}},
		},
	}); err != nil {
		t.Fatalf("update execution window: %v", err)
	}
	consumerStopErr := errors.New("caller aborted stream")
	_, abortErr := modV1.Client().Stream(admin, llm.StreamRequest{
		TenantID:   tenantA,
		ProviderID: providerID,
		Input:      []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "ping"}},
	}, func(llm.StreamEvent) error { return consumerStopErr })
	if !errors.Is(abortErr, consumerStopErr) {
		t.Fatalf("expected consumer callback error verbatim, got %v", abortErr)
	}
	if evs := metering.snapshot()[before:]; len(evs) != 1 || evs[0].Operation != spi.OperationStream ||
		evs[0].ErrorCode != llm.CodeConsumerAborted || evs[0].StatusCode != 0 || evs[0].TTFT <= 0 {
		t.Fatalf("expected a consumer_aborted stream event with TTFT>0, got %+v", evs)
	}

	// Consumer callback returning a domain *apperr.Error must still attribute metering as CodeConsumerAborted
	// while returning the caller's original *apperr.Error verbatim.
	callerAppErr := apperr.New(apperr.KindConflict, "caller.local_state_conflict", "caller stopped")
	_, appAbortErr := modV1.Client().Stream(admin, llm.StreamRequest{
		TenantID:   tenantA,
		ProviderID: providerID,
		Input:      []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "ping"}},
	}, func(llm.StreamEvent) error { return callerAppErr })
	if !errors.Is(appAbortErr, callerAppErr) {
		t.Fatalf("expected caller *apperr.Error verbatim, got %v", appAbortErr)
	}
	if evs := metering.snapshot()[before:]; len(evs) != 2 || evs[1].ErrorCode != llm.CodeConsumerAborted || evs[1].StatusCode != 0 || evs[1].TTFT <= 0 {
		t.Fatalf("expected *apperr.Error consumer abort to record CodeConsumerAborted, got %+v", evs)
	}

	// Verify base_url rejects query parameters / URL fragments and missing protocol_config is rejected.
	for _, badURL := range []string{upstream.URL + "/v1?key=leak", upstream.URL + "/v1#frag"} {
		if _, badURLErr := cli.CreateProvider(ctxA, &llmrequestsv1.CreateProviderRequest{
			DisplayName: "Bad BaseURL",
			ProtocolConfig: &llmrequestsv1.CreateProviderRequest_Responses{
				Responses: &llmrequestsv1.ResponsesProviderConfig{BaseUrl: badURL, DefaultModel: "gpt-5.2"},
			},
		}); connect.CodeOf(badURLErr) != connect.CodeInvalidArgument {
			t.Fatalf("base_url %q: expected InvalidArgument, got %v (%v)", badURL, connect.CodeOf(badURLErr), badURLErr)
		}
	}
	if _, missingProtocolErr := cli.CreateProvider(ctxA, &llmrequestsv1.CreateProviderRequest{
		DisplayName: "Missing Protocol Branch",
	}); connect.CodeOf(missingProtocolErr) != connect.CodeInvalidArgument {
		t.Fatalf("missing protocol_config: expected InvalidArgument, got %v (%v)", connect.CodeOf(missingProtocolErr), missingProtocolErr)
	}

	// 7. Key rotation v1 -> v2 seamlessly decrypts v1-sealed row for Client.Stream.
	cfgV2 := cfgV1
	cfgV2.SecretEncryptionKeyID = "v2"
	cfgV2.SecretEncryptionKey = config.NewSecret(testSecretKeyV2)
	cfgV2.PreviousSecretEncryptionKeys = map[string]config.Secret{"v1": config.NewSecret(testSecretKeyV1)}
	modV2 := agentsession.New(cfgV2, agentsession.Dependencies{
		Pool:         rolePools.App,
		CursorSealer: sealer,
		HTTPClient:   upstream.Client(),
	})
	streamRes, err := modV2.Client().Stream(admin, llm.StreamRequest{
		TenantID:   tenantA,
		ProviderID: providerID,
		Input:      []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "ping"}},
	}, nil)
	if err != nil || streamRes.Usage.TotalTokens == nil || *streamRes.Usage.TotalTokens != 5 {
		t.Fatalf("rotated keyring Stream failed: res=%+v err=%v", streamRes, err)
	}

	// 8. Cross-tenant AAD tamper check & DB CHECK constraint matrix (secret_shape, auth_state, acp_shape, oauth).
	verifyCrossTenantAADTampering(t, testDB, modV1, tenantB, pA.GetId(), upstream.URL+"/v1")
	verifyProviderDBConstraints(t, testDB, rolePools.App, tenantA)

	// 9. Polymorphic ACP + keyless custom HTTP + 1:N catalog + bidirectional keyset pagination + clear_secret/disable + Goose Down -> Up reversibility.
	verifyPolymorphicACPAndKeylessProviders(ctxA, t, cli, upstream.URL)
	verifyPaginationAndCleanup(ctxA, t, cli, pA.GetId())
	verifyMigrationDownUp(t, testDB)
	verifyPostMigrationSmoke(ctxA, t, cli, upstream.URL+"/v1")
}

func verifyUpdateSemantics(
	ctxA context.Context,
	t *testing.T,
	tenantB uuid.UUID,
	cli llmrequestsv1connect.LlmProviderServiceClient,
	providerID string,
	baseURL string,
) {
	t.Helper()
	ctxB := withTestTenantHeader(ctxA, tenantB)

	updated, err := cli.UpdateProvider(ctxA, &llmrequestsv1.UpdateProviderRequest{
		ProviderId:  providerID,
		DisplayName: new("Responses Renamed"),
	})
	if err != nil || !updated.GetProvider().GetHasSecret() || updated.GetProvider().GetSecretHint() != "...9876" {
		t.Fatalf("UpdateProvider(omit api_key) did not preserve secret: resp=%+v err=%v", updated, err)
	}
	// Case-insensitive trimmed duplicate display_name in same tenant must fail with AlreadyExists,
	// whereas another tenant can freely use the same display_name.
	if _, dupErr := cli.CreateProvider(ctxA, &llmrequestsv1.CreateProviderRequest{
		DisplayName: "  responses renamed  ",
		ProtocolConfig: &llmrequestsv1.CreateProviderRequest_Responses{
			Responses: &llmrequestsv1.ResponsesProviderConfig{BaseUrl: baseURL, DefaultModel: "gpt-5.2"},
		},
		Enabled: new(false),
	}); connect.CodeOf(dupErr) != connect.CodeAlreadyExists {
		t.Fatalf("expected AlreadyExists for case-insensitive duplicate display_name in same tenant, got %v (%v)", connect.CodeOf(dupErr), dupErr)
	}
	dupOtherTenant, err := cli.CreateProvider(ctxB, &llmrequestsv1.CreateProviderRequest{
		DisplayName: "Responses Renamed",
		ProtocolConfig: &llmrequestsv1.CreateProviderRequest_Responses{
			Responses: &llmrequestsv1.ResponsesProviderConfig{BaseUrl: baseURL, DefaultModel: "gpt-5.2"},
		},
		Enabled: new(false),
	})
	if err != nil {
		t.Fatalf("same display_name in another tenant must succeed: %v", err)
	}
	if _, delErr := cli.DeleteProvider(ctxB, &llmrequestsv1.DeleteProviderRequest{ProviderId: dupOtherTenant.GetProvider().GetId()}); delErr != nil {
		t.Fatalf("cleanup cross-tenant same-name provider: %v", delErr)
	}

	wsUpdated, err := cli.UpdateProvider(ctxA, &llmrequestsv1.UpdateProviderRequest{
		ProviderId: providerID,
		ApiKey:     new("   "),
	})
	if err != nil || !wsUpdated.GetProvider().GetHasSecret() || wsUpdated.GetProvider().GetSecretHint() != "...9876" {
		t.Fatalf("UpdateProvider(whitespace api_key) did not preserve secret: resp=%+v err=%v", wsUpdated, err)
	}
	if _, err := cli.UpdateProvider(ctxA, &llmrequestsv1.UpdateProviderRequest{
		ProviderId: providerID,
		ProtocolConfig: &llmrequestsv1.UpdateProviderRequest_Messages{
			Messages: &llmrequestsv1.MessagesProviderConfig{DefaultModel: "claude-sonnet-4-5"},
		},
	}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("expected InvalidArgument when mutating protocol, got %v (%v)", connect.CodeOf(err), err)
	}
	if _, err := cli.UpdateProvider(ctxA, &llmrequestsv1.UpdateProviderRequest{
		ProviderId:  providerID,
		ApiKey:      new("sk-conflict"),
		ClearSecret: true,
	}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("expected InvalidArgument when combining api_key and clear_secret, got %v", err)
	}
}

func verifyProviderRolePrivileges(
	t *testing.T,
	testDB *dbtest.TestDatabase,
	rolePools dbtest.RolePools,
	cfg agentsession.Config,
	tenantA, tenantB uuid.UUID,
	providerIDStr, rawSecret string,
) {
	t.Helper()
	ctx := t.Context()

	superConn, err := pgx.Connect(ctx, testDB.Superuser)
	if err != nil {
		t.Fatalf("connect superuser: %v", err)
	}
	t.Cleanup(func() { _ = superConn.Close(context.WithoutCancel(ctx)) })

	var ct []byte
	if qErr := superConn.QueryRow(ctx, `SELECT secret_ciphertext FROM public.llm_providers LIMIT 1`).Scan(&ct); qErr != nil {
		t.Fatalf("superuser read secret_ciphertext: %v", qErr)
	}
	if len(ct) == 0 || strings.Contains(string(ct), rawSecret) {
		t.Fatalf("expected encrypted ciphertext not containing plaintext, got %q", string(ct))
	}

	providerID, err := llm.ParseProviderID(providerIDStr)
	if err != nil {
		t.Fatalf("ParseProviderID(worker check): %v", err)
	}
	workerMod := agentsession.New(cfg, agentsession.Dependencies{Pool: rolePools.Worker})
	if got, getErr := workerMod.Providers().GetProvider(modelAdmin(ctx, tenantA), tenantA, providerID); getErr != nil || got.ID != providerID {
		t.Fatalf("role_worker own-tenant GetProvider failed: got=%+v err=%v", got, getErr)
	}
	if _, getErr := workerMod.Providers().GetProvider(modelAdmin(ctx, tenantB), tenantB, providerID); getErr == nil || !strings.Contains(getErr.Error(), llm.CodeProviderNotFound) {
		t.Fatalf("role_worker cross-tenant FORCE RLS expected %s, got %v", llm.CodeProviderNotFound, getErr)
	}
	// role_worker holds SELECT-only privileges on public.llm_providers (least privilege).
	for _, tc := range []struct {
		name string
		sql  string
		args []any
	}{
		{
			name: "INSERT",
			sql:  `INSERT INTO public.llm_providers (id, tenant_id, display_name, protocol, auth_mode, config_json) VALUES ($1,$2,'worker-denied','responses','none','{"base_url":"https://example.com"}')`,
			args: []any{uuid.NewV7(), tenantA},
		},
		{
			name: "UPDATE",
			sql:  `UPDATE public.llm_providers SET enabled = false WHERE id = $1`,
			args: []any{providerID.UUID()},
		},
		{
			name: "DELETE",
			sql:  `DELETE FROM public.llm_providers WHERE id = $1`,
			args: []any{providerID.UUID()},
		},
	} {
		wTx, beginErr := rolePools.Worker.RawPool().Begin(ctx)
		if beginErr != nil {
			t.Fatalf("role_worker begin %s tx: %v", tc.name, beginErr)
		}
		_, _ = wTx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantA.String())
		_, execErr := wTx.Exec(ctx, tc.sql, tc.args...)
		_ = wTx.Rollback(ctx)
		if !isPGInsufficientPrivilege(execErr) {
			t.Fatalf("role_worker %s llm_providers err = %v, want PG 42501", tc.name, execErr)
		}
	}

	var safeCount int64
	if qErr := rolePools.AdminRO.RawPool().QueryRow(ctx, `SELECT count(id) FROM public.llm_providers WHERE protocol = 'responses' AND auth_mode = 'api_key' AND jsonb_array_length(models_json) = 1`).Scan(&safeCount); qErr != nil || safeCount != 1 {
		t.Fatalf("role_admin_ro safe SELECT failed: count=%d err=%v", safeCount, qErr)
	}
	var leaked []byte
	if qErr := rolePools.AdminRO.RawPool().QueryRow(ctx, `SELECT secret_ciphertext FROM public.llm_providers LIMIT 1`).Scan(&leaked); !isPGInsufficientPrivilege(qErr) {
		t.Fatalf("expected role_admin_ro secret_ciphertext SELECT to fail with 42501, got %v", qErr)
	}

	sysTx, err := superConn.Begin(ctx)
	if err != nil {
		t.Fatalf("begin system_ro tx: %v", err)
	}
	defer func() { _ = sysTx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := sysTx.Exec(ctx, `SET LOCAL ROLE role_system_ro`); err != nil {
		t.Fatalf("SET LOCAL ROLE role_system_ro: %v", err)
	}
	var sysProtocol string
	var sysHint string
	if err := sysTx.QueryRow(ctx, `SELECT protocol, secret_hint FROM public.llm_providers LIMIT 1`).Scan(&sysProtocol, &sysHint); err != nil || sysProtocol != string(llm.ProtocolResponses) || sysHint != "...9876" {
		t.Fatalf("role_system_ro safe SELECT failed: protocol=%q hint=%q err=%v", sysProtocol, sysHint, err)
	}
	if err := sysTx.QueryRow(ctx, `SELECT secret_ciphertext FROM public.llm_providers LIMIT 1`).Scan(&leaked); !isPGInsufficientPrivilege(err) {
		t.Fatalf("expected role_system_ro secret_ciphertext SELECT to fail with 42501, got %v", err)
	}

	var rwCount int64
	if err := rolePools.AdminRW.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.llm_providers`).Scan(&rwCount); !isPGInsufficientPrivilege(err) {
		t.Fatalf("expected role_admin_rw SELECT to fail with 42501, got count=%d err=%v", rwCount, err)
	}
}

func verifyCrossTenantAADTampering(
	t *testing.T,
	testDB *dbtest.TestDatabase,
	mod *agentsession.Module,
	tenantB uuid.UUID,
	sourceProviderID, baseURL string,
) {
	t.Helper()
	ctx := modelAdmin(t.Context(), tenantB)

	srcID, err := llm.ParseProviderID(sourceProviderID)
	if err != nil {
		t.Fatalf("ParseProviderID(source): %v", err)
	}
	bProv, err := mod.Providers().CreateProvider(ctx, llm.CreateProviderInput{
		TenantID:    tenantB,
		DisplayName: "Tenant B Target",
		Config:      llm.ResponsesConfig{BaseURL: baseURL, DefaultModel: "gpt-5.2"},
		Secret:      crypto.NewBearer("sk-tenant-b-valid-0001"),
	})
	if err != nil {
		t.Fatalf("CreateProvider(tenantB): %v", err)
	}

	superConn, err := pgx.Connect(ctx, testDB.Superuser)
	if err != nil {
		t.Fatalf("connect superuser: %v", err)
	}
	t.Cleanup(func() { _ = superConn.Close(context.WithoutCancel(ctx)) })

	if _, err := superConn.Exec(
		ctx,
		`UPDATE public.llm_providers AS dst
		 SET secret_ciphertext = src.secret_ciphertext, secret_hint = src.secret_hint
		 FROM public.llm_providers AS src
		 WHERE src.id = $1 AND dst.id = $2`,
		srcID.UUID(),
		bProv.ID.UUID(),
	); err != nil {
		t.Fatalf("tamper copy ciphertext: %v", err)
	}
	if _, err := mod.Client().Stream(ctx, llm.StreamRequest{
		TenantID:   tenantB,
		ProviderID: bProv.ID,
		Input:      []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "hi"}},
	}, nil); err == nil || !strings.Contains(err.Error(), llm.CodeProviderStoreFailed) {
		t.Fatalf("expected AAD tamper decryption failure (%s), got %v", llm.CodeProviderStoreFailed, err)
	}
	if err := mod.Providers().DeleteProvider(ctx, tenantB, bProv.ID); err != nil {
		t.Fatalf("cleanup tenantB provider: %v", err)
	}
}

func verifyPaginationAndCleanup(
	ctx context.Context,
	t *testing.T,
	cli llmrequestsv1connect.LlmProviderServiceClient,
	firstID string,
) {
	t.Helper()

	p2, err := cli.CreateProvider(ctx, &llmrequestsv1.CreateProviderRequest{
		DisplayName: "Messages Secondary",
		ProtocolConfig: &llmrequestsv1.CreateProviderRequest_Messages{
			Messages: &llmrequestsv1.MessagesProviderConfig{DefaultModel: "claude-sonnet-4-5"},
		},
		Enabled: new(false),
	})
	if err != nil {
		t.Fatalf("CreateProvider(messages): %v", err)
	}
	p3, err := cli.CreateProvider(ctx, &llmrequestsv1.CreateProviderRequest{
		DisplayName: "Gemini Interactions Tertiary",
		ProtocolConfig: &llmrequestsv1.CreateProviderRequest_GeminiInteractions{
			GeminiInteractions: &llmrequestsv1.GeminiInteractionsProviderConfig{
				DefaultModel: "gemini-2.5-flash",
			},
		},
		Enabled: new(false),
	})
	if err != nil {
		t.Fatalf("CreateProvider(gemini_interactions): %v", err)
	}

	page1, err := cli.ListProviders(ctx, &llmrequestsv1.ListProvidersRequest{PageSize: 2})
	if err != nil || len(page1.GetItems()) != 2 || page1.GetNextPageToken() == "" || page1.GetPrevPageToken() != "" {
		t.Fatalf("unexpected page1: len=%d next=%q prev=%q err=%v", len(page1.GetItems()), page1.GetNextPageToken(), page1.GetPrevPageToken(), err)
	}
	// Mutating a non-key attribute must preserve the partition at the cursor.
	if _, renameErr := cli.UpdateProvider(ctx, &llmrequestsv1.UpdateProviderRequest{
		ProviderId: firstID, DisplayName: new("Renamed after first page"),
	}); renameErr != nil {
		t.Fatal(renameErr)
	}
	page2, err := cli.ListProviders(ctx, &llmrequestsv1.ListProvidersRequest{PageSize: 2, PageToken: page1.GetNextPageToken()})
	if err != nil || len(page2.GetItems()) != 1 || page2.GetNextPageToken() != "" || page2.GetPrevPageToken() == "" {
		t.Fatalf("unexpected page2: len=%d next=%q prev=%q err=%v", len(page2.GetItems()), page2.GetNextPageToken(), page2.GetPrevPageToken(), err)
	}
	backTo1, err := cli.ListProviders(ctx, &llmrequestsv1.ListProvidersRequest{PageSize: 2, PageToken: page2.GetPrevPageToken()})
	if err != nil || len(backTo1.GetItems()) != 2 || backTo1.GetItems()[0].GetId() != page1.GetItems()[0].GetId() {
		t.Fatalf("backward pagination mismatch: got=%+v err=%v", backTo1.GetItems(), err)
	}

	for i, item := range page1.GetItems() {
		if item.GetId() != backTo1.GetItems()[i].GetId() {
			t.Fatal("backward traversal changed page order")
		}
	}
	remaining := map[string]bool{firstID: true, p2.GetProvider().GetId(): true, p3.GetProvider().GetId(): true}
	items := slices.Concat(page1.GetItems(), page2.GetItems())
	for i, item := range items {
		if !remaining[item.GetId()] || item.GetHasSecret() != (item.GetSecretHint() != "") {
			t.Fatal("unexpected ID or inconsistent projection")
		}
		delete(remaining, item.GetId())
		if i == 0 {
			continue
		}
		prev := items[i-1]
		order := prev.GetCreatedAt().AsTime().Compare(item.GetCreatedAt().AsTime())
		if order < 0 || order == 0 && prev.GetId() <= item.GetId() {
			t.Fatal("pages are not strictly descending by creation time and ID")
		}
	}

	// Clearing secret on an enabled api_key provider must be rejected with FailedPrecondition,
	// whereas ClearSecret + Enabled=false succeeds atomically.
	if _, clearErr := cli.UpdateProvider(ctx, &llmrequestsv1.UpdateProviderRequest{
		ProviderId:  firstID,
		ClearSecret: true,
	}); connect.CodeOf(clearErr) != connect.CodeFailedPrecondition {
		t.Fatalf("expected FailedPrecondition clearing secret on enabled api_key provider, got %v (%v)", connect.CodeOf(clearErr), clearErr)
	}
	cleared, err := cli.UpdateProvider(ctx, &llmrequestsv1.UpdateProviderRequest{
		ProviderId:  firstID,
		ClearSecret: true,
		Enabled:     new(false),
	})
	if err != nil || cleared.GetProvider().GetHasSecret() || cleared.GetProvider().GetSecretHint() != "" || cleared.GetProvider().GetEnabled() {
		t.Fatalf("expected cleared disabled provider, got resp=%+v err=%v", cleared, err)
	}
	for _, id := range []string{firstID, p2.GetProvider().GetId(), p3.GetProvider().GetId()} {
		if _, delErr := cli.DeleteProvider(ctx, &llmrequestsv1.DeleteProviderRequest{ProviderId: id}); delErr != nil {
			t.Fatalf("DeleteProvider(%s): %v", id, delErr)
		}
	}
}

func verifyPolymorphicACPAndKeylessProviders(
	ctx context.Context,
	t *testing.T,
	cli llmrequestsv1connect.LlmProviderServiceClient,
	upstreamURL string,
) {
	t.Helper()

	// 1. Create ACP provider in the same table; defaults to AuthModeNone and TransportDeviceACP.
	acpResp, err := cli.CreateProvider(ctx, &llmrequestsv1.CreateProviderRequest{
		DisplayName: "Local AGY ACP",
		ProtocolConfig: &llmrequestsv1.CreateProviderRequest_Acp{
			Acp: &llmrequestsv1.AcpProviderConfig{
				EnvironmentId:          "env-macbook",
				Command:                "agy",
				Args:                   []string{"--acp"},
				DefaultConfigOverrides: map[string]string{"model": "gemini-4-neon"},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateProvider(ACP): %v", err)
	}
	acpP := acpResp.GetProvider()
	if acpP.GetAcp() == nil ||
		acpP.GetAuthMode() != llmrequestsv1.AuthMode_AUTH_MODE_NONE ||
		acpP.GetCapabilities().GetTransport() != llmrequestsv1.ProviderTransport_PROVIDER_TRANSPORT_DEVICE_ACP ||
		!acpP.GetCapabilities().GetSupportsContinuation() {
		t.Fatalf("unexpected ACP provider projection: %+v", acpP)
	}
	// ListProviders filters cleanly by PROTOCOL_ACP.
	acpList, err := cli.ListProviders(ctx, &llmrequestsv1.ListProvidersRequest{
		Protocol: llmrequestsv1.Protocol_PROTOCOL_ACP,
		PageSize: 10,
	})
	if err != nil || len(acpList.GetItems()) != 1 || acpList.GetItems()[0].GetId() != acpP.GetId() {
		t.Fatalf("ListProviders(PROTOCOL_ACP) = (%+v, %v)", acpList.GetItems(), err)
	}
	// HTTP ProbeProvider rejects ACP with FailedPrecondition (CodeTransportUnsupported).
	if _, probeErr := cli.ProbeProvider(ctx, &llmrequestsv1.ProbeProviderRequest{ProviderId: acpP.GetId()}); connect.CodeOf(probeErr) != connect.CodeFailedPrecondition {
		t.Fatalf("ProbeProvider(ACP) code = %v (%v), want FailedPrecondition", connect.CodeOf(probeErr), probeErr)
	}
	// Mutating ACP environment_id is forbidden, while updating cached_config_options with the same launch identity succeeds.
	if _, envErr := cli.UpdateProvider(ctx, &llmrequestsv1.UpdateProviderRequest{
		ProviderId: acpP.GetId(),
		ProtocolConfig: &llmrequestsv1.UpdateProviderRequest_Acp{
			Acp: &llmrequestsv1.AcpProviderConfig{EnvironmentId: "env-other", Command: "agy"},
		},
	}); connect.CodeOf(envErr) != connect.CodeInvalidArgument {
		t.Fatalf("mutating ACP environment_id code = %v (%v), want InvalidArgument", connect.CodeOf(envErr), envErr)
	}
	updatedACP, err := cli.UpdateProvider(ctx, &llmrequestsv1.UpdateProviderRequest{
		ProviderId: acpP.GetId(),
		ProtocolConfig: &llmrequestsv1.UpdateProviderRequest_Acp{
			Acp: &llmrequestsv1.AcpProviderConfig{
				EnvironmentId: "env-macbook",
				Command:       "agy",
				Args:          []string{"--acp"},
				CachedConfigOptions: []*llmrequestsv1.AcpConfigOption{
					{Id: "model", Name: "Model", CurrentValue: "gemini-4-neon", Choices: []*llmrequestsv1.AcpConfigChoice{{Value: "gemini-4-neon", Name: "Neon"}}},
				},
			},
		},
	})
	if err != nil || len(updatedACP.GetProvider().GetAcp().GetCachedConfigOptions()) != 1 {
		t.Fatalf("UpdateProvider(ACP cached_config_options) = (%+v, %v)", updatedACP, err)
	}

	// 2. A custom DeepSeek Responses gateway can run without an Authorization header.
	keylessResp, err := cli.CreateProvider(ctx, &llmrequestsv1.CreateProviderRequest{
		DisplayName: "Keyless Local Gateway",
		ProtocolConfig: &llmrequestsv1.CreateProviderRequest_DeepSeekResponses{
			DeepSeekResponses: &llmrequestsv1.DeepSeekResponsesProviderConfig{
				BaseUrl:      upstreamURL + "/keyless",
				DefaultModel: "local-llm",
			},
		},
		AuthMode: llmrequestsv1.AuthMode_AUTH_MODE_NONE,
		Models: []*llmrequestsv1.ModelSpec{{
			Id:            "local-llm",
			ContextWindow: new(int64(32768)),
			Effort:        &llmrequestsv1.ModelEffort{SupportedLevels: []string{"low"}, DefaultLevel: "low"},
		}},
	})
	if err != nil || keylessResp.GetProvider().GetHasSecret() ||
		keylessResp.GetProvider().GetDeepSeekResponses().GetBaseUrl() != upstreamURL+"/keyless" ||
		keylessResp.GetProvider().GetDeepSeekResponses().GetDefaultModel() != "local-llm" ||
		len(keylessResp.GetProvider().GetModels()) != 1 || keylessResp.GetProvider().GetModels()[0].GetContextWindow() != 32768 ||
		keylessResp.GetProvider().GetCapabilities().GetSupportsContinuation() ||
		keylessResp.GetProvider().GetCapabilities().GetSupportsStore() ||
		keylessResp.GetProvider().GetCapabilities().GetSupportsEncryptedReasoning() ||
		!keylessResp.GetProvider().GetCapabilities().GetSupportsDeveloperRole() {
		t.Fatalf("CreateProvider(keyless): resp=%+v err=%v", keylessResp, err)
	}
	keylessProbe, err := cli.ProbeProvider(ctx, &llmrequestsv1.ProbeProviderRequest{ProviderId: keylessResp.GetProvider().GetId()})
	if err != nil || !keylessProbe.GetOk() || keylessProbe.GetModel() != "local-llm" {
		t.Fatalf("ProbeProvider(keyless) failed: resp=%+v err=%v", keylessProbe, err)
	}
	// Unlisted model override against non-empty catalog is rejected.
	if _, err := cli.ProbeProvider(ctx, &llmrequestsv1.ProbeProviderRequest{
		ProviderId: keylessResp.GetProvider().GetId(),
		Model:      new("not-in-catalog"),
	}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("ProbeProvider(unlisted model) code = %v (%v), want InvalidArgument", connect.CodeOf(err), err)
	}
	// Clear the model catalog explicitly.
	if _, err := cli.UpdateProvider(ctx, &llmrequestsv1.UpdateProviderRequest{
		ProviderId: keylessResp.GetProvider().GetId(),
		CatalogAdmission: &llmrequestsv1.CatalogAdmissionChange{
			Mode: llmrequestsv1.CatalogAdmissionMode_CATALOG_ADMISSION_MODE_OPEN,
		},
	}); err != nil {
		t.Fatalf("UpdateProvider(clear catalog): %v", err)
	}
	// Transition none -> api_key requires supplying a key, and api_key -> none requires explicit clear_secret (never silent deletion).
	if _, err := cli.UpdateProvider(ctx, &llmrequestsv1.UpdateProviderRequest{
		ProviderId: keylessResp.GetProvider().GetId(),
		AuthMode:   llmrequestsv1.AuthMode_AUTH_MODE_API_KEY.Enum(),
	}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("none->api_key without key code = %v (%v), want FailedPrecondition", connect.CodeOf(err), err)
	}
	if _, err := cli.UpdateProvider(ctx, &llmrequestsv1.UpdateProviderRequest{
		ProviderId: keylessResp.GetProvider().GetId(),
		AuthMode:   llmrequestsv1.AuthMode_AUTH_MODE_API_KEY.Enum(),
		ApiKey:     new("sk-switched-mode-4321"),
	}); err != nil {
		t.Fatalf("none->api_key with key failed: %v", err)
	}
	if _, err := cli.UpdateProvider(ctx, &llmrequestsv1.UpdateProviderRequest{
		ProviderId: keylessResp.GetProvider().GetId(),
		AuthMode:   llmrequestsv1.AuthMode_AUTH_MODE_NONE.Enum(),
	}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("api_key->none without clear_secret code = %v (%v), want InvalidArgument", connect.CodeOf(err), err)
	}
	if _, err := cli.UpdateProvider(ctx, &llmrequestsv1.UpdateProviderRequest{
		ProviderId:  keylessResp.GetProvider().GetId(),
		AuthMode:    llmrequestsv1.AuthMode_AUTH_MODE_NONE.Enum(),
		ClearSecret: true,
	}); err != nil {
		t.Fatalf("api_key->none with clear_secret failed: %v", err)
	}

	// Clean up ACP & keyless rows so pagination tests see exact fixture count.
	for _, id := range []string{acpP.GetId(), keylessResp.GetProvider().GetId()} {
		if _, err := cli.DeleteProvider(ctx, &llmrequestsv1.DeleteProviderRequest{ProviderId: id}); err != nil {
			t.Fatalf("DeleteProvider(%s): %v", id, err)
		}
	}
}

func verifyProviderDBConstraints(t *testing.T, testDB *dbtest.TestDatabase, appPool *db.Pool, tenantID uuid.UUID) {
	t.Helper()
	ctx := t.Context()

	superConn, err := pgx.Connect(ctx, testDB.Superuser)
	if err != nil {
		t.Fatalf("connect superuser: %v", err)
	}
	t.Cleanup(func() { _ = superConn.Close(context.WithoutCancel(ctx)) })

	invalidInserts := []struct {
		name string
		sql  string
	}{
		{
			name: "vendor name rejected as a protocol",
			sql:  `INSERT INTO public.llm_providers (id, tenant_id, display_name, protocol, config_json, models_json, auth_mode, enabled) VALUES ($1, $2, 'bad0', 'openai', '{}'::jsonb, '[]'::jsonb, 'api_key', false)`,
		},
		{
			name: "enabled api_key without secret",
			sql:  `INSERT INTO public.llm_providers (id, tenant_id, display_name, protocol, config_json, models_json, auth_mode, enabled) VALUES ($1, $2, 'bad1', 'responses', '{}'::jsonb, '[]'::jsonb, 'api_key', true)`,
		},
		{
			name: "none without base_url",
			sql:  `INSERT INTO public.llm_providers (id, tenant_id, display_name, protocol, config_json, models_json, auth_mode, enabled) VALUES ($1, $2, 'bad2', 'responses', '{}'::jsonb, '[]'::jsonb, 'none', true)`,
		},
		{
			name: "oauth reserved rejected by auth_state",
			sql:  `INSERT INTO public.llm_providers (id, tenant_id, display_name, protocol, config_json, models_json, auth_mode, enabled) VALUES ($1, $2, 'bad3', 'responses', '{}'::jsonb, '[]'::jsonb, 'oauth', false)`,
		},
		{
			name: "acp with non-empty models",
			sql:  `INSERT INTO public.llm_providers (id, tenant_id, display_name, protocol, config_json, models_json, auth_mode, enabled) VALUES ($1, $2, 'bad4', 'acp', '{"environment_id":"e1","command":"agy"}'::jsonb, '[{"id":"m1"}]'::jsonb, 'none', true)`,
		},
		{
			name: "secret hint mismatch with null ciphertext",
			sql:  `INSERT INTO public.llm_providers (id, tenant_id, display_name, protocol, config_json, models_json, auth_mode, secret_hint, enabled) VALUES ($1, $2, 'bad5', 'responses', '{"base_url":"https://x.example.com"}'::jsonb, '[]'::jsonb, 'none', '...1234', true)`,
		},
		{
			name: "acp with non-array cached_config_options",
			sql:  `INSERT INTO public.llm_providers (id, tenant_id, display_name, protocol, config_json, models_json, auth_mode, enabled) VALUES ($1, $2, 'bad6', 'acp', '{"environment_id":"e1","command":"agy","cached_config_options":{}}'::jsonb, '[]'::jsonb, 'none', true)`,
		},
		{
			name: "acp with forbidden HTTP store key",
			sql:  `INSERT INTO public.llm_providers (id, tenant_id, display_name, protocol, config_json, models_json, auth_mode, enabled) VALUES ($1, $2, 'bad7', 'acp', '{"environment_id":"e1","command":"agy","store":true}'::jsonb, '[]'::jsonb, 'none', true)`,
		},
		{
			name: "acp with removed stateless option",
			sql:  `INSERT INTO public.llm_providers (id, tenant_id, display_name, protocol, config_json, models_json, auth_mode, enabled) VALUES ($1, $2, 'bad8', 'acp', '{"environment_id":"e1","command":"agy","stateless":true}'::jsonb, '[]'::jsonb, 'none', true)`,
		},
		{
			name: "acp with unknown option",
			sql:  `INSERT INTO public.llm_providers (id, tenant_id, display_name, protocol, config_json, models_json, auth_mode, enabled) VALUES ($1, $2, 'bad9', 'acp', '{"environment_id":"e1","command":"agy","disable_native_compact":true}'::jsonb, '[]'::jsonb, 'none', true)`,
		},
	}
	for _, tc := range invalidInserts {
		if _, execErr := superConn.Exec(ctx, tc.sql, uuid.NewV7(), tenantID); execErr == nil {
			t.Fatalf("DB CHECK constraint failed to reject %s", tc.name)
		}
	}

	verifyStoredProviderOperations(t, appPool, superConn, tenantID)
	verifyProxyCatalog(t, appPool, tenantID)
}

func (tr *proxyCatalogTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body string
	switch req.URL.String() {
	case "https://proxy.example/v1/models":
		if tr.offline {
			return nil, errors.New("discovery unavailable")
		}
		body = `{"data":[{"id":"gemini-4-neon"}]}`
	case "https://models.dev/experimental/v2.0/api.json":
		if tr.offline {
			return nil, context.DeadlineExceeded
		}
		body = `{"openai":{"models":{}},"deepseek":{"models":{}},"anthropic":{"models":{}},"google":{"models":{"gemini-4-neon":{"limit":{"context":1000000,"output":65536},"capabilities":{"reasoning":{"supported":true,"effort":["low","medium","high"],"default":{"type":"effort","value":"medium"}}}}}}}`
	default:
		return nil, errors.New("unexpected catalog request")
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func verifyProxyCatalog(t *testing.T, pool *db.Pool, tenant uuid.UUID) {
	t.Helper()
	ctx := modelAdmin(t.Context(), tenant)
	transport := &proxyCatalogTransport{}
	providers := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
		Pool: pool, HTTPClient: &http.Client{Transport: transport},
	}).Providers()
	p, err := providers.CreateProvider(ctx, llm.CreateProviderInput{
		TenantID: tenant, DisplayName: "tokenflux-gemini", AuthMode: llm.AuthModeNone,
		Config: llm.ResponsesConfig{BaseURL: "https://proxy.example/v1"},
		ModelSettings: &llm.ModelSettings{
			ExtraModelIDs: []string{"custom"},
			ModelOverrides: []llm.ModelOverrideRule{
				{Pattern: "*", MaxOutputTokens: new(int64(8192))},
				{Pattern: "custom", ContextWindow: new(int64(500000)), Effort: &llm.ModelEffort{
					SupportedLevels: []llm.ReasoningEffort{"high"}, DefaultLevel: "high",
				}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	refresh := llm.RefreshModelCatalogInput{TenantID: tenant, ProviderID: p.ID}
	result, err := providers.RefreshModelCatalog(ctx, refresh)
	if err != nil || result.FilledContextWindows != 1 || len(result.Provider.Models) != 2 {
		t.Fatalf("refresh: %+v %v", result, err)
	}
	transport.offline = true
	if _, err = providers.RefreshModelCatalog(ctx, refresh); err != nil {
		t.Fatal(err)
	}
	catalog, err := providers.ListModels(ctx, tenant, p.ID)
	httpCatalog, ok := catalog.(llm.HTTPModelCatalog)
	if err != nil || !ok || httpCatalog.ModelSettings == nil || len(httpCatalog.Models) != 2 {
		t.Fatalf("offline catalog: %+v %v", catalog, err)
	}
	svc := clientservice.New(clientservice.Dependencies{TenantTx: pool, Store: store.New(), Wire: &bindingWire{}})
	for i, id := range []string{"gemini-4-neon", "custom"} {
		row := httpCatalog.Models[i]
		bound, bindErr := svc.BindModel(ctx, tenant, p.ID, id)
		effortOK := (i == 0 && row.Effort == nil) || (i == 1 && row.Effort != nil && row.Effort.DefaultLevel == "high")
		if bindErr != nil || row.ID != id || !effortOK || row.ContextWindow == nil ||
			*row.ContextWindow != []int64{1000000, 500000}[i] ||
			row.MaxOutputTokens == nil || *row.MaxOutputTokens != 8192 || !reflect.DeepEqual(row, bound.Profile().Model) {
			t.Fatalf("selection and execution for %q: %+v %v", id, row, bindErr)
		}
	}
	updated, _, err := providers.UpdateProvider(ctx, llm.UpdateProviderInput{TenantID: tenant, ProviderID: p.ID, ModelSettings: &llm.ModelSettings{}})
	if err != nil || len(updated.Models) != 1 || *updated.Models[0].MaxOutputTokens != 65536 {
		t.Fatalf("reset: %+v %v", updated.Models, err)
	}
	if err = providers.DeleteProvider(ctx, tenant, p.ID); err != nil {
		t.Fatal(err)
	}
}

func (c *providerQueryCounts) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	c.count(data.SQL)
	return ctx
}

func (*providerQueryCounts) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (*providerQueryCounts) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}

func (c *providerQueryCounts) TraceBatchQuery(_ context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	c.count(data.SQL)
}

func (*providerQueryCounts) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func (c *providerQueryCounts) count(sql string) {
	switch {
	case strings.HasPrefix(sql, "-- name: GetProviderForResolution "):
		c.resolutions++
	case strings.HasPrefix(sql, "-- name: UpdateProvider "):
		c.updates++
	}
}

func (unownedTarget) ResolveTarget(context.Context, uuid.UUID, llm.ProviderID) (spi.ResolvedTarget, bool, error) {
	return spi.ResolvedTarget{}, false, nil
}

func (w *bindingWire) Stream(_ context.Context, _ domain.ResolvedTarget, req llm.StreamRequest, _ func(llm.StreamEvent) error) (llm.StreamResult, error) {
	w.request = req
	return llm.StreamResult{Model: req.Model, FinishReason: llm.FinishReasonStop}, nil
}

func verifyStoredProviderOperations(t *testing.T, appPool *db.Pool, superConn *pgx.Conn, tenantID uuid.UUID) {
	t.Helper()
	ctx := modelAdmin(t.Context(), tenantID)
	counts := &providerQueryCounts{}
	cfg := appPool.RawPool().Config()
	cfg.ConnConfig.Tracer = counts
	rawPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open traced app pool: %v", err)
	}
	pool := db.NewPool(rawPool)
	defer pool.Close()
	providers := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{Pool: pool}).Providers()
	const route = "https://gw.example/v1"
	p, err := providers.CreateProvider(ctx, llm.CreateProviderInput{
		TenantID:    tenantID,
		DisplayName: "Stored Responses",
		Config:      llm.ResponsesConfig{BaseURL: route, DefaultModel: "gpt-5"},
		AuthMode:    llm.AuthModeNone,
	})
	if err != nil {
		t.Fatalf("create stored provider: %v", err)
	}
	wire := &bindingWire{}
	svc := clientservice.New(clientservice.Dependencies{
		TenantTx: pool, Store: store.New(), Wire: wire, TargetResolver: unownedTarget{},
	})
	boundUncatalogued, err := svc.BindModel(ctx, tenantID, p.ID, "")
	if err != nil || boundUncatalogued.Profile().Model.ID != "gpt-5" || counts.resolutions != 1 {
		t.Fatalf("missing catalog should allow default_model execution: (%+v, %v), reads=%d", boundUncatalogued, err, counts.resolutions)
	}
	settings := llm.ModelSettings{
		ModelOverrides: []llm.ModelOverrideRule{{
			Pattern: "gpt-5",
			Literal: true,
			Set:     &llm.ModelOverrideSet{ContextWindow: new(int64(256000))},
		}},
	}
	if _, _, err = providers.UpdateProvider(ctx, llm.UpdateProviderInput{TenantID: tenantID, ProviderID: p.ID, ModelSettings: &settings}); err != nil || counts.updates != 1 {
		t.Fatalf("supply eligible catalog: %v, writes=%d", err, counts.updates)
	}
	counts.resolutions, counts.updates = 0, 0
	bound, err := svc.BindModel(ctx, tenantID, p.ID, "")
	if err != nil || bound.Profile().Protocol != llm.ProtocolResponses || bound.Profile().EndpointDigest != crypto.SHA256Hex(route) {
		t.Fatalf("BindModel(db) = (%+v, %v)", bound, err)
	}
	res, err := bound.Stream(ctx, llm.StreamRequest{}, nil)
	if err != nil || res.Model != "gpt-5" || counts.resolutions != 1 || wire.request.TenantID != tenantID || wire.request.ProviderID != p.ID {
		t.Fatalf("db bound Stream = (%+v, %v, dbCalls=%d)", res, err, counts.resolutions)
	}

	if _, err = superConn.Exec(ctx, `UPDATE public.llm_providers SET models_json = '[{"id":"gpt-5"},{"id":"gpt-5"}]' WHERE id = $1`, p.ID.UUID()); err != nil {
		t.Fatalf("corrupt inherited catalog: %v", err)
	}
	_, _, err = providers.UpdateProvider(ctx, llm.UpdateProviderInput{TenantID: tenantID, ProviderID: p.ID, DisplayName: new("Renamed")})
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != llm.CodeProviderInvalidInput || counts.updates != 0 {
		t.Fatalf("corrupt catalog update = %v, writes=%d, want invalid input and no writes", err, counts.updates)
	}
	acp, err := providers.CreateProvider(ctx, llm.CreateProviderInput{
		TenantID:    tenantID,
		DisplayName: "Local ACP",
		Config:      llm.ACPConfig{EnvironmentID: "env-mac", Command: "agy"},
	})
	if err != nil {
		t.Fatalf("create ACP provider: %v", err)
	}
	_, _, err = providers.UpdateProvider(ctx, llm.UpdateProviderInput{
		TenantID: tenantID, ProviderID: acp.ID, Config: llm.ACPConfig{EnvironmentID: "env-other", Command: "agy"},
	})
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != llm.CodeProviderInvalidInput || counts.updates != 0 {
		t.Fatalf("immutable ACP environment_id = %v, writes=%d, want invalid input and no writes", err, counts.updates)
	}
	updated, discover, err := providers.UpdateProvider(ctx, llm.UpdateProviderInput{
		TenantID: tenantID, ProviderID: acp.ID, Config: llm.ACPConfig{EnvironmentID: "env-mac", Command: "agy-v2"},
	})
	if err != nil || counts.updates != 1 || updated.ID != acp.ID || discover {
		t.Fatalf("valid ACP update = %v, writes=%d, id=%v, discover=%t; want one write and no discovery", err, counts.updates, updated.ID, discover)
	}
	for _, id := range []llm.ProviderID{p.ID, acp.ID} {
		if err := providers.DeleteProvider(ctx, tenantID, id); err != nil {
			t.Fatalf("cleanup provider %s: %v", id, err)
		}
	}
}

func verifyMigrationDownUp(t *testing.T, testDB *dbtest.TestDatabase) {
	t.Helper()
	ctx := t.Context()

	connCfg, err := pgx.ParseConfig(testDB.Migrator)
	if err != nil {
		t.Fatalf("parse migrator DSN: %v", err)
	}
	sqlDB := stdlib.OpenDB(*connCfg)
	t.Cleanup(func() { _ = sqlDB.Close() })
	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS, goose.WithAllowOutofOrder(true))
	if err != nil {
		t.Fatalf("goose.NewProvider: %v", err)
	}
	const llmProvidersVersion int64 = 20261221102123
	statuses, err := provider.Status(ctx)
	if err != nil {
		t.Fatalf("goose Status: %v", err)
	}
	var prevVersion int64
	foundTarget := false
	for _, st := range statuses {
		if st.Source.Version == llmProvidersVersion {
			foundTarget = true
			break
		}
		prevVersion = st.Source.Version
	}
	if !foundTarget {
		t.Fatalf("target migration %d not found in status list", llmProvidersVersion)
	}
	if _, err := provider.DownTo(ctx, prevVersion); err != nil {
		t.Fatalf("goose DownTo(%d): %v", prevVersion, err)
	}
	var regclass *string
	if err := sqlDB.QueryRowContext(ctx, `SELECT to_regclass('public.llm_providers')::text`).Scan(&regclass); err != nil || regclass != nil {
		t.Fatalf("expected public.llm_providers dropped after DownTo, got regclass=%v err=%v", regclass, err)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("goose Up after DownTo: %v", err)
	}
}

func verifyPostMigrationSmoke(
	ctx context.Context,
	t *testing.T,
	cli llmrequestsv1connect.LlmProviderServiceClient,
	baseURL string,
) {
	t.Helper()
	rebuilt, err := cli.CreateProvider(ctx, &llmrequestsv1.CreateProviderRequest{
		DisplayName: "Post-Rebuild Smoke",
		ProtocolConfig: &llmrequestsv1.CreateProviderRequest_Responses{
			Responses: &llmrequestsv1.ResponsesProviderConfig{
				BaseUrl:      baseURL,
				DefaultModel: "gpt-5.2",
			},
		},
		ApiKey: "sk-post-rebuild-1234",
	})
	if err != nil || !rebuilt.GetProvider().GetHasSecret() {
		t.Fatalf("post-rebuild CreateProvider failed: resp=%+v err=%v", rebuilt, err)
	}
	if _, err := cli.DeleteProvider(ctx, &llmrequestsv1.DeleteProviderRequest{ProviderId: rebuilt.GetProvider().GetId()}); err != nil {
		t.Fatalf("post-rebuild DeleteProvider failed: %v", err)
	}
}

func modelAdmin(ctx context.Context, tenant uuid.UUID) context.Context {
	return authctx.WithContext(ctx, authctx.AuthContext{
		Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession,
		ActorID: uuid.NewV7(), TenantID: tenant,
		Permissions: []authctx.Permission{public.PermProvidersRead, public.PermProvidersWrite},
	})
}

func mountProviderServiceTestServer(t *testing.T, mod *agentsession.Module) (string, *http.Client) {
	t.Helper()

	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	router := httpkit.NewRouter()
	mod.RegisterPublic(reg, router)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tid, err := uuid.Parse(r.Header.Get("X-Test-Tenant-Id"))
		if err == nil && tid != uuid.Nil() {
			r = r.WithContext(modelAdmin(r.Context(), tid))
		}
		router.ServeHTTP(w, r)
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv.URL, srv.Client()
}

func withTestTenantHeader(ctx context.Context, tenantID uuid.UUID) context.Context {
	nextCtx, info := connect.NewClientContext(ctx)
	info.RequestHeader().Set("X-Test-Tenant-ID", tenantID.String())
	return nextCtx
}

func newMockResponsesProbeServer(t *testing.T, gate *openingGate) *httptest.Server {
	t.Helper()
	return httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/keyless/responses" {
			if gate != nil {
				gate.modelCalls.Add(1)
				body, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, "invalid body", http.StatusBadRequest)
					return
				}
				gate.lastRequest.Store(&body)
				select {
				case <-gate.advance:
				case <-r.Context().Done():
					return
				case <-t.Context().Done():
					return
				}
			}
			if r.Header.Get("Authorization") != "" {
				http.Error(w, `{"error":{"code":"unexpected_auth","message":"expected no auth header"}}`, http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n")
			_, _ = fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_keyless\",\"status\":\"completed\",\"usage\":{\"input_tokens\":2,\"output_tokens\":1,\"total_tokens\":3}}}\n\n")
			return
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer sk-") {
			http.Error(w, `{"error":{"code":"invalid_api_key","message":"bad key"}}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch r.URL.Path {
		case "/v1/responses":
			_, _ = fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n")
			_, _ = fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_ok\",\"status\":\"completed\",\"usage\":{\"input_tokens\":3,\"output_tokens\":2,\"total_tokens\":5}}}\n\n")
		case "/trunc/responses":
			_, _ = fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
}

func isPGInsufficientPrivilege(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == pgerrcode.InsufficientPrivilege
}

func TestLLMProvidersListPaginationExplainPG18(t *testing.T) {
	ctx := t.Context()
	testDB, pools, st := openTestEnv(t)

	const (
		targetRows  = 1500
		otherTenant = 3
		otherRows   = 1000
		pageLimit   = int32(11)
		wantIndex   = "idx_llm_providers_tenant_created"
	)

	targetTenant := uuid.NewV7()
	tenants := make([]uuid.UUID, 0, 1+otherTenant)
	tenants = append(tenants, targetTenant)
	for range otherTenant {
		tenants = append(tenants, uuid.NewV7())
	}

	// Seed a multi-tenant dataset with varied protocols, enabled flags, created_at ties,
	// and reverse-skewed updated_at so statistics reflect real pagination selectivity.
	protocols := []llm.Protocol{
		llm.ProtocolResponses,
		llm.ProtocolResponses,
		llm.ProtocolMessages,
		llm.ProtocolChatCompletions,
		llm.ProtocolGeminiInteractions,
		llm.ProtocolACP,
	}
	baseTime := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	seedRows := make([][]any, 0, targetRows+otherTenant*otherRows)
	for ti, tid := range tenants {
		count := otherRows
		if ti == 0 {
			count = targetRows
		}
		for i := range count {
			proto := protocols[i%len(protocols)]
			enabled := (i/len(protocols))%3 != 0
			cfgJSON := `{"base_url":"https://gw.example/v1","default_model":"m"}`
			modelsJSON := `[]`
			if proto == llm.ProtocolACP {
				cfgJSON = `{"environment_id":"env-1","command":"agy"}`
				modelsJSON = `null`
			}
			createdAt := baseTime.Add(time.Duration(i/2) * time.Second)
			updatedAt := baseTime.Add(time.Duration(count-i) * time.Second)
			seedRows = append(seedRows, []any{
				uuid.NewV7(),
				tid,
				fmt.Sprintf("provider-%d-%04d", ti, i),
				string(proto),
				cfgJSON,
				modelsJSON,
				string(llm.AuthModeNone),
				nil,
				"",
				enabled,
				createdAt,
				updatedAt,
			})
		}
	}

	superConn, err := pgx.Connect(ctx, testDB.Superuser)
	if err != nil {
		t.Fatalf("connect superuser for fixture seed: %v", err)
	}
	t.Cleanup(func() { _ = superConn.Close(context.WithoutCancel(ctx)) })
	if _, err = superConn.CopyFrom(
		ctx,
		pgx.Identifier{"public", "llm_providers"},
		[]string{
			"id", "tenant_id", "display_name", "protocol", "config_json", "models_json",
			"auth_mode", "secret_ciphertext", "secret_hint", "enabled", "created_at", "updated_at",
		},
		pgx.CopyFromRows(seedRows),
	); err != nil {
		t.Fatalf("seed llm_providers via CopyFrom: %v", err)
	}
	migConn := testDB.OpenMigrator(t)
	if _, err = migConn.Exec(ctx, `VACUUM ANALYZE public.llm_providers`); err != nil {
		t.Fatalf("VACUUM ANALYZE public.llm_providers: %v", err)
	}

	// Verify RLS and FORCE RLS are active and the pooled role cannot bypass RLS.
	var rlsEnabled, forceRLS bool
	if err = migConn.QueryRow(ctx, `SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE oid = 'public.llm_providers'::regclass`).Scan(&rlsEnabled, &forceRLS); err != nil || !rlsEnabled || !forceRLS {
		t.Fatalf("public.llm_providers (relrowsecurity, relforcerowsecurity) = (%t, %t, %v), want (true, true)", rlsEnabled, forceRLS, err)
	}
	var currentRole string
	var rolSuper, rolBypassRLS, rlsActive bool
	if err = pools.App.RawPool().QueryRow(ctx, `SELECT current_user, rolsuper, rolbypassrls, row_security_active('public.llm_providers'::regclass) FROM pg_roles WHERE rolname = current_user`).Scan(&currentRole, &rolSuper, &rolBypassRLS, &rlsActive); err != nil {
		t.Fatalf("inspect app role: %v", err)
	}
	if currentRole != "role_app_tenant" || rolSuper || rolBypassRLS || !rlsActive {
		t.Fatalf("unexpected app role (%q, super=%t, bypassrls=%t, rls_active=%t), want non-bypass role_app_tenant with active RLS", currentRole, rolSuper, rolBypassRLS, rlsActive)
	}

	// Trace the exact production sqlc queries emitted by Store.ListProviders under role_app_tenant.
	reads, tracer := traceSessionQueries(t, pools.App)

	explainAndCheck := func(
		t *testing.T,
		caseName string,
		wantSQLName string,
		q store.ProviderListQuery,
		forbidSort bool,
	) []store.ProviderView {
		t.Helper()
		tracer.query = pgx.TraceQueryStartData{}
		var rows []store.ProviderView
		if readErr := reads.WithinTenantRead(ctx, targetTenant, func(txCtx context.Context, r db.Reader) error {
			var listErr error
			rows, listErr = st.ListProviders(txCtx, r, q)
			return listErr
		}); readErr != nil {
			t.Fatalf("%s: Store.ListProviders failed: %v", caseName, readErr)
		}
		if !strings.HasPrefix(tracer.query.SQL, "-- name: "+wantSQLName+" ") {
			t.Fatalf("%s: captured SQL %q, want prefix %q", caseName, tracer.query.SQL, "-- name: "+wantSQLName+" ")
		}
		if len(rows) == 0 {
			t.Fatalf("%s: expected non-empty page", caseName)
		}
		for _, row := range rows {
			if row.TenantID != targetTenant {
				t.Fatalf("%s: FORCE RLS leaked foreign tenant %s", caseName, row.TenantID)
			}
			if q.Protocol != "" && row.Protocol != q.Protocol {
				t.Fatalf("%s: protocol = %q, want %q", caseName, row.Protocol, q.Protocol)
			}
			if q.Enabled != nil && row.Enabled != *q.Enabled {
				t.Fatalf("%s: enabled = %t, want %t", caseName, row.Enabled, *q.Enabled)
			}
		}

		tx, txErr := pools.App.RawPool().BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if txErr != nil {
			t.Fatalf("%s: begin EXPLAIN tx: %v", caseName, txErr)
		}
		if _, txErr = tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, targetTenant.String()); txErr != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("%s: set app.tenant_id: %v", caseName, txErr)
		}
		var planJSON []byte
		txErr = tx.QueryRow(ctx, "EXPLAIN (FORMAT JSON)\n"+tracer.query.SQL, tracer.query.Args...).Scan(&planJSON)
		_ = tx.Rollback(ctx)
		if txErr != nil {
			t.Fatalf("%s: EXPLAIN (FORMAT JSON) failed: %v", caseName, txErr)
		}

		var docs []explainDoc
		if umErr := json.Unmarshal(planJSON, &docs); umErr != nil || len(docs) == 0 {
			t.Fatalf("%s: invalid EXPLAIN JSON: %v\n%s", caseName, umErr, string(planJSON))
		}
		var (
			summary       []string
			usedWantIndex bool
			usedAnyIndex  bool
			hasSort       bool
		)
		const legacyIndex = "idx_llm_providers_tenant_updated"
		var walk func(node explainPlanNode)
		walk = func(node explainPlanNode) {
			if node.RelationName == "llm_providers" {
				summary = append(summary, fmt.Sprintf("%s(%s)", node.NodeType, node.IndexName))
				if node.NodeType == "Seq Scan" {
					t.Fatalf("%s: unexpected Seq Scan on llm_providers:\n%s", caseName, string(planJSON))
				}
			} else {
				summary = append(summary, node.NodeType)
			}
			if node.NodeType == "Sort" {
				hasSort = true
			}
			if node.IndexName != "" && (node.RelationName == "llm_providers" || node.NodeType == "Bitmap Index Scan") {
				if node.IndexName == legacyIndex {
					t.Fatalf("%s: unexpected scan on legacy index %q:\n%s", caseName, legacyIndex, string(planJSON))
				}
				usedAnyIndex = true
				if node.IndexName == wantIndex {
					usedWantIndex = true
				}
			}
			for _, child := range node.Plans {
				walk(child)
			}
		}
		walk(docs[0].Plan)
		t.Logf("EXPLAIN %-34s -> %s", caseName, strings.Join(summary, " -> "))

		if !usedAnyIndex {
			t.Fatalf("%s: expected index access path on llm_providers:\n%s", caseName, string(planJSON))
		}
		if forbidSort {
			if !usedWantIndex {
				t.Fatalf("%s: expected index %q in unfiltered pagination plan:\n%s", caseName, wantIndex, string(planJSON))
			}
			if hasSort {
				t.Fatalf("%s: unexpected Sort node in unfiltered pagination plan:\n%s", caseName, string(planJSON))
			}
		}
		return rows
	}

	boolTrue := true
	boolFalse := false
	filters := []struct {
		name       string
		protocol   llm.Protocol
		enabled    *bool
		forbidSort bool
	}{
		{name: "unfiltered", forbidSort: true},
		{name: "protocol_responses", protocol: llm.ProtocolResponses},
		{name: "enabled_true", enabled: &boolTrue},
		{name: "protocol_acp_enabled_false", protocol: llm.ProtocolACP, enabled: &boolFalse},
	}

	for _, f := range filters {
		t.Run(f.name, func(t *testing.T) {
			base := store.ProviderListQuery{
				TenantID:  targetTenant,
				Protocol:  f.protocol,
				Enabled:   f.enabled,
				PageLimit: pageLimit,
			}
			page1 := explainAndCheck(t, f.name+"/first", "ListProvidersFirst", base, f.forbidSort)
			if len(page1) < 2 {
				t.Fatalf("%s/first: need at least 2 rows to seek, got %d", f.name, len(page1))
			}
			nextCursorTS := page1[len(page1)-2].CreatedAt
			nextCursorID := page1[len(page1)-2].ID.UUID()
			descQuery := base
			descQuery.CursorTS = &nextCursorTS
			descQuery.CursorID = &nextCursorID
			page2 := explainAndCheck(t, f.name+"/desc_seek", "ListProvidersDescSeek", descQuery, f.forbidSort)

			prevCursorTS := page2[0].CreatedAt
			prevCursorID := page2[0].ID.UUID()
			ascQuery := base
			ascQuery.CursorTS = &prevCursorTS
			ascQuery.CursorID = &prevCursorID
			ascQuery.Backward = true
			pageBack := explainAndCheck(t, f.name+"/asc_seek", "ListProvidersAscSeek", ascQuery, f.forbidSort)
			if pageBack[0].ID != page1[len(page1)-2].ID {
				t.Fatalf("%s/asc_seek: first backward row = %s, want %s", f.name, pageBack[0].ID, page1[len(page1)-2].ID)
			}
		})
	}
}
