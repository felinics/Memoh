package llmprovider

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/client"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var errStaleCache = errors.New("agentcore: cached turn snapshot superseded before dispatch")

// A new checkpoint changes the replay window, not the retry budget or the
// upstream's rejection of server-side storage for this inference.
type inference struct {
	out       output
	backedOff bool
	compacted bool
	stateless bool
}

type output struct {
	log       domain.ProviderRequestLogPayload
	attempts  int32
	items     []llm.InputItem
	onDelta   domain.DeltaHandler
	started   bool
	baseIndex int64
}

func (r *Provider) RequestLLM(ctx context.Context, onDelta domain.DeltaHandler) (int64, error) {
	call := inference{out: output{onDelta: onDelta}}
	var index int64
	for {
		if index != 0 && r.Spec.BeforeModelDispatch != nil {
			if err := r.Spec.BeforeModelDispatch(ctx); err != nil {
				return 0, err
			}
		}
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
		call.compacted = true
		index = next
	}
}

// A takeover may repeat the authorized dispatch, but not its backoff. Search
// past transparent checkpoints without loading unrelated model output.
func (s *step) restore429(ctx context.Context) (bool, error) {
	if s.SettingsAt >= s.Session.HeadCommitIndex {
		return false, nil
	}
	var used bool
	err := s.Owner.Tx.WithinTenantRead(ctx, s.Session.TenantID, func(ctx context.Context, reader db.Reader) error {
		used = false
		head := s.Session.HeadCommitIndex
		page := store.ListCommitsRangeParams{
			TenantID: s.Session.TenantID, SessionID: s.Session.ID, ExpectedRevertClock: &s.Session.RevertClock,
			FromEnd: true, GroupLimit: 32,
			Range: store.CommitRange{
				AfterCommitIndex: s.SettingsAt, UpToCommitIndex: &head,
				CommitTypes: []domain.CommitType{
					domain.CommitTypeLogOther, domain.CommitTypeIndexEventSteer, domain.CommitTypeWorkEvent,
					domain.CommitTypeWorkCompletedTool, domain.CommitTypeResume, domain.CommitTypeCompactionPoint,
					domain.CommitTypeLogProviderRequest, domain.CommitTypeCompletedFailure,
				},
			},
		}
		for head > s.SettingsAt {
			rows, err := s.Owner.Store.ListCommitsRange(ctx, reader, page)
			if err != nil || len(rows) == 0 {
				return err
			}
			head = rows[0].CommitIndex - 1
			var decided bool
			used, decided, err = s.retryPage(ctx, reader, rows)
			if err != nil || decided {
				return err
			}
		}
		return nil
	})
	return used, err
}

func (s *step) retryPage(ctx context.Context, reader db.Reader, rows []domain.CommitRecord) (bool, bool, error) {
	for len(rows) > 0 {
		start := len(rows) - 1
		index := rows[start].CommitIndex
		for start > 0 && rows[start-1].CommitIndex == index {
			start--
		}
		group := rows[start:]
		rows = rows[:start]
		if slices.ContainsFunc(group, func(r domain.CommitRecord) bool { return r.CommitType == domain.CommitTypeCompactionPoint }) {
			// A filtered page cannot prove the absence of extra parts.
			var err error
			group, err = s.ReadRange(ctx, reader, index-1, index)
			if err != nil {
				return false, false, err
			}
		}
		if spent, decided := retryDecision(group); decided {
			return spent, true, nil
		}
	}
	return false, false, nil
}

func retryDecision(group []domain.CommitRecord) (bool, bool) {
	if automaticCheckpoint(group) {
		return false, false
	}
	spent := false
	for _, r := range group {
		switch r.CommitType {
		case domain.CommitTypeLogOther:
			if retry, ok := r.Payload.(domain.RetryLogPayload); ok && retry.RecoveryScope == "" {
				spent = true
			}
		case domain.CommitTypeResume:
			if resume, ok := r.Payload.(domain.ResumePayload); !ok || resume.Reason != domain.ResumeReasonRecovery {
				return false, true
			}
		case domain.CommitTypeWorkCompletedTool,
			domain.CommitTypeCompactionPoint, domain.CommitTypeLogProviderRequest, domain.CommitTypeCompletedFailure, domain.CommitTypeSnapshotLlmSettings:
			return false, true
		default:
			if r.CommitType.IsIndexEventSteer() || r.CommitType.IsWorkEvent() {
				return false, true
			}
			continue
		}
	}
	return spent, spent
}

func automaticCheckpoint(group []domain.CommitRecord) bool {
	if len(group) != 2 && len(group) != 3 {
		return false
	}
	for i, r := range group {
		if r.SourceEventID != "" || r.CommitIndex != group[0].CommitIndex || int(r.PartIndex) != i {
			return false
		}
	}
	if _, ok := group[1].Payload.(domain.ResumePayload); !ok {
		return false
	}
	if len(group) == 2 {
		p, ok := group[0].Payload.(domain.CompactionHandoffPayload)
		return ok && p.Prefix != nil
	}
	_, summary := group[0].Payload.(domain.CompactionSummaryPayload)
	_, log := group[2].Payload.(domain.ProviderRequestLogPayload)
	return summary && log
}

func (s *step) infer(ctx context.Context, model llm.BoundModel, call *inference) (int64, bool, error) {
	var history windowHistory
	id := s.continuationID()
	for {
		input, media, err := s.prepareInput(ctx, id, &history)
		if id != "" && errors.Is(err, errFullReplay) {
			id = ""
			continue
		}
		if err != nil {
			return 0, false, err
		}
		index, compacted, attemptErr := s.inferOnce(ctx, model, call, input, &media, &history)
		if !errors.Is(attemptErr, errFullReplay) {
			return index, compacted, attemptErr
		}
		if s.Owner.Spec.BeforeModelDispatch != nil {
			if checkErr := s.Owner.Spec.BeforeModelDispatch(ctx); checkErr != nil {
				return 0, false, checkErr
			}
		}
		// Only a dispatched request consumes its single-use binding.
		id = ""
		model, err = s.bind(ctx)
		if err != nil {
			return 0, false, err
		}
		if err = s.loadPrefix(ctx, s.Settings.Cwd); err != nil {
			return 0, false, err
		}
	}
}

func (s *step) inferOnce(ctx context.Context, model llm.BoundModel, call *inference, input replayWindow, media *mediaKeys, history *windowHistory) (int64, bool, error) {
	if !call.compacted {
		if index, err := s.preflightWindow(ctx, input, history); err != nil || index != 0 {
			return index, index != 0 && err == nil, err
		}
	}
	dispatch, err := s.finishWindow(ctx, input, media)
	if err != nil {
		return 0, false, err
	}
	out := &call.out
	res, err := call.stream(ctx, s, model, dispatch, out)
	if err == nil {
		index, commitErr := s.commitOutput(ctx, out, res)
		return index, false, commitErr
	}
	pe := providerRejection(ctx, err)
	if out.started || pe == nil || pe.Retryable {
		return 0, false, err
	}
	return s.handleRejection(ctx, call, input, history, pe, err)
}

func (s *step) handleRejection(ctx context.Context, call *inference, input replayWindow, history *windowHistory, pe *llm.ProtocolError, cause error) (int64, bool, error) {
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
	if pe.ContextWindowExceeded && !call.compacted && s.profile.Compaction.Mode != llm.CompactionStrategyDisabled {
		index, err := s.autoCompact(ctx, history, input, cause)
		return index, index != 0 && err == nil, err
	}
	index, err := s.failRequest(ctx, cause)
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

func (s *step) replayRejected(ctx context.Context) error {
	// Persist the invalidation even if the next binding or replay fails.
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

// Check coordination after all request preparation, including a fresh binding
// for a retry. No database transaction spans the outbound call.
func (s *step) dispatch(ctx context.Context, model llm.BoundModel, req llm.StreamRequest, out *output, check func(context.Context) error) (llm.StreamResult, error) {
	profile := model.Profile()
	if err := domain.ValidateContextWindowEligible(profile.Model); err != nil {
		return llm.StreamResult{}, err
	}
	if err := client.EnforceStreamModelCapabilities(profile.Protocol, profile.Model, &req); err != nil {
		return llm.StreamResult{}, err
	}
	if s.fromCache {
		if err := s.checkCachedHead(ctx); err != nil {
			return llm.StreamResult{}, err
		}
	}
	if check != nil {
		if err := check(ctx); err != nil {
			return llm.StreamResult{}, err
		}
	}
	out.baseIndex = s.Session.HeadCommitIndex
	out.attempts++
	res, err := model.Stream(ctx, req, out.accept)
	if err == nil {
		// Retries span window changes; usage comes from the successful request.
		out.log = s.requestLog(profile, res, prefixDigest(req.SystemPrompt, req.Tools))
		out.log.Retries = out.attempts - 1
	}
	return res, err
}

// Only an explicit HTTP 429 before any output permits one local retry.
// Reuse the input only while the current prompt and tool offer still match.
func (call *inference) stream(ctx context.Context, s *step, model llm.BoundModel, input replayWindow, out *output) (llm.StreamResult, error) {
	req := s.streamRequest(input.items, input.continuationID)
	check := s.Owner.Spec.BeforeModelDispatch
	res, err := s.dispatch(ctx, model, req, out, check)
	pe := providerRejection(ctx, err)
	if out.started || pe == nil || call.backedOff || !pe.Retryable || pe.StatusCode != http.StatusTooManyRequests {
		return res, err
	}
	if s.Owner.Spec.Restore429 {
		used, restoreErr := s.restore429(ctx)
		if restoreErr != nil {
			if ctx.Err() != nil {
				return llm.StreamResult{}, restoreErr
			}
			return llm.StreamResult{}, errors.Join(domain.ErrDispatchCheckFailed, restoreErr)
		}
		if used {
			call.backedOff = true
			return res, err
		}
	}
	if err = s.backoff(ctx); err != nil {
		return res, err
	}
	if check != nil {
		if checkErr := check(ctx); checkErr != nil {
			return llm.StreamResult{}, checkErr
		}
	}
	call.backedOff = true
	if err = s.checkRetryPrefix(ctx); err != nil {
		return llm.StreamResult{}, err
	}
	model, err = s.bind(ctx)
	if err != nil {
		return res, err
	}
	return s.dispatch(ctx, model, req, out, check)
}

func (s *step) checkRetryPrefix(ctx context.Context) error {
	if s.Settings.Cwd == nil {
		return nil
	}
	digest := s.digest
	if err := s.loadPrefix(ctx, s.Settings.Cwd); err != nil {
		return err
	}
	if s.digest != digest {
		// Rebuild the request without renewing the retry allowance.
		return errStaleCache
	}
	return nil
}

// A failed coordination check is not a provider response, even when its
// underlying error carries protocol details.
func providerRejection(ctx context.Context, err error) *llm.ProtocolError {
	pe, _ := errors.AsType[*llm.ProtocolError](err)
	if pe != nil && !pe.OutcomeUncertain && ctx.Err() == nil &&
		!errors.Is(err, domain.ErrDispatchCheckFailed) && !errors.Is(err, domain.ErrDispatchYielded) {
		return pe
	}
	return nil
}

func (s *step) streamRequest(input []llm.InputItem, continuationID string) llm.StreamRequest {
	supportsReasoning := s.profile.Model.SupportsReasoning == nil || *s.profile.Model.SupportsReasoning
	req := llm.StreamRequest{
		Input:                input,
		Tools:                slices.Clone(s.tools),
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
	index, err := s.appendGroup(ctx, []domain.CommitPayload{payload}, nil)
	if err != nil {
		return err
	}
	if index != s.Session.HeadCommitIndex+1 {
		return apperr.New(apperr.KindConflict, public.CodeClockConflict, "session changed before model retry")
	}
	s.Session.HeadCommitIndex = index
	s.Session.CommitSeq++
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
	index, writeErr := s.appendGroup(ctx, []domain.CommitPayload{
		domain.CompletedFailurePayload{
			Kind:        domain.FailureKindFailed,
			AbortReason: domain.AbortReasonUpstreamFailed,
			Message:     "The provider could not complete the request.",
		},
	}, nil)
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

// A cached window may predate a concurrent append. Check the row version
// without reserving a request or holding a transaction across the model call.
func (s *step) checkCachedHead(ctx context.Context) error {
	err := db.SingleTenantRead(ctx, s.Owner.Tx, s.Session.TenantID, func(ctx context.Context, r db.Reader) error {
		base, readErr := s.Owner.Store.GetSessionBaseline(ctx, r, s.Session.TenantID, s.Session.ID)
		if readErr != nil {
			return readErr
		}
		if !base.TurnOpen || base.TurnClock != s.Session.TurnClock || base.RevertClock != s.Session.RevertClock || base.CommitSeq != s.Session.CommitSeq {
			return errStaleCache
		}
		return nil
	})
	if err == nil || errors.Is(err, errStaleCache) || ctx.Err() != nil {
		return err
	}
	return errors.Join(domain.ErrDispatchCheckFailed, err)
}
