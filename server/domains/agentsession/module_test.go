package agentsession_test

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1/llmrequestsv1connect"
	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

type moduleFuncResolver func(context.Context, uuid.UUID, llm.ProviderID) (spi.ResolvedTarget, bool, error)

type moduleUsageRecorder struct {
	mu     sync.Mutex
	events []spi.UsageEvent
}

func (f moduleFuncResolver) ResolveTarget(ctx context.Context, tenantID uuid.UUID, providerID llm.ProviderID) (spi.ResolvedTarget, bool, error) {
	return f(ctx, tenantID, providerID)
}

func (r *moduleUsageRecorder) RecordUsage(_ context.Context, ev spi.UsageEvent) {
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.mu.Unlock()
}

func (r *moduleUsageRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.events)
}

func modelAdmin(ctx context.Context, tenant uuid.UUID) context.Context {
	return authctx.WithContext(ctx, authctx.AuthContext{
		Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession,
		ActorID: uuid.NewV7(), TenantID: tenant,
		Permissions: []authctx.Permission{public.PermProvidersRead, public.PermProvidersWrite},
	})
}

func TestPublicServicesEnforceCustomerScope(t *testing.T) {
	t.Parallel()

	api := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{})
	t.Cleanup(api.DrainObservers)
	worker := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{Worker: true})
	if worker.Operator() != nil || api.StartTurns(t.Context()) == nil {
		t.Fatal("only the API accepts sessions; only workers execute them")
	}
	providers := api.Providers()
	operator := api.Operator()
	ac := authctx.AuthContext{
		Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession,
		ActorID: uuid.NewV7(), TenantID: uuid.NewV7(),
		Permissions: []authctx.Permission{public.PermChatUse, public.PermProvidersRead},
	}
	ctx := authctx.WithContext(t.Context(), ac)
	denied := func(err error) {
		t.Helper()
		if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindPermissionDenied {
			t.Fatalf("expected permission denial before storage or inference, got %v", err)
		}
	}
	_, err := providers.GetProvider(ctx, uuid.NewV7(), llm.NewProviderID())
	denied(err)
	_, err = api.Client().BindModel(ctx, ac.TenantID, llm.NewProviderID(), "model")
	denied(err)
	_, err = operator.Observer(ctx, ac.TenantID, uuid.NewV7())
	denied(err)
	_, err = operator.SubmitControl(ctx, sessionoperator.Submission{
		TenantID: uuid.NewV7(), ActorID: ac.ActorID, Action: &sessionoperator.InputCommand{Text: "hello"},
	})
	denied(err)
	_, err = operator.WatchTurn(ctx, ac.TenantID, uuid.NewV7(), "", "", "", nil)
	denied(err)
}

func TestConfigValidationAndKeyringRotation(t *testing.T) {
	t.Parallel()

	cfg := agentsession.DefaultConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate(): %v", err)
	}
	if kr, ok, err := cfg.BuildKeyring(); err != nil || ok || kr != nil {
		t.Fatalf("empty key BuildKeyring() = (%v, %v, %v), want (nil, false, nil)", kr, ok, err)
	}

	// Non-dev strict_tls rejects allow_insecure_custom_base_url and weak dev secrets.
	strictBad := agentsession.DefaultConfig()
	strictBad.AllowInsecureCustomBaseURL = true
	strictBad.SecretEncryptionKey = config.NewSecret("dev-secret-change-me-01234567890123456789")
	if err := strictBad.ValidateWithOptions(agentsession.ValidateOptions{IsDev: false, AllowPrivateHTTP: false}); err == nil {
		t.Fatal("expected strict_tls non-dev config to reject allow_insecure_custom_base_url and weak secret")
	}

	// Duplicate active KID in previous keys must fail validation.
	dupKID := agentsession.DefaultConfig()
	dupKID.SecretEncryptionKeyID = "v2"
	dupKID.SecretEncryptionKey = config.NewSecret("9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08")
	dupKID.PreviousSecretEncryptionKeys = map[string]config.Secret{
		"v2": config.NewSecret("2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"),
	}
	if err := dupKID.ValidateWithOptions(agentsession.ValidateOptions{IsDev: false}); err == nil {
		t.Fatal("expected previous_secret_encryption_keys reusing active kid to fail validation")
	}

	// Valid rotated keyring builds cleanly and decrypts prior-key envelopes.
	rotCfg := agentsession.DefaultConfig()
	rotCfg.SecretEncryptionKeyID = "v2"
	rotCfg.SecretEncryptionKey = config.NewSecret("9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08")
	rotCfg.PreviousSecretEncryptionKeys = map[string]config.Secret{
		"v1": config.NewSecret("2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"),
	}
	if err := rotCfg.ValidateWithOptions(agentsession.ValidateOptions{IsDev: false}); err != nil {
		t.Fatalf("valid rotated config failed validation: %v", err)
	}
	kr, ok, err := rotCfg.BuildKeyring()
	if err != nil || !ok || kr == nil || kr.CurrentID() != "v2" {
		t.Fatalf("BuildKeyring() = (%v, %v, %v), want active v2 keyring", kr, ok, err)
	}
}

func TestManagedAskHostCapabilities(t *testing.T) {
	t.Parallel()
	cache, err := redis.Open(redis.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	complete := agentsession.Dependencies{
		Redis: cache, TenantTx: stubTenantTransactor{}, WakeupEnqueuer: stubWakeupEnqueuer{},
	}
	connector, business, worker := complete, complete, complete
	connector.Role, business.Role, worker.Worker = app.RoleClientConnector, app.RoleBusinessAPI, true
	noDB, noRedis, noQueue := connector, connector, connector
	noDB.TenantTx, noRedis.Redis, noQueue.WakeupEnqueuer = nil, nil, nil
	for _, tc := range []struct {
		name string
		deps agentsession.Dependencies
		want bool
	}{
		{"combined", complete, true},
		{"connector", connector, true},
		{"business API", business, false},
		{"worker", worker, false},
		{"no tenant storage", noDB, false},
		{"no turn coordination", noRedis, false},
		{"no producer", noQueue, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mod := agentsession.New(agentsession.DefaultConfig(), tc.deps)
			t.Cleanup(func() { _ = mod.Close() })
			t.Cleanup(mod.OnDrain)
			asks := mod.ManagedAsks()
			if (asks != nil) != tc.want {
				t.Fatalf("managed asks available = %t, want %t", asks != nil, tc.want)
			}
			if _, ok := asks.(sessionoperator.Service); ok {
				t.Fatal("managed port exposed customer operations")
			}
			if _, ok := mod.Operator().(sessionoperator.ManagedAsks); ok {
				t.Fatal("customer operator exposed managed asks")
			}
			if tc.deps.Role != app.RoleClientConnector {
				return
			}
			if mod.Operator() == nil || mod.StartTurns(t.Context()) == nil || mod.EventPublisher() != nil {
				t.Fatal("the connector must serve observations without a turn worker or event publisher")
			}
			tenant, actor := uuid.NewV7(), uuid.NewV7()
			ctx := authctxtest.WithCustomer(t.Context(), actor, tenant, public.PermChatUse)
			req := sessionoperator.Submission{
				TenantID: tenant, ActorID: actor, ConversationID: uuid.NewV7().String(), MessageID: uuid.NewV7().String(),
				Action: &sessionoperator.ResumeCommand{},
			}
			_, err := mod.Operator().SubmitControl(ctx, req)
			_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeStoreFailed)
			err = mod.Operator().StopTurn(ctx, tenant, actor, req.ConversationID, req.MessageID, nil)
			_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeStoreFailed)
			err = mod.Operator().StopTurnTarget(ctx, tenant, actor, req.ConversationID, sessionoperator.TurnTarget{TurnClock: 1}, nil)
			_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeStoreFailed)
		})
	}
}

func TestModuleCustomerRPCSurfaces(t *testing.T) {
	t.Parallel()

	business := []string{
		agentsessionv1connect.AgentChatServiceName,
		agentsessionv1connect.AgentObservationServiceName,
		agentsessionv1connect.AgentScheduleServiceName,
		llmrequestsv1connect.LlmProviderServiceName,
	}
	connector := []string{agentsessionv1connect.AgentStreamServiceName, agentsessionv1connect.McpServiceName}
	combined := slices.Concat(business, connector)
	slices.Sort(combined)
	for _, tc := range []struct {
		name string
		deps agentsession.Dependencies
		want []string
	}{
		{"single process", agentsession.Dependencies{}, combined},
		{"business API", agentsession.Dependencies{Role: app.RoleBusinessAPI}, business},
		{"client connector", agentsession.Dependencies{Role: app.RoleClientConnector}, connector},
		{"conflicting roles", agentsession.Dependencies{Role: app.RoleBusinessAPI | app.RoleClientConnector}, nil},
		{"connector as worker", agentsession.Dependencies{Role: app.RoleClientConnector, Worker: true}, nil},
		{"business API as worker", agentsession.Dependencies{Role: app.RoleBusinessAPI, Worker: true}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mod := agentsession.New(agentsession.DefaultConfig(), tc.deps)
			if (mod == nil) != (tc.want == nil) {
				t.Fatalf("host accepted = %t, want %t", mod != nil, tc.want != nil)
			}
			reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
			mod.RegisterPublic(reg, httpkit.NewRouter())
			if got := reg.RegisteredServices(); !slices.Equal(got, tc.want) {
				t.Fatalf("customer services = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestModuleOfflineRegistrationRBACAndFailClosed(t *testing.T) {
	t.Parallel()

	mod := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{})
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	router := httpkit.NewRouter()
	mod.RegisterPublic(reg, router)

	if err := reg.ValidateAllAnnotated(); err != nil {
		t.Fatalf("ValidateAllAnnotated: %v", err)
	}
	procs := reg.Procedures()
	wantProcs := []string{
		agentsessionv1connect.AgentChatServiceSubmitControlProcedure,
		agentsessionv1connect.AgentChatServiceStopTurnProcedure,
		agentsessionv1connect.AgentChatServiceGetConversationProcedure,
		agentsessionv1connect.AgentObservationServiceListConversationsProcedure,
		agentsessionv1connect.AgentObservationServiceGetConversationStateProcedure,
		agentsessionv1connect.AgentObservationServiceGetConversationIndexProcedure,
		agentsessionv1connect.AgentObservationServiceGetConversationHistoryProcedure,
		agentsessionv1connect.AgentObservationServiceCountConversationHistoryProcedure,
		agentsessionv1connect.AgentObservationServiceGetConversationUsageProcedure,
		agentsessionv1connect.AgentObservationServiceQuerySessionSQLProcedure,
		agentsessionv1connect.AgentScheduleServiceListSchedulesProcedure,
		agentsessionv1connect.AgentScheduleServiceChangeScheduleProcedure,
		agentsessionv1connect.McpServiceListMcpServersProcedure,
		agentsessionv1connect.McpServiceGetMcpServerProcedure,
		agentsessionv1connect.McpServiceCreateMcpServerProcedure,
		agentsessionv1connect.McpServiceUpdateMcpServerProcedure,
		agentsessionv1connect.McpServiceDeleteMcpServerProcedure,
		agentsessionv1connect.McpServiceSetMcpServerEnabledProcedure,
		agentsessionv1connect.McpServiceReconnectMcpServerProcedure,
		agentsessionv1connect.McpServiceTransferMcpServerScopeProcedure,
		agentsessionv1connect.McpServiceCallMcpToolProcedure,
		llmrequestsv1connect.LlmProviderServiceCreateProviderProcedure,
		llmrequestsv1connect.LlmProviderServiceGetProviderProcedure,
		llmrequestsv1connect.LlmProviderServiceListProvidersProcedure,
		llmrequestsv1connect.LlmProviderServiceUpdateProviderProcedure,
		llmrequestsv1connect.LlmProviderServiceDeleteProviderProcedure,
		llmrequestsv1connect.LlmProviderServiceProbeProviderProcedure,
		agentsessionv1connect.AgentStreamServiceWatchTurnProcedure,
		agentsessionv1connect.AgentChatServiceGetChatWorkProcedure,
		agentsessionv1connect.AgentStreamServiceObserveProcedure,
	}
	gotProcs := make([]string, 0, len(procs))
	for _, p := range procs {
		gotProcs = append(gotProcs, p.Procedure)
		if strings.HasPrefix(p.Procedure, "/"+agentsessionv1connect.AgentChatServiceName+"/") ||
			strings.HasPrefix(p.Procedure, "/"+agentsessionv1connect.AgentScheduleServiceName+"/") ||
			strings.HasPrefix(p.Procedure, "/"+agentsessionv1connect.AgentStreamServiceName+"/") ||
			strings.HasPrefix(p.Procedure, "/"+agentsessionv1connect.AgentObservationServiceName+"/") ||
			strings.HasPrefix(p.Procedure, "/"+agentsessionv1connect.McpServiceName+"/") {
			if p.Plane != commonv1.Plane_PLANE_CUSTOMER || p.Auth != commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED ||
				p.Scope != commonv1.AuthScope_AUTH_SCOPE_TENANT || p.Permission != public.PermChatUse || !p.AllowMachine {
				t.Errorf("unexpected conversation authorization: %+v", p)
			}
		}
	}
	for _, want := range wantProcs {
		if !slices.Contains(gotProcs, want) {
			t.Errorf("missing mounted procedure %q in %v", want, gotProcs)
		}
	}

	perms := mod.RolePermissions()
	if len(perms.StaffRoles) != 0 || len(perms.AccountPerms) != 0 {
		t.Fatalf("unexpected non-tenant permissions: staff=%v account=%v", perms.StaffRoles, perms.AccountPerms)
	}
	if !slices.Equal(perms.TenantRoles["OWNER"], []authctx.Permission{public.PermProvidersRead, public.PermProvidersWrite, public.PermChatUse}) ||
		!slices.Equal(perms.TenantRoles["ADMIN"], []authctx.Permission{public.PermProvidersRead, public.PermProvidersWrite, public.PermChatUse}) ||
		!slices.Equal(perms.TenantRoles["MEMBER"], []authctx.Permission{public.PermProvidersRead, public.PermChatUse}) {
		t.Fatalf("unexpected TenantRoles permission matrix: %+v", perms.TenantRoles)
	}

	// Offline module with nil Pool fails closed cleanly without panicking.
	tenant := uuid.NewV7()
	ctx := modelAdmin(t.Context(), tenant)
	_, err := mod.Providers().GetProvider(ctx, tenant, llm.NewProviderID())
	if err == nil || !strings.Contains(err.Error(), llm.CodeProviderStoreFailed) {
		t.Fatalf("expected %s on offline GetProvider, got %v", llm.CodeProviderStoreFailed, err)
	}
	_, err = mod.Client().Stream(ctx, llm.StreamRequest{
		TenantID:   tenant,
		ProviderID: llm.NewProviderID(),
	}, nil)
	if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != llm.CodeProviderStoreFailed {
		t.Fatalf("expected apperr %s on offline Stream, got %v", llm.CodeProviderStoreFailed, err)
	}

	// Nil *Module receivers remain safe across all exported methods.
	var nilMod *agentsession.Module
	if nilMod.Client() != nil || nilMod.Providers() != nil || nilMod.Operator() != nil || nilMod.ManagedAsks() != nil {
		t.Fatal("nil *Module must not expose services")
	}
	nilMod.RegisterPublic(nil, nil)
	nilMod.OnDrain()
	if len(nilMod.RolePermissions().TenantRoles) == 0 {
		t.Fatal("nil *Module RolePermissions must still return static RBAC mapping")
	}

	// Container.NotifyDrain broadcasts to Module via app.DrainHook without concrete coupling.
	var _ app.DrainHook = mod
	container := app.NewContainer()
	container.Add(mod)
	container.Add(agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{Worker: true}))
	container.NotifyDrain()
	container.NotifyDrain()
}

func TestRealWireEncodeErrorsClassifyAsLocalInvalidInputWithoutUsage(t *testing.T) {
	t.Parallel()

	var httpHits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		httpHits++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	tenantID := uuid.NewV7()
	ctx := modelAdmin(t.Context(), tenantID)
	respProvID := llm.NewProviderID()
	gemProvID := llm.NewProviderID()
	hook := &moduleUsageRecorder{}

	cfg := agentsession.DefaultConfig()
	cfg.AllowInsecureCustomBaseURL = true
	mod := agentsession.New(cfg, agentsession.Dependencies{
		HTTPClient: srv.Client(),
		Extension: spi.Extension{
			Metering: hook,
			TargetResolver: moduleFuncResolver(func(_ context.Context, tid uuid.UUID, pid llm.ProviderID) (spi.ResolvedTarget, bool, error) {
				if pid == gemProvID {
					return spi.ResolvedTarget{
						TenantID:   tid,
						ProviderID: pid,
						Config:     llm.GeminiInteractionsConfig{BaseURL: srv.URL, DefaultModel: "gemini-2.5-flash"},
						Models:     []llm.ModelSpec{{ID: "gemini-2.5-flash", ContextWindow: new(int64(256000))}},
						Credential: spi.NoCredential(),
					}, true, nil
				}
				return spi.ResolvedTarget{
					TenantID:   tid,
					ProviderID: pid,
					Config:     llm.ResponsesConfig{BaseURL: srv.URL + "/v1", DefaultModel: "gpt-5"},
					Models: []llm.ModelSpec{
						{ID: "gpt-5", ContextWindow: new(int64(256000))},
						{ID: "small", ContextWindow: new(int64(255999))},
					},
					Credential: spi.NoCredential(),
				}, true, nil
			}),
		},
	})

	badUTF8 := string([]byte{0xff})
	checkLocalInvalid := func(name string, err error) {
		t.Helper()
		ae, ok := errors.AsType[*apperr.Error](err)
		if !ok || ae.Kind != apperr.KindInvalidInput || ae.Code != llm.CodeProviderInvalidInput || ae.Retryable {
			t.Fatalf("%s = %#v, want non-retryable KindInvalidInput %s", name, err, llm.CodeProviderInvalidInput)
		}
	}

	// 1. Invalid UTF-8 in SystemPrompt (doJSONPost marshalRequestJSON) fails locally without HTTP or metering.
	_, err := mod.Client().Stream(ctx, llm.StreamRequest{
		TenantID:     tenantID,
		ProviderID:   respProvID,
		SystemPrompt: badUTF8,
		Input:        []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "ok"}},
	}, nil)
	checkLocalInvalid("bad UTF-8 SystemPrompt", err)

	// 2. Invalid UTF-8 in Responses MessageItem (encodeResponsesMessage marshalRequestJSON) fails locally.
	_, err = mod.Client().Stream(ctx, llm.StreamRequest{
		TenantID:   tenantID,
		ProviderID: respProvID,
		Input:      []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: badUTF8}},
	}, nil)
	checkLocalInvalid("bad UTF-8 Responses MessageItem", err)

	// 3. Invalid UTF-8 in a Gemini Interactions function result fails during local request encoding.
	_, err = mod.Client().Stream(ctx, llm.StreamRequest{
		TenantID:   tenantID,
		ProviderID: gemProvID,
		Input: []llm.InputItem{
			llm.ToolCallItem{CallID: "c1", Name: "fn", Arguments: jsontext.Value(`{}`)},
			llm.ToolResultItem{CallID: "c1", Name: "fn", Output: badUTF8},
		},
	}, nil)
	checkLocalInvalid("bad UTF-8 Gemini Interactions ToolResultItem", err)

	if httpHits != 0 || hook.count() != 0 {
		t.Fatalf("local JSON encode failures must emit 0 HTTP hits and 0 UsageEvents, got hits=%d usage=%d", httpHits, hook.count())
	}
}
