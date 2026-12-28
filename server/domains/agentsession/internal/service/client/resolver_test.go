package client_test

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	clientservice "github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/client"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

type stubWire struct {
	mu            sync.Mutex
	calls         int
	lastStreamReq llm.StreamRequest
	streamErr     error
}

type recordingHook struct {
	mu     sync.Mutex
	events []spi.UsageEvent
}

type funcResolver func(ctx context.Context, tenantID uuid.UUID, providerID llm.ProviderID) (spi.ResolvedTarget, bool, error)

func (h *recordingHook) RecordUsage(_ context.Context, ev spi.UsageEvent) {
	h.mu.Lock()
	h.events = append(h.events, ev)
	h.mu.Unlock()
}

func (h *recordingHook) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.events)
}

func (w *stubWire) Stream(_ context.Context, target domain.ResolvedTarget, req llm.StreamRequest, _ func(llm.StreamEvent) error) (llm.StreamResult, error) {
	w.mu.Lock()
	w.calls++
	w.lastStreamReq = req
	err := w.streamErr
	w.mu.Unlock()
	if err != nil {
		return llm.StreamResult{}, err
	}
	model := req.Model
	if model == "" {
		model = target.Endpoint.DefaultModel
	}
	return llm.StreamResult{Model: model, FinishReason: llm.FinishReasonStop}, nil
}

func (f funcResolver) ResolveTarget(ctx context.Context, tenantID uuid.UUID, providerID llm.ProviderID) (spi.ResolvedTarget, bool, error) {
	return f(ctx, tenantID, providerID)
}

func TestCatalogFetcherUsesOnlyTheSavedConnection(t *testing.T) {
	t.Parallel()
	svc := clientservice.New(clientservice.Dependencies{
		TargetResolver: funcResolver(func(context.Context, uuid.UUID, llm.ProviderID) (spi.ResolvedTarget, bool, error) {
			t.Fatal("catalog discovery consulted the host resolver")
			return spi.ResolvedTarget{}, false, nil
		}),
	})
	rec := store.ProviderRecord{
		ID: llm.NewProviderID(), TenantID: uuid.NewV7(), Enabled: true,
		Protocol: llm.ProtocolResponses, AuthMode: llm.AuthModeNone,
		ConfigJSON: []byte(`{"base_url":"https://saved.example/v1"}`), ModelsJSON: []byte(`null`),
	}
	fetch := clientservice.CatalogFetcher(svc, func(_ context.Context, target domain.ResolvedTarget) ([]llm.ModelSpec, error) {
		if target.ProviderID != rec.ID || target.EndpointDigest != crypto.SHA256Hex("https://saved.example/v1") {
			t.Fatal("discovery did not use the stored provider")
		}
		return nil, &llm.ProtocolError{StatusCode: http.StatusTooManyRequests}
	})
	if _, err := fetch(t.Context(), rec); !isClientErrCode(err, llm.CodeUpstreamFailed) {
		t.Fatalf("catalog discovery error = %v, want mapped upstream failure", err)
	}
}

func TestHostTargetResolverOwnershipAndIsolation(t *testing.T) {
	t.Parallel()

	tenantID := uuid.NewV7()
	ctx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), tenantID, public.PermProvidersWrite)
	hostProvID := llm.NewProviderID()
	acpProvID := llm.NewProviderID()
	cred, err := spi.APIKeyCredential(crypto.NewBearer("sk-host-managed"))
	if err != nil {
		t.Fatalf("APIKeyCredential: %v", err)
	}

	wire := &stubWire{}
	svc := clientservice.New(clientservice.Dependencies{
		Wire:                       wire,
		AllowInsecureCustomBaseURL: true,
		TargetResolver: funcResolver(func(_ context.Context, tid uuid.UUID, pid llm.ProviderID) (spi.ResolvedTarget, bool, error) {
			switch pid {
			case hostProvID:
				return spi.ResolvedTarget{
					TenantID:   tid,
					ProviderID: pid,
					Config:     llm.ResponsesConfig{BaseURL: "https://gateway.example.com/v1", DefaultModel: "gpt-5"},
					Models:     []llm.ModelSpec{{ID: "gpt-5", ContextWindow: new(int64(256000))}},
					Credential: cred,
				}, true, nil
			case acpProvID:
				return spi.ResolvedTarget{
					TenantID:   tid,
					ProviderID: pid,
					Config:     llm.ACPConfig{EnvironmentID: "env-1", Command: "agy"},
					Credential: spi.NoCredential(),
				}, true, nil
			default:
				return spi.ResolvedTarget{}, false, nil
			}
		}),
	})

	// 1. Host-owned HTTP provider succeeds without DB configured.
	res, err := svc.Stream(ctx, llm.StreamRequest{TenantID: tenantID, ProviderID: hostProvID}, nil)
	if err != nil || res.Model != "gpt-5" {
		t.Fatalf("host-owned Stream = (%+v, %v)", res, err)
	}

	// 2. Host-owned ACP provider fails closed with CodeTransportUnsupported on BindModel, Stream, and Probe with zero wire calls.
	beforeCalls := wire.calls
	if _, acpErr := svc.BindModel(ctx, tenantID, acpProvID, ""); !isClientErrCode(acpErr, llm.CodeTransportUnsupported) {
		t.Fatalf("ACP BindModel = %v, want %s", acpErr, llm.CodeTransportUnsupported)
	}
	if _, acpErr := svc.Stream(ctx, llm.StreamRequest{TenantID: tenantID, ProviderID: acpProvID}, nil); !isClientErrCode(acpErr, llm.CodeTransportUnsupported) {
		t.Fatalf("ACP Stream = %v, want %s", acpErr, llm.CodeTransportUnsupported)
	}
	if _, acpErr := svc.Probe(ctx, llm.ProbeProviderInput{TenantID: tenantID, ProviderID: acpProvID}); !isClientErrCode(acpErr, llm.CodeTransportUnsupported) {
		t.Fatalf("ACP Probe = %v, want %s", acpErr, llm.CodeTransportUnsupported)
	}
	if wire.calls != beforeCalls {
		t.Fatalf("ACP operations must not dispatch to wire executor, got %d extra calls", wire.calls-beforeCalls)
	}

	// A worker uses the same routing and wire without retaining the caller's context.
	worker := clientservice.WorkerModels(svc)
	bound, err := worker.BindModel(t.Context(), tenantID, hostProvID, "")
	if err != nil {
		t.Fatal(err)
	}
	if res, err := bound.Stream(t.Context(), llm.StreamRequest{}, nil); err != nil || res.Model != "gpt-5" || wire.calls != beforeCalls+1 {
		t.Fatalf("worker stream = (%+v, %v), wire calls = %d", res, err, wire.calls)
	}
	type deviceResolver interface {
		ResolveACPEnvironment(context.Context, uuid.UUID, llm.ProviderID) (string, error)
	}
	device, ok := worker.(deviceResolver)
	if !ok {
		t.Fatal("worker lost ACP resolution")
	}
	if env, err := device.ResolveACPEnvironment(t.Context(), tenantID, acpProvID); err != nil || env != "env-1" {
		t.Fatalf("worker ACP environment = (%q, %v)", env, err)
	}
	if _, exposed := any(svc).(deviceResolver); exposed {
		t.Fatal("direct client exposes worker-only ACP resolution")
	}

	// 3. Unowned provider falls back to DB resolver (which reports unconfigured store cleanly).
	if _, fbErr := svc.Stream(ctx, llm.StreamRequest{TenantID: tenantID, ProviderID: llm.NewProviderID()}, nil); !isClientErrCode(fbErr, llm.CodeProviderStoreFailed) {
		t.Fatalf("unowned fallback = %v, want %s", fbErr, llm.CodeProviderStoreFailed)
	}

	// 4. Host error must NEVER fall back to DB resolver.
	deniedErr := apperr.New(apperr.KindPermissionDenied, "host.quota_denied", "denied by host")
	denied := clientservice.New(clientservice.Dependencies{
		Wire: wire,
		TargetResolver: funcResolver(func(context.Context, uuid.UUID, llm.ProviderID) (spi.ResolvedTarget, bool, error) {
			return spi.ResolvedTarget{}, true, deniedErr
		}),
	})
	if _, hostErr := denied.Stream(ctx, llm.StreamRequest{TenantID: tenantID, ProviderID: hostProvID}, nil); !errors.Is(hostErr, deniedErr) {
		t.Fatalf("host denial must propagate verbatim without fallback, got %v", hostErr)
	}

	// 5. Malformed host targets fail without fallback, including keyless default endpoints.
	badTargets := []spi.ResolvedTarget{
		{TenantID: uuid.NewV7(), ProviderID: hostProvID, Config: llm.ResponsesConfig{DefaultModel: "gpt-5"}, Credential: cred},
		{TenantID: tenantID, ProviderID: hostProvID, Config: llm.ResponsesConfig{DefaultModel: "gpt-5"}},
		{TenantID: tenantID, ProviderID: hostProvID, Config: llm.ResponsesConfig{DefaultModel: "gpt-5"}, Credential: spi.NoCredential()},
		{TenantID: tenantID, ProviderID: hostProvID, Config: llm.DeepSeekResponses("deepseek-flash"), Credential: spi.NoCredential()},
	}
	for i, bad := range badTargets {
		malformed := clientservice.New(clientservice.Dependencies{
			Wire: wire,
			TargetResolver: funcResolver(func(context.Context, uuid.UUID, llm.ProviderID) (spi.ResolvedTarget, bool, error) {
				return bad, true, nil
			}),
		})
		if _, badErr := malformed.Stream(ctx, llm.StreamRequest{TenantID: tenantID, ProviderID: hostProvID}, nil); badErr == nil {
			t.Fatalf("malformed host target[%d] must fail", i)
		}
	}
	if wire.calls != beforeCalls+1 {
		t.Fatal("a rejected target must not dispatch a request")
	}
}

func TestPreflightErrorsDoNotEmitUsageEvents(t *testing.T) {
	t.Parallel()

	tenantID := uuid.NewV7()
	ctx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), tenantID, public.PermProvidersWrite)
	provID := llm.NewProviderID()
	cred, err := spi.APIKeyCredential(crypto.NewBearer("sk-host"))
	if err != nil {
		t.Fatalf("APIKeyCredential: %v", err)
	}
	hook := &recordingHook{}
	wire := &stubWire{}
	svc := clientservice.New(clientservice.Dependencies{
		Wire:                       wire,
		Metering:                   hook,
		AllowInsecureCustomBaseURL: true,
		TargetResolver: funcResolver(func(_ context.Context, tid uuid.UUID, pid llm.ProviderID) (spi.ResolvedTarget, bool, error) {
			return spi.ResolvedTarget{
				TenantID:   tid,
				ProviderID: pid,
				Config:     llm.ResponsesConfig{BaseURL: "https://gateway.example.com/v1", DefaultModel: "gpt-5"},
				Models: []llm.ModelSpec{
					{ID: "gpt-5", ContextWindow: new(int64(256000))},
					{ID: "small", ContextWindow: new(int64(255999))},
					{ID: "unknown"},
				},
				Credential: cred,
			}, true, nil
		}),
	})

	for _, model := range []string{"small", "unknown"} {
		if _, err := svc.BindModel(ctx, tenantID, provID, model); !isClientErrCode(err, llm.CodeProviderInvalidInput) {
			t.Fatalf("BindModel(%q): %v", model, err)
		}
		if _, err := clientservice.WorkerModels(svc).BindModel(t.Context(), tenantID, provID, model); !isClientErrCode(err, llm.CodeProviderInvalidInput) {
			t.Fatalf("worker BindModel(%q): %v", model, err)
		}
		if _, err := svc.Stream(ctx, llm.StreamRequest{TenantID: tenantID, ProviderID: provID, Model: model}, nil); !isClientErrCode(err, llm.CodeProviderInvalidInput) {
			t.Fatalf("Stream(%q): %v", model, err)
		}
	}
	if wire.calls != 0 || hook.count() != 0 {
		t.Fatalf("window rejection reached wire or metering: %d calls, %d events", wire.calls, hook.count())
	}

	// 1. Unlisted model rejected before wire execution must emit 0 UsageEvents.
	if _, listErr := svc.Stream(ctx, llm.StreamRequest{TenantID: tenantID, ProviderID: provID, Model: "gpt-99"}, nil); !isClientErrCode(listErr, llm.CodeProviderInvalidInput) {
		t.Fatalf("unlisted model Stream = %v, want %s", listErr, llm.CodeProviderInvalidInput)
	}
	if hook.count() != 0 {
		t.Fatalf("unlisted model preflight must emit 0 UsageEvents, got %d", hook.count())
	}

	// 2. Local *apperr.Error returned by wire (e.g. capability rejection) must emit 0 UsageEvents.
	wire.streamErr = apperr.New(apperr.KindPrecondition, llm.CodeContinuationUnsupported, "no continuation")
	if _, preErr := svc.Stream(ctx, llm.StreamRequest{TenantID: tenantID, ProviderID: provID}, nil); !isClientErrCode(preErr, llm.CodeContinuationUnsupported) {
		t.Fatalf("preflight Stream = %v, want %s", preErr, llm.CodeContinuationUnsupported)
	}
	if hook.count() != 0 {
		t.Fatalf("local preflight wire errors must emit 0 UsageEvents, got %d", hook.count())
	}

	// 3. Consumer-wrapped *apperr.Error and upstream ProtocolError still emit UsageEvents with resolved protocol and model.
	wire.streamErr = &domain.ConsumerError{Err: apperr.New(apperr.KindConflict, "caller.stop", "stop")}
	if _, abortErr := svc.Stream(ctx, llm.StreamRequest{TenantID: tenantID, ProviderID: provID}, nil); !isClientErrCode(abortErr, "caller.stop") {
		t.Fatalf("consumer abort Stream = %v, want caller.stop", abortErr)
	}
	wire.streamErr = &llm.ProtocolError{StatusCode: http.StatusTooManyRequests, Protocol: llm.ProtocolResponses, Code: "rate_limit", Retryable: true}
	if _, protoErr := svc.Stream(ctx, llm.StreamRequest{TenantID: tenantID, ProviderID: provID}, nil); !isClientErrCode(protoErr, llm.CodeUpstreamFailed) {
		t.Fatalf("protocol error Stream = %v, want %s", protoErr, llm.CodeUpstreamFailed)
	}
	if hook.count() != 2 || hook.events[0].Protocol != llm.ProtocolResponses || hook.events[0].ErrorCode != llm.CodeConsumerAborted || hook.events[0].Model != "gpt-5" || hook.events[1].Protocol != llm.ProtocolResponses || hook.events[1].StatusCode != http.StatusTooManyRequests {
		t.Fatalf("unexpected emitted UsageEvents: %+v", hook.events)
	}
	wire.streamErr = nil
	for _, model := range []string{"small", "unknown"} {
		probe, err := svc.Probe(ctx, llm.ProbeProviderInput{TenantID: tenantID, ProviderID: provID, Model: model})
		if err != nil || !probe.OK || probe.Model != model || wire.lastStreamReq.MaxOutputTokens != 16 {
			t.Fatalf("Probe(%q): %+v, %v", model, probe, err)
		}
	}
}

func TestCatalogCapabilityEnforcementDefaultStoreAndContextWindowMapping(t *testing.T) {
	t.Parallel()

	tenantID := uuid.NewV7()
	ctx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), tenantID, public.PermProvidersWrite)
	provID := llm.NewProviderID()
	cred, err := spi.APIKeyCredential(crypto.NewBearer("sk-host"))
	if err != nil {
		t.Fatalf("APIKeyCredential: %v", err)
	}
	hook := &recordingHook{}
	wire := &stubWire{}
	svc := clientservice.New(clientservice.Dependencies{
		Wire:                       wire,
		Metering:                   hook,
		AllowInsecureCustomBaseURL: true,
		TargetResolver: funcResolver(func(_ context.Context, tid uuid.UUID, pid llm.ProviderID) (spi.ResolvedTarget, bool, error) {
			return spi.ResolvedTarget{
				TenantID:   tid,
				ProviderID: pid,
				Config: llm.GeminiInteractionsConfig{
					BaseURL:      "https://gateway.example.com",
					DefaultModel: "restricted-m",
					Store:        new(false),
				},
				Models: []llm.ModelSpec{
					{
						ID:                "restricted-m",
						ContextWindow:     new(int64(256000)),
						MaxOutputTokens:   new(int64(1024)),
						SupportsTools:     new(false),
						SupportsReasoning: new(false),
						SupportsVision:    new(false),
					},
				},
				Credential: cred,
			}, true, nil
		}),
	})

	// 1. Cataloged ModelSpec rejects tools, reasoning, vision, and excessive max_output_tokens before calling wire or emitting usage.
	badReqs := []llm.StreamRequest{
		{TenantID: tenantID, ProviderID: provID, Tools: []llm.ToolDefinition{{Name: "calc"}}},
		{TenantID: tenantID, ProviderID: provID, ReasoningEffort: llm.ReasoningEffortHigh},
		{TenantID: tenantID, ProviderID: provID, ThinkingBudgetTokens: 2048},
		{TenantID: tenantID, ProviderID: provID, Input: []llm.InputItem{llm.MessageItem{
			Role:  llm.RoleUser,
			Parts: []llm.ContentPart{{Type: llm.ContentPartTypeImageURL, URL: "https://example.com/a.png"}},
		}}},
		{TenantID: tenantID, ProviderID: provID, MaxOutputTokens: 2048},
	}
	for i, bad := range badReqs {
		if _, capErr := svc.Stream(ctx, bad, nil); !isClientErrCode(capErr, llm.CodeProviderInvalidInput) {
			t.Fatalf("badReq[%d] = %v, want %s", i, capErr, llm.CodeProviderInvalidInput)
		}
	}
	if wire.calls != 0 || hook.count() != 0 {
		t.Fatalf("model capability preflight must not invoke wire (%d) or metering (%d)", wire.calls, hook.count())
	}

	// 2. DefaultStore propagates from provider config when req.Store is nil, and explicit req.Store overrides it.
	if _, defErr := svc.Stream(ctx, llm.StreamRequest{
		TenantID:   tenantID,
		ProviderID: provID,
		Input:      []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "ok"}},
	}, nil); defErr != nil {
		t.Fatalf("Stream(default store): %v", defErr)
	}
	if wire.lastStreamReq.Store == nil || *wire.lastStreamReq.Store {
		t.Fatalf("expected DefaultStore=false propagated to wire, got %v", wire.lastStreamReq.Store)
	}
	if _, ovrErr := svc.Stream(ctx, llm.StreamRequest{
		TenantID:   tenantID,
		ProviderID: provID,
		Store:      new(true),
		Input:      []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "ok"}},
	}, nil); ovrErr != nil {
		t.Fatalf("Stream(explicit store override): %v", ovrErr)
	}
	if wire.lastStreamReq.Store == nil || !*wire.lastStreamReq.Store {
		t.Fatalf("expected explicit Store=true override preserved, got %v", wire.lastStreamReq.Store)
	}

	// 3. ProtocolError{ContextWindowExceeded: true} maps cleanly to apperr.KindPrecondition + CodeContextWindowExceeded.
	wire.streamErr = &llm.ProtocolError{
		StatusCode:            http.StatusBadRequest,
		Protocol:              llm.ProtocolGeminiInteractions,
		Code:                  "context_length_exceeded",
		Message:               "context length exceeded",
		ContextWindowExceeded: true,
	}
	_, ctxErr := svc.Stream(ctx, llm.StreamRequest{TenantID: tenantID, ProviderID: provID}, nil)
	ae, ok := errors.AsType[*apperr.Error](ctxErr)
	if !ok || ae.Kind != apperr.KindPrecondition || ae.Code != llm.CodeContextWindowExceeded || !llm.IsContextWindowExceeded(ctxErr) {
		t.Fatalf("ContextWindowExceeded mapping = %#v, want KindPrecondition / %s", ctxErr, llm.CodeContextWindowExceeded)
	}

	// 4. Probe sets Store=false on store-capable providers so probes never persist server residue.
	wire.streamErr = nil
	probeRes, probeErr := svc.Probe(ctx, llm.ProbeProviderInput{TenantID: tenantID, ProviderID: provID})
	if probeErr != nil || !probeRes.OK || wire.lastStreamReq.Store == nil || *wire.lastStreamReq.Store {
		t.Fatalf("Probe store=false check failed: res=%+v store=%v err=%v", probeRes, wire.lastStreamReq.Store, probeErr)
	}

	// 5. Messages catalog MaxOutputTokens clamps default 4096 budget and rejects thinking budget >= model limit.
	msgProvID := llm.NewProviderID()
	msgSvc := clientservice.New(clientservice.Dependencies{
		Wire:                       wire,
		AllowInsecureCustomBaseURL: true,
		TargetResolver: funcResolver(func(_ context.Context, tid uuid.UUID, pid llm.ProviderID) (spi.ResolvedTarget, bool, error) {
			return spi.ResolvedTarget{
				TenantID:   tid,
				ProviderID: pid,
				Config:     llm.MessagesConfig{BaseURL: "https://gateway.example.com", DefaultModel: "claude-small"},
				Models:     []llm.ModelSpec{{ID: "claude-small", ContextWindow: new(int64(256000)), MaxOutputTokens: new(int64(2048))}},
				Credential: cred,
			}, true, nil
		}),
	})
	if _, msgErr := msgSvc.Stream(ctx, llm.StreamRequest{
		TenantID:   tenantID,
		ProviderID: msgProvID,
		Input:      []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "hi"}},
	}, nil); msgErr != nil {
		t.Fatalf("Messages clamped default budget Stream failed: %v", msgErr)
	}
	if wire.lastStreamReq.MaxOutputTokens != 2048 {
		t.Fatalf("expected Messages MaxOutputTokens clamped to catalog limit 2048, got %d", wire.lastStreamReq.MaxOutputTokens)
	}
	if _, thinkErr := msgSvc.Stream(ctx, llm.StreamRequest{
		TenantID:             tenantID,
		ProviderID:           msgProvID,
		ThinkingBudgetTokens: 2048,
	}, nil); !isClientErrCode(thinkErr, llm.CodeProviderInvalidInput) {
		t.Fatalf("Messages thinking_budget >= catalog max_output_tokens = %v, want %s", thinkErr, llm.CodeProviderInvalidInput)
	}

	// 6. Probe clamps probeMaxOutputTokens (16) to catalog MaxOutputTokens when lower (e.g. 8).
	tinyProvID := llm.NewProviderID()
	tinySvc := clientservice.New(clientservice.Dependencies{
		Wire:                       wire,
		AllowInsecureCustomBaseURL: true,
		TargetResolver: funcResolver(func(_ context.Context, tid uuid.UUID, pid llm.ProviderID) (spi.ResolvedTarget, bool, error) {
			return spi.ResolvedTarget{
				TenantID:   tid,
				ProviderID: pid,
				Config:     llm.ResponsesConfig{BaseURL: "https://gateway.example.com/v1", DefaultModel: "tiny-m"},
				Models:     []llm.ModelSpec{{ID: "tiny-m", MaxOutputTokens: new(int64(8))}},
				Credential: cred,
			}, true, nil
		}),
	})
	tinyProbe, tinyErr := tinySvc.Probe(ctx, llm.ProbeProviderInput{TenantID: tenantID, ProviderID: tinyProvID})
	if tinyErr != nil || !tinyProbe.OK || wire.lastStreamReq.MaxOutputTokens != 8 {
		t.Fatalf("Probe tiny catalog cap check failed: res=%+v maxOut=%d err=%v", tinyProbe, wire.lastStreamReq.MaxOutputTokens, tinyErr)
	}
}

func TestBindModelProfileAndSingleUse(t *testing.T) {
	t.Parallel()

	tenantID := uuid.NewV7()
	ctx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), tenantID, public.PermProvidersWrite)
	cred, _ := spi.APIKeyCredential(crypto.NewBearer("sk-bind"))
	pResponses, pGemini, pDeepSeek := llm.NewProviderID(), llm.NewProviderID(), llm.NewProviderID()
	hostTargets := map[llm.ProviderID]spi.ResolvedTarget{
		pResponses: {TenantID: tenantID, ProviderID: pResponses, Config: llm.ResponsesConfig{BaseURL: "https://gw.example/v1", DefaultModel: "gpt-5"}, Models: []llm.ModelSpec{{ID: "gpt-5", ContextWindow: new(int64(256000))}}, Credential: cred},
		pGemini:    {TenantID: tenantID, ProviderID: pGemini, Config: llm.GeminiInteractionsConfig{BaseURL: "https://gw.example", DefaultModel: "gemini-2.5-flash", Store: new(false), CompactionStrategy: &llm.CompactionStrategy{Mode: llm.CompactionStrategyDisabled, SummaryModel: "gemini-lite"}}, Models: []llm.ModelSpec{{ID: "gemini-2.5-flash", ContextWindow: new(int64(256000))}}, Credential: cred},
		pDeepSeek:  {TenantID: tenantID, ProviderID: pDeepSeek, Config: llm.DeepSeekResponses("deepseek-flash"), Models: []llm.ModelSpec{{ID: "deepseek-flash", ContextWindow: new(int64(256000))}}, Credential: cred},
	}
	var resolves atomic.Int32
	wire, hook := &stubWire{}, &recordingHook{}
	svc := clientservice.New(clientservice.Dependencies{
		Wire: wire, Metering: hook, AllowInsecureCustomBaseURL: true,
		TargetResolver: funcResolver(func(_ context.Context, _ uuid.UUID, pid llm.ProviderID) (spi.ResolvedTarget, bool, error) {
			resolves.Add(1)
			tgt, ok := hostTargets[pid]
			return tgt, ok, nil
		}),
	})

	// Compare each authenticated binding with the explicit canonical route
	// under the same identity, not with a digest of an unauthenticated URL.
	hostDigest := func(id llm.ProviderID, route string) string {
		t.Helper()
		original := hostTargets[id]
		defer func() { hostTargets[id] = original }()
		target := original
		target.Config = llm.ResponsesConfig{BaseURL: route, DefaultModel: "gpt-5"}
		target.Models = []llm.ModelSpec{{ID: "gpt-5", ContextWindow: new(int64(256000))}}
		hostTargets[id] = target
		bound, bindErr := svc.BindModel(ctx, tenantID, id, "")
		if bindErr != nil {
			t.Fatal(bindErr)
		}
		got := bound.Profile().EndpointDigest
		if len(got) != 64 || got == crypto.SHA256Hex(route) {
			t.Fatal("host identity is missing from the bound route")
		}
		return got
	}
	bmResponses, err := svc.BindModel(ctx, tenantID, pResponses, "")
	if err != nil || bmResponses.Profile().Protocol != llm.ProtocolResponses || bmResponses.Profile().EndpointDigest != hostDigest(pResponses, "https://gw.example/v1") ||
		bmResponses.Profile().Stateful || !bmResponses.Profile().Capabilities.SupportsEncryptedReasoning ||
		*bmResponses.Profile().Model.ContextWindow != 256000 || bmResponses.Profile().Compaction.Mode != llm.CompactionStrategyAuto {
		t.Fatalf("BindModel(responses) = (%+v, %v)", bmResponses, err)
	}
	snapshot := bmResponses.Profile()
	*snapshot.Model.ContextWindow = 1
	if *bmResponses.Profile().Model.ContextWindow != 256000 {
		t.Fatal("mutating a returned profile changed the bound model")
	}
	bmGemini, err := svc.BindModel(ctx, tenantID, pGemini, "")
	if err != nil || bmGemini.Profile().Protocol != llm.ProtocolGeminiInteractions || bmGemini.Profile().EndpointDigest != hostDigest(pGemini, "https://gw.example/v1beta") || bmGemini.Profile().Stateful || bmGemini.Profile().Compaction != (llm.CompactionStrategy{Mode: llm.CompactionStrategyDisabled, SummaryModel: "gemini-lite"}) {
		t.Fatalf("BindModel(gemini_interactions store=false) = (%+v, %v)", bmGemini, err)
	}
	if bmDS, dsErr := svc.BindModel(ctx, tenantID, pDeepSeek, ""); dsErr != nil || bmDS.Profile().Protocol != llm.ProtocolDeepSeekResponses ||
		bmDS.Profile().EndpointDigest != hostDigest(pDeepSeek, llm.DeepSeekBaseURL) || bmDS.Profile().Stateful || bmDS.Profile().Capabilities.SupportsEncryptedReasoning {
		t.Fatalf("BindModel(deepseek responses) = (%+v, %v)", bmDS, dsErr)
	}

	r0, w0, h0 := resolves.Load(), wire.calls, hook.count()
	for _, bad := range []llm.StreamRequest{{TenantID: uuid.NewV7()}, {ProviderID: pGemini}, {Model: "other"}} {
		if _, mErr := bmResponses.Stream(ctx, bad, nil); !isClientErrCode(mErr, llm.CodeProviderInvalidInput) {
			t.Fatalf("mismatch Stream(%+v) = %v", bad, mErr)
		}
	}
	if wire.calls != w0 || hook.count() != h0 {
		t.Fatalf("mismatch invoked wire/metering: %d/%d", wire.calls-w0, hook.count()-h0)
	}
	if res, sErr := bmResponses.Stream(ctx, llm.StreamRequest{}, nil); sErr != nil || res.Model != "gpt-5" || hook.events[h0].TenantID != tenantID || hook.events[h0].ProviderID != pResponses || hook.events[h0].Protocol != llm.ProtocolResponses || hook.events[h0].Operation != spi.OperationStream {
		t.Fatalf("bound Stream = (%+v, %v, ev=%+v)", res, sErr, hook.events)
	}
	if _, rErr := bmResponses.Stream(ctx, llm.StreamRequest{}, nil); !isClientErrCode(rErr, llm.CodeProviderInvalidInput) {
		t.Fatalf("reuse after Stream = %v", rErr)
	}
	var okCount atomic.Int32
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, sErr := bmGemini.Stream(ctx, llm.StreamRequest{ProviderID: pGemini}, nil); sErr == nil {
				okCount.Add(1)
			}
		})
	}
	wg.Wait()
	if okCount.Load() != 1 || resolves.Load() != r0 || wire.lastStreamReq.Store == nil || *wire.lastStreamReq.Store {
		t.Fatalf("concurrent single-use = (ok=%d resolves=%d store=%v)", okCount.Load(), resolves.Load()-r0, wire.lastStreamReq.Store)
	}
}

func TestUnknownItemCanReplayOnRejectsCompaction(t *testing.T) {
	t.Parallel()

	allCaps := llm.CapabilitiesFor(llm.ResponsesConfig{})
	var noCaps llm.ProviderCapabilities

	tests := []struct {
		name string
		item llm.UnknownItem
		caps llm.ProviderCapabilities
		want bool
	}{
		{"responses compaction without ciphertext", llm.UnknownItem{Protocol: llm.ProtocolResponses, Raw: jsontext.Value(`{"type":"compaction"}`)}, allCaps, false},
		{"responses compaction with ciphertext", llm.UnknownItem{Protocol: llm.ProtocolResponses, Raw: jsontext.Value(`{"type":"compaction","encrypted_content":"enc"}`)}, allCaps, false},
		{"responses ordinary unknown", llm.UnknownItem{Protocol: llm.ProtocolResponses, Raw: jsontext.Value(`{"type":"web_search_call"}`)}, noCaps, true},
		{"responses encrypted reasoning disallowed", llm.UnknownItem{Protocol: llm.ProtocolResponses, Raw: jsontext.Value(`{"type":"reasoning","encrypted_content":"enc"}`)}, noCaps, false},
		{"responses encrypted reasoning allowed", llm.UnknownItem{Protocol: llm.ProtocolResponses, Raw: jsontext.Value(`{"type":"reasoning","encrypted_content":"enc"}`)}, allCaps, true},
		{"responses null encrypted_content", llm.UnknownItem{Protocol: llm.ProtocolResponses, Raw: jsontext.Value(`{"type":"reasoning","encrypted_content":null}`)}, noCaps, true},
		{"responses invalid json", llm.UnknownItem{Protocol: llm.ProtocolResponses, Raw: jsontext.Value(`{`)}, allCaps, false},
		{"deepseek requires typed reasoning", llm.UnknownItem{Protocol: llm.ProtocolDeepSeekResponses, Raw: jsontext.Value(`{"type":"reasoning"}`)}, llm.CapabilitiesFor(llm.DeepSeekResponsesConfig{}), false},
		{"non-responses unknown", llm.UnknownItem{Protocol: llm.ProtocolMessages, Raw: jsontext.Value(`{"type":"server_tool_use"}`)}, noCaps, true},
	}
	for _, tc := range tests {
		if got := tc.item.CanReplayOn(tc.caps); got != tc.want {
			t.Errorf("%s: CanReplayOn() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func isClientErrCode(err error, want string) bool {
	ae, ok := errors.AsType[*apperr.Error](err)
	return ok && ae.Code == want
}
