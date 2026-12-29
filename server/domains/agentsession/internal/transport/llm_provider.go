// Package transport mounts customer-plane memoh.llmrequests.v1.LlmProviderService RPCs.
package transport

import (
	"context"
	"maps"
	"slices"
	"strings"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	llmrequestsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1/llmrequestsv1connect"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const (
	serviceLlmProviderName = "LlmProviderService"
	fieldProviderID        = "provider_id"
)

var _ llmrequestsv1connect.LlmProviderServiceHandler = (*Handler)(nil)

// Handler implements customer-plane memoh.llmrequests.v1.LlmProviderService ConnectRPC procedures.
type Handler struct {
	svc llm.Service
}

// NewHandler constructs a Handler backed by svc.
func NewHandler(svc llm.Service) *Handler {
	return &Handler{svc: svc}
}

// RegisterPublic mounts memoh.llmrequests.v1.LlmProviderService onto reg and router.
func (h *Handler) RegisterPublic(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if reg == nil {
		return
	}
	sd := llmrequestsv1.File_memoh_llmrequests_v1_llm_provider_proto.Services().ByName(serviceLlmProviderName)
	reg.MountRouter(router, sd, func(srv *connect.Server) {
		llmrequestsv1connect.RegisterLlmProviderServiceHandler(srv, h)
	})
}

// CreateProvider creates one tenant-scoped LLM provider without echoing secret material.
func (h *Handler) CreateProvider(
	ctx context.Context,
	req *llmrequestsv1.CreateProviderRequest,
) (*llmrequestsv1.CreateProviderResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	cfg, err := fromProtoCreateProtocolConfig(req)
	if err != nil {
		return nil, err
	}
	authMode, err := fromProtoCreateAuthMode(req.GetAuthMode())
	if err != nil {
		return nil, err
	}
	models, err := fromProtoModelSpecs(req.GetModels())
	if err != nil {
		return nil, err
	}
	var modelSettings *llm.ModelSettings
	if req.GetModelSettings() != nil {
		modelSettings, err = fromProtoModelSettings(req.GetModelSettings())
		if err != nil {
			return nil, err
		}
	}
	ownerScope, err := fromProtoOwnerScope(req.GetOwnerScope(), true)
	if err != nil {
		return nil, err
	}
	created, err := h.svc.CreateProvider(ctx, llm.CreateProviderInput{
		TenantID:      ac.TenantID,
		OwnerScope:    ownerScope,
		DisplayName:   req.GetDisplayName(),
		Config:        cfg,
		Models:        models,
		ModelSettings: modelSettings,
		AuthMode:      authMode,
		Secret:        crypto.NewBearer(req.GetApiKey()),
		Enabled:       req.Enabled,
	})
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	return &llmrequestsv1.CreateProviderResponse{Provider: toProtoProvider(created)}, nil
}

// GetProvider returns one safe tenant-scoped LLM provider view.
func (h *Handler) GetProvider(
	ctx context.Context,
	req *llmrequestsv1.GetProviderRequest,
) (*llmrequestsv1.GetProviderResponse, error) {
	tenantID, providerID, err := providerTarget(ctx, req.GetProviderId())
	if err != nil {
		return nil, err
	}
	item, err := h.svc.GetProvider(ctx, tenantID, providerID)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	return &llmrequestsv1.GetProviderResponse{Provider: toProtoProvider(item)}, nil
}

// GetModelCatalog reads one provider's selection facts without a session or a probe.
func (h *Handler) GetModelCatalog(
	ctx context.Context,
	req *llmrequestsv1.GetModelCatalogRequest,
) (*llmrequestsv1.GetModelCatalogResponse, error) {
	tenantID, providerID, err := providerTarget(ctx, req.GetProviderId())
	if err != nil {
		return nil, err
	}
	catalog, err := h.svc.ListModels(ctx, tenantID, providerID)
	if err != nil {
		return nil, err
	}
	out := &llmrequestsv1.GetModelCatalogResponse{}
	switch c := catalog.(type) {
	case llm.HTTPModelCatalog:
		http := &llmrequestsv1.GetModelCatalogResponse_Http{
			DefaultModel:  c.DefaultModel,
			ModelSettings: toProtoModelSettings(c.ModelSettings),
		}
		if c.Models != nil {
			http.Catalog = &llmrequestsv1.ModelCatalog{Models: toProtoModelSpecs(c.Models)}
		}
		out.Catalog = &llmrequestsv1.GetModelCatalogResponse_Http_{Http: http}
	case llm.ACPModelCatalog:
		acp := &llmrequestsv1.GetModelCatalogResponse_Acp{DefaultModel: c.DefaultModel}
		if c.ModelOption != nil {
			acp.ModelOption = toProtoACPOption(*c.ModelOption)
		}
		out.Catalog = &llmrequestsv1.GetModelCatalogResponse_Acp_{Acp: acp}
	default:
		return nil, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "unsupported model catalog")
	}
	setNoStore(ctx)
	return out, nil
}

// RefreshModelCatalog refreshes a saved provider's catalog and returns its safe management view.
func (h *Handler) RefreshModelCatalog(
	ctx context.Context,
	req *llmrequestsv1.RefreshModelCatalogRequest,
) (*llmrequestsv1.RefreshModelCatalogResponse, error) {
	tenantID, providerID, err := providerTarget(ctx, req.GetProviderId())
	if err != nil {
		return nil, err
	}
	result, err := h.svc.RefreshModelCatalog(ctx, llm.RefreshModelCatalogInput{
		TenantID: tenantID, ProviderID: providerID, ModelsDevSource: req.GetModelsDevSource(),
	})
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	return &llmrequestsv1.RefreshModelCatalogResponse{
		Provider: toProtoProvider(result.Provider), FilledContextWindows: result.FilledContextWindows,
	}, nil
}

// ProbeAcpProvider connects to the bound workspace daemon, discovers ACP options, and persists them.
func (h *Handler) ProbeAcpProvider(
	ctx context.Context,
	req *llmrequestsv1.ProbeAcpProviderRequest,
) (*llmrequestsv1.ProbeAcpProviderResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	providerID, err := parseProviderID(req.GetProviderId())
	if err != nil {
		return nil, err
	}
	prov, err := h.svc.ProbeACPProvider(ctx, llm.ProbeACPProviderInput{
		TenantID:         ac.TenantID,
		ActorID:          ac.ActorID,
		ProviderID:       providerID,
		WorkingDirectory: req.GetWorkingDirectory(),
	})
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	return &llmrequestsv1.ProbeAcpProviderResponse{
		Provider: toProtoProvider(prov),
	}, nil
}

// ListAcpEnvironments lists tenant workspaces visible to the caller that can host ACP clients.
func (h *Handler) ListAcpEnvironments(
	ctx context.Context,
	_ *llmrequestsv1.ListAcpEnvironmentsRequest,
) (*llmrequestsv1.ListAcpEnvironmentsResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	envs, err := h.svc.ListACPEnvironments(ctx, ac.TenantID)
	if err != nil {
		return nil, err
	}
	out := make([]*llmrequestsv1.AcpEnvironment, 0, len(envs))
	for _, env := range envs {
		out = append(out, &llmrequestsv1.AcpEnvironment{
			WorkspaceId: env.WorkspaceID,
			Name:        env.Name,
			Online:      env.Online,
			SupportsAcp: env.SupportsACP,
		})
	}
	setNoStore(ctx)
	return &llmrequestsv1.ListAcpEnvironmentsResponse{Items: out}, nil
}

// TransferProviderScope migrates a provider between personal user scope and team tenant scope.
func (h *Handler) TransferProviderScope(
	ctx context.Context,
	req *llmrequestsv1.TransferProviderScopeRequest,
) (*llmrequestsv1.TransferProviderScopeResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	providerID, err := parseProviderID(req.GetProviderId())
	if err != nil {
		return nil, err
	}
	targetScope, err := fromProtoOwnerScope(req.GetTargetScope(), false)
	if err != nil {
		return nil, err
	}
	res, err := h.svc.TransferProviderScope(ctx, llm.TransferProviderScopeInput{
		TenantID:    ac.TenantID,
		ActorID:     ac.ActorID,
		ProviderID:  providerID,
		TargetScope: targetScope,
	})
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	return &llmrequestsv1.TransferProviderScopeResponse{
		Provider: toProtoProvider(res.Provider),
		Changed:  res.Changed,
	}, nil
}

// GetAcpClientUsage returns cached or refreshed usage telemetry for an ACP provider.
func (h *Handler) GetAcpClientUsage(
	ctx context.Context,
	req *llmrequestsv1.GetAcpClientUsageRequest,
) (*llmrequestsv1.GetAcpClientUsageResponse, error) {
	tenantID, providerID, err := providerTarget(ctx, req.GetProviderId())
	if err != nil {
		return nil, err
	}
	usage, err := h.svc.GetACPClientUsage(ctx, llm.GetACPClientUsageInput{
		TenantID:      tenantID,
		ProviderID:    providerID,
		Cached:        req.GetCached(),
		MaxAgeSeconds: req.MaxAgeSeconds,
	})
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	return &llmrequestsv1.GetAcpClientUsageResponse{
		Usage: toProtoACPClientUsage(usage),
	}, nil
}

// ListProviders returns a keyset-paginated page of tenant-scoped LLM providers.
func (h *Handler) ListProviders(
	ctx context.Context,
	req *llmrequestsv1.ListProvidersRequest,
) (*llmrequestsv1.ListProvidersResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	protocol, err := fromProtoProtocolFilter(req.GetProtocol())
	if err != nil {
		return nil, err
	}
	ownerScope, err := fromProtoOwnerScope(req.GetOwnerScope(), true)
	if err != nil {
		return nil, err
	}
	page, err := h.svc.ListProviders(ctx, llm.ListProvidersParams{
		TenantID:   ac.TenantID,
		Protocol:   protocol,
		OwnerScope: ownerScope,
		Enabled:    req.Enabled,
		PageSize:   req.GetPageSize(),
		PageToken:  req.GetPageToken(),
	})
	if err != nil {
		return nil, err
	}
	items := make([]*llmrequestsv1.LlmProvider, 0, len(page.Items))
	for _, p := range page.Items {
		items = append(items, toProtoProvider(p))
	}
	setNoStore(ctx)
	return &llmrequestsv1.ListProvidersResponse{
		Items:         items,
		NextPageToken: page.NextPageToken,
		PrevPageToken: page.PrevPageToken,
	}, nil
}

// UpdateProvider mutates an existing tenant-scoped LLM provider.
func (h *Handler) UpdateProvider(
	ctx context.Context,
	req *llmrequestsv1.UpdateProviderRequest,
) (*llmrequestsv1.UpdateProviderResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return nil, err
	}
	in, err := buildUpdateProviderInput(ac.TenantID, req)
	if err != nil {
		return nil, err
	}
	updated, discover, err := h.svc.UpdateProvider(ctx, in)
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	return &llmrequestsv1.UpdateProviderResponse{Provider: toProtoProvider(updated), DiscoverModels: discover}, nil
}

// DeleteProvider removes an existing tenant-scoped LLM provider.
func (h *Handler) DeleteProvider(
	ctx context.Context,
	req *llmrequestsv1.DeleteProviderRequest,
) (*llmrequestsv1.DeleteProviderResponse, error) {
	tenantID, providerID, err := providerTarget(ctx, req.GetProviderId())
	if err != nil {
		return nil, err
	}
	if err := h.svc.DeleteProvider(ctx, tenantID, providerID); err != nil {
		return nil, err
	}
	return &llmrequestsv1.DeleteProviderResponse{}, nil
}

// ProbeProvider tests live connectivity and credential validity for a tenant-scoped LLM provider.
func (h *Handler) ProbeProvider(
	ctx context.Context,
	req *llmrequestsv1.ProbeProviderRequest,
) (*llmrequestsv1.ProbeProviderResponse, error) {
	tenantID, providerID, err := providerTarget(ctx, req.GetProviderId())
	if err != nil {
		return nil, err
	}
	res, err := h.svc.ProbeProvider(ctx, llm.ProbeProviderInput{
		TenantID:   tenantID,
		ProviderID: providerID,
		Model:      req.GetModel(),
	})
	if err != nil {
		return nil, err
	}
	setNoStore(ctx)
	return &llmrequestsv1.ProbeProviderResponse{
		Ok:        res.OK,
		Model:     res.Model,
		TtftMs:    res.TTFT.Milliseconds(),
		ElapsedMs: res.Elapsed.Milliseconds(),
		Message:   res.Message,
	}, nil
}

func buildUpdateProviderInput(
	tenantID uuid.UUID,
	req *llmrequestsv1.UpdateProviderRequest,
) (llm.UpdateProviderInput, error) {
	providerID, err := parseProviderID(req.GetProviderId())
	if err != nil {
		return llm.UpdateProviderInput{}, err
	}
	var cfg llm.ProtocolConfig
	if req.GetProtocolConfig() != nil {
		cfg, err = fromProtoUpdateProtocolConfig(req)
		if err != nil {
			return llm.UpdateProviderInput{}, err
		}
	}
	var authMode *llm.AuthMode
	if req.AuthMode != nil {
		mode, modeErr := fromProtoUpdateAuthMode(req.GetAuthMode())
		if modeErr != nil {
			return llm.UpdateProviderInput{}, modeErr
		}
		authMode = &mode
	}
	var models *[]llm.ModelSpec
	if req.GetModelCatalog() != nil {
		parsed, modErr := fromProtoModelCatalog(req.GetModelCatalog())
		if modErr != nil {
			return llm.UpdateProviderInput{}, modErr
		}
		models = &parsed
	}
	var modelSettings *llm.ModelSettings
	if req.GetModelSettings() != nil {
		modelSettings, err = fromProtoModelSettings(req.GetModelSettings())
		if err != nil {
			return llm.UpdateProviderInput{}, err
		}
	}
	secretUpdate, err := fromProtoSecretUpdate(req.ApiKey, req.GetClearSecret())
	if err != nil {
		return llm.UpdateProviderInput{}, err
	}
	return llm.UpdateProviderInput{
		TenantID:      tenantID,
		ProviderID:    providerID,
		DisplayName:   req.DisplayName,
		Config:        cfg,
		Models:        models,
		ModelSettings: modelSettings,
		AuthMode:      authMode,
		SecretUpdate:  secretUpdate,
		Enabled:       req.Enabled,
	}, nil
}

func providerTarget(ctx context.Context, raw string) (uuid.UUID, llm.ProviderID, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return uuid.Nil(), llm.ProviderID{}, err
	}
	id, err := parseProviderID(raw)
	return ac.TenantID, id, err
}

func parseProviderID(raw string) (llm.ProviderID, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return llm.ProviderID{}, apperr.FieldError(llm.CodeProviderInvalidInput, "provider_id is required", fieldProviderID, apperr.ViolationRequired, "provider_id is required")
	}
	id, err := llm.ParseProviderID(trimmed)
	if err != nil || id.IsZero() {
		return llm.ProviderID{}, apperr.FieldError(llm.CodeProviderInvalidInput, "invalid provider_id", fieldProviderID, apperr.ViolationInvalidFormat, "must be a valid llmp_* identifier")
	}
	return id, nil
}

func fromProtoProtocolFilter(p llmrequestsv1.Protocol) (llm.Protocol, error) {
	switch p {
	case llmrequestsv1.Protocol_PROTOCOL_UNSPECIFIED:
		return "", nil
	case llmrequestsv1.Protocol_PROTOCOL_RESPONSES:
		return llm.ProtocolResponses, nil
	case llmrequestsv1.Protocol_PROTOCOL_DEEP_SEEK_RESPONSES:
		return llm.ProtocolDeepSeekResponses, nil
	case llmrequestsv1.Protocol_PROTOCOL_CHAT_COMPLETIONS:
		return llm.ProtocolChatCompletions, nil
	case llmrequestsv1.Protocol_PROTOCOL_MESSAGES:
		return llm.ProtocolMessages, nil
	case llmrequestsv1.Protocol_PROTOCOL_GEMINI_INTERACTIONS:
		return llm.ProtocolGeminiInteractions, nil
	case llmrequestsv1.Protocol_PROTOCOL_ACP:
		return llm.ProtocolACP, nil
	default:
		return "", apperr.FieldError(llm.CodeProviderInvalidInput, "invalid protocol", "protocol", apperr.ViolationInvalidEnum, "unsupported protocol")
	}
}

func fromProtoCreateAuthMode(m llmrequestsv1.AuthMode) (llm.AuthMode, error) {
	if m == llmrequestsv1.AuthMode_AUTH_MODE_UNSPECIFIED {
		return "", nil
	}
	return fromProtoExplicitAuthMode(m, "unsupported auth_mode")
}

func fromProtoUpdateAuthMode(m llmrequestsv1.AuthMode) (llm.AuthMode, error) {
	return fromProtoExplicitAuthMode(m, "auth_mode must be explicitly specified")
}

func fromProtoExplicitAuthMode(m llmrequestsv1.AuthMode, description string) (llm.AuthMode, error) {
	switch m {
	case llmrequestsv1.AuthMode_AUTH_MODE_API_KEY:
		return llm.AuthModeAPIKey, nil
	case llmrequestsv1.AuthMode_AUTH_MODE_NONE:
		return llm.AuthModeNone, nil
	case llmrequestsv1.AuthMode_AUTH_MODE_OAUTH:
		return llm.AuthModeOAuth, nil
	default:
		return "", apperr.FieldError(llm.CodeProviderInvalidInput, "invalid auth_mode", "auth_mode", apperr.ViolationInvalidEnum, description)
	}
}

// fromProtoModelCatalog converts a non-nil proto ModelCatalog into a non-nil slice so empty replaces the catalog.
func fromProtoModelCatalog(catalog *llmrequestsv1.ModelCatalog) ([]llm.ModelSpec, error) {
	parsed, err := fromProtoModelSpecs(catalog.GetModels())
	if err != nil {
		return nil, err
	}
	if parsed == nil {
		return []llm.ModelSpec{}, nil
	}
	return parsed, nil
}

func fromProtoModelSpecs(raw []*llmrequestsv1.ModelSpec) ([]llm.ModelSpec, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]llm.ModelSpec, 0, len(raw))
	for _, entry := range raw {
		if entry == nil {
			return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "model entry must not be nil", "models", apperr.ViolationRequired, "model entry must not be nil")
		}
		out = append(out, llm.ModelSpec{
			ID:                entry.GetId(),
			DisplayName:       entry.GetDisplayName(),
			ContextWindow:     entry.ContextWindow,
			MaxOutputTokens:   entry.MaxOutputTokens,
			SupportsTools:     entry.SupportsTools,
			SupportsReasoning: entry.SupportsReasoning,
			SupportsVision:    entry.SupportsVision,
			Effort:            fromProtoModelEffort(entry.GetEffort()),
			ServiceTiers:      modelOptions[llm.ServiceTier](entry.GetServiceTiers()),
		})
	}
	return out, nil
}

func modelOptions[To, From ~string](in []From) []To {
	if in == nil {
		return nil
	}
	out := make([]To, len(in))
	for i, value := range in {
		out[i] = To(value)
	}
	return out
}

func fromProtoModelEffort(in *llmrequestsv1.ModelEffort) *llm.ModelEffort {
	if in == nil {
		return nil
	}
	return &llm.ModelEffort{
		SupportedLevels: modelOptions[llm.ReasoningEffort](in.GetSupportedLevels()),
		DefaultLevel:    llm.ReasoningEffort(in.GetDefaultLevel()),
	}
}

// fromProtoModelSettings converts a non-nil proto ModelSettings message without normalizing or filtering values.
func fromProtoModelSettings(in *llmrequestsv1.ModelSettings) (*llm.ModelSettings, error) {
	var overrides []llm.ModelOverrideRule
	if raw := in.GetModelOverrides(); len(raw) > 0 {
		overrides = make([]llm.ModelOverrideRule, 0, len(raw))
		for _, entry := range raw {
			if entry == nil {
				return nil, apperr.FieldError(
					llm.CodeProviderInvalidInput,
					"model override rule must not be nil",
					"model_settings.model_overrides",
					apperr.ViolationRequired,
					"model override rule must not be nil",
				)
			}
			overrides = append(overrides, llm.ModelOverrideRule{
				Pattern:         entry.GetPattern(),
				ContextWindow:   entry.ContextWindow,
				MaxOutputTokens: entry.MaxOutputTokens,
				Effort:          fromProtoModelEffort(entry.GetEffort()),
				ServiceTiers:    modelOptions[llm.ServiceTier](entry.GetServiceTiers()),
			})
		}
	}
	return &llm.ModelSettings{
		ExtraModelIDs:  slices.Clone(in.GetExtraModelIds()),
		ModelOverrides: overrides,
	}, nil
}

func fromProtoSecretUpdate(apiKey *string, clearSecret bool) (llm.SecretUpdate, error) {
	hasNonEmptyKey := apiKey != nil && strings.TrimSpace(*apiKey) != ""
	if clearSecret && hasNonEmptyKey {
		return llm.KeepSecret(), apperr.FieldError(
			llm.CodeProviderInvalidInput,
			"clear_secret cannot be combined with a non-empty api_key",
			"clear_secret",
			apperr.ViolationNotAllowed,
			"clear_secret and api_key are mutually exclusive",
		)
	}
	if clearSecret {
		return llm.ClearSecret(), nil
	}
	if hasNonEmptyKey {
		return llm.ReplaceSecret(crypto.NewBearer(*apiKey)), nil
	}
	return llm.KeepSecret(), nil
}

func fromProtoCreateProtocolConfig(req *llmrequestsv1.CreateProviderRequest) (llm.ProtocolConfig, error) {
	switch cfg := req.GetProtocolConfig().(type) {
	case *llmrequestsv1.CreateProviderRequest_Responses:
		return fromProtoResponses(cfg.Responses)
	case *llmrequestsv1.CreateProviderRequest_DeepSeekResponses:
		return fromProtoDeepSeekResponses(cfg.DeepSeekResponses)
	case *llmrequestsv1.CreateProviderRequest_ChatCompletions:
		return fromProtoChatCompletions(cfg.ChatCompletions)
	case *llmrequestsv1.CreateProviderRequest_Messages:
		return fromProtoMessages(cfg.Messages)
	case *llmrequestsv1.CreateProviderRequest_GeminiInteractions:
		return fromProtoGeminiInteractions(cfg.GeminiInteractions)
	case *llmrequestsv1.CreateProviderRequest_Acp:
		return fromProtoACP(cfg.Acp)
	default:
		return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "protocol_config is required", "protocol_config", apperr.ViolationRequired, "protocol_config is required")
	}
}

func fromProtoUpdateProtocolConfig(req *llmrequestsv1.UpdateProviderRequest) (llm.ProtocolConfig, error) {
	switch cfg := req.GetProtocolConfig().(type) {
	case *llmrequestsv1.UpdateProviderRequest_Responses:
		return fromProtoResponses(cfg.Responses)
	case *llmrequestsv1.UpdateProviderRequest_DeepSeekResponses:
		return fromProtoDeepSeekResponses(cfg.DeepSeekResponses)
	case *llmrequestsv1.UpdateProviderRequest_ChatCompletions:
		return fromProtoChatCompletions(cfg.ChatCompletions)
	case *llmrequestsv1.UpdateProviderRequest_Messages:
		return fromProtoMessages(cfg.Messages)
	case *llmrequestsv1.UpdateProviderRequest_GeminiInteractions:
		return fromProtoGeminiInteractions(cfg.GeminiInteractions)
	case *llmrequestsv1.UpdateProviderRequest_Acp:
		return fromProtoACP(cfg.Acp)
	default:
		return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "unsupported protocol_config", "protocol_config", apperr.ViolationInvalidEnum, "unsupported protocol_config")
	}
}

func missingProviderConfig(field string) error {
	message := field + " config is required"
	return apperr.FieldError(llm.CodeProviderInvalidInput, message, field, apperr.ViolationRequired, message)
}

func fromProtoResponses(p *llmrequestsv1.ResponsesProviderConfig) (llm.ProtocolConfig, error) {
	if p == nil {
		return nil, missingProviderConfig("responses")
	}
	compaction, err := fromProtoCompactionStrategy(p.GetCompactionStrategy(), "responses.compaction_strategy")
	if err != nil {
		return nil, err
	}
	return llm.ResponsesConfig{
		BaseURL:            p.GetBaseUrl(),
		DefaultModel:       p.GetDefaultModel(),
		Organization:       p.GetOrganization(),
		CompactionStrategy: compaction,
	}, nil
}

func fromProtoDeepSeekResponses(p *llmrequestsv1.DeepSeekResponsesProviderConfig) (llm.ProtocolConfig, error) {
	if p == nil {
		return nil, missingProviderConfig("deep_seek_responses")
	}
	compaction, err := fromProtoCompactionStrategy(p.GetCompactionStrategy(), "deep_seek_responses.compaction_strategy")
	if err != nil {
		return nil, err
	}
	return llm.DeepSeekResponsesConfig{
		BaseURL:            p.GetBaseUrl(),
		DefaultModel:       p.GetDefaultModel(),
		CompactionStrategy: compaction,
	}, nil
}

func fromProtoChatCompletions(p *llmrequestsv1.ChatCompletionsProviderConfig) (llm.ProtocolConfig, error) {
	if p == nil {
		return nil, missingProviderConfig("chat_completions")
	}
	compaction, err := fromProtoCompactionStrategy(p.GetCompactionStrategy(), "chat_completions.compaction_strategy")
	if err != nil {
		return nil, err
	}
	return llm.ChatCompletionsConfig{
		BaseURL:            p.GetBaseUrl(),
		DefaultModel:       p.GetDefaultModel(),
		Organization:       p.GetOrganization(),
		SystemForDeveloper: p.GetSystemForDeveloper(),
		CompactionStrategy: compaction,
	}, nil
}

func fromProtoMessages(p *llmrequestsv1.MessagesProviderConfig) (llm.ProtocolConfig, error) {
	if p == nil {
		return nil, missingProviderConfig("messages")
	}
	compaction, err := fromProtoCompactionStrategy(p.GetCompactionStrategy(), "messages.compaction_strategy")
	if err != nil {
		return nil, err
	}
	return llm.MessagesConfig{
		BaseURL:            p.GetBaseUrl(),
		DefaultModel:       p.GetDefaultModel(),
		APIVersion:         p.GetApiVersion(),
		BetaHeaders:        slices.Clone(p.GetBetaHeaders()),
		CompactionStrategy: compaction,
	}, nil
}

func fromProtoGeminiInteractions(p *llmrequestsv1.GeminiInteractionsProviderConfig) (llm.ProtocolConfig, error) {
	if p == nil {
		return nil, missingProviderConfig("gemini_interactions")
	}
	compaction, err := fromProtoCompactionStrategy(p.GetCompactionStrategy(), "gemini_interactions.compaction_strategy")
	if err != nil {
		return nil, err
	}
	return llm.GeminiInteractionsConfig{
		BaseURL:            p.GetBaseUrl(),
		DefaultModel:       p.GetDefaultModel(),
		Store:              p.Store,
		CompactionStrategy: compaction,
	}, nil
}

func fromProtoACP(p *llmrequestsv1.AcpProviderConfig) (llm.ProtocolConfig, error) {
	if p == nil {
		return nil, missingProviderConfig("acp")
	}
	cachedOpts, err := fromProtoACPOptions(p.GetCachedConfigOptions())
	if err != nil {
		return nil, err
	}
	return llm.ACPConfig{
		EnvironmentID:          p.GetEnvironmentId(),
		Command:                p.GetCommand(),
		Args:                   slices.Clone(p.GetArgs()),
		DefaultConfigOverrides: maps.Clone(p.GetDefaultConfigOverrides()),
		CachedConfigOptions:    cachedOpts,
	}, nil
}

func fromProtoCompactionStrategy(p *llmrequestsv1.CompactionStrategy, field string) (*llm.CompactionStrategy, error) {
	var strategy *llm.CompactionStrategy
	if p != nil {
		strategy = &llm.CompactionStrategy{SummaryModel: p.GetSummaryModel()}
		switch p.GetMode() {
		case llmrequestsv1.CompactionStrategyMode_COMPACTION_STRATEGY_MODE_UNSPECIFIED,
			llmrequestsv1.CompactionStrategyMode_COMPACTION_STRATEGY_MODE_AUTO:
			strategy.Mode = llm.CompactionStrategyAuto
		case llmrequestsv1.CompactionStrategyMode_COMPACTION_STRATEGY_MODE_DISABLED:
			strategy.Mode = llm.CompactionStrategyDisabled
		default:
			return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "invalid compaction_strategy mode", field+".mode", apperr.ViolationInvalidEnum, "unsupported compaction_strategy mode")
		}
	}
	return strategy, nil
}

func fromProtoACPOptions(raw []*llmrequestsv1.AcpConfigOption) ([]llm.ACPConfigOption, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]llm.ACPConfigOption, 0, len(raw))
	for _, entry := range raw {
		if entry == nil {
			return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "acp config option must not be nil", "acp.cached_config_options", apperr.ViolationRequired, "option entry must not be nil")
		}
		var choices []llm.ACPConfigChoice
		for _, ch := range entry.GetChoices() {
			if ch == nil {
				return nil, apperr.FieldError(llm.CodeProviderInvalidInput, "acp config choice must not be nil", "acp.cached_config_options.choices", apperr.ViolationRequired, "choice entry must not be nil")
			}
			choices = append(choices, llm.ACPConfigChoice{
				Value:       ch.GetValue(),
				Name:        ch.GetName(),
				Description: ch.GetDescription(),
			})
		}
		out = append(out, llm.ACPConfigOption{
			ID:           entry.GetId(),
			Name:         entry.GetName(),
			Category:     entry.GetCategory(),
			Type:         entry.GetType(),
			CurrentValue: entry.GetCurrentValue(),
			Choices:      choices,
		})
	}
	return out, nil
}

func toProtoProvider(p llm.Provider) *llmrequestsv1.LlmProvider {
	caps := p.Capabilities()
	ownerUserID := ""
	if p.OwnerUserID != uuid.Nil() {
		ownerUserID = p.OwnerUserID.String()
	}
	out := &llmrequestsv1.LlmProvider{
		Id:              p.ID.String(),
		DisplayName:     p.DisplayName,
		HasSecret:       p.HasSecret,
		SecretHint:      p.SecretHint,
		Enabled:         p.Enabled,
		CreatedAt:       timestamppb.New(p.CreatedAt),
		UpdatedAt:       timestamppb.New(p.UpdatedAt),
		AuthMode:        toProtoAuthMode(p.AuthMode),
		Models:          toProtoModelSpecs(p.Models),
		ModelSettings:   toProtoModelSettings(p.ModelSettings),
		HasModelCatalog: caps.Transport == llm.TransportHTTP && p.Models != nil,
		Capabilities:    toProtoCapabilities(caps),
		OwnerScope:      toProtoOwnerScope(p.OwnerScope),
		OwnerUserId:     ownerUserID,
		ReadOnly:        p.ReadOnly,
	}
	setProtoProtocolConfig(out, p.Config)
	return out
}

func setProtoProtocolConfig(out *llmrequestsv1.LlmProvider, rawCfg llm.ProtocolConfig) {
	val, ok := llm.CanonicalProtocolConfig(rawCfg)
	if !ok {
		return
	}
	switch cfg := val.(type) {
	case llm.ResponsesConfig:
		out.ProtocolConfig = &llmrequestsv1.LlmProvider_Responses{Responses: toProtoResponsesConfig(cfg)}
	case llm.DeepSeekResponsesConfig:
		out.ProtocolConfig = &llmrequestsv1.LlmProvider_DeepSeekResponses{DeepSeekResponses: toProtoDeepSeekResponsesConfig(cfg)}
	case llm.ChatCompletionsConfig:
		out.ProtocolConfig = &llmrequestsv1.LlmProvider_ChatCompletions{ChatCompletions: toProtoChatCompletionsConfig(cfg)}
	case llm.MessagesConfig:
		out.ProtocolConfig = &llmrequestsv1.LlmProvider_Messages{Messages: toProtoMessagesConfig(cfg)}
	case llm.GeminiInteractionsConfig:
		out.ProtocolConfig = &llmrequestsv1.LlmProvider_GeminiInteractions{GeminiInteractions: toProtoGeminiInteractionsConfig(cfg)}
	case llm.ACPConfig:
		out.ProtocolConfig = &llmrequestsv1.LlmProvider_Acp{Acp: toProtoACPConfig(cfg)}
	}
}

func toProtoResponsesConfig(cfg llm.ResponsesConfig) *llmrequestsv1.ResponsesProviderConfig {
	return &llmrequestsv1.ResponsesProviderConfig{
		BaseUrl:            cfg.BaseURL,
		DefaultModel:       cfg.DefaultModel,
		Organization:       cfg.Organization,
		CompactionStrategy: toProtoCompactionStrategy(cfg.CompactionStrategy),
	}
}

func toProtoDeepSeekResponsesConfig(cfg llm.DeepSeekResponsesConfig) *llmrequestsv1.DeepSeekResponsesProviderConfig {
	return &llmrequestsv1.DeepSeekResponsesProviderConfig{
		BaseUrl:            cfg.BaseURL,
		DefaultModel:       cfg.DefaultModel,
		CompactionStrategy: toProtoCompactionStrategy(cfg.CompactionStrategy),
	}
}

func toProtoChatCompletionsConfig(cfg llm.ChatCompletionsConfig) *llmrequestsv1.ChatCompletionsProviderConfig {
	return &llmrequestsv1.ChatCompletionsProviderConfig{
		BaseUrl:            cfg.BaseURL,
		DefaultModel:       cfg.DefaultModel,
		Organization:       cfg.Organization,
		CompactionStrategy: toProtoCompactionStrategy(cfg.CompactionStrategy),
		SystemForDeveloper: cfg.SystemForDeveloper,
	}
}

func toProtoMessagesConfig(cfg llm.MessagesConfig) *llmrequestsv1.MessagesProviderConfig {
	return &llmrequestsv1.MessagesProviderConfig{
		BaseUrl:            cfg.BaseURL,
		DefaultModel:       cfg.DefaultModel,
		ApiVersion:         cfg.APIVersion,
		BetaHeaders:        slices.Clone(cfg.BetaHeaders),
		CompactionStrategy: toProtoCompactionStrategy(cfg.CompactionStrategy),
	}
}

func toProtoGeminiInteractionsConfig(cfg llm.GeminiInteractionsConfig) *llmrequestsv1.GeminiInteractionsProviderConfig {
	return &llmrequestsv1.GeminiInteractionsProviderConfig{
		BaseUrl:            cfg.BaseURL,
		DefaultModel:       cfg.DefaultModel,
		Store:              cfg.Store,
		CompactionStrategy: toProtoCompactionStrategy(cfg.CompactionStrategy),
	}
}

func toProtoACPConfig(cfg llm.ACPConfig) *llmrequestsv1.AcpProviderConfig {
	out := &llmrequestsv1.AcpProviderConfig{
		EnvironmentId:          cfg.EnvironmentID,
		Command:                cfg.Command,
		Args:                   slices.Clone(cfg.Args),
		DefaultConfigOverrides: maps.Clone(cfg.DefaultConfigOverrides),
		CachedConfigOptions:    toProtoACPOptions(cfg.CachedConfigOptions),
		EnvironmentName:        cfg.EnvironmentName,
		EnvironmentOnline:      cfg.EnvironmentOnline,
	}
	if cfg.ProbedCapabilities != nil {
		out.ProbedCapabilities = &llmrequestsv1.AcpProbedCapabilities{
			ProtocolVersion:            cfg.ProbedCapabilities.ProtocolVersion,
			SupportsLoadSession:        cfg.ProbedCapabilities.SupportsLoadSession,
			SupportsResumeSession:      cfg.ProbedCapabilities.SupportsResumeSession,
			SupportsSystemPromptAppend: cfg.ProbedCapabilities.SupportsSystemPromptAppend,
			SupportsCompact:            cfg.ProbedCapabilities.SupportsCompact,
			AvailableCommands:          slices.Clone(cfg.ProbedCapabilities.AvailableCommands),
		}
	}
	if cfg.LastProbe != nil {
		lp := &llmrequestsv1.AcpProbeStatus{
			Status:           toProtoACPProbeHealth(cfg.LastProbe.Status),
			LatencyMs:        cfg.LastProbe.LatencyMS,
			Message:          cfg.LastProbe.Message,
			WorkingDirectory: cfg.LastProbe.WorkingDirectory,
		}
		if cfg.LastProbe.ProbedAt != nil && !cfg.LastProbe.ProbedAt.IsZero() {
			lp.ProbedAt = timestamppb.New(*cfg.LastProbe.ProbedAt)
		}
		out.LastProbe = lp
	}
	return out
}

func toProtoCompactionStrategy(in *llm.CompactionStrategy) *llmrequestsv1.CompactionStrategy {
	if in == nil {
		return nil
	}
	var mode llmrequestsv1.CompactionStrategyMode
	switch in.Mode {
	case llm.CompactionStrategyAuto:
		mode = llmrequestsv1.CompactionStrategyMode_COMPACTION_STRATEGY_MODE_AUTO
	case llm.CompactionStrategyDisabled:
		mode = llmrequestsv1.CompactionStrategyMode_COMPACTION_STRATEGY_MODE_DISABLED
	default:
		mode = llmrequestsv1.CompactionStrategyMode_COMPACTION_STRATEGY_MODE_UNSPECIFIED
	}
	return &llmrequestsv1.CompactionStrategy{
		Mode:         mode,
		SummaryModel: in.SummaryModel,
	}
}

func toProtoACPOptions(in []llm.ACPConfigOption) []*llmrequestsv1.AcpConfigOption {
	if len(in) == 0 {
		return nil
	}
	out := make([]*llmrequestsv1.AcpConfigOption, 0, len(in))
	for _, opt := range in {
		out = append(out, toProtoACPOption(opt))
	}
	return out
}

func toProtoACPOption(opt llm.ACPConfigOption) *llmrequestsv1.AcpConfigOption {
	out := &llmrequestsv1.AcpConfigOption{
		Id: opt.ID, Name: opt.Name, Category: opt.Category, Type: opt.Type, CurrentValue: opt.CurrentValue,
	}
	for _, ch := range opt.Choices {
		out.Choices = append(out.Choices, &llmrequestsv1.AcpConfigChoice{
			Value: ch.Value, Name: ch.Name, Description: ch.Description,
		})
	}
	return out
}

func fromProtoOwnerScope(s llmrequestsv1.OwnerScope, allowEmpty bool) (llm.OwnerScope, error) {
	switch s {
	case llmrequestsv1.OwnerScope_OWNER_SCOPE_UNSPECIFIED:
		if allowEmpty {
			return "", nil
		}
		return "", apperr.FieldError(llm.CodeProviderInvalidInput, "target_scope is required", "target_scope", apperr.ViolationRequired, "target_scope must be tenant or user")
	case llmrequestsv1.OwnerScope_OWNER_SCOPE_TENANT:
		return llm.OwnerScopeTenant, nil
	case llmrequestsv1.OwnerScope_OWNER_SCOPE_USER:
		return llm.OwnerScopeUser, nil
	default:
		return "", apperr.FieldError(llm.CodeProviderInvalidInput, "invalid owner_scope", "owner_scope", apperr.ViolationInvalidEnum, "owner_scope must be tenant or user")
	}
}

func toProtoOwnerScope(s llm.OwnerScope) llmrequestsv1.OwnerScope {
	switch s {
	case llm.OwnerScopeUser:
		return llmrequestsv1.OwnerScope_OWNER_SCOPE_USER
	case llm.OwnerScopeTenant, "":
		return llmrequestsv1.OwnerScope_OWNER_SCOPE_TENANT
	default:
		return llmrequestsv1.OwnerScope_OWNER_SCOPE_UNSPECIFIED
	}
}

func toProtoACPProbeHealth(h llm.ACPProbeHealth) llmrequestsv1.AcpProbeHealth {
	switch h {
	case llm.ACPProbeHealthHealthy:
		return llmrequestsv1.AcpProbeHealth_ACP_PROBE_HEALTH_HEALTHY
	case llm.ACPProbeHealthFailed:
		return llmrequestsv1.AcpProbeHealth_ACP_PROBE_HEALTH_FAILED
	case llm.ACPProbeHealthOffline:
		return llmrequestsv1.AcpProbeHealth_ACP_PROBE_HEALTH_OFFLINE
	case llm.ACPProbeHealthUnknown:
		return llmrequestsv1.AcpProbeHealth_ACP_PROBE_HEALTH_UNKNOWN
	default:
		return llmrequestsv1.AcpProbeHealth_ACP_PROBE_HEALTH_UNSPECIFIED
	}
}

func toProtoACPUsageStatus(s llm.ACPUsageStatus) llmrequestsv1.AcpUsageStatus {
	switch s {
	case llm.ACPUsageStatusIdle:
		return llmrequestsv1.AcpUsageStatus_ACP_USAGE_STATUS_IDLE
	case llm.ACPUsageStatusAvailable:
		return llmrequestsv1.AcpUsageStatus_ACP_USAGE_STATUS_AVAILABLE
	case llm.ACPUsageStatusUnavailable:
		return llmrequestsv1.AcpUsageStatus_ACP_USAGE_STATUS_UNAVAILABLE
	case llm.ACPUsageStatusFailed:
		return llmrequestsv1.AcpUsageStatus_ACP_USAGE_STATUS_FAILED
	default:
		return llmrequestsv1.AcpUsageStatus_ACP_USAGE_STATUS_UNSPECIFIED
	}
}

func toProtoACPClientUsage(u llm.ACPClientUsage) *llmrequestsv1.AcpClientUsage {
	out := &llmrequestsv1.AcpClientUsage{
		ProviderId:          u.ProviderID.String(),
		Status:              toProtoACPUsageStatus(u.Status),
		FromCache:           u.FromCache,
		UnavailableReason:   u.UnavailableReason,
		Message:             u.Message,
		Description:         u.Description,
		RequestCount:        u.RequestCount,
		InputTokens:         u.InputTokens,
		OutputTokens:        u.OutputTokens,
		CachedTokens:        u.CachedTokens,
		CacheCreationTokens: u.CacheCreationTokens,
		ReasoningTokens:     u.ReasoningTokens,
		TotalTokens:         u.TotalTokens,
	}
	if u.FetchedAt != nil && !u.FetchedAt.IsZero() {
		out.FetchedAt = timestamppb.New(*u.FetchedAt)
	}
	if u.LastUsedAt != nil && !u.LastUsedAt.IsZero() {
		out.LastUsedAt = timestamppb.New(*u.LastUsedAt)
	}
	for _, g := range u.QuotaGroups {
		pg := &llmrequestsv1.AcpQuotaGroup{
			Name:        g.Name,
			Description: g.Description,
		}
		for _, b := range g.Buckets {
			pb := &llmrequestsv1.AcpQuotaBucket{
				Id:                b.ID,
				Name:              b.Name,
				Window:            b.Window,
				RemainingFraction: b.RemainingFraction,
				RemainingAmount:   b.RemainingAmount,
			}
			if b.ResetsAt != nil && !b.ResetsAt.IsZero() {
				pb.ResetsAt = timestamppb.New(*b.ResetsAt)
			}
			pg.Buckets = append(pg.Buckets, pb)
		}
		out.QuotaGroups = append(out.QuotaGroups, pg)
	}
	return out
}

func toProtoModelSpecs(models []llm.ModelSpec) []*llmrequestsv1.ModelSpec {
	if models == nil {
		return nil
	}
	out := make([]*llmrequestsv1.ModelSpec, 0, len(models))
	for _, m := range models {
		out = append(out, &llmrequestsv1.ModelSpec{
			Id:                m.ID,
			DisplayName:       m.DisplayName,
			ContextWindow:     m.ContextWindow,
			MaxOutputTokens:   m.MaxOutputTokens,
			SupportsTools:     m.SupportsTools,
			SupportsReasoning: m.SupportsReasoning,
			SupportsVision:    m.SupportsVision,
			Effort:            toProtoModelEffort(m.Effort),
			ServiceTiers:      modelOptions[string](m.ServiceTiers),
		})
	}
	return out
}

func toProtoModelEffort(in *llm.ModelEffort) *llmrequestsv1.ModelEffort {
	if in == nil {
		return nil
	}
	return &llmrequestsv1.ModelEffort{
		SupportedLevels: modelOptions[string](in.SupportedLevels),
		DefaultLevel:    string(in.DefaultLevel),
	}
}

func toProtoModelSettings(in *llm.ModelSettings) *llmrequestsv1.ModelSettings {
	if in == nil {
		return nil
	}
	var overrides []*llmrequestsv1.ModelOverrideRule
	if len(in.ModelOverrides) > 0 {
		overrides = make([]*llmrequestsv1.ModelOverrideRule, 0, len(in.ModelOverrides))
		for _, rule := range in.ModelOverrides {
			overrides = append(overrides, &llmrequestsv1.ModelOverrideRule{
				Pattern:         rule.Pattern,
				ContextWindow:   rule.ContextWindow,
				MaxOutputTokens: rule.MaxOutputTokens,
				Effort:          toProtoModelEffort(rule.Effort),
				ServiceTiers:    modelOptions[string](rule.ServiceTiers),
			})
		}
	}
	return &llmrequestsv1.ModelSettings{
		ExtraModelIds:  slices.Clone(in.ExtraModelIDs),
		ModelOverrides: overrides,
	}
}

func toProtoCapabilities(caps llm.ProviderCapabilities) *llmrequestsv1.ProviderCapabilities {
	return &llmrequestsv1.ProviderCapabilities{
		Transport:                  toProtoTransport(caps.Transport),
		SupportsContinuation:       caps.SupportsContinuation,
		SupportsStore:              caps.SupportsStore,
		SupportsEncryptedReasoning: caps.SupportsEncryptedReasoning,
		SupportsDeveloperRole:      caps.SupportsDeveloperRole,
	}
}

func toProtoAuthMode(m llm.AuthMode) llmrequestsv1.AuthMode {
	switch m {
	case llm.AuthModeAPIKey:
		return llmrequestsv1.AuthMode_AUTH_MODE_API_KEY
	case llm.AuthModeNone:
		return llmrequestsv1.AuthMode_AUTH_MODE_NONE
	case llm.AuthModeOAuth:
		return llmrequestsv1.AuthMode_AUTH_MODE_OAUTH
	default:
		return llmrequestsv1.AuthMode_AUTH_MODE_UNSPECIFIED
	}
}

func toProtoTransport(t llm.ProviderTransport) llmrequestsv1.ProviderTransport {
	switch t {
	case llm.TransportHTTP:
		return llmrequestsv1.ProviderTransport_PROVIDER_TRANSPORT_HTTP
	case llm.TransportDeviceACP:
		return llmrequestsv1.ProviderTransport_PROVIDER_TRANSPORT_DEVICE_ACP
	default:
		return llmrequestsv1.ProviderTransport_PROVIDER_TRANSPORT_UNSPECIFIED
	}
}

func setNoStore(ctx context.Context) {
	if info, ok := connect.CallInfoForServerContext(ctx); ok {
		info.ResponseHeader().Set("Cache-Control", "no-store")
	}
}
