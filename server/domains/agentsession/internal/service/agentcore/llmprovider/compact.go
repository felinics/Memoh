package llmprovider

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	shrinkNone          shrinkPolicy = iota // Manual compaction or a model switch.
	shrinkDetach                            // Retiring a remote cursor is itself progress.
	shrinkRequireSaving                     // Preflight: never evict solely for savings.
	shrinkStrict                            // A rejected full request must get smaller.
	shrinkBestEffort                        // A rejected delta may detach after exhausting the prefix.
)

const remoteCompactionV2Timeout = 30 * time.Second

var errNoCompactableHistory = apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "no new history is available for compaction")

type shrinkPolicy uint8

type replaceRule struct {
	policy   shrinkPolicy
	baseline int64
}

type remoteCompactionCapability interface {
	SupportsRemoteCompaction() bool
}

func (r *Provider) Compact(ctx context.Context, resume *bool) (int64, error) {
	if handled, idx, err := r.tryCompactACP(ctx, resume); handled {
		return idx, err
	}
	s, _, err := r.prepare(ctx, true)
	if err != nil {
		return 0, err
	}
	decision, err := compactDecision(s.State, resume)
	if err != nil {
		return 0, err
	}
	if next, ok := decision.(domain.ResumePayload); ok {
		s.State = domain.AgentState{Stage: domain.StateStageResuming, ResumeReason: next.Reason}
	}
	history := windowHistory{}
	if err = s.loadHistory(ctx, &history); err != nil {
		return 0, err
	}
	var rule replaceRule
	if s.continuationID() != "" && s.matchesContinuation(history.records) {
		rule.policy = shrinkDetach
	}
	return s.commitCompaction(ctx, &history, decision, rule)
}

// Propose the lifecycle decision from the same head whose history is replaced.
func compactDecision(state domain.AgentState, resume *bool) (domain.CommitPayload, error) {
	if !state.ResumesAfter(resume) {
		return domain.CompletedSuccessPayload{}, nil
	}
	reason := domain.MergeResumeReason(state.ResumeReason, domain.ResumeReasonUserRequest)
	if !state.AtSafePoint().CanResume(reason) {
		return nil, apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "cannot resume after compaction at this execution position")
	}
	return domain.ResumePayload{Reason: reason}, nil
}

func (s *step) matchesContinuation(rows []domain.CommitRecord) bool {
	for i, r := range rows {
		if r.CommitIndex != s.Continuation.CommitIndex {
			continue
		}
		if !s.matchesGroup(rows[i:]) {
			return false
		}
		input, err := continuationInput(rows[i:], s.Continuation.Pos(), s.continuationID())
		if err != nil {
			return false
		}
		_, err = s.project(input, false, nil)
		return err == nil
	}
	return false
}

// inputBudget returns the hard input token budget for model given reserved output tokens.
// When both context window and dedicated input token limit are positive, the tighter bound wins.
// A dedicated input token limit is never reduced by requestedOutput.
func inputBudget(model llm.ModelSpec, requestedOutput int) (int64, bool) {
	var budget int64
	bounded := false
	if model.ContextWindow != nil && *model.ContextWindow > 0 {
		budget = max(0, *model.ContextWindow-int64(max(0, requestedOutput)))
		bounded = true
	}
	if model.InputTokenLimit != nil && *model.InputTokenLimit > 0 {
		if !bounded || *model.InputTokenLimit < budget {
			budget = *model.InputTokenLimit
		}
		bounded = true
	}
	return budget, bounded
}

// scalePercent computes floor(limit * percent / 100) using quotient and remainder
// arithmetic to avoid signed int64 multiplication overflow.
func scalePercent(limit int64, percent int32) int64 {
	if limit <= 0 || percent <= 0 {
		return 0
	}
	if percent >= 100 {
		return limit
	}
	p := int64(percent)
	return (limit/100)*p + ((limit%100)*p)/100
}

// preflightInputBudget returns the automatic compaction preflight threshold.
// Explicit EffectiveContextWindowPercent and AutoCompactionTokenLimit values can
// only tighten this threshold and never loosen the hard input budget.
func preflightInputBudget(model llm.ModelSpec, requestedOutput int) (int64, bool) {
	limit, bounded := inputBudget(model, requestedOutput)
	if bounded && model.EffectiveContextWindowPercent != nil &&
		*model.EffectiveContextWindowPercent >= 1 && *model.EffectiveContextWindowPercent <= 100 {
		limit = min(limit, scalePercent(limit, *model.EffectiveContextWindowPercent))
	}
	if model.AutoCompactionTokenLimit != nil && *model.AutoCompactionTokenLimit > 0 {
		if !bounded || *model.AutoCompactionTokenLimit < limit {
			limit = *model.AutoCompactionTokenLimit
		}
		bounded = true
	}
	return limit, bounded
}

func (s *step) reservedOutputTokens() (int, error) {
	req := s.streamRequest(nil, "")
	return req.EffectiveMaxOutputTokens(s.profile.Protocol, s.profile.Model.MaxOutputTokens)
}

func (s *step) inputLimit() (int64, bool, error) {
	reserved, err := s.reservedOutputTokens()
	if err != nil {
		return 0, true, err
	}
	limit, bounded := inputBudget(s.profile.Model, reserved)
	return limit, bounded, nil
}

func (s *step) preflightInputLimit() (int64, bool, error) {
	reserved, err := s.reservedOutputTokens()
	if err != nil {
		return 0, true, err
	}
	limit, bounded := preflightInputBudget(s.profile.Model, reserved)
	return limit, bounded, nil
}

func (s *step) validUsageBase(input replayWindow) (int64, bool) {
	if s.Usage.CommitIndex <= max(s.Checkpoint.CommitIndex, s.portableThrough) || s.Usage.CommitIndex != input.responseIndex {
		return 0, false
	}
	log, ok := s.Usage.Payload.(domain.ProviderRequestLogPayload)
	if !ok || !s.matchesOrigin(log) || log.PrefixDigest != s.digest {
		return 0, false
	}
	return usageBase(log)
}

func (s *step) localLimitFor(limit int64) int64 {
	fixed := satSum(estimateText(s.prompt), estimateTools(s.tools))
	return max(0, limit-fixed)
}

// A local replay has no remote usage base. The prompt and tools occupy
// the same space for every candidate in a single replacement.
func (s *step) localInputLimit() (int64, bool, error) {
	limit, bounded, err := s.inputLimit()
	if err != nil || !bounded {
		return limit, bounded, err
	}
	return s.localLimitFor(limit), true, nil
}

func (s *step) remainingWindowFor(input replayWindow, resolveLimit func() (int64, bool, error)) (int64, bool, error) {
	if base, valid := s.validUsageBase(input); valid {
		limit, bounded, err := resolveLimit()
		if err != nil || !bounded {
			return limit, bounded, err
		}
		return limit - satSum(base, s.unmeteredOutput, estimateItems(input.items[input.metered:])), true, nil
	}
	if input.continuationID != "" {
		// The size of a delta says nothing about the server-side context.
		return 0, false, nil
	}
	limit, bounded, err := resolveLimit()
	if err != nil || !bounded {
		return limit, bounded, err
	}
	return s.localLimitFor(limit) - estimateItems(input.items), true, nil
}

func (s *step) remainingWindow(input replayWindow) (int64, bool, error) {
	return s.remainingWindowFor(input, s.inputLimit)
}

func (s *step) fitsWindow(w replayWindow) (bool, error) {
	remaining, bounded, err := s.remainingWindow(w)
	return !bounded || remaining > 0, err
}

func (s *step) fitsPreflightWindow(w replayWindow) (bool, error) {
	remaining, bounded, err := s.remainingWindowFor(w, s.preflightInputLimit)
	return !bounded || remaining > 0, err
}

// Soft preflight evaluates the unresolved replay window directly and never
// resolves media before deciding whether to replace the request.
func (s *step) preflightWindow(ctx context.Context, w replayWindow, history *windowHistory) (int64, error) {
	if s.profile.Compaction.Mode == llm.CompactionStrategyDisabled {
		return 0, nil
	}
	fits, err := s.fitsPreflightWindow(w)
	if err != nil || fits {
		return 0, err
	}
	return s.autoCompact(ctx, history, w, nil)
}

func (s *step) recordUnmeteredOutput(rows []domain.CommitRecord) {
	s.unmeteredOutput = 0
	log, ok := s.Usage.Payload.(domain.ProviderRequestLogPayload)
	if !ok || usageCoversOutput(log) {
		return
	}
	for _, r := range rows {
		if r.CommitIndex == s.Usage.CommitIndex {
			s.unmeteredOutput = satSum(s.unmeteredOutput, estimateOutput(r))
		}
	}
}

func estimateOutput(r domain.CommitRecord) int64 {
	switch p := r.Payload.(type) {
	case domain.PendingToolsSnapshotPayload:
		var total int64
		for _, c := range p.Calls {
			total = satSum(total, estimateItem(llm.ToolCallItem{Name: c.Name, Arguments: c.Arguments}))
		}
		return total
	case domain.ReasoningPayload:
		return estimateItem(replayReasoning(p))
	case domain.WorkUnknownPayload:
		return estimateItem(llm.UnknownItem{Protocol: p.Protocol, Raw: p.Raw})
	case domain.AssistantCommentaryPayload:
		return estimateAssistantOutput(p.Parts, p.ProviderItem)
	case domain.AssistantFinalPayload:
		return estimateAssistantOutput(p.Parts, p.ProviderItem)
	}
	return 0
}

// tryRemoteCompactionV2 attempts native OpenAI Responses remote_v2 compaction when supported
// by the resolver and bound model. Any failure returns nil so callers smoothly fall back to the local window prefix.
func (s *step) tryRemoteCompactionV2(ctx context.Context, records []domain.CommitRecord) *domain.NativeCompactionArtifact {
	if !s.canAttemptRemoteCompactionV2(records) {
		return nil
	}
	w, media, err := s.assembleWindow(replayInput{records: records})
	if err != nil || len(w.items) == 0 {
		return nil
	}
	resolved, err := s.finishWindow(ctx, w, &media)
	if err != nil || len(resolved.items) == 0 {
		return nil
	}
	model, err := s.bind(ctx)
	if err != nil {
		return nil
	}
	compactor, ok := model.(llm.RemoteCompactor)
	if !ok {
		return nil
	}
	req := s.streamRequest(resolved.items, "")
	req.ResponsesSessionKey = ""
	compactCtx, cancel := context.WithTimeout(ctx, remoteCompactionV2Timeout)
	defer cancel()
	res, err := compactor.CompactRemoteV2(compactCtx, req)
	if err != nil || strings.TrimSpace(res.EncryptedContent) == "" {
		return nil
	}
	return &domain.NativeCompactionArtifact{
		ProviderID:       s.Settings.ProviderID,
		EndpointDigest:   s.profile.EndpointDigest,
		Model:            s.Settings.Model,
		ID:               res.ID,
		EncryptedContent: res.EncryptedContent,
	}
}

func (s *step) canAttemptRemoteCompactionV2(records []domain.CommitRecord) bool {
	if s.Settings.Protocol != llm.ProtocolResponses || !s.profile.Capabilities.SupportsEncryptedReasoning {
		return false
	}
	if s.profile.EndpointDigest == "" || s.Owner == nil || s.Owner.Models == nil || len(records) == 0 {
		return false
	}
	if s.portableThrough > 0 && s.Session.HeadCommitIndex <= s.portableThrough {
		return false
	}
	capCheck, ok := s.Owner.Models.(remoteCompactionCapability)
	return ok && capCheck.SupportsRemoteCompaction()
}

func (s *step) autoCompact(ctx context.Context, history *windowHistory, input replayWindow, rejection error) (int64, error) {
	if err := s.loadHistory(ctx, history); err != nil {
		return 0, err
	}
	// Compare full requests as projected. A remote delta has no comparable
	// size, so only a rejected delta needs a local full-replay estimate.
	rule := replaceRule{policy: shrinkDetach}
	if input.continuationID == "" {
		rule = replaceRule{policy: shrinkRequireSaving, baseline: estimateItems(input.items)}
		if rejection != nil {
			rule.policy = shrinkStrict
		}
	} else if rejection != nil {
		// A closed opaque item can prevent full replay. Its price is only
		// advisory; planTrim must still validate all active work.
		if w, _, err := s.assembleWindow(replayInput{records: history.records}); err == nil {
			rule = replaceRule{policy: shrinkBestEffort, baseline: estimateItems(s.withResumePrompt(w).items)}
		}
	}
	index, err := s.commitCompaction(ctx, history, domain.ResumePayload{Reason: s.State.ResumeReason}, rule)
	if err == nil || ctx.Err() != nil {
		return index, err
	}
	if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Kind == apperr.KindPrecondition {
		if rejection != nil {
			return s.failRequest(ctx, rejection)
		}
		if errors.Is(err, errNoCompactableHistory) || ae.Code == llm.CodeContextWindowExceeded {
			return 0, nil
		}
	}
	return index, err
}
