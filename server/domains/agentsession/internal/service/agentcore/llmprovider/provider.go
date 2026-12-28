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
	fromCache bool
	// Only history already sent in a rejected request loses its native state.
	portableThrough int64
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
	model, err := s.bind(ctx, s.Settings.Model)
	if err != nil {
		return nil, nil, err
	}
	if err := s.loadPrefix(ctx, current.Settings.Cwd, !compact); err != nil {
		return nil, nil, err
	}
	return s, model, nil
}

// Only instructions are cached across steps. Freeze one tool selection for
// the continuation check, replay budget, retries and response validation.
func (s *step) loadPrefix(ctx context.Context, bound *domain.WorkspaceCwd, withTools bool) error {
	spec := &s.Owner.Spec
	s.basePrompt = spec.SystemPrompt
	s.prompt = s.basePrompt
	s.tools = nil
	if withTools {
		var view domain.AgentContextPrefix
		if spec.LoadPrefix != nil && bound != nil && bound.Validate() == nil && agentcore.SameCwd(bound, s.Settings.Cwd) {
			var err error
			view, err = spec.LoadPrefix(ctx, new(*bound))
			if err != nil {
				return err
			}
		}
		s.tools = s.requestTools(view.Workspace)
		s.prompt = s.renderPrefix(view)
	}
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

func (s *step) bind(ctx context.Context, id string) (llm.BoundModel, error) {
	model, err := s.Owner.Models.BindModel(ctx, s.Session.TenantID, s.Settings.ProviderID, id)
	if err != nil {
		return nil, err
	}
	p := model.Profile()
	if p.Protocol != s.Settings.Protocol || p.Model.ID != id {
		return nil, apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "resolved provider does not match the session's execution settings")
	}
	// A request may explicitly opt out of storage after a rejection. A retry
	// must not send an already prepared stateful request to a stateless binding.
	if s.profile.Protocol != "" && (!s.matchesEndpoint(p.EndpointDigest) ||
		p.Capabilities != s.profile.Capabilities || (s.profile.Stateful && !p.Stateful)) {
		return nil, apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "resolved provider endpoint or capabilities changed during step")
	}
	if s.profile.Protocol == "" {
		s.profile = p
	}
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
