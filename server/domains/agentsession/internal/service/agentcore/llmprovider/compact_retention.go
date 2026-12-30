package llmprovider

import (
	"context"
	"errors"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// An idle maintenance command has no new business outcome. Its transparent
// checkpoint keeps the existing answer or failure as the notification source.
func compactionPayloads(state domain.AgentState, point, decision domain.CommitPayload) []domain.CommitPayload {
	if _, stop := decision.(domain.CompletedSuccessPayload); stop &&
		(state.Stage == domain.StateStageCompletedSuccess || state.Stage == domain.StateStageCompletedFailure) {
		return []domain.CommitPayload{point}
	}
	return []domain.CommitPayload{point, decision}
}

// Recompute from the last committed generation. A failed append never ages a
// candidate, and a later progress group can change the physical predecessor.
func (s *step) commitCompaction(ctx context.Context, history *windowHistory, decision domain.CommitPayload, rule replaceRule) (int64, error) {
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		plan, err := s.planTrim(ctx, history.records)
		if err != nil {
			return 0, err
		}
		detach := rule.policy == shrinkDetach || rule.policy == shrinkBestEffort
		canShrink := rule.policy == shrinkStrict && len(plan.point.Prefix.Items) > 0
		if (!plan.fresh && !detach && !canShrink) || plan.point.ThroughCommitIndex <= 0 {
			return 0, errNoCompactableHistory
		}
		point, err := s.fitReplacement(ctx, &plan, rule)
		if err != nil {
			return 0, err
		}
		if native := s.tryRemoteCompactionV2(ctx, history.records); native != nil {
			point.NativeCompaction = native
		}
		head := s.Session.HeadCommitIndex
		payloads := []domain.CommitPayload{point, decision}
		if s.Session.ParentSessionID != nil {
			payloads = compactionPayloads(s.State, point, decision)
		}
		index, err := s.appendGroup(ctx, payloads, &head)
		if !errors.Is(err, store.ErrRetentionChanged) {
			return index, err
		}
		delta, next, err := s.ReadRetentionDelta(ctx, head)
		if err != nil {
			return 0, err
		}
		history.records = append(history.records, delta...)
		s.Session.HeadCommitIndex = next
	}
}

// Progressively drop optional history (and finally the delivered user anchor)
// when the target hard window or an upstream rejection requires a smaller prefix.
func (s *step) fitReplacement(ctx context.Context, plan *trimPlan, rule replaceRule) (domain.CompactionHandoffPayload, error) {
	limit, bounded, err := s.localInputLimit()
	if err != nil {
		return domain.CompactionHandoffPayload{}, err
	}
	point := plan.point
	// Use a private snapshot so the old usage and continuation cannot cover
	// any part of the candidate, even when both models match.
	candidate := *s
	candidate.Checkpoint = domain.CommitRecord{CommitIndex: s.Session.HeadCommitIndex + 1, CommitType: domain.CommitTypeCompactionPoint}
	evict := plan.selection.evictOrder
	for {
		candidate.Checkpoint.Payload = point
		w, media, err := candidate.projectSwitch([]domain.CommitRecord{candidate.Checkpoint})
		if err != nil {
			return domain.CompactionHandoffPayload{}, err
		}
		deficit, err := rule.deficit(estimateItems(w.items), limit, bounded, len(evict) == 0)
		if err != nil {
			return domain.CompactionHandoffPayload{}, err
		}
		if deficit == 0 {
			if err = candidate.finalizeSwitch(ctx, &w, &media); err != nil {
				return domain.CompactionHandoffPayload{}, err
			}
			return point, nil
		}
		evict = evictPrefixBatch(&plan.selection, evict, deficit)
		point.Prefix = &domain.TrimCompactionPrefix{Items: plan.selection.buildPrefix()}
	}
}

// The hard window always wins. Preflight may reject a candidate for lack
// of savings, but only an upstream rejection can force further eviction.
func (rule replaceRule) deficit(cost, limit int64, bounded, exhausted bool) (int64, error) {
	if bounded && cost >= limit {
		if exhausted {
			return 0, apperr.New(apperr.KindPrecondition, llm.CodeContextWindowExceeded, "retained input exceeds the target model context window")
		}
		return satSum(cost-limit, 1), nil
	}
	if rule.policy == shrinkNone || rule.policy == shrinkDetach || cost < rule.baseline || (rule.policy == shrinkBestEffort && exhausted) {
		return 0, nil
	}
	if rule.policy == shrinkRequireSaving || exhausted {
		return 0, errNoCompactableHistory
	}
	return satSum(cost-rule.baseline, 1), nil
}

func evictPrefixBatch(sel *trimSelectionPlan, evict []int, deficit int64) []int {
	var dropped int64
	cut := 0
	for cut < len(evict) && (cut == 0 || dropped < deficit) {
		// Evict the delivered anchor K alone after re-checking the projection.
		idx := evict[cut]
		if cut > 0 && sel.units[idx].required {
			break
		}
		sel.keep[idx] = false
		dropped = satSum(dropped, sel.units[idx].cost)
		cut++
	}
	return evict[cut:]
}
