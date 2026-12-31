package llmprovider

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math/rand/v2"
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

const (
	maxTransientRetries = int32(6)
	retryBaseDelay      = time.Second
	maxRetryDelay       = 30 * time.Second
)

var errStaleCache = errors.New("agentcore: cached turn snapshot superseded before dispatch")

// A new checkpoint changes the replay window, not the retry budget or the
// upstream's rejection of server-side storage for this inference.
type inference struct {
	out            output
	retries        int32
	restoredBudget bool
	compacted      bool
	stateless      bool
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
	if handled, idx, err := r.tryRequestACP(ctx, onDelta); handled {
		return idx, err
	}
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

// A takeover may repeat the authorized dispatch, but must inherit the already
// spent retry count. Search past transparent checkpoints without loading unrelated output.
func (s *step) restoreRetryCount(ctx context.Context) (int32, error) {
	if s.SettingsAt >= s.Session.HeadCommitIndex {
		return 0, nil
	}
	var used int32
	err := s.Owner.Tx.WithinTenantRead(ctx, s.Session.TenantID, func(ctx context.Context, reader db.Reader) error {
		used = 0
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
			count, stopped, pageErr := s.retryPageCount(ctx, reader, rows)
			if pageErr != nil {
				return pageErr
			}
			used += count
			if stopped {
				return nil
			}
		}
		return nil
	})
	return used, err
}

func (s *step) retryPageCount(ctx context.Context, reader db.Reader, rows []domain.CommitRecord) (int32, bool, error) {
	var total int32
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
				return 0, false, err
			}
		}
		count, reset := retryGroupCount(group)
		if reset {
			return total, true, nil
		}
		total += count
	}
	return total, false, nil
}

// retryGroupCount counts unscoped retry logs in group and reports whether group resets the retry budget.
func retryGroupCount(group []domain.CommitRecord) (int32, bool) {
	if automaticCheckpoint(group) {
		return 0, false
	}
	var count int32
	for _, r := range group {
		switch r.CommitType {
		case domain.CommitTypeLogOther:
			if retry, ok := r.Payload.(domain.RetryLogPayload); ok && retry.RecoveryScope == "" {
				count++
			}
		case domain.CommitTypeResume:
			if resume, ok := r.Payload.(domain.ResumePayload); !ok || resume.Reason != domain.ResumeReasonRecovery {
				return 0, true
			}
		case domain.CommitTypeWorkCompletedTool,
			domain.CommitTypeCompactionPoint, domain.CommitTypeLogProviderRequest, domain.CommitTypeCompletedFailure, domain.CommitTypeSnapshotLlmSettings:
			return 0, true
		default:
			if r.CommitType.IsIndexEventSteer() || r.CommitType.IsWorkEvent() {
				return 0, true
			}
			continue
		}
	}
	return count, false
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
	case llm.CompactionItem:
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
	if err := validateExecutionModelBudget(profile.Model); err != nil {
		return llm.StreamResult{}, err
	}
	if s.profile.Protocol != "" && !SameExecutionModel(s.profile.Model, profile.Model) {
		return llm.StreamResult{}, apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "resolved provider endpoint or capabilities changed during step")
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

// Retry transient upstream failures (429, 408, 409, 5xx, and safe pre-output
// stream interruptions/idle timeouts) up to maxTransientRetries with exponential
// backoff, jitter, and Retry-After support while honoring BeforeModelDispatch yield.
func (call *inference) stream(ctx context.Context, s *step, model llm.BoundModel, input replayWindow, out *output) (llm.StreamResult, error) {
	req := s.streamRequest(input.items, input.continuationID)
	check := s.Owner.Spec.BeforeModelDispatch
	for {
		res, err := s.dispatch(ctx, model, req, out, check)
		pe, retryable := transientRetryCandidate(ctx, err, out.started, input.continuationID != "")
		if !retryable {
			return res, err
		}
		nextModel, proceed, retryErr := call.prepareNextRetry(ctx, s, pe, err, check)
		if retryErr != nil {
			return res, retryErr
		}
		if !proceed {
			return res, err
		}
		model = nextModel
	}
}

func (call *inference) prepareNextRetry(
	ctx context.Context,
	s *step,
	pe *llm.ProtocolError,
	cause error,
	check func(context.Context) error,
) (llm.BoundModel, bool, error) {
	if err := call.syncRestoredRetries(ctx, s); err != nil {
		return nil, false, err
	}
	if call.retries >= maxTransientRetries {
		return nil, false, nil
	}
	attempt := call.retries + 1
	delay := computeRetryDelay(int(attempt), pe, s.now())
	if err := s.backoff(ctx, attempt, delay, pe, cause); err != nil {
		return nil, false, err
	}
	call.retries = attempt
	if check != nil {
		if err := check(ctx); err != nil {
			return nil, false, err
		}
	}
	if err := s.checkRetryPrefix(ctx); err != nil {
		return nil, false, err
	}
	model, err := s.bind(ctx)
	if err != nil {
		return nil, false, err
	}
	return model, true, nil
}

func (call *inference) syncRestoredRetries(ctx context.Context, s *step) error {
	if !s.Owner.Spec.Restore429 || call.restoredBudget {
		return nil
	}
	used, err := s.restoreRetryCount(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		return errors.Join(domain.ErrDispatchCheckFailed, err)
	}
	call.restoredBudget = true
	call.retries = max(call.retries, used)
	return nil
}

// transientRetryCandidate checks whether err is eligible for automated exponential backoff retry
// without violating safety invariants (no visible output emitted, no coordination error, no
// uncertain stateful continuation replay).
func transientRetryCandidate(ctx context.Context, err error, started, statefulContinuation bool) (*llm.ProtocolError, bool) {
	if err == nil || started || isRetryBlockedError(ctx, err) {
		return nil, false
	}
	if pe, ok := errors.AsType[*llm.ProtocolError](err); ok && pe != nil {
		if isRetryableProtocolFailure(pe, statefulContinuation) {
			return pe, true
		}
		return nil, false
	}
	return nil, !statefulContinuation && isRetryableTransportError(err)
}

func isRetryBlockedError(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, domain.ErrDispatchCheckFailed) || errors.Is(err, domain.ErrDispatchYielded)
}

func isRetryableProtocolFailure(pe *llm.ProtocolError, statefulContinuation bool) bool {
	if !pe.Retryable {
		return false
	}
	if !pe.OutcomeUncertain {
		return true
	}
	// Recoverable stream interruptions/idle timeouts or pre-header timeouts are safe to retry
	// only before any output is emitted and on stateless (pure) requests.
	if statefulContinuation || pe.StatusCode != 0 {
		return false
	}
	return pe.Code == "stream_idle_timeout" || pe.Code == "stream_truncated" || errors.Is(pe.Err, context.DeadlineExceeded)
}

func isRetryableTransportError(err error) bool {
	ae, ok := errors.AsType[*apperr.Error](err)
	return ok && ae.Retryable && ae.Code == llm.CodeUpstreamFailed &&
		(ae.Kind == apperr.KindDependency || ae.Kind == apperr.KindTimeout)
}

func (s *step) now() time.Time {
	if s.Owner != nil && s.Owner.Spec.Now != nil {
		return s.Owner.Spec.Now()
	}
	return time.Now()
}

func computeRetryDelay(attempt int, pe *llm.ProtocolError, now time.Time) time.Duration {
	return computeRetryDelayWithRand(attempt, pe, now, rand.Int64N)
}

func computeRetryDelayWithRand(attempt int, pe *llm.ProtocolError, now time.Time, randInt64N func(int64) int64) time.Duration {
	shift := max(0, min(attempt-1, 10))
	base := min(retryBaseDelay<<shift, maxRetryDelay)
	low := base * 9 / 10
	high := base + base/10
	span := int64(high-low) + 1
	jittered := low
	if span > 1 && randInt64N != nil {
		jittered = low + time.Duration(randInt64N(span))
	}
	serverDelay := pe.RetryAfterDelay(now)
	return min(max(jittered, serverDelay), maxRetryDelay)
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
	if s.Settings.Protocol == llm.ProtocolResponses && !s.Session.ID.IsZero() {
		req.PromptCacheKey = s.Session.ID.String()
		req.ResponsesSessionKey = fmt.Sprintf("%s:%s:%d:%d", s.Session.TenantID.String(), s.Session.ID.String(), s.Session.RevertClock, s.Session.TurnClock)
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

func (s *step) backoff(ctx context.Context, attempt int32, delay time.Duration, pe *llm.ProtocolError, cause error) error {
	reason := retryAuditReason(pe, cause)
	var meta []byte
	if pe != nil {
		diag := struct {
			StatusCode   int    `json:"status_code,omitzero"`
			Code         string `json:"code,omitzero"`
			RetryAfterMS int64  `json:"retry_after_ms,omitzero"`
			RequestID    string `json:"request_id,omitzero"`
		}{
			StatusCode:   pe.StatusCode,
			Code:         pe.Code,
			RetryAfterMS: pe.RetryAfterDelay(s.now()).Milliseconds(),
			RequestID:    pe.RequestID,
		}
		if raw, mErr := json.Marshal(diag); mErr == nil && string(raw) != "{}" {
			meta = raw
		}
	}
	if err := s.commitRejection(ctx, domain.RetryLogPayload{
		Attempt:   attempt,
		BackoffMS: delay.Milliseconds(),
		Reason:    reason,
		Metadata:  meta,
	}); err != nil {
		return err
	}
	if s.Owner != nil && s.Owner.Spec.RetryDelay != nil {
		return s.Owner.Spec.RetryDelay(ctx, delay)
	}
	if delay <= 0 {
		return ctx.Err()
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

func retryAuditReason(pe *llm.ProtocolError, cause error) string {
	if pe != nil {
		return llm.FormatUpstreamFailureSummary(pe)
	}
	if cause != nil {
		return llm.FormatUpstreamFailureSummary(cause)
	}
	return "transient provider rejection"
}

func (s *step) failRequest(ctx context.Context, err error) (int64, error) {
	summary := llm.FormatUpstreamFailureSummary(err)
	index, writeErr := s.appendGroup(ctx, []domain.CommitPayload{
		domain.FailureNoticePayload{
			Message: summary,
		},
		domain.CompletedFailurePayload{
			Kind:        domain.FailureKindFailed,
			AbortReason: domain.AbortReasonUpstreamFailed,
			Message:     summary,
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
