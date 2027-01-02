package sessionoperator

import (
	"context"
	"encoding/json/v2"
	"errors"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

const (
	managedProviderList           = "provider list"
	managedProviderGet            = "provider get"
	managedProviderModels         = "provider models list"
	managedProbe                  = "provider test"
	managedACPEnvs                = "acp envs"
	managedACPClientList          = "acp client list"
	managedACPClientAdd           = "acp client add"
	managedACPClientProbe         = "acp client probe"
	managedACPClientUsage         = "acp client usage"
	managedACPClientDelete        = "acp client delete"
	managedACPClientTransferScope = "acp client transfer-scope"

	// Even with all three optional flags, this fits in a 64 KiB terminal reply.
	managedModelLimit = 512
)

type managedProviderService interface {
	ListProviders(context.Context, llm.ListProvidersParams) (llm.ProviderPage, error)
	GetProvider(context.Context, uuid.UUID, llm.ProviderID) (llm.Provider, error)
	ListModels(context.Context, uuid.UUID, llm.ProviderID) (llm.ModelCatalog, error)
	ProbeProvider(context.Context, llm.ProbeProviderInput) (llm.ProbeResult, error)
}

type managedACPProber interface {
	ProbeACPProvider(context.Context, llm.ProbeACPProviderInput) (llm.Provider, error)
}

type managedACPManager interface {
	CreateProvider(context.Context, llm.CreateProviderInput) (llm.Provider, error)
	DeleteProvider(context.Context, uuid.UUID, llm.ProviderID) error
	ProbeACPProvider(context.Context, llm.ProbeACPProviderInput) (llm.Provider, error)
}

type managedACPLifecycle interface {
	ListACPEnvironments(context.Context, uuid.UUID) ([]llm.ACPEnvironment, error)
	TransferProviderScope(context.Context, llm.TransferProviderScopeInput) (llm.TransferProviderScopeResult, error)
	GetACPClientUsage(context.Context, llm.GetACPClientUsageInput) (llm.ACPClientUsage, error)
}
type managedProviderSummary struct {
	ID           llm.ProviderID `json:"id"`
	DisplayName  string         `json:"display_name,omitzero"`
	Protocol     llm.Protocol   `json:"protocol"`
	DefaultModel string         `json:"default_model,omitzero"`
	Enabled      bool           `json:"enabled"`
}

type managedModelSupport struct {
	ID                            string            `json:"id"`
	DisplayName                   string            `json:"display_name,omitzero"`
	IsDefault                     bool              `json:"is_default"`
	ContextWindow                 *int64            `json:"context_window,omitzero"`
	InputTokenLimit               *int64            `json:"input_token_limit,omitzero"`
	MaxOutputTokens               *int64            `json:"max_output_tokens,omitzero"`
	EffectiveContextWindowPercent *int32            `json:"effective_context_window_percent,omitzero"`
	AutoCompactionTokenLimit      *int64            `json:"auto_compaction_token_limit,omitzero"`
	SupportsTools                 *bool             `json:"supports_tools,omitzero"`
	SupportsReasoning             *bool             `json:"supports_reasoning,omitzero"`
	SupportsVision                *bool             `json:"supports_vision,omitzero"`
	Effort                        *llm.ModelEffort  `json:"effort,omitzero"`
	ServiceTiers                  []llm.ServiceTier `json:"service_tiers,omitzero"`
}

type managedACPChoice struct {
	Value       string `json:"value"`
	Name        string `json:"name,omitzero"`
	Description string `json:"description,omitzero"`
}

type managedACPModelOption struct {
	ID           string             `json:"id,omitzero"`
	Name         string             `json:"name,omitzero"`
	CurrentValue string             `json:"current_value,omitzero"`
	ChoiceCount  int                `json:"choice_count"`
	Choices      []managedACPChoice `json:"choices,omitzero"`
}

type managedACPClientSummary struct {
	ID                llm.ProviderID `json:"id"`
	DisplayName       string         `json:"display_name,omitzero"`
	OwnerScope        llm.OwnerScope `json:"owner_scope,omitzero"`
	EnvironmentID     string         `json:"environment_id,omitzero"`
	EnvironmentName   string         `json:"environment_name,omitzero"`
	EnvironmentOnline *bool          `json:"environment_online,omitzero"`
	Command           string         `json:"command,omitzero"`
	Args              []string       `json:"args,omitzero"`
	DefaultModel      string         `json:"default_model,omitzero"`
	ProbeStatus       string         `json:"probe_status,omitzero"`
	Enabled           bool           `json:"enabled"`
	OptionCount       int            `json:"option_count"`
}

// WithManagedProviders connects verified agent executions to saved catalogs and live probes.
func (s *Operator) WithManagedProviders(svc managedProviderService) *Operator {
	s.providers = svc
	return s
}

func (s *Operator) managedProvider(ctx context.Context, caller op.ManagedAskCaller, req op.ManagedRequest) ([]byte, error) {
	if s.providers == nil {
		return nil, apperr.New(apperr.KindDependency, llm.CodeProviderStoreFailed, "provider service unavailable")
	}

	// Keep the execution credential checked by ManagedCommand. The provider
	// service authorizes that same read or write grant, not a customer login.
	// Leave time for ToolService to recheck access before delivery.
	_, until := managedAskDeadlines(ctx)
	ctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	ctx = shared.WithProviderActor(ctx, caller.ActorID)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := s.runManagedProvider(ctx, caller, req)
	if cancelErr := ctx.Err(); cancelErr != nil {
		err = cancelErr
	}
	if err != nil {
		isProbe := req.Path == managedProbe || req.Path == managedACPClientProbe || (req.Path == managedACPClientAdd && req.Probe)
		return nil, managedProviderFailure(err, isProbe)
	}
	return data, nil
}

func (s *Operator) runManagedProvider(ctx context.Context, caller op.ManagedAskCaller, req op.ManagedRequest) ([]byte, error) {
	tenant := caller.TenantID
	switch req.Path {
	case managedProviderList:
		page, err := s.providers.ListProviders(ctx, llm.ListProvidersParams{
			TenantID: tenant, Protocol: llm.Protocol(req.Protocol), Enabled: req.Enabled,
			PageSize: min(req.Limit, pagination.MaxPageSize), PageToken: req.PageToken,
		})
		if err != nil {
			return nil, err
		}
		return managedProviderPage(page)
	case managedACPEnvs:
		return s.runManagedACPEnvs(ctx, tenant)
	case managedACPClientList:
		page, err := s.providers.ListProviders(ctx, llm.ListProvidersParams{
			TenantID: tenant, Protocol: llm.ProtocolACP, OwnerScope: llm.OwnerScope(req.Scope), Enabled: req.Enabled,
			PageSize: min(req.Limit, pagination.MaxPageSize), PageToken: req.PageToken,
		})
		if err != nil {
			return nil, err
		}
		return managedACPClientPage(page)
	case managedACPClientAdd:
		return s.runManagedACPAdd(ctx, caller, req)
	}
	return s.runManagedProviderByID(ctx, caller, req)
}

func (s *Operator) runManagedProviderByID(ctx context.Context, caller op.ManagedAskCaller, req op.ManagedRequest) ([]byte, error) {
	tenant := caller.TenantID
	id, err := llm.ParseProviderID(req.Provider)
	if err != nil {
		return nil, invalidManagedProvider()
	}
	switch req.Path {
	case managedProviderGet:
		p, getErr := s.providers.GetProvider(ctx, tenant, id)
		if getErr != nil {
			return nil, getErr
		}
		return json.Marshal(managedProviderView(p))
	case managedProviderModels:
		catalog, listErr := s.providers.ListModels(ctx, tenant, id)
		if listErr != nil {
			return nil, listErr
		}
		catalog, listErr = s.projectManagedCatalog(ctx, tenant, caller.ActorID, id, catalog)
		if listErr != nil {
			return nil, listErr
		}
		return managedModelCatalog(id, catalog)
	case managedACPClientProbe:
		return s.runManagedACPProbe(ctx, caller, id, req.Cwd)
	case managedACPClientUsage:
		return s.runManagedACPUsage(ctx, tenant, id, req)
	case managedACPClientDelete:
		return s.runManagedACPDelete(ctx, tenant, id)
	case managedACPClientTransferScope:
		return s.runManagedACPTransferScope(ctx, caller, id, req.TargetScope)
	case managedProbe:
		return s.runManagedProbe(ctx, caller, id, req.Model)
	default:
		return nil, invalidManagedProvider()
	}
}

func (s *Operator) runManagedACPEnvs(ctx context.Context, tenant uuid.UUID) ([]byte, error) {
	lc, ok := s.providers.(managedACPLifecycle)
	if !ok {
		return nil, apperr.New(apperr.KindDependency, llm.CodeProviderStoreFailed, "ACP environments unavailable")
	}
	envs, err := lc.ListACPEnvironments(ctx, tenant)
	if err != nil {
		return nil, err
	}
	type envRow struct {
		WorkspaceID string `json:"workspace_id"`
		Name        string `json:"name,omitzero"`
		Online      bool   `json:"online"`
		SupportsACP bool   `json:"supports_acp"`
	}
	items := make([]envRow, 0, len(envs))
	for _, e := range envs {
		items = append(items, envRow{
			WorkspaceID: e.WorkspaceID,
			Name:        e.Name,
			Online:      e.Online,
			SupportsACP: e.SupportsACP,
		})
	}
	return json.Marshal(struct {
		Environments []envRow `json:"environments"`
	}{items})
}

func (s *Operator) runManagedACPUsage(ctx context.Context, tenant uuid.UUID, id llm.ProviderID, req op.ManagedRequest) ([]byte, error) {
	lc, ok := s.providers.(managedACPLifecycle)
	if !ok {
		return nil, apperr.New(apperr.KindDependency, llm.CodeProviderStoreFailed, "ACP usage unavailable")
	}
	usage, err := lc.GetACPClientUsage(ctx, llm.GetACPClientUsageInput{
		TenantID:      tenant,
		ProviderID:    id,
		Cached:        req.Cached,
		MaxAgeSeconds: req.MaxAgeSeconds,
	})
	if err != nil {
		return nil, err
	}
	var fetchedAt, lastUsedAt string
	if usage.FetchedAt != nil {
		fetchedAt = usage.FetchedAt.UTC().Format(time.RFC3339)
	}
	if usage.LastUsedAt != nil {
		lastUsedAt = usage.LastUsedAt.UTC().Format(time.RFC3339)
	}
	return json.Marshal(struct {
		ProviderID          llm.ProviderID     `json:"provider_id"`
		Status              llm.ACPUsageStatus `json:"status"`
		FromCache           bool               `json:"from_cache"`
		FetchedAt           string             `json:"fetched_at,omitzero"`
		RequestCount        int64              `json:"request_count"`
		InputTokens         int64              `json:"input_tokens"`
		OutputTokens        int64              `json:"output_tokens"`
		CachedTokens        int64              `json:"cached_tokens"`
		CacheCreationTokens int64              `json:"cache_creation_tokens"`
		ReasoningTokens     int64              `json:"reasoning_tokens"`
		TotalTokens         int64              `json:"total_tokens"`
		LastUsedAt          string             `json:"last_used_at,omitzero"`
	}{
		ProviderID:          usage.ProviderID,
		Status:              usage.Status,
		FromCache:           usage.FromCache,
		FetchedAt:           fetchedAt,
		RequestCount:        usage.RequestCount,
		InputTokens:         usage.InputTokens,
		OutputTokens:        usage.OutputTokens,
		CachedTokens:        usage.CachedTokens,
		CacheCreationTokens: usage.CacheCreationTokens,
		ReasoningTokens:     usage.ReasoningTokens,
		TotalTokens:         usage.TotalTokens,
		LastUsedAt:          lastUsedAt,
	})
}

func (s *Operator) runManagedACPTransferScope(ctx context.Context, caller op.ManagedAskCaller, id llm.ProviderID, targetScope string) ([]byte, error) {
	lc, ok := s.providers.(managedACPLifecycle)
	if !ok {
		return nil, apperr.New(apperr.KindDependency, llm.CodeProviderStoreFailed, "ACP scope transfer unavailable")
	}
	res, err := lc.TransferProviderScope(ctx, llm.TransferProviderScopeInput{
		TenantID:    caller.TenantID,
		ActorID:     caller.ActorID,
		ProviderID:  id,
		TargetScope: llm.OwnerScope(targetScope),
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Provider managedACPClientSummary `json:"provider"`
		Changed  bool                    `json:"changed"`
	}{managedACPClientView(res.Provider), res.Changed})
}

func (s *Operator) runManagedACPAdd(ctx context.Context, caller op.ManagedAskCaller, req op.ManagedRequest) ([]byte, error) {
	mgr, ok := s.providers.(managedACPManager)
	if !ok {
		return nil, apperr.New(apperr.KindDependency, llm.CodeProviderStoreFailed, "ACP management unavailable")
	}
	var overrides map[string]string
	if req.Model != "" {
		overrides = map[string]string{"model": req.Model}
	}
	created, err := mgr.CreateProvider(ctx, llm.CreateProviderInput{
		TenantID:    caller.TenantID,
		OwnerScope:  llm.OwnerScope(req.Scope),
		OwnerUserID: caller.ActorID,
		DisplayName: req.Label,
		Config: llm.ACPConfig{
			EnvironmentID:          req.Env,
			Command:                req.Command,
			Args:                   req.Args,
			DefaultConfigOverrides: overrides,
		},
		AuthMode: llm.AuthModeNone,
	})
	if err != nil {
		return nil, err
	}
	if req.Probe {
		probed, probeErr := mgr.ProbeACPProvider(ctx, llm.ProbeACPProviderInput{
			TenantID:         caller.TenantID,
			ActorID:          caller.ActorID,
			ProviderID:       created.ID,
			WorkingDirectory: req.Cwd,
		})
		if probeErr != nil {
			return nil, probeErr
		}
		created = probed
	}
	return json.Marshal(managedACPClientView(created))
}

func (s *Operator) runManagedACPProbe(ctx context.Context, caller op.ManagedAskCaller, id llm.ProviderID, cwd string) ([]byte, error) {
	mgr, ok := s.providers.(managedACPProber)
	if !ok {
		return nil, apperr.New(apperr.KindDependency, llm.CodeProviderStoreFailed, "ACP probe unavailable")
	}
	probed, err := mgr.ProbeACPProvider(ctx, llm.ProbeACPProviderInput{
		TenantID:         caller.TenantID,
		ActorID:          caller.ActorID,
		ProviderID:       id,
		WorkingDirectory: cwd,
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(managedACPClientView(probed))
}

func (s *Operator) runManagedACPDelete(ctx context.Context, tenant uuid.UUID, id llm.ProviderID) ([]byte, error) {
	mgr, ok := s.providers.(managedACPManager)
	if !ok {
		return nil, apperr.New(apperr.KindDependency, llm.CodeProviderStoreFailed, "ACP delete unavailable")
	}
	p, err := s.providers.GetProvider(ctx, tenant, id)
	if err != nil {
		return nil, err
	}
	if p.Protocol() != llm.ProtocolACP {
		return nil, invalidManagedProvider()
	}
	if delErr := mgr.DeleteProvider(ctx, tenant, id); delErr != nil {
		return nil, delErr
	}
	return json.Marshal(struct {
		ProviderID llm.ProviderID `json:"provider_id"`
		Deleted    bool           `json:"deleted"`
	}{id, true})
}

func (s *Operator) runManagedProbe(ctx context.Context, caller op.ManagedAskCaller, id llm.ProviderID, model string) ([]byte, error) {
	tenant := caller.TenantID
	if acpProber, ok := s.providers.(managedACPProber); ok {
		if p, getErr := s.providers.GetProvider(ctx, tenant, id); getErr == nil && p.Protocol() == llm.ProtocolACP {
			probed, probeErr := acpProber.ProbeACPProvider(ctx, llm.ProbeACPProviderInput{
				TenantID:   tenant,
				ActorID:    caller.ActorID,
				ProviderID: id,
			})
			if probeErr != nil {
				return nil, probeErr
			}
			return json.Marshal(struct {
				ProviderID llm.ProviderID `json:"provider_id"`
				OK         bool           `json:"ok"`
			}{probed.ID, true})
		}
	}
	if s.pool != nil && s.store != nil {
		if err := shared.AuthorizeProvider(ctx, tenant, public.PermProvidersWrite); err != nil {
			return nil, err
		}
		resolved, resErr := s.resolveManagedProbeModel(ctx, tenant, caller.ActorID, id, model)
		if resErr != nil {
			return nil, resErr
		}
		model = resolved
	}
	result, probeErr := s.providers.ProbeProvider(ctx, llm.ProbeProviderInput{TenantID: tenant, ProviderID: id, Model: model})
	if probeErr != nil {
		return nil, probeErr
	}
	return json.Marshal(struct {
		ProviderID llm.ProviderID `json:"provider_id"`
		OK         bool           `json:"ok"`
	}{id, result.OK})
}

func managedProviderPage(page llm.ProviderPage) ([]byte, error) {
	if len(page.Items) > int(pagination.MaxPageSize) {
		return nil, invalidManagedProvider()
	}
	items := make([]managedProviderSummary, len(page.Items))
	for i, p := range page.Items {
		items[i] = managedProviderView(p)
	}
	return json.Marshal(struct {
		Items         []managedProviderSummary `json:"items"`
		NextPageToken string                   `json:"next_page_token,omitzero"`
		PrevPageToken string                   `json:"prev_page_token,omitzero"`
	}{items, page.NextPageToken, page.PrevPageToken})
}

func managedProviderView(p llm.Provider) managedProviderSummary {
	return managedProviderSummary{
		ID:           p.ID,
		DisplayName:  p.DisplayName,
		Protocol:     p.Protocol(),
		DefaultModel: providerDefaultModel(p.Config),
		Enabled:      p.Enabled,
	}
}

func managedACPClientPage(page llm.ProviderPage) ([]byte, error) {
	if len(page.Items) > int(pagination.MaxPageSize) {
		return nil, invalidManagedProvider()
	}
	items := make([]managedACPClientSummary, len(page.Items))
	for i, p := range page.Items {
		items[i] = managedACPClientView(p)
	}
	return json.Marshal(struct {
		Items         []managedACPClientSummary `json:"items"`
		NextPageToken string                    `json:"next_page_token,omitzero"`
		PrevPageToken string                    `json:"prev_page_token,omitzero"`
	}{items, page.NextPageToken, page.PrevPageToken})
}

func managedACPClientView(p llm.Provider) managedACPClientSummary {
	out := managedACPClientSummary{
		ID:           p.ID,
		DisplayName:  p.DisplayName,
		OwnerScope:   p.OwnerScope,
		DefaultModel: providerDefaultModel(p.Config),
		Enabled:      p.Enabled,
	}
	if cfg, ok := p.Config.(llm.ACPConfig); ok {
		out.EnvironmentID = cfg.EnvironmentID
		out.EnvironmentName = cfg.EnvironmentName
		out.EnvironmentOnline = cfg.EnvironmentOnline
		out.Command = cfg.Command
		out.Args = cfg.Args
		out.OptionCount = len(cfg.CachedConfigOptions)
		if cfg.LastProbe != nil {
			out.ProbeStatus = string(cfg.LastProbe.Status)
		}
	}
	return out
}

func providerDefaultModel(cfg llm.ProtocolConfig) string {
	switch c := cfg.(type) {
	case llm.ResponsesConfig:
		return c.DefaultModel
	case llm.DeepSeekResponsesConfig:
		return c.DefaultModel
	case llm.ChatCompletionsConfig:
		return c.DefaultModel
	case llm.MessagesConfig:
		return c.DefaultModel
	case llm.GeminiInteractionsConfig:
		return c.DefaultModel
	case llm.ACPConfig:
		return c.DefaultConfigOverrides["model"]
	default:
		return ""
	}
}

func managedModelCatalog(id llm.ProviderID, catalog llm.ModelCatalog) ([]byte, error) {
	switch c := catalog.(type) {
	case llm.HTTPModelCatalog:
		return managedHTTPModelCatalog(id, c)
	case llm.ACPModelCatalog:
		return managedACPModelCatalog(id, c)
	default:
		return nil, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "unsupported model catalog")
	}
}

func managedHTTPModelCatalog(id llm.ProviderID, c llm.HTTPModelCatalog) ([]byte, error) {
	customModelsAllowed := c.Models == nil
	if c.Projection != nil && c.Projection.Admission.Valid() {
		customModelsAllowed = c.Projection.Admission == llm.CatalogAdmissionOpen
	}
	var items []managedModelSupport
	if c.Models != nil {
		items = make([]managedModelSupport, min(len(c.Models), managedModelLimit))
		for i := range items {
			m := &c.Models[i]
			items[i] = managedModelSupport{
				ID:                            m.ID,
				DisplayName:                   m.DisplayName,
				IsDefault:                     c.DefaultModel != "" && m.ID == c.DefaultModel,
				ContextWindow:                 m.ContextWindow,
				InputTokenLimit:               m.InputTokenLimit,
				MaxOutputTokens:               m.MaxOutputTokens,
				EffectiveContextWindowPercent: m.EffectiveContextWindowPercent,
				AutoCompactionTokenLimit:      m.AutoCompactionTokenLimit,
				SupportsTools:                 m.SupportsTools,
				SupportsReasoning:             m.SupportsReasoning,
				SupportsVision:                m.SupportsVision,
				Effort:                        m.Effort,
				ServiceTiers:                  m.ServiceTiers,
			}
		}
	}
	marshalCatalog := func(slice []managedModelSupport, truncated bool) ([]byte, error) {
		var models *[]managedModelSupport
		if c.Models != nil {
			models = &slice
		}
		return json.Marshal(struct {
			Kind                string                 `json:"kind"`
			ProviderID          llm.ProviderID         `json:"provider_id"`
			DefaultModel        string                 `json:"default_model,omitzero"`
			CustomModelsAllowed bool                   `json:"custom_models_allowed"`
			ModelCount          int                    `json:"model_count"`
			Models              *[]managedModelSupport `json:"models"`
			Truncated           bool                   `json:"truncated,omitzero"`
		}{"http", id, c.DefaultModel, customModelsAllowed, len(c.Models), models, truncated})
	}
	truncated := len(c.Models) > managedModelLimit
	data, err := marshalCatalog(items, truncated)
	if err != nil || len(data) <= managedMaxReplyBytes {
		return data, err
	}
	for len(items) > 1 && len(data) > managedMaxReplyBytes {
		items = items[:len(items)/2]
		truncated = true
		data, err = marshalCatalog(items, truncated)
		if err != nil {
			return nil, err
		}
	}
	return data, nil
}

func managedACPModelCatalog(id llm.ProviderID, c llm.ACPModelCatalog) ([]byte, error) {
	var model *managedACPModelOption
	if c.ModelOption != nil {
		choices := make([]managedACPChoice, min(len(c.ModelOption.Choices), managedModelLimit))
		for i := range choices {
			ch := c.ModelOption.Choices[i]
			choices[i] = managedACPChoice{Value: ch.Value, Name: ch.Name, Description: ch.Description}
		}
		model = &managedACPModelOption{
			ID:           c.ModelOption.ID,
			Name:         c.ModelOption.Name,
			CurrentValue: c.ModelOption.CurrentValue,
			ChoiceCount:  len(c.ModelOption.Choices),
			Choices:      choices,
		}
	}
	return json.Marshal(struct {
		Kind         string                 `json:"kind"`
		ProviderID   llm.ProviderID         `json:"provider_id"`
		DefaultModel string                 `json:"default_model,omitzero"`
		ModelOption  *managedACPModelOption `json:"model_option"`
	}{"acp", id, c.DefaultModel, model})
}

func invalidManagedProvider() error {
	return apperr.FieldError(llm.CodeProviderInvalidInput, "invalid provider request", "provider", apperr.ViolationInvalidFormat, "invalid provider request")
}

// Keep only the failure class. The provider's cause, fields and diagnostic
// text must never reach a shared terminal.
func managedProviderFailure(err error, probe bool) error {
	if failure, ok := errors.AsType[*apperr.Error](err); ok && !llm.IsOutcomeUncertain(err) {
		switch failure.Kind {
		case apperr.KindPermissionDenied, apperr.KindUnauthenticated:
			return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "managed provider access denied")
		case apperr.KindInvalidInput:
			return invalidManagedProvider()
		case apperr.KindNotFound:
			return apperr.New(apperr.KindNotFound, llm.CodeProviderNotFound, "provider not found")
		case apperr.KindPrecondition:
			return apperr.New(apperr.KindPrecondition, llm.CodeUpstreamFailed, "provider unavailable")
		default:
			// Other failures do not prove that the probe was rejected.
		}
	}
	if probe {
		return apperr.New(apperr.KindDependency, op.CodeManagedAskOutcomeUnknown, "provider probe could not be confirmed")
	}
	return apperr.New(apperr.KindDependency, llm.CodeProviderStoreFailed, "provider service unavailable")
}

func (s *Operator) projectManagedCatalog(
	ctx context.Context,
	tenant, actor uuid.UUID,
	id llm.ProviderID,
	catalog llm.ModelCatalog,
) (llm.ModelCatalog, error) {
	httpCatalog, ok := catalog.(llm.HTTPModelCatalog)
	if !ok || httpCatalog.Projection != nil || s.pool == nil || s.store == nil {
		return catalog, nil
	}
	prov, found, err := s.loadManagedProviderView(ctx, tenant, actor, id)
	if err != nil {
		return nil, err
	}
	if !found || prov.Protocol == llm.ProtocolACP {
		return catalog, nil
	}
	return turncontrol.HTTPModelCatalogFromView(prov)
}

func (s *Operator) resolveManagedProbeModel(
	ctx context.Context,
	tenant, actor uuid.UUID,
	id llm.ProviderID,
	requested string,
) (string, error) {
	prov, found, err := s.loadManagedProviderView(ctx, tenant, actor, id)
	if err != nil {
		return "", err
	}
	if !found {
		return requested, nil
	}
	return resolveManagedProbeModelFromView(prov, requested)
}

func (s *Operator) loadManagedProviderView(
	ctx context.Context,
	tenant, actor uuid.UUID,
	id llm.ProviderID,
) (store.ProviderView, bool, error) {
	var (
		prov  store.ProviderView
		found bool
	)
	err := db.SingleTenantActorRead(ctx, s.pool, tenant, actor, func(ctx context.Context, r db.Reader) error {
		var loadErr error
		prov, loadErr = s.store.GetProvider(ctx, r, tenant, id)
		if loadErr != nil {
			if ae, ok := errors.AsType[*apperr.Error](loadErr); ok && ae.Kind == apperr.KindNotFound {
				return nil
			}
			return loadErr
		}
		found = true
		return nil
	})
	return prov, found, err
}

func resolveManagedProbeModelFromView(prov store.ProviderView, requested string) (string, error) {
	if prov.Protocol == llm.ProtocolACP {
		return requested, nil
	}
	if !prov.Enabled {
		return "", apperr.New(apperr.KindPrecondition, llm.CodeProviderDisabled, "provider is disabled")
	}
	catalog, err := domain.DecodeProviderCatalogLayers(
		prov.Protocol,
		prov.ConfigJSON,
		prov.ModelsJSON,
		prov.ModelReferenceJSON,
		prov.ExtraModelIDsJSON,
		prov.ModelOverridesJSON,
	)
	if err != nil {
		return "", err
	}
	ep, err := domain.ResolveEndpoint(catalog.Config)
	if err != nil {
		return "", err
	}
	proj, err := domain.ProjectCatalog(catalog)
	if err != nil {
		return "", err
	}
	model := requested
	if model == "" && ep.DefaultModel == "" {
		model = selectProbeFallbackModel(ep.Protocol, proj.EffectiveModels())
	}
	spec, err := proj.Resolve(model)
	if err != nil {
		return "", err
	}
	return spec.ID, nil
}

func selectProbeFallbackModel(protocol llm.Protocol, models []llm.ModelSpec) string {
	if len(models) == 0 {
		return ""
	}
	if protocol == llm.ProtocolDeepSeekResponses {
		for _, m := range models {
			if _, err := m.ResolveDeepSeekEffort(""); err == nil {
				return m.ID
			}
		}
	}
	return models[0].ID
}
