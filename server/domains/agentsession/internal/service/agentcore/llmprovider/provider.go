// Package llmprovider executes model and tool operations for one owned turn.
package llmprovider

import (
	"context"
	"slices"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// Provider implements the four model operations within an already owned turn.
type Provider struct {
	*agentcore.Turn
}

type step struct {
	agentcore.Snapshot
	fromCache   bool
	acpProgress map[public.CommitPos]bool
	// Only history already sent in a rejected request loses its native state.
	portableThrough int64
	unmeteredOutput int64
	profile         llm.ModelProfile
	basePrompt      string
	prompt          string
	tools           []llm.ToolDefinition
	digest          string
}

func (r *Provider) prepare(ctx context.Context, compact bool) (*step, llm.BoundModel, error) {
	if compact {
		r.InvalidateCache()
	}
	current, fromCache, err := r.ReadSnapshotCached(ctx, true)
	if err != nil {
		return nil, nil, err
	}
	s, model, err := r.prepareFromSnapshot(ctx, current, fromCache, compact)
	if err != nil && fromCache {
		r.InvalidateCache()
		fresh, freshErr := r.ReadSnapshot(ctx, true)
		if freshErr != nil {
			return nil, nil, freshErr
		}
		return r.prepareFromSnapshot(ctx, fresh, false, compact)
	}
	return s, model, err
}

func (r *Provider) prepareFromSnapshot(ctx context.Context, current *agentcore.Snapshot, fromCache, compact bool) (*step, llm.BoundModel, error) {
	if (compact && !current.State.CanCompact()) || (!compact && !current.State.CanRequestLLM()) {
		return nil, nil, apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "provider operation is not allowed at this execution position")
	}
	if current.Settings.Protocol == llm.ProtocolACP || r.Models == nil {
		return nil, nil, apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "no transport configured for this provider")
	}
	s := &step{Snapshot: *current, fromCache: fromCache}
	model, err := s.bind(ctx)
	if err != nil {
		return nil, nil, err
	}
	if err := s.loadPrefix(ctx, current.Settings.Cwd); err != nil {
		return nil, nil, err
	}
	return s, model, nil
}

// Use one current binding view for the prompt, tools and replay budget.
// Project documents can be cached across attempts, grants cannot.
func (s *step) loadPrefix(ctx context.Context, bound *domain.WorkspaceCwd) error {
	spec := &s.Owner.Spec
	var view domain.AgentContextPrefix
	if spec.LoadPrefix != nil {
		var cwdArg *domain.WorkspaceCwd
		if bound != nil && bound.Validate() == nil && agentcore.SameCwd(bound, s.Settings.Cwd) {
			cwdArg = new(*bound)
		}
		if cwdArg != nil || s.Session.SessionType == domain.SessionTypeSubagent || s.Session.Title != "" {
			var err error
			view, err = spec.LoadPrefix(ctx, cwdArg)
			if err != nil {
				return err
			}
		}
	}
	s.basePrompt = spec.SystemPrompt
	s.tools = s.requestTools(view.Workspace)
	s.prompt = s.renderPrefix(view)
	s.digest = prefixDigest(s.prompt, s.tools)
	return nil
}

func (s *step) requestTools(caps public.WorkspaceCapabilities) []llm.ToolDefinition {
	if supported := s.profile.Model.SupportsTools; supported != nil && !*supported {
		return nil
	}
	spec := &s.Owner.Spec
	// Reserved names must never bypass the binding check via ordinary tools.
	tools := slices.DeleteFunc(slices.Clone(spec.Tools), func(tool llm.ToolDefinition) bool {
		return domain.ToolKind(tool.Name) != domain.PendingCallKindTool
	})
	var wsTools []llm.ToolDefinition
	if spec.WorkspaceTools != nil && caps.Source != "" {
		wsTools = spec.WorkspaceTools(caps)
	}
	if spec.AwaitTool != nil && !slices.ContainsFunc(wsTools, func(t llm.ToolDefinition) bool {
		return t.Name == domain.AwaitEventToolName
	}) {
		tools = append(tools, *spec.AwaitTool)
	}
	return append(tools, wsTools...)
}

// SameExecutionModel reports whether a and b declare identical execution limits
// and model capabilities, ignoring cosmetic metadata such as DisplayName.
func SameExecutionModel(a, b llm.ModelSpec) bool {
	a.DisplayName = ""
	b.DisplayName = ""
	return a.Equal(b)
}

func validateExecutionModelBudget(spec llm.ModelSpec) error {
	if err := domain.ValidateContextWindowEligible(spec); err != nil {
		return err
	}
	if spec.InputTokenLimit != nil && *spec.InputTokenLimit <= 0 {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "input_token_limit must be positive",
			"model", apperr.ViolationMinValue, "input_token_limit must be positive when specified")
	}
	if spec.EffectiveContextWindowPercent != nil {
		if *spec.EffectiveContextWindowPercent < 1 {
			return apperr.FieldError(llm.CodeProviderInvalidInput, "effective_context_window_percent must be between 1 and 100",
				"model", apperr.ViolationMinValue, "effective_context_window_percent must be between 1 and 100 when specified")
		}
		if *spec.EffectiveContextWindowPercent > 100 {
			return apperr.FieldError(llm.CodeProviderInvalidInput, "effective_context_window_percent must be between 1 and 100",
				"model", apperr.ViolationMaxValue, "effective_context_window_percent must be between 1 and 100 when specified")
		}
	}
	if spec.AutoCompactionTokenLimit != nil && *spec.AutoCompactionTokenLimit <= 0 {
		return apperr.FieldError(llm.CodeProviderInvalidInput, "auto_compaction_token_limit must be positive",
			"model", apperr.ViolationMinValue, "auto_compaction_token_limit must be positive when specified")
	}
	return nil
}

func (s *step) bind(ctx context.Context) (llm.BoundModel, error) {
	id := s.Settings.Model
	model, err := s.Owner.Models.BindModel(ctx, s.Session.TenantID, s.Settings.ProviderID, id)
	if err != nil {
		return nil, err
	}
	p := model.Profile()
	p.Model = p.Model.Clone()
	if p.Protocol != s.Settings.Protocol || p.Model.ID != id {
		return nil, apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "resolved provider does not match the session's execution settings")
	}
	if err := validateExecutionModelBudget(p.Model); err != nil {
		return nil, err
	}
	// A request may explicitly opt out of storage after a rejection. A retry
	// must not send an already prepared stateful request to a stateless binding.
	if s.profile.Protocol != "" && (!s.matchesEndpoint(p.EndpointDigest) ||
		p.Capabilities != s.profile.Capabilities ||
		(s.profile.Stateful && !p.Stateful) ||
		!SameExecutionModel(s.profile.Model, p.Model)) {
		return nil, apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "resolved provider endpoint or capabilities changed during step")
	}
	if s.profile.Protocol != "" && !s.profile.Stateful {
		p.Stateful = false
	}
	s.profile = p
	return model, nil
}

func (s *step) appendGroup(ctx context.Context, payloads []domain.CommitPayload, retentionReadThrough *int64) (int64, error) {
	// Unlike model output, these writes return only an index. The next step
	// must reload the committed checkpoint or decision, not the old window.
	s.Owner.InvalidateCache()
	return s.Append(ctx, commitInputs(payloads), retentionReadThrough)
}

func commitInputs(payloads []domain.CommitPayload) []store.CommitInput {
	inputs := make([]store.CommitInput, len(payloads))
	for i, payload := range payloads {
		inputs[i].Payload = payload
	}
	return inputs
}
