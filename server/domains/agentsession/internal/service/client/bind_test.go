package client_test

import (
	"context"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/client"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

type bindingWire struct {
	stubWire
	model string
}

func (w *bindingWire) Stream(ctx context.Context, target domain.ResolvedTarget, req llm.StreamRequest, onEvent func(llm.StreamEvent) error) (llm.StreamResult, error) {
	w.model = target.BoundModelID()
	return w.stubWire.Stream(ctx, target, req, onEvent)
}

func TestClientAuthorizesBeforeResolutionAndBoundDispatch(t *testing.T) {
	t.Parallel()
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	id := llm.NewProviderID()
	wire, hook := &stubWire{}, &recordingHook{}
	resolutions := 0
	var api llm.Client = client.New(client.Dependencies{
		Wire: wire, Metering: hook,
		TargetResolver: funcResolver(func(_ context.Context, tid uuid.UUID, pid llm.ProviderID) (spi.ResolvedTarget, bool, error) {
			resolutions++
			return spi.ResolvedTarget{
				TenantID: tid, ProviderID: pid, Credential: spi.NoCredential(),
				Config: llm.ResponsesConfig{BaseURL: "https://gw.example/v1", DefaultModel: "chosen"},
				Models: []llm.ModelSpec{{ID: "chosen", ContextWindow: new(int64(256000))}},
			}, true, nil
		}),
	})
	ctx := t.Context()
	const write = public.PermProvidersWrite
	writer := authctxtest.WithMachine(ctx, actor, tenant, authctx.CredentialTenantAPIKey, write)
	bound, err := api.BindModel(writer, tenant, id, "")
	if err != nil {
		t.Fatal(err)
	}
	missingActor := authctxtest.Customer(actor, tenant, write)
	missingActor.ActorID = uuid.Nil()
	for _, tc := range []struct {
		ctx  context.Context
		code string
	}{
		{ctx, authctx.CodeUnauthenticated},
		{authctxtest.WithStaff(ctx, actor, "", write), authctx.CodeWrongPlane},
		{authctx.WithContext(ctx, missingActor), authctx.CodeForbidden},
		{authctxtest.WithCustomer(ctx, actor, uuid.Nil(), write), authctx.CodeTenantRequired},
		{authctxtest.WithCustomer(ctx, actor, uuid.NewV7(), write), authctx.CodeForbidden},
		{authctxtest.WithCustomer(ctx, actor, tenant, public.PermProvidersRead, public.PermChatUse), authctx.CodeForbidden},
	} {
		_, err = api.BindModel(tc.ctx, tenant, id, "")
		_ = apperrtest.RequireCode(t, err, tc.code)
		_, err = api.Stream(tc.ctx, llm.StreamRequest{TenantID: tenant, ProviderID: id}, nil)
		_ = apperrtest.RequireCode(t, err, tc.code)
		_, err = api.Probe(tc.ctx, llm.ProbeProviderInput{TenantID: tenant, ProviderID: id})
		_ = apperrtest.RequireCode(t, err, tc.code)
		_, err = bound.Stream(tc.ctx, llm.StreamRequest{}, nil)
		_ = apperrtest.RequireCode(t, err, tc.code)
	}
	if resolutions != 1 || wire.calls != 0 || hook.count() != 0 {
		t.Fatalf("unauthorized call reached resolver, wire or meter: %d/%d/%d", resolutions, wire.calls, hook.count())
	}
	if _, err = bound.Stream(writer, llm.StreamRequest{}, nil); err != nil || resolutions != 1 || wire.calls != 1 || hook.count() != 1 {
		t.Fatalf("authorized dispatch after denials: %v, resolver/wire/meter: %d/%d/%d", err, resolutions, wire.calls, hook.count())
	}
}

func TestUncataloguedDefaultAllowsStreamAndProbe(t *testing.T) {
	t.Parallel()
	tenant, id := uuid.NewV7(), llm.NewProviderID()
	ctx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), tenant, public.PermProvidersWrite)
	wire, hook := &stubWire{}, &recordingHook{}
	var catalog []llm.ModelSpec
	svc := client.New(client.Dependencies{
		Wire: wire, Metering: hook,
		TargetResolver: funcResolver(func(_ context.Context, tid uuid.UUID, pid llm.ProviderID) (spi.ResolvedTarget, bool, error) {
			return spi.ResolvedTarget{
				TenantID: tid, ProviderID: pid, Models: catalog, Credential: spi.NoCredential(),
				Config: llm.ResponsesConfig{BaseURL: "https://gw.example/v1", DefaultModel: "custom"},
			}, true, nil
		}),
	})
	if res, err := svc.Stream(ctx, llm.StreamRequest{TenantID: tenant, ProviderID: id}, nil); err != nil || res.Model != "custom" || wire.calls != 1 || hook.count() != 1 {
		t.Fatalf("uncatalogued stream: %v, calls=%d, usage=%d", err, wire.calls, hook.count())
	}
	probe := llm.ProbeProviderInput{TenantID: tenant, ProviderID: id}
	if res, err := svc.Probe(ctx, probe); err != nil || !res.OK || res.Model != "custom" || wire.calls != 2 || hook.count() != 2 {
		t.Fatalf("uncatalogued probe: %+v, %v", res, err)
	}
	catalog = []llm.ModelSpec{}
	if _, err := svc.Probe(ctx, probe); !isClientErrCode(err, llm.CodeProviderInvalidInput) || wire.calls != 2 || hook.count() != 2 {
		t.Fatalf("empty catalog probe: %v, calls=%d, usage=%d", err, wire.calls, hook.count())
	}
	if _, err := svc.Stream(ctx, llm.StreamRequest{TenantID: tenant, ProviderID: id}, nil); !isClientErrCode(err, llm.CodeProviderInvalidInput) || wire.calls != 2 || hook.count() != 2 {
		t.Fatalf("empty catalog stream: %v, calls=%d, usage=%d", err, wire.calls, hook.count())
	}
}

func TestProbeWithoutDefaultModelFallsBackToFirstCatalogModel(t *testing.T) {
	t.Parallel()
	tenant, id := uuid.NewV7(), llm.NewProviderID()
	ctx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), tenant, public.PermProvidersWrite)
	wire := &bindingWire{}
	svc := client.New(client.Dependencies{
		Wire: wire,
		TargetResolver: funcResolver(func(_ context.Context, tid uuid.UUID, pid llm.ProviderID) (spi.ResolvedTarget, bool, error) {
			return spi.ResolvedTarget{
				TenantID: tid, ProviderID: pid, Credential: spi.NoCredential(),
				Config: llm.ResponsesConfig{BaseURL: "https://gw.example/v1"},
				Models: []llm.ModelSpec{{ID: "gpt-4o-mini", ContextWindow: new(int64(128000))}, {ID: "gpt-5"}},
			}, true, nil
		}),
	})
	res, err := svc.Probe(ctx, llm.ProbeProviderInput{TenantID: tenant, ProviderID: id})
	if err != nil || !res.OK || res.Model != "gpt-4o-mini" || wire.model != "gpt-4o-mini" {
		t.Fatalf("Probe fallback = (%+v, bound=%q, err=%v), want gpt-4o-mini", res, wire.model, err)
	}
}

func TestBindingChecksCurrentInputAgainstSelectedRow(t *testing.T) {
	t.Parallel()
	models := []llm.ModelSpec{
		{ID: "default", ContextWindow: new(int64(255999)), SupportsVision: new(true)},
		{ID: "chosen", ContextWindow: new(int64(256000)), SupportsVision: new(false)},
	}
	wire := &bindingWire{}
	svc := client.New(client.Dependencies{
		Wire: wire,
		TargetResolver: funcResolver(func(_ context.Context, tid uuid.UUID, pid llm.ProviderID) (spi.ResolvedTarget, bool, error) {
			return spi.ResolvedTarget{
				TenantID: tid, ProviderID: pid, Models: models, Credential: spi.NoCredential(),
				Config: llm.ResponsesConfig{BaseURL: "https://gw.example/v1", DefaultModel: "default"},
			}, true, nil
		}),
	})
	msg := &llm.MessageItem{Role: llm.RoleUser, Text: "hello"}
	req := llm.StreamRequest{TenantID: uuid.NewV7(), ProviderID: llm.NewProviderID(), Model: "chosen", Input: []llm.InputItem{msg}}
	ctx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), req.TenantID, public.PermProvidersWrite)
	bound, err := svc.BindModel(ctx, req.TenantID, req.ProviderID, req.Model)
	if err != nil {
		t.Fatal(err)
	}
	profile := bound.Profile()
	if err := client.EnforceStreamModelCapabilities(profile.Protocol, profile.Model, &req); err != nil {
		t.Fatal(err)
	}
	*profile.Model.SupportsVision = true
	*models[1].SupportsVision = true
	msg.Parts = []llm.ContentPart{{Type: llm.ContentPartTypeImageURL, URL: "https://example.org/image.png"}}
	if _, err := bound.Stream(ctx, req, nil); !isClientErrCode(err, llm.CodeProviderInvalidInput) || wire.calls != 0 {
		t.Fatalf("changed input on original binding: err=%v calls=%d", err, wire.calls)
	}
	if res, err := svc.Stream(ctx, req, nil); err != nil || res.Model != req.Model || wire.model != req.Model {
		t.Fatalf("rebound stream: result=%q bound=%q err=%v", res.Model, wire.model, err)
	}
	*models[1].SupportsVision = false
	if _, err := svc.Stream(ctx, req, nil); !isClientErrCode(err, llm.CodeProviderInvalidInput) || wire.calls != 1 {
		t.Fatalf("rebound text-only model: err=%v calls=%d", err, wire.calls)
	}
	probe := llm.ProbeProviderInput{TenantID: req.TenantID, ProviderID: req.ProviderID}
	if res, err := svc.Probe(ctx, probe); err != nil || !res.OK || res.Model != "default" || wire.model != res.Model {
		t.Fatalf("probe: result=%+v bound=%q err=%v", res, wire.model, err)
	}
}
