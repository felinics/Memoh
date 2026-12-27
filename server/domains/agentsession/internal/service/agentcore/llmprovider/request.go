package llmprovider

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/client"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var errStaleCache = errors.New("agentcore: cached turn snapshot superseded before dispatch")

// A new checkpoint changes the replay window, not the retry budget or the
// upstream's rejection of server-side storage for this inference.
type inference struct {
	onDelta    domain.DeltaHandler
	retried429 bool
	stateless  bool
}

type output struct {
	items     []llm.InputItem
	onDelta   domain.DeltaHandler
	started   bool
	baseIndex int64
	attempts  int32
	log       domain.ProviderRequestLogPayload
}

func (r *Provider) RequestLLM(ctx context.Context, onDelta domain.DeltaHandler) (int64, error) {
	call := inference{onDelta: onDelta}
	var index int64
	for {
		s, model, err := r.prepare(ctx, false)
		if err != nil {
			return index, err
		}
		if index != 0 && s.Session.MainTrackCommitIndex != index {
			return index, apperr.New(apperr.KindConflict, public.CodeClockConflict, "session advanced after compaction")
		}
		if call.stateless {
			s.profile.Stateful = false
		}
		next, compacted, err := s.infer(ctx, model, &call)
		if errors.Is(err, errStaleCache) {
			r.InvalidateCache()
			continue
		}
		if err != nil || !compacted {
			return next, err
		}
		index = next
	}
}

func (s *step) infer(ctx context.Context, model llm.BoundModel, call *inference) (int64, bool, error) {
	var history windowHistory
	out := output{onDelta: call.onDelta}
	input, err := s.requestInput(ctx, &history)
	for err == nil {
		index, compacted, attemptErr := s.inferOnce(ctx, model, call, input, &history, &out)
		if !errors.Is(attemptErr, errFullReplay) {
			return index, compacted, attemptErr
		}
		// A rejection consumes the binding, even during pre-compaction.
		input, err = s.inferenceInput(ctx, "", &history)
		if err == nil {
			model, err = s.bind(ctx, s.Settings.Model)
		}
	}
	return 0, false, err
}

func (s *step) inferOnce(ctx context.Context, model llm.BoundModel, call *inference, input replayWindow, history *windowHistory, out *output) (int64, bool, error) {
	index, err := s.preCompact(ctx, model, input, history)
	if err != nil || index != 0 {
		return index, err == nil, err
	}
	res, err := call.stream(ctx, s, model, input, out)
	if err == nil {
		index, err = s.commitOutput(ctx, out, res)
		return index, false, err
	}
	pe, rejected := out.rejection(ctx, err)
	if !rejected || pe.Retryable {
		return 0, false, err
	}
	if s.retryPortable(pe, input.items) {
		return 0, false, s.replayRejected(ctx)
	}
	if input.continuationID != "" && (pe.ContinuationExpired || pe.ContinuationUnsupported) {
		// An expired ID still permits starting a fresh chain.
		if pe.ContinuationUnsupported {
			call.stateless = true
			s.profile.Stateful = false
		}
		return 0, false, s.replayRejected(ctx)
	}
	if pe.ContextWindowExceeded && s.canAutoCompact(input) {
		if releaseErr := s.setRequestInFlight(ctx, false); releaseErr != nil {
			return 0, false, releaseErr
		}
		index, err = s.autoCompact(ctx, nil, history, err)
		return index, err == nil, err
	}
	index, err = s.failRequest(ctx, err)
	return index, false, err
}

// A rejected old ciphertext is not a change to the provider's capabilities.
func (s *step) retryPortable(pe *llm.ProtocolError, input []llm.InputItem) bool {
	if !pe.EncryptedContentRejected || s.Settings.Protocol != llm.ProtocolResponses ||
		s.Session.HeadCommitIndex <= 0 || !slices.ContainsFunc(input, encryptedItem) {
		return false
	}
	// Only a newer model response or checkpoint can supply fresh ciphertext.
	if s.portableThrough > 0 && max(s.Usage.CommitIndex, s.Checkpoint.CommitIndex) <= s.portableThrough {
		return false
	}
	s.portableThrough = s.Session.HeadCommitIndex
	return true
}

func encryptedItem(item llm.InputItem) bool {
	switch v := item.(type) {
	case llm.ReasoningItem:
		return v.EncryptedContent != ""
	case llm.UnknownItem:
		return v.Protocol == llm.ProtocolResponses && !v.CanReplayOn(llm.ProviderCapabilities{})
	default:
		return false
	}
}

func (s *step) setRequestInFlight(ctx context.Context, active bool) error {
	err := s.Owner.Tx.WithinTenantTx(ctx, s.Session.TenantID, nil, func(ctx context.Context, tx db.Tx) error {
		return s.Owner.Store.SetRequestInFlight(ctx, tx, s.Session, active)
	})
	if err == nil {
		s.reserved = active
	}
	return err
}

func (s *step) replayRejected(ctx context.Context) error {
	// Settle the rejected dispatch before rebinding, even if replay later fails.
	invalid := domain.ContinuationInvalidPayload{Reason: "provider rejected continuation"}
	if s.Settings.Protocol == llm.ProtocolResponses {
		invalid.Reason = "provider rejected encrypted history"
		invalid.PortableThrough = s.portableThrough
	}
	if err := s.commitRejection(ctx, invalid); err != nil {
		return err
	}
	s.Continuation = domain.CommitRecord{CommitIndex: s.Session.HeadCommitIndex, Payload: invalid}
	return errFullReplay
}

// Commit the reservation before every dispatch, outside the retryable DB
// closure. A successful stream still needs to commit its result.
func (s *step) dispatch(ctx context.Context, model llm.BoundModel, req llm.StreamRequest, out *output) (llm.StreamResult, error) {
	// A summary or retry has its own binding. Resolve before reserving the
	// request, including when a host supplies the bound model.
	profile := model.Profile()
	if err := client.EnforceStreamModelCapabilities(profile.Protocol, profile.Model, &req); err != nil {
		return llm.StreamResult{}, err
	}
	if err := s.setRequestInFlight(ctx, true); err != nil {
		if s.fromCache && isClockConflict(err) {
			return llm.StreamResult{}, errStaleCache
		}
		return llm.StreamResult{}, err
	}
	out.baseIndex = s.Session.HeadCommitIndex
	out.attempts++
	res, err := model.Stream(ctx, req, out.accept)
	if err == nil {
		// Count every dispatch for this window, but bill only the successful binding.
		out.log = s.requestLog(profile, res.Model, res.Usage, res.Elapsed, res.TTFT)
		out.log.Retries = out.attempts - 1
		return res, nil
	}
	// A direct caller can explicitly repeat a transient HTTP rejection.
	// A worker must instead settle it, so a crash cannot turn an upstream
	// error into an automatic retry. Neither path retries uncertain output.
	if pe, rejected := out.rejection(ctx, err); rejected && pe.Retryable && pe.StatusCode >= http.StatusBadRequest && !s.Owner.Store.Coordinated() {
		if releaseErr := s.setRequestInFlight(ctx, false); releaseErr != nil {
			return res, releaseErr
		}
	}
	return res, err
}

// Only an explicit HTTP 429 before any output permits one local retry.
// Keep the input fixed, but obtain a fresh single-use binding.
func (call *inference) stream(ctx context.Context, s *step, model llm.BoundModel, input replayWindow, out *output) (llm.StreamResult, error) {
	req := s.streamRequest(input.items, input.continuationID)
	res, err := s.dispatch(ctx, model, req, out)
	pe, rejected := out.rejection(ctx, err)
	if !rejected || call.retried429 || !pe.Retryable || pe.StatusCode != http.StatusTooManyRequests {
		return res, err
	}
	if err = s.backoff(ctx); err != nil {
		return res, err
	}
	model, err = s.bind(ctx, s.Settings.Model)
	if err != nil {
		return res, err
	}
	call.retried429 = true
	return s.dispatch(ctx, model, req, out)
}

// A callback failure, partial response or uncertain outcome never permits replay.
func (o *output) rejection(ctx context.Context, err error) (*llm.ProtocolError, bool) {
	pe, ok := errors.AsType[*llm.ProtocolError](err)
	return pe, ok && pe != nil && ctx.Err() == nil && !o.started && !pe.OutcomeUncertain
}

func (s *step) streamRequest(input []llm.InputItem, continuationID string) llm.StreamRequest {
	supportsReasoning := s.profile.Model.SupportsReasoning == nil || *s.profile.Model.SupportsReasoning
	req := llm.StreamRequest{
		Input:                input,
		Tools:                s.Owner.Spec.Tools,
		SystemPrompt:         s.prompt,
		ReasoningEffort:      s.Settings.ReasoningEffort,
		ThinkingBudgetTokens: s.Settings.ThinkingBudgetTokens,
		ServiceTier:          s.Settings.ServiceTier,
		IncludeEncryptedReasoning: s.profile.Capabilities.SupportsEncryptedReasoning &&
			supportsReasoning && s.Settings.ReasoningEffort != llm.ReasoningEffortNone,
	}
	if s.supportsContinuation() {
		req.ContinuationID = continuationID
	} else if !s.profile.Stateful && s.profile.Capabilities.SupportsStore {
		req.Store = new(false)
	}
	return req
}

// Only our own rejection record may advance the fixed head before redispatch.
func (s *step) commitRejection(ctx context.Context, payload domain.CommitPayload) error {
	s.Owner.InvalidateCache()
	index, err := s.appendGroup(ctx, []domain.CommitPayload{payload})
	if err != nil {
		return err
	}
	if index != s.Session.HeadCommitIndex+1 {
		return apperr.New(apperr.KindConflict, public.CodeClockConflict, "session changed before model retry")
	}
	s.Session.HeadCommitIndex = index
	if !payload.CommitType().IsNonMainTrack() {
		s.Session.MainTrackCommitIndex = index
	}
	return nil
}

func (s *step) backoff(ctx context.Context) error {
	const delay = 500 * time.Millisecond
	if err := s.commitRejection(ctx, domain.RetryLogPayload{
		Attempt: 1, BackoffMS: delay.Milliseconds(), Reason: "transient provider rejection",
	}); err != nil {
		return err
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *step) failRequest(ctx context.Context, err error) (int64, error) {
	s.Owner.InvalidateCache()
	index, writeErr := s.appendGroup(ctx, []domain.CommitPayload{
		domain.CompletedFailurePayload{
			Kind:        domain.FailureKindFailed,
			AbortReason: domain.AbortReasonUpstreamFailed,
			Message:     "The provider could not complete the request.",
		},
	})
	if writeErr != nil {
		return index, errors.Join(err, writeErr)
	}
	return index, err
}

func (o *output) accept(event llm.StreamEvent) error {
	o.started = true
	switch e := event.(type) {
	case llm.OutputItemEvent:
		o.items = append(o.items, e.Item)
		return nil
	case llm.TextDeltaEvent, llm.ReasoningDeltaEvent, llm.ToolCallDeltaEvent:
	default:
		return nil
	}
	if o.onDelta != nil {
		return o.onDelta(o.baseIndex, event)
	}
	return nil
}

func isClockConflict(err error) bool {
	ae, ok := errors.AsType[*apperr.Error](err)
	return ok && ae.Code == public.CodeClockConflict
}
