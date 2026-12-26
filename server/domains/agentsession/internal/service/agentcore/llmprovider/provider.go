// Package llmprovider executes model and tool operations for one owned turn.
package llmprovider

import (
	"context"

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
	// This step holds the reservation until a result or rejection commits.
	// A local retention retry still belongs to the same request.
	reserved bool
	// Only history already sent in a rejected request loses its native state.
	portableThrough int64
	profile         llm.ModelProfile
	prompt          string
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
	if err := s.loadPrefix(ctx); err != nil {
		return nil, nil, err
	}
	return s, model, nil
}

func (s *step) loadPrefix(ctx context.Context) error {
	var err error
	s.prompt, err = s.Owner.ContextPrefix(ctx, s.Settings.Cwd)
	if err == nil {
		s.digest = s.prefixDigest()
	}
	return err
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

func (s *step) appendGroup(ctx context.Context, payloads []domain.CommitPayload) (int64, error) {
	return s.appendGroupAt(ctx, payloads, nil)
}

func (s *step) appendGroupResult(ctx context.Context, payloads []domain.CommitPayload, closeTurn bool) (store.AppendCommitGroupResult, error) {
	inputs := make([]store.CommitInput, len(payloads))
	for i, payload := range payloads {
		inputs[i].Payload = payload
	}
	res, err := s.AppendGroupWithClose(ctx, inputs, nil, s.reserved, closeTurn)
	if err == nil {
		s.reserved = false
	}
	return res, err
}

func (s *step) appendGroupAt(ctx context.Context, payloads []domain.CommitPayload, retentionReadThrough *int64) (int64, error) {
	inputs := make([]store.CommitInput, len(payloads))
	for i, payload := range payloads {
		inputs[i].Payload = payload
	}
	index, err := s.Append(ctx, inputs, retentionReadThrough, s.reserved)
	if err == nil {
		s.reserved = false
	}
	return index, err
}
