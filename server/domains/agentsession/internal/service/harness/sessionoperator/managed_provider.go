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
	ID       llm.ProviderID `json:"id"`
	Protocol llm.Protocol   `json:"protocol"`
	Enabled  bool           `json:"enabled"`
}

type managedModelSupport struct {
	IsDefault         bool  `json:"is_default"`
	SupportsTools     *bool `json:"supports_tools,omitzero"`
	SupportsReasoning *bool `json:"supports_reasoning,omitzero"`
	SupportsVision    *bool `json:"supports_vision,omitzero"`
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
		return json.Marshal(managedProviderSummary{p.ID, p.Protocol(), p.Enabled})
	case managedProviderModels:
		catalog, listErr := s.providers.ListModels(ctx, tenant, id)
		if listErr != nil {
			return nil, listErr
		}
		return managedModelCatalog(id, catalog)
	case managedProbe:
		result, probeErr := s.providers.ProbeProvider(ctx, llm.ProbeProviderInput{TenantID: tenant, ProviderID: id, Model: req.Model})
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
		items[i] = managedProviderSummary{p.ID, p.Protocol(), p.Enabled}
	}
	return json.Marshal(struct {
		Items         []managedProviderSummary `json:"items"`
		NextPageToken string                   `json:"next_page_token,omitzero"`
		PrevPageToken string                   `json:"prev_page_token,omitzero"`
	}{items, page.NextPageToken, page.PrevPageToken})
}

func managedModelCatalog(id llm.ProviderID, catalog llm.ModelCatalog) ([]byte, error) {
	// Both HTTP model IDs and ACP option values can contain private configuration.
	// Order is descriptive only; an array position never selects a model.
	switch c := catalog.(type) {
	case llm.HTTPModelCatalog:
		var models *[]managedModelSupport
		if c.Models != nil {
			items := make([]managedModelSupport, min(len(c.Models), managedModelLimit))
			for i := range items {
				m := &c.Models[i]
				items[i] = managedModelSupport{
					IsDefault:     c.DefaultModel != "" && m.ID == c.DefaultModel,
					SupportsTools: m.SupportsTools, SupportsReasoning: m.SupportsReasoning, SupportsVision: m.SupportsVision,
				}
			}
			models = &items
		}
		return json.Marshal(struct {
			Kind                string                 `json:"kind"`
			ProviderID          llm.ProviderID         `json:"provider_id"`
			CustomModelsAllowed bool                   `json:"custom_models_allowed"`
			ModelCount          int                    `json:"model_count"`
			Models              *[]managedModelSupport `json:"models"`
			Truncated           bool                   `json:"truncated,omitzero"`
		}{"http", id, c.Models == nil, len(c.Models), models, len(c.Models) > managedModelLimit})
	case llm.ACPModelCatalog:
		type option struct {
			ChoiceCount int `json:"choice_count"`
		}
		var model *option
		if c.ModelOption != nil {
			model = &option{len(c.ModelOption.Choices)}
		}
		return json.Marshal(struct {
			Kind        string         `json:"kind"`
			ProviderID  llm.ProviderID `json:"provider_id"`
			ModelOption *option        `json:"model_option"`
		}{"acp", id, model})
	default:
		return nil, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "unsupported model catalog")
	}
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
