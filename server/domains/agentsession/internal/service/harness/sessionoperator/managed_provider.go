package sessionoperator

import (
	"context"
	"encoding/json/v2"
	"errors"
	"uuid"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

const (
	managedProviderList   = "provider list"
	managedProviderGet    = "provider get"
	managedProviderModels = "provider models list"
	managedProbe          = "provider test"

	// Even with all three optional flags, this fits in a 64 KiB terminal reply.
	managedModelLimit = 512
)

type managedProviderService interface {
	ListProviders(context.Context, llm.ListProvidersParams) (llm.ProviderPage, error)
	GetProvider(context.Context, uuid.UUID, llm.ProviderID) (llm.Provider, error)
	ListModels(context.Context, uuid.UUID, llm.ProviderID) (llm.ModelCatalog, error)
	ProbeProvider(context.Context, llm.ProbeProviderInput) (llm.ProbeResult, error)
}

type managedProviderSummary struct {
	ID           llm.ProviderID `json:"id"`
	DisplayName  string         `json:"display_name,omitzero"`
	Protocol     llm.Protocol   `json:"protocol"`
	DefaultModel string         `json:"default_model,omitzero"`
	Enabled      bool           `json:"enabled"`
}

type managedModelSupport struct {
	ID                string            `json:"id"`
	DisplayName       string            `json:"display_name,omitzero"`
	IsDefault         bool              `json:"is_default"`
	ContextWindow     *int64            `json:"context_window,omitzero"`
	MaxOutputTokens   *int64            `json:"max_output_tokens,omitzero"`
	SupportsTools     *bool             `json:"supports_tools,omitzero"`
	SupportsReasoning *bool             `json:"supports_reasoning,omitzero"`
	SupportsVision    *bool             `json:"supports_vision,omitzero"`
	Effort            *llm.ModelEffort  `json:"effort,omitzero"`
	ServiceTiers      []llm.ServiceTier `json:"service_tiers,omitzero"`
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := s.runManagedProvider(ctx, caller.TenantID, req)
	if cancelErr := ctx.Err(); cancelErr != nil {
		err = cancelErr
	}
	if err != nil {
		return nil, managedProviderFailure(err, req.Path == managedProbe)
	}
	return data, nil
}

func (s *Operator) runManagedProvider(ctx context.Context, tenant uuid.UUID, req op.ManagedRequest) ([]byte, error) {
	if req.Path == managedProviderList {
		page, err := s.providers.ListProviders(ctx, llm.ListProvidersParams{
			TenantID: tenant, Protocol: llm.Protocol(req.Protocol), Enabled: req.Enabled,
			PageSize: min(req.Limit, pagination.MaxPageSize), PageToken: req.PageToken,
		})
		if err != nil {
			return nil, err
		}
		return managedProviderPage(page)
	}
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
		return managedModelCatalog(id, catalog)
	case managedProbe:
		model := req.Model
		if model == "" {
			model = s.probeFallbackModel(ctx, tenant, id)
		}
		result, probeErr := s.providers.ProbeProvider(ctx, llm.ProbeProviderInput{TenantID: tenant, ProviderID: id, Model: model})
		if probeErr != nil {
			return nil, probeErr
		}
		return json.Marshal(struct {
			ProviderID llm.ProviderID `json:"provider_id"`
			OK         bool           `json:"ok"`
		}{id, result.OK})
	default:
		return nil, invalidManagedProvider()
	}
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
	var items []managedModelSupport
	if c.Models != nil {
		items = make([]managedModelSupport, min(len(c.Models), managedModelLimit))
		for i := range items {
			m := &c.Models[i]
			items[i] = managedModelSupport{
				ID:                m.ID,
				DisplayName:       m.DisplayName,
				IsDefault:         c.DefaultModel != "" && m.ID == c.DefaultModel,
				ContextWindow:     m.ContextWindow,
				MaxOutputTokens:   m.MaxOutputTokens,
				SupportsTools:     m.SupportsTools,
				SupportsReasoning: m.SupportsReasoning,
				SupportsVision:    m.SupportsVision,
				Effort:            m.Effort,
				ServiceTiers:      m.ServiceTiers,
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
		}{"http", id, c.DefaultModel, c.Models == nil, len(c.Models), models, truncated})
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

func (s *Operator) probeFallbackModel(ctx context.Context, tenant uuid.UUID, id llm.ProviderID) string {
	if s.pool == nil || s.store == nil {
		return ""
	}
	var fallback string
	_ = s.pool.WithinTenantRead(ctx, tenant, func(ctx context.Context, r db.Reader) error {
		prov, err := s.store.GetProvider(ctx, r, tenant, id)
		if err != nil {
			return err
		}
		fallback = fallbackModelFromProvider(prov.ConfigJSON, prov.ModelsJSON)
		return nil
	})
	return fallback
}

func fallbackModelFromProvider(configJSON, modelsJSON []byte) string {
	var cfg struct {
		DefaultModel string `json:"default_model"`
	}
	if len(configJSON) != 0 && json.Unmarshal(configJSON, &cfg) == nil && cfg.DefaultModel != "" {
		return ""
	}
	var models []llm.ModelSpec
	if len(modelsJSON) != 0 && json.Unmarshal(modelsJSON, &models) == nil && len(models) != 0 {
		return models[0].ID
	}
	return ""
}
