package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

type encodedCommitBatch struct {
	ids            []uuid.UUID
	partIndices    []int32
	commitTypes    []string
	payloads       []string
	sourceEventIDs []string
}

type optionalCommitResult struct {
	record domain.CommitRecord
	found  bool
}

type fencedAppendPrep struct {
	payloads             []domain.CommitPayload
	encoded              encodedCommitBatch
	requireNoOpenPending bool
	toolInstanceIDs      []string
}

type optionalProviderViewRow struct {
	ProviderID         *uuid.UUID
	ProviderTenantID   *uuid.UUID
	OwnerScope         *string
	OwnerUserID        *uuid.UUID
	DisplayName        *string
	Protocol           *string
	ConfigJSON         []byte
	ModelsJSON         []byte
	ModelReferenceJSON []byte
	ExtraModelIDsJSON  []byte
	ModelOverridesJSON []byte
	AuthMode           *string
	SecretHint         *string
	Enabled            *bool
	CreatedAt          *time.Time
	UpdatedAt          *time.Time
}

func wrapStoreErr(ctx context.Context, err error, msg string) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if ctx.Err() != nil && isPGCode(err, pgerrcode.QueryCanceled) {
		return ctx.Err()
	}
	return apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, msg)
}

func (s *Store) lockAndCheckFence(
	ctx context.Context,
	conn raw.DBTX,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	fence domain.SessionFence,
	allowClosedTurn bool,
) (LockedSession, error) {
	locked, err := s.lockSessionForWrite(ctx, conn, tenantID, sessionID)
	if err != nil {
		return LockedSession{}, err
	}
	if locked.Session.Fence() != fence {
		return LockedSession{}, apperr.New(apperr.KindConflict, public.CodeClockConflict, "agent session clock conflict")
	}
	if s.leaseTokenHash != "" && locked.LeaseTokenHash != s.leaseTokenHash {
		return LockedSession{}, apperr.New(apperr.KindConflict, public.CodeClockConflict, "agent session lease conflict")
	}
	if !allowClosedTurn && !locked.Session.TurnOpen {
		return LockedSession{}, apperr.New(apperr.KindConflict, public.CodeClockConflict, "agent session turn is closed")
	}
	return locked, nil
}

// lockSessionForWrite acquires the session row lock (FOR UPDATE) FIRST and reads head/main-track
// commit indices in a separate statement AFTER the lock is held so EvalPlanQual cannot return
// stale scalar subquery results under PostgreSQL READ COMMITTED.
func (s *Store) lockSessionForWrite(
	ctx context.Context,
	conn raw.DBTX,
	tenantID uuid.UUID,
	sessionID public.SessionID,
) (LockedSession, error) {
	sess, err := s.q.LockSessionForWrite(ctx, conn, sqlcgen.LockSessionForWriteParams{
		TenantID: tenantID,
		ID:       sessionID.UUID(),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return LockedSession{}, apperr.Wrap(err, apperr.KindNotFound, public.CodeSessionNotFound, "agent session not found")
		}
		return LockedSession{}, wrapStoreErr(ctx, err, "failed to lock agent session")
	}
	session, err := s.sessionWithLockedHeads(ctx, conn, sess)
	if err != nil {
		return LockedSession{}, wrapStoreErr(ctx, err, "failed to read head commit indices")
	}
	return LockedSession{
		Session:        session,
		LeaseTokenHash: sess.LeaseTokenHash,
		ActorID:        sess.ActorID,
		ConversationID: sess.ConversationID,
	}, nil
}

func (s *Store) sessionWithLockedHeads(ctx context.Context, conn raw.DBTX, row sqlcgen.AgentSession) (domain.Session, error) {
	indices, err := s.q.GetHeadCommitIndices(ctx, conn, sqlcgen.GetHeadCommitIndicesParams{
		TenantID:                row.TenantID,
		AgentSessionID:          row.ID,
		NonMainTrackCommitTypes: nonMainTrackCommitTypeStrings,
	})
	if err != nil {
		return domain.Session{}, err
	}
	return sessionFromModel(row, indices.HeadCommitIndex, indices.MainTrackCommitIndex), nil
}

// Key only the control's decision, never a standalone retry log. Leave
// caller-owned keys and slices intact across transaction retries.
func (s *Store) controlInputs(inputs []CommitInput) []CommitInput {
	if s.controlSource == "" {
		return inputs
	}
	decision := false
	for _, input := range inputs {
		if input.SourceEventID != "" {
			return inputs
		}
		payload, err := domain.CanonicalizeCommitPayload(input.Payload)
		if err != nil {
			// The ordinary append path reports malformed payloads.
			return inputs
		}
		kind := payload.CommitType()
		// Idle settings changes and ACP compaction commit their receipt
		// without starting another inference or completing the session again.
		if kind == domain.CommitTypeSnapshotLlmSettings || kind == domain.CommitTypeCompactionPoint ||
			payload.PayloadType() == domain.PayloadTypeContinuationACP || kind.IsLifecycleDecision() {
			decision = true
		}
	}
	if !decision {
		return inputs
	}
	keyed := slices.Clone(inputs)
	keyed[0].SourceEventID = s.controlSource
	for i := 1; i < len(keyed); i++ {
		keyed[i].SourceEventID = s.controlSource + ":" + strconv.Itoa(i)
	}
	return keyed
}

func (s *Store) checkSourceEventIdempotency(
	ctx context.Context,
	conn raw.DBTX,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	inputs []CommitInput,
) (AppendCommitGroupResult, bool, error) {
	sourceIDs := collectSourceEventIDs(inputs)
	// A partially keyed settlement tail cannot identify the entire operation.
	if len(sourceIDs) == 0 || len(sourceIDs) != len(inputs) {
		return AppendCommitGroupResult{}, false, nil
	}
	existing, err := s.q.GetCommitsBySourceEventIDs(ctx, conn, sqlcgen.GetCommitsBySourceEventIDsParams{
		TenantID:       tenantID,
		AgentSessionID: sessionID.UUID(),
		SourceEventIds: sourceIDs,
	})
	if err != nil {
		return AppendCommitGroupResult{}, false, wrapStoreErr(ctx, err, "failed to check source_event_id idempotency")
	}
	if len(existing) == 0 {
		return AppendCommitGroupResult{}, false, nil
	}
	if len(existing) != len(sourceIDs) || !allSameCommitIndex(existing) {
		return AppendCommitGroupResult{}, false, apperr.New(apperr.KindConflict, public.CodeClockConflict, "partial or conflicting source_event_id collision")
	}
	commitIndex := existing[0].CommitIndex
	rows, err := s.q.GetCommitExact(ctx, conn, sqlcgen.GetCommitExactParams{
		TenantID:       tenantID,
		AgentSessionID: sessionID.UUID(),
		CommitIndex:    commitIndex,
	})
	if err != nil {
		return AppendCommitGroupResult{}, false, wrapStoreErr(ctx, err, "failed to load idempotent commit group")
	}
	records, err := decodeCommitRows(rows)
	if err != nil {
		return AppendCommitGroupResult{}, false, err
	}
	if !sameSourceOperation(inputs, records) {
		return AppendCommitGroupResult{}, false, apperr.New(apperr.KindConflict, public.CodeClockConflict, "source_event_id belongs to another operation")
	}
	return AppendCommitGroupResult{
		CommitIndex:      commitIndex,
		Records:          records,
		AlreadyCommitted: true,
	}, true, nil
}

// Tool settlements can precede a keyed stop in the same group. Match the
// keyed parts, not their offsets or the number of calls still pending on retry.
func sameSourceOperation(inputs []CommitInput, records []domain.CommitRecord) bool {
	keyed := make(map[string]domain.CommitPayload, len(inputs))
	for _, record := range records {
		if record.SourceEventID != "" {
			keyed[record.SourceEventID] = record.Payload
		}
	}
	if len(keyed) != len(inputs) {
		return false
	}
	for _, input := range inputs {
		got := keyed[strings.TrimSpace(input.SourceEventID)]
		want, err := domain.CanonicalizeCommitPayload(input.Payload)
		if err != nil || got == nil || got.PayloadType() != want.PayloadType() {
			return false
		}
		if stop, ok := want.(domain.CompletedFailurePayload); ok {
			prev, matched := got.(domain.CompletedFailurePayload)
			if !matched || prev.StopCommandID != stop.StopCommandID ||
				(stop.CancelID != "" && prev.CancelID != "" && prev.CancelID != stop.CancelID) {
				return false
			}
		}
	}
	return true
}

func (s *Store) appendOrdinaryGroupLocked(
	ctx context.Context,
	conn raw.DBTX,
	params AppendCommitGroupParams,
	locked domain.Session,
) (AppendCommitGroupResult, *effectiveCompletion, bool, error) {
	tenantID, sessionID, inputs := locked.TenantID, locked.ID, params.Commits
	headCommitIndex := locked.HeadCommitIndex
	payloads, err := canonicalizeCommitPayloads(inputs)
	if err != nil {
		return AppendCommitGroupResult{}, nil, false, err
	}
	needReset, err := domain.ValidateAndNormalizeCommitBatch(payloads, func() ([]domain.PendingToolCall, error) {
		snap, loadErr := s.loadLatestPendingTools(ctx, conn, tenantID, sessionID)
		if loadErr != nil {
			return nil, loadErr
		}
		return snap.Calls, nil
	})
	if err != nil {
		return AppendCommitGroupResult{}, nil, false, mapBatchValidationError(err)
	}
	if headCommitIndex > 0 {
		if histErr := s.rejectExistingToolInstanceIDs(ctx, conn, tenantID, sessionID, collectToolInstanceIDs(payloads)); histErr != nil {
			return AppendCommitGroupResult{}, nil, false, histErr
		}
	}
	if needReset {
		inputs = append(slices.Clip(inputs), CommitInput{
			Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{}},
		})
		payloads = append(slices.Clip(payloads), domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{}})
	}
	priorCompleted, err := s.preparePriorCompletedForBatchLocked(ctx, conn, locked, payloads)
	if err != nil {
		return AppendCommitGroupResult{}, nil, false, err
	}
	encoded, err := encodeCommitInputs(inputs)
	if err != nil {
		return AppendCommitGroupResult{}, nil, false, err
	}
	res, err := s.insertEncodedGroupLocked(ctx, conn, locked, headCommitIndex+1, encoded, params.Now, params.CloseTurn, resolveNextAwaitTimeoutUpdate(payloads))
	if err != nil {
		return AppendCommitGroupResult{}, nil, false, err
	}
	return s.attachBatchCompletionIntentsLocked(ctx, conn, locked, priorCompleted, res, params.Now, params.CloseTurn)
}

func (s *Store) preparePriorCompletedForBatchLocked(
	ctx context.Context,
	conn raw.DBTX,
	locked domain.Session,
	payloads []domain.CommitPayload,
) (bool, error) {
	if locked.CompletionSeq == 0 || !s.tracksCompletion(&locked) || !batchMayTransitionCompletion(payloads) {
		return false, nil
	}
	_, prior, err := s.loadLockedProjection(ctx, conn, locked.TenantID, locked.ID, locked.HeadCommitIndex, completionSnapshotError)
	return prior != nil, err
}

func (s *Store) isMaintenanceCompaction(terminal *domain.CommitRecord, priorCompleted bool, session *domain.Session, restart, compaction bool) bool {
	if terminal == nil || restart || !compaction || terminal.CommitType != domain.CommitTypeCompletedSuccess {
		return false
	}
	return (priorCompleted && !session.CompletionResetPending) || (!s.completionIntentsEnabled && session.CompletionSeq == 0)
}

func (s *Store) attachBatchCompletionIntentsLocked(
	ctx context.Context,
	conn raw.DBTX,
	locked domain.Session,
	priorCompleted bool,
	res AppendCommitGroupResult,
	now time.Time,
	closeTurn bool,
) (AppendCommitGroupResult, *effectiveCompletion, bool, error) {
	session := &locked
	resolvedNow := resolveTimestamp(now)
	terminal, restart, compaction := classifyBatchCompletionTransition(res.Records)
	// Maintenance compaction on a completed session keeps original completion
	// semantics without marking pending or emitting a new parent notification.
	if s.isMaintenanceCompaction(terminal, priorCompleted, session, restart, compaction) {
		return res, nil, false, nil
	}
	if terminal == nil {
		return s.attachNonTerminalCompletionIntentsLocked(ctx, conn, session, priorCompleted, restart, closeTurn, res, resolvedNow)
	}
	deferred, err := s.deferOpenTerminalCompletionLocked(ctx, conn, session, true, closeTurn, resolvedNow)
	if err != nil || deferred {
		return res, nil, false, err
	}
	reset := priorCompleted || (session.CompletionResetPending && session.CompletionSeq > 0)
	intents, err := s.writeCompletionLocked(ctx, conn, session, reset, terminal, resolvedNow)
	if err != nil {
		return AppendCommitGroupResult{}, nil, false, err
	}
	res.CompletionIntents = intents
	return res, buildEffectiveCompletion(*session, *terminal), false, nil
}

func buildEffectiveCompletion(session domain.Session, terminal domain.CommitRecord) *effectiveCompletion {
	outcome, _, ok := classifySubagentTerminalOutcome(terminal.Payload)
	if !ok {
		return nil
	}
	return &effectiveCompletion{
		Terminal: terminal,
		SourceID: formatCompletionSourceID(session.ID, session.RevertClock, terminal.ID),
		Outcome:  outcome,
	}
}

func (s *Store) attachNonTerminalCompletionIntentsLocked(
	ctx context.Context,
	conn raw.DBTX,
	session *domain.Session,
	priorCompleted bool,
	restart bool,
	closeTurn bool,
	res AppendCommitGroupResult,
	resolvedNow time.Time,
) (AppendCommitGroupResult, *effectiveCompletion, bool, error) {
	if !restart {
		return res, nil, closeTurn && session.CompletionResetPending, nil
	}
	if session.CompletionResetPending && session.CompletionSeq == 0 {
		if err := s.clearCompletionResetPendingLocked(ctx, conn, session, resolvedNow); err != nil {
			return AppendCommitGroupResult{}, nil, false, err
		}
		return res, nil, false, nil
	}
	if !s.tracksCompletion(session) || (!priorCompleted && !session.CompletionResetPending) {
		return res, nil, false, nil
	}
	intents, err := s.writeCompletionLocked(ctx, conn, session, true, nil, resolvedNow)
	if err != nil {
		return AppendCommitGroupResult{}, nil, false, err
	}
	res.CompletionIntents = intents
	return res, nil, false, nil
}

func (s *Store) insertTrustedGroupLocked(
	ctx context.Context,
	conn raw.DBTX,
	locked domain.Session,
	commitIndex int64,
	inputs []CommitInput,
	rawNow time.Time,
	emitCompletionIntents bool,
) (AppendCommitGroupResult, error) {
	res, _, err := s.insertTrustedGroupWithCompletionLocked(ctx, conn, locked, commitIndex, inputs, rawNow, emitCompletionIntents)
	return res, err
}

func (s *Store) insertTrustedGroupWithCompletionLocked(
	ctx context.Context,
	conn raw.DBTX,
	locked domain.Session,
	commitIndex int64,
	inputs []CommitInput,
	rawNow time.Time,
	emitCompletionIntents bool,
) (AppendCommitGroupResult, *effectiveCompletion, error) {
	payloads, err := canonicalizeCommitPayloads(inputs)
	if err != nil {
		return AppendCommitGroupResult{}, nil, err
	}
	if err = domain.ValidateCommitGroup(payloads); err != nil {
		return AppendCommitGroupResult{}, nil, mapBatchValidationError(err)
	}
	var priorCompleted bool
	if emitCompletionIntents {
		priorCompleted, err = s.preparePriorCompletedForBatchLocked(ctx, conn, locked, payloads)
		if err != nil {
			return AppendCommitGroupResult{}, nil, err
		}
	}
	encoded, err := encodeCommitInputs(inputs)
	if err != nil {
		return AppendCommitGroupResult{}, nil, err
	}
	res, err := s.insertEncodedGroupLocked(ctx, conn, locked, commitIndex, encoded, rawNow, false, resolveNextAwaitTimeoutUpdate(payloads))
	if err != nil {
		return AppendCommitGroupResult{}, nil, err
	}
	if emitCompletionIntents {
		var eff *effectiveCompletion
		res, eff, _, err = s.attachBatchCompletionIntentsLocked(ctx, conn, locked, priorCompleted, res, rawNow, false)
		return res, eff, err
	}
	return res, nil, nil
}

func canonicalizeCommitPayloads(inputs []CommitInput) ([]domain.CommitPayload, error) {
	payloads := make([]domain.CommitPayload, len(inputs))
	for i, in := range inputs {
		norm, err := domain.CanonicalizeCommitPayload(in.Payload)
		if err != nil {
			return nil, invalidField("commits", apperr.ViolationRequired, "commit payload must not be nil")
		}
		payloads[i] = norm
	}
	return payloads, nil
}

func (s *Store) insertCommitGroupNoTouch(
	ctx context.Context,
	conn raw.DBTX,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	commitIndex int64,
	encoded encodedCommitBatch,
	now time.Time,
) error {
	if err := s.q.InsertCommitGroup(ctx, conn, sqlcgen.InsertCommitGroupParams{
		TenantID:       tenantID,
		AgentSessionID: sessionID.UUID(),
		CommitIndex:    commitIndex,
		Now:            now,
		Ids:            encoded.ids,
		PartIndices:    encoded.partIndices,
		CommitTypes:    encoded.commitTypes,
		Payloads:       encoded.payloads,
		SourceEventIds: encoded.sourceEventIDs,
	}); err != nil {
		if isPGCode(err, pgerrcode.UniqueViolation, pgerrcode.SerializationFailure) {
			return apperr.Wrap(err, apperr.KindConflict, public.CodeClockConflict, "agent session commit conflict")
		}
		return wrapStoreErr(ctx, err, "failed to append commit group")
	}
	return nil
}

func validateCreateSessionParams(params CreateSessionParams) error {
	if err := validateTenantAndSession(params.TenantID, params.ID); err != nil {
		return err
	}
	if (params.ActorID == nil) != (params.ConversationID == nil) {
		return invalidField("conversation_id", apperr.ViolationRequired, "conversation and owner must both be set or both omitted")
	}
	if params.ActorID != nil && *params.ActorID == uuid.Nil() {
		return invalidField("actor_id", apperr.ViolationRequired, "actor_id must not be nil")
	}
	if params.ConversationID != nil && *params.ConversationID == uuid.Nil() {
		return invalidField("conversation_id", apperr.ViolationRequired, "conversation_id must not be nil")
	}
	if title := strings.TrimSpace(params.Title); title != "" {
		if !utf8.ValidString(title) || strings.ContainsAny(title, "\r\n\x00") {
			return invalidField("title", apperr.ViolationInvalidFormat, "title must be valid single-line UTF-8 without NUL")
		}
		if utf8.RuneCountInString(title) > domain.MaxConversationTitleRunes {
			return invalidField("title", apperr.ViolationMaxLength, "title must not exceed 200 characters")
		}
	}
	return nil
}

func (s *Store) prepareNewSessionBatch(commits []CommitInput) (encodedCommitBatch, bool, error) {
	if err := validateCommitSlice(commits); err != nil {
		return encodedCommitBatch{}, false, err
	}
	commits = s.controlInputs(commits)
	payloads, err := canonicalizeCommitPayloads(commits)
	if err != nil {
		return encodedCommitBatch{}, false, err
	}
	needReset, err := domain.ValidateAndNormalizeCommitBatch(payloads, func() ([]domain.PendingToolCall, error) {
		return nil, nil
	})
	if err != nil {
		return encodedCommitBatch{}, false, mapBatchValidationError(err)
	}
	if needReset {
		commits = append(slices.Clip(commits), CommitInput{
			Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{}},
		})
	}
	encoded, err := encodeCommitInputs(commits)
	if err != nil {
		return encodedCommitBatch{}, false, err
	}
	return encoded, hasMainTrackPayload(payloads), nil
}

func (s *Store) appendCommitGroupNoTouch(
	ctx context.Context,
	conn raw.DBTX,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	head int64,
	mainTrack int64,
	commits []CommitInput,
	now time.Time,
) (int64, int64, error) {
	if err := validateCommitSlice(commits); err != nil {
		return 0, 0, err
	}
	commits = s.controlInputs(commits)
	if _, handled, err := s.checkSourceEventIdempotency(ctx, conn, tenantID, sessionID, commits); err != nil {
		return 0, 0, err
	} else if handled {
		return head, mainTrack, nil
	}
	payloads, err := canonicalizeCommitPayloads(commits)
	if err != nil {
		return 0, 0, err
	}
	needReset, err := domain.ValidateAndNormalizeCommitBatch(payloads, func() ([]domain.PendingToolCall, error) {
		snap, loadErr := s.loadLatestPendingTools(ctx, conn, tenantID, sessionID)
		if loadErr != nil {
			return nil, loadErr
		}
		return snap.Calls, nil
	})
	if err != nil {
		return 0, 0, mapBatchValidationError(err)
	}
	if head > 0 {
		if histErr := s.rejectExistingToolInstanceIDs(ctx, conn, tenantID, sessionID, collectToolInstanceIDs(payloads)); histErr != nil {
			return 0, 0, histErr
		}
	}
	if needReset {
		commits = append(slices.Clip(commits), CommitInput{
			Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{}},
		})
	}
	encoded, err := encodeCommitInputs(commits)
	if err != nil {
		return 0, 0, err
	}
	nextIndex := head + 1
	if err = s.insertCommitGroupNoTouch(ctx, conn, tenantID, sessionID, nextIndex, encoded, now); err != nil {
		return 0, 0, err
	}
	if hasMainTrackPayload(payloads) {
		mainTrack = nextIndex
	}
	return nextIndex, mainTrack, nil
}

func validateCommitSlice(commits []CommitInput) error {
	if len(commits) == 0 {
		return invalidField("commits", apperr.ViolationRequired, "commits must contain at least one entry")
	}
	keyed, err := validateCommitInputSourceIDs(commits)
	if err != nil {
		return err
	}
	if keyed > 0 && keyed < len(commits) {
		return invalidField("commits.source_event_id", apperr.ViolationInvalidFormat, "source_event_id must be set on either all commits or none")
	}
	return nil
}

func hasMainTrackPayload(payloads []domain.CommitPayload) bool {
	for _, p := range payloads {
		if !p.CommitType().IsNonMainTrack() {
			return true
		}
	}
	return false
}

func (s *Store) tryAppendCommitGroupFenced(
	ctx context.Context,
	conn raw.DBTX,
	params AppendCommitGroupParams,
) (AppendCommitGroupResult, *effectiveCompletion, bool, error) {
	if !s.canAppendCommitGroupFenced(params) {
		return AppendCommitGroupResult{}, nil, false, nil
	}
	prep, eligible, err := prepareFencedAppend(params)
	if err != nil || !eligible {
		return AppendCommitGroupResult{}, nil, false, err
	}
	transition := batchMayTransitionCompletion(prep.payloads)
	if params.CloseTurn && !transition {
		// Fall back to the full locked path so closing a turn with a deferred
		// open terminal has exact post-insert heads and hierarchy metadata.
		return AppendCommitGroupResult{}, nil, false, nil
	}
	nextIndex := *params.ExpectedHeadIndex + 1
	now := resolveTimestamp(params.Now)
	projection := resolveNextAwaitTimeoutUpdate(prep.payloads)
	rows, err := s.q.AppendCommitGroupFenced(ctx, conn, sqlcgen.AppendCommitGroupFencedParams{
		RequireInitialCompletion: false,
		UpdateNextAwaitTimeout:   projection.update,
		NextAwaitTimeoutAt:       projection.deadline,
		CommitIndex:              nextIndex,
		Now:                      now,
		CloseTurn:                params.CloseTurn,
		TenantID:                 params.TenantID,
		AgentSessionID:           params.SessionID.UUID(),
		RevertClock:              params.Fence.RevertClock,
		TurnClock:                params.Fence.TurnClock,
		LeaseTokenHash:           s.leaseTokenHash,
		ExpectedCommitSeq:        *params.ExpectedCommitSeq,
		RequireNoOpenPending:     prep.requireNoOpenPending,
		ToolInstanceIds:          prep.toolInstanceIDs,
		Ids:                      prep.encoded.ids,
		PartIndices:              prep.encoded.partIndices,
		CommitTypes:              prep.encoded.commitTypes,
		Payloads:                 prep.encoded.payloads,
		SourceEventIds:           prep.encoded.sourceEventIDs,
	})
	if err != nil {
		if isPGCode(err, pgerrcode.UniqueViolation, pgerrcode.SerializationFailure) {
			return AppendCommitGroupResult{}, nil, false, apperr.Wrap(err, apperr.KindConflict, public.CodeClockConflict, "agent session commit conflict")
		}
		return AppendCommitGroupResult{}, nil, false, wrapStoreErr(ctx, err, "failed to append commit group")
	}
	if rows != int64(len(prep.encoded.ids)) {
		return AppendCommitGroupResult{}, nil, false, nil
	}
	records, err := buildCommittedRecords(params.TenantID, params.SessionID, nextIndex, prep.encoded, now)
	if err != nil {
		return AppendCommitGroupResult{}, nil, false, err
	}
	res := AppendCommitGroupResult{CommitIndex: nextIndex, Records: records}
	if !transition {
		return res, nil, true, nil
	}
	res, eff, err := s.attachFencedCompletionIntents(ctx, conn, params, prep.payloads, res, now)
	return res, eff, true, err
}

func (s *Store) attachFencedCompletionIntents(
	ctx context.Context, conn raw.DBTX, params AppendCommitGroupParams,
	payloads []domain.CommitPayload, res AppendCommitGroupResult, now time.Time,
) (AppendCommitGroupResult, *effectiveCompletion, error) {
	// The fenced UPDATE owns the row until commit. Read completion metadata
	// under that lock, projecting the prior state only through the old head.
	row, err := s.q.GetSessionBaseline(ctx, conn, sqlcgen.GetSessionBaselineParams{TenantID: params.TenantID, ID: params.SessionID.UUID()})
	if err != nil {
		return AppendCommitGroupResult{}, nil, wrapStoreErr(ctx, err, "failed to load completion watermark")
	}
	locked := domain.Session{
		TenantID: params.TenantID, ID: params.SessionID, RevertClock: row.RevertClock,
		TurnOpen: row.TurnOpen, CompletionSeq: row.CompletionSeq, CompletionResetPending: row.CompletionResetPending,
		HeadCommitIndex: *params.ExpectedHeadIndex,
	}
	prior, err := s.preparePriorCompletedForBatchLocked(ctx, conn, locked, payloads)
	if err != nil {
		return AppendCommitGroupResult{}, nil, err
	}
	res, eff, _, err := s.attachBatchCompletionIntentsLocked(ctx, conn, locked, prior, res, now, params.CloseTurn)
	return res, eff, err
}

func prepareFencedAppend(params AppendCommitGroupParams) (fencedAppendPrep, bool, error) {
	payloads, err := canonicalizeCommitPayloads(params.Commits)
	if err != nil {
		return fencedAppendPrep{}, false, err
	}
	// Relative deadlines must be anchored to the database clock after locking.
	for _, payload := range payloads {
		if snap, ok := payload.(domain.PendingToolsSnapshotPayload); ok && slices.ContainsFunc(snap.Calls, domain.PendingToolCall.IsAwaitCall) {
			return fencedAppendPrep{}, false, nil
		}
	}
	requireNoOpenPending := false
	needReset, err := domain.ValidateAndNormalizeCommitBatch(payloads, func() ([]domain.PendingToolCall, error) {
		requireNoOpenPending = true
		return nil, nil
	})
	if err != nil {
		return fencedAppendPrep{}, false, mapBatchValidationError(err)
	}
	if needReset {
		return fencedAppendPrep{}, false, nil
	}
	encoded, err := encodeCommitInputs(params.Commits)
	if err != nil {
		return fencedAppendPrep{}, false, err
	}
	toolInstanceIDs := collectToolInstanceIDs(payloads)
	if toolInstanceIDs == nil {
		toolInstanceIDs = []string{}
	}
	return fencedAppendPrep{
		payloads:             payloads,
		encoded:              encoded,
		requireNoOpenPending: requireNoOpenPending,
		toolInstanceIDs:      toolInstanceIDs,
	}, true, nil
}

func (s *Store) canAppendCommitGroupFenced(params AppendCommitGroupParams) bool {
	return s.leaseTokenHash != "" &&
		s.controlSource == "" &&
		!params.AllowClosedTurn &&
		params.ExpectedMainTrackIndex != nil &&
		params.ExpectedHeadIndex != nil &&
		params.ExpectedCommitSeq != nil &&
		*params.ExpectedCommitSeq > 0 &&
		params.RetentionReadThrough == nil &&
		len(collectSourceEventIDs(params.Commits)) == 0
}

func (s *Store) trySettlePendingToolsFenced(
	ctx context.Context,
	conn raw.DBTX,
	params SettlePendingToolsParams,
) (AppendCommitGroupResult, bool, error) {
	if !s.canSettlePendingToolsFenced(params) {
		return AppendCommitGroupResult{}, false, nil
	}
	commits, matched := matchSettlementCommits(params.ExpectedPendingCalls, params)
	if !matched {
		return AppendCommitGroupResult{}, false, nil
	}
	payloads, err := canonicalizeCommitPayloads(commits)
	if err != nil {
		return AppendCommitGroupResult{}, false, err
	}
	if err = domain.ValidateCommitGroup(payloads); err != nil {
		return AppendCommitGroupResult{}, false, mapBatchValidationError(err)
	}
	encoded, err := encodeCommitInputs(commits)
	if err != nil {
		return AppendCommitGroupResult{}, false, err
	}
	nextIndex := *params.ExpectedHeadIndex + 1
	now := resolveTimestamp(params.Now)
	rows, err := s.q.SettlePendingToolsFenced(ctx, conn, sqlcgen.SettlePendingToolsFencedParams{
		CommitIndex:       nextIndex,
		Now:               now,
		TenantID:          params.TenantID,
		AgentSessionID:    params.SessionID.UUID(),
		RevertClock:       params.Fence.RevertClock,
		TurnClock:         params.Fence.TurnClock,
		LeaseTokenHash:    s.leaseTokenHash,
		ExpectedCommitSeq: *params.ExpectedCommitSeq,
		Ids:               encoded.ids,
		PartIndices:       encoded.partIndices,
		CommitTypes:       encoded.commitTypes,
		Payloads:          encoded.payloads,
		SourceEventIds:    encoded.sourceEventIDs,
	})
	if err != nil {
		if isPGCode(err, pgerrcode.UniqueViolation, pgerrcode.SerializationFailure) {
			return AppendCommitGroupResult{}, false, apperr.Wrap(err, apperr.KindConflict, public.CodeClockConflict, "agent session commit conflict")
		}
		return AppendCommitGroupResult{}, false, wrapStoreErr(ctx, err, "failed to settle pending tools")
	}
	if rows != int64(len(encoded.ids)) {
		return AppendCommitGroupResult{}, false, nil
	}
	records, err := buildCommittedRecords(params.TenantID, params.SessionID, nextIndex, encoded, now)
	if err != nil {
		return AppendCommitGroupResult{}, false, err
	}
	return AppendCommitGroupResult{CommitIndex: nextIndex, Records: records}, true, nil
}

func (s *Store) canSettlePendingToolsFenced(params SettlePendingToolsParams) bool {
	if s.leaseTokenHash == "" ||
		s.controlSource != "" ||
		params.AllowClosedTurn ||
		len(params.TrailingCommits) != 0 ||
		params.ExpectedMainTrackIndex != nil ||
		params.ExpectedHeadIndex == nil ||
		params.ExpectedCommitSeq == nil ||
		*params.ExpectedCommitSeq <= 0 ||
		len(params.ExpectedPendingCalls) == 0 ||
		slices.ContainsFunc(params.ExpectedPendingCalls, domain.PendingToolCall.IsAwaitCall) {
		return false
	}
	for _, settlement := range params.Settlements {
		if settlement.ExpectedCall.RequiresDispatchClaim() && settlement.ExpectedCall.DispatchID != "" {
			return false
		}
	}
	return true
}

func (s *Store) replaceDispatchAction(before, after domain.PendingToolCall) (bool, bool, string) {
	source := s.dispatchSource(before, after)
	bind := after.RequiresDispatchClaim() && before.DispatchID == "" && after.DispatchID != ""
	clearSlot := before.RequiresDispatchClaim() && before.DispatchID != "" &&
		(!after.RequiresDispatchClaim() || after.DispatchID != before.DispatchID)
	return bind, clearSlot, source
}

func (s *Store) applyReplaceDispatchLocked(
	ctx context.Context,
	conn raw.DBTX,
	locked LockedSession,
	expected domain.PendingToolCall,
	bind, clearSlot bool,
	source string,
) error {
	if bind {
		rows, bindErr := s.q.BindDispatch(ctx, conn, sqlcgen.BindDispatchParams{
			TenantID: locked.Session.TenantID, ID: locked.Session.ID.UUID(), LeaseTokenHash: s.leaseTokenHash, DispatchSource: source,
		})
		if bindErr != nil {
			return wrapStoreErr(ctx, bindErr, "failed to bind dispatch")
		}
		if rows != 1 {
			return ErrTurnConflict
		}
		return nil
	}
	if clearSlot && s.leaseTokenHash != "" {
		return s.clearDispatchLocked(ctx, conn, locked, expected)
	}
	return nil
}

func (s *Store) clearClaimedSettlementsLocked(ctx context.Context, conn raw.DBTX, locked LockedSession, settlements []PendingToolSettlement) error {
	for _, settlement := range settlements {
		if err := s.clearDispatchLocked(ctx, conn, locked, settlement.ExpectedCall); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) clearDispatchLocked(ctx context.Context, conn raw.DBTX, locked LockedSession, call domain.PendingToolCall) error {
	if s.leaseTokenHash == "" || !call.RequiresDispatchClaim() || call.DispatchID == "" {
		return nil
	}
	// finalizeCommitGroupLocked has already incremented commit_seq for this group.
	if locked.ActorID != nil && locked.ConversationID != nil {
		if _, err := s.q.ClaimDispatch(ctx, conn, sqlcgen.ClaimDispatchParams{
			TenantID: locked.Session.TenantID, ID: locked.Session.ID.UUID(),
			TurnClock: locked.Session.TurnClock, RevertClock: locked.Session.RevertClock,
			CommitSeq: locked.Session.CommitSeq + 1,
			OwnerID:   *locked.ActorID, ConversationID: *locked.ConversationID,
			LeaseTokenHash: s.leaseTokenHash,
			DispatchSource: dispatchProof(call, s.leaseTokenHash),
		}); err != nil {
			return wrapStoreErr(ctx, err, "failed to clear dispatch")
		}
		return nil
	}
	if _, err := s.q.BindDispatch(ctx, conn, sqlcgen.BindDispatchParams{
		TenantID: locked.Session.TenantID, ID: locked.Session.ID.UUID(),
		LeaseTokenHash: s.leaseTokenHash, DispatchSource: "",
	}); err != nil {
		return wrapStoreErr(ctx, err, "failed to clear dispatch")
	}
	return nil
}

func decodeExistingSessionAdmissionRow(row sqlcgen.GetExistingSessionAdmissionRow) (ExistingSessionAdmission, error) {
	out := ExistingSessionAdmission{
		Session: sessionFromModel(sqlcgen.AgentSession{
			ID:          row.ID,
			TenantID:    row.TenantID,
			RevertClock: row.RevertClock,
			TurnClock:   row.TurnClock,
			TurnOpen:    row.TurnOpen,
			CreatedAt:   row.CreatedAt,
			UpdatedAt:   row.UpdatedAt,
		}, 0, 0),
		HasRecordedSourceID: row.HasRecordedSourceID,
	}
	if len(row.SettingsPayload) > 0 {
		payload, err := domain.UnmarshalCommitPayload(domain.CommitTypeSnapshotLlmSettings, row.SettingsPayload)
		if err != nil {
			return ExistingSessionAdmission{}, apperr.Wrap(err, apperr.KindInternal, public.CodeInvalidPayload, "failed to decode persisted commit payload")
		}
		if settings, ok := payload.(domain.LlmSettingsSnapshotPayload); ok {
			out.Settings = settings
			out.HasSettings = true
		}
	}
	out.Provider, out.HasProvider = decodeOptionalProviderView(optionalProviderViewRow{
		ProviderID:         row.ProviderID,
		ProviderTenantID:   row.ProviderTenantID,
		OwnerScope:         row.ProviderOwnerScope,
		OwnerUserID:        row.ProviderOwnerUserID,
		DisplayName:        row.DisplayName,
		Protocol:           row.Protocol,
		ConfigJSON:         row.ConfigJson,
		ModelsJSON:         row.ModelsJson,
		ModelReferenceJSON: row.ModelReferenceJson,
		ExtraModelIDsJSON:  row.ExtraModelIdsJson,
		ModelOverridesJSON: row.ModelOverridesJson,
		AuthMode:           row.AuthMode,
		SecretHint:         row.SecretHint,
		Enabled:            row.Enabled,
		CreatedAt:          row.ProviderCreatedAt,
		UpdatedAt:          row.ProviderUpdatedAt,
	})
	return out, nil
}

func decodeOptionalProviderView(row optionalProviderViewRow) (ProviderView, bool) {
	if row.ProviderID == nil || row.ProviderTenantID == nil || row.DisplayName == nil ||
		row.Protocol == nil || row.AuthMode == nil || row.SecretHint == nil ||
		row.Enabled == nil || row.CreatedAt == nil || row.UpdatedAt == nil {
		return ProviderView{}, false
	}
	scope := llm.OwnerScopeTenant
	if row.OwnerScope != nil && *row.OwnerScope != "" {
		scope = llm.OwnerScope(*row.OwnerScope)
	}
	return ProviderView{
		ID:                 llm.ProviderIDFromUUID(*row.ProviderID),
		TenantID:           *row.ProviderTenantID,
		OwnerScope:         scope,
		OwnerUserID:        cloneOptionalUUID(row.OwnerUserID),
		DisplayName:        *row.DisplayName,
		Protocol:           llm.Protocol(*row.Protocol),
		ConfigJSON:         row.ConfigJSON,
		ModelsJSON:         row.ModelsJSON,
		ModelReferenceJSON: row.ModelReferenceJSON,
		ExtraModelIDsJSON:  row.ExtraModelIDsJSON,
		ModelOverridesJSON: row.ModelOverridesJSON,
		AuthMode:           llm.AuthMode(*row.AuthMode),
		SecretHint:         *row.SecretHint,
		Enabled:            *row.Enabled,
		CreatedAt:          row.CreatedAt.UTC(),
		UpdatedAt:          row.UpdatedAt.UTC(),
	}, true
}

func (s *Store) insertEncodedGroupLocked(
	ctx context.Context,
	conn raw.DBTX,
	locked domain.Session,
	commitIndex int64,
	encoded encodedCommitBatch,
	rawNow time.Time,
	closeTurn bool,
	projection awaitProjection,
) (AppendCommitGroupResult, error) {
	tenantID, sessionID := locked.TenantID, locked.ID
	now := resolveTimestamp(rawNow)
	err := s.q.InsertCommitGroup(ctx, conn, sqlcgen.InsertCommitGroupParams{
		TenantID:       tenantID,
		AgentSessionID: sessionID.UUID(),
		CommitIndex:    commitIndex,
		Now:            now,
		Ids:            encoded.ids,
		PartIndices:    encoded.partIndices,
		CommitTypes:    encoded.commitTypes,
		Payloads:       encoded.payloads,
		SourceEventIds: encoded.sourceEventIDs,
	})
	if err != nil {
		if isPGCode(err, pgerrcode.UniqueViolation, pgerrcode.SerializationFailure) {
			return AppendCommitGroupResult{}, apperr.Wrap(err, apperr.KindConflict, public.CodeClockConflict, "agent session commit conflict")
		}
		return AppendCommitGroupResult{}, wrapStoreErr(ctx, err, "failed to append commit group")
	}
	if err = s.finalizeCommitGroupLocked(ctx, conn, locked, now, closeTurn, projection); err != nil {
		return AppendCommitGroupResult{}, err
	}
	records, err := buildCommittedRecords(tenantID, sessionID, commitIndex, encoded, now)
	if err != nil {
		return AppendCommitGroupResult{}, err
	}
	return AppendCommitGroupResult{
		CommitIndex: commitIndex,
		Records:     records,
	}, nil
}

func buildCommittedRecords(
	tenantID uuid.UUID,
	sessionID public.SessionID,
	commitIndex int64,
	encoded encodedCommitBatch,
	now time.Time,
) ([]domain.CommitRecord, error) {
	records := make([]domain.CommitRecord, len(encoded.ids))
	for i := range encoded.ids {
		ct := domain.CommitType(encoded.commitTypes[i])
		payload, err := domain.UnmarshalCommitPayload(ct, []byte(encoded.payloads[i]))
		if err != nil {
			return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeInvalidPayload, "failed to decode persisted commit payload")
		}
		records[i] = domain.CommitRecord{
			ID:            domain.CommitIDFromUUID(encoded.ids[i]),
			TenantID:      tenantID,
			SessionID:     sessionID,
			CommitIndex:   commitIndex,
			PartIndex:     encoded.partIndices[i],
			CommitType:    ct,
			Payload:       payload,
			SourceEventID: encoded.sourceEventIDs[i],
			CreatedAt:     now,
		}
	}
	return records, nil
}

func (s *Store) finalizeCommitGroupLocked(
	ctx context.Context,
	conn raw.DBTX,
	locked domain.Session,
	now time.Time,
	closeTurn bool,
	projection awaitProjection,
) error {
	tenantID, sessionID := locked.TenantID, locked.ID
	switch {
	case closeTurn:
		if _, err := s.q.StopTurn(ctx, conn, sqlcgen.StopTurnParams{
			Now:      now,
			TenantID: tenantID,
			ID:       sessionID.UUID(),
		}); err != nil {
			return wrapStoreErr(ctx, err, "failed to close agent session turn")
		}
	case s.leaseTokenHash != "" && locked.TurnOpen && !projection.update:
		// Only an open turn can defer updated_at to close. A standalone
		// progress note or form must refresh the directory on its own.
		if err := s.q.BumpSessionCommitSeq(ctx, conn, sqlcgen.BumpSessionCommitSeqParams{
			TenantID: tenantID,
			ID:       sessionID.UUID(),
		}); err != nil {
			return wrapStoreErr(ctx, err, "failed to advance session commit sequence")
		}
	default:
		if err := s.q.RecordSessionCommit(ctx, conn, sqlcgen.RecordSessionCommitParams{
			TenantID:               tenantID,
			ID:                     sessionID.UUID(),
			Now:                    now,
			UpdateNextAwaitTimeout: projection.update,
			NextAwaitTimeoutAt:     projection.deadline,
		}); err != nil {
			return wrapStoreErr(ctx, err, "failed to record session commit")
		}
	}
	return nil
}

// withRevertClockFence enforces the monotonic sandwich invariant
// expected == revert_clock(t_pre) <= revert_clock(t_data) <= revert_clock(t_post) == expected
// unconditionally under PostgreSQL READ COMMITTED for any read operation when expected != nil.
func withRevertClockFence[T any](
	ctx context.Context,
	s *Store,
	conn raw.DBTX,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	expected *int64,
	readFn func() (T, error),
) (T, error) {
	var zero T
	if err := s.verifyExpectedRevertClock(ctx, conn, tenantID, sessionID, expected); err != nil {
		return zero, err
	}
	val, err := readFn()
	if err != nil {
		return zero, err
	}
	if err := s.verifyExpectedRevertClock(ctx, conn, tenantID, sessionID, expected); err != nil {
		return zero, err
	}
	return val, nil
}

func (s *Store) verifyExpectedRevertClock(
	ctx context.Context,
	conn raw.DBTX,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	expected *int64,
) error {
	if expected == nil {
		return nil
	}
	actual, err := s.q.GetSessionRevertClock(ctx, conn, sqlcgen.GetSessionRevertClockParams{
		TenantID: tenantID,
		ID:       sessionID.UUID(),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.Wrap(err, apperr.KindNotFound, public.CodeSessionNotFound, "agent session not found")
		}
		return wrapStoreErr(ctx, err, "failed to verify revert clock")
	}
	if actual != *expected {
		return apperr.New(apperr.KindConflict, public.CodeClockConflict, "agent session revert clock changed")
	}
	return nil
}

func (s *Store) queryCommitsRange(
	ctx context.Context,
	conn raw.DBTX,
	params ListCommitsRangeParams,
) ([]sqlcgen.AgentSessionCommit, error) {
	var limitPtr *int32
	if params.GroupLimit > 0 {
		limitPtr = &params.GroupLimit
	}
	if len(params.Range.CommitTypes) == 0 {
		if params.Range.UpToCommitIndex != nil &&
			(params.GroupLimit == 0 || *params.Range.UpToCommitIndex-params.Range.AfterCommitIndex <= int64(params.GroupLimit)) {
			return s.q.ListCommitsInRangeAll(ctx, conn, sqlcgen.ListCommitsInRangeAllParams{
				TenantID:         params.TenantID,
				AgentSessionID:   params.SessionID.UUID(),
				AfterCommitIndex: params.Range.AfterCommitIndex,
				UpToCommitIndex:  *params.Range.UpToCommitIndex,
			})
		}
		if params.FromEnd {
			return s.q.ListCommitGroupsDescAll(ctx, conn, sqlcgen.ListCommitGroupsDescAllParams{
				TenantID:         params.TenantID,
				AgentSessionID:   params.SessionID.UUID(),
				AfterCommitIndex: params.Range.AfterCommitIndex,
				UpToCommitIndex:  params.Range.UpToCommitIndex,
				GroupLimit:       limitPtr,
			})
		}
		return s.q.ListCommitGroupsAscAll(ctx, conn, sqlcgen.ListCommitGroupsAscAllParams{
			TenantID:         params.TenantID,
			AgentSessionID:   params.SessionID.UUID(),
			AfterCommitIndex: params.Range.AfterCommitIndex,
			UpToCommitIndex:  params.Range.UpToCommitIndex,
			GroupLimit:       limitPtr,
		})
	}
	types := expandedCommitTypesToStrings(params.Range.CommitTypes)
	if params.FromEnd {
		return s.q.ListCommitGroupsDescByTypes(ctx, conn, sqlcgen.ListCommitGroupsDescByTypesParams{
			TenantID:         params.TenantID,
			AgentSessionID:   params.SessionID.UUID(),
			CommitTypes:      types,
			AfterCommitIndex: params.Range.AfterCommitIndex,
			UpToCommitIndex:  params.Range.UpToCommitIndex,
			GroupLimit:       limitPtr,
		})
	}
	return s.q.ListCommitGroupsAscByTypes(ctx, conn, sqlcgen.ListCommitGroupsAscByTypesParams{
		TenantID:         params.TenantID,
		AgentSessionID:   params.SessionID.UUID(),
		CommitTypes:      types,
		AfterCommitIndex: params.Range.AfterCommitIndex,
		UpToCommitIndex:  params.Range.UpToCommitIndex,
		GroupLimit:       limitPtr,
	})
}

func posSpanBounds(params ListCommitsInPosSpanParams) (int64, int32, int64, int32, *int32) {
	fromCI, fromPI := int64(0), int32(0)
	if params.FromPos != nil {
		fromCI, fromPI = params.FromPos.CommitIndex, params.FromPos.PartIndex
	}
	toCI, toPI := int64(math.MaxInt64), int32(math.MaxInt32)
	if params.ToPos != nil {
		toCI, toPI = params.ToPos.CommitIndex, params.ToPos.PartIndex
	}
	var limitPtr *int32
	if params.Limit > 0 {
		limitPtr = &params.Limit
	}
	return fromCI, fromPI, toCI, toPI, limitPtr
}

func (s *Store) queryCommitsInPosSpan(
	ctx context.Context,
	conn raw.DBTX,
	params ListCommitsInPosSpanParams,
) ([]sqlcgen.AgentSessionCommit, error) {
	fromCI, fromPI, toCI, toPI, limitPtr := posSpanBounds(params)
	if len(params.CommitTypes) == 0 {
		return s.q.ListCommitsInPosSpanAll(ctx, conn, sqlcgen.ListCommitsInPosSpanAllParams{
			TenantID:        params.TenantID,
			AgentSessionID:  params.SessionID.UUID(),
			FromCommitIndex: fromCI,
			FromPartIndex:   fromPI,
			ToCommitIndex:   toCI,
			ToPartIndex:     toPI,
			RowLimit:        limitPtr,
		})
	}
	return s.q.ListCommitsInPosSpanByTypes(ctx, conn, sqlcgen.ListCommitsInPosSpanByTypesParams{
		TenantID:        params.TenantID,
		AgentSessionID:  params.SessionID.UUID(),
		CommitTypes:     expandedCommitTypesToStrings(params.CommitTypes),
		FromCommitIndex: fromCI,
		FromPartIndex:   fromPI,
		ToCommitIndex:   toCI,
		ToPartIndex:     toPI,
		RowLimit:        limitPtr,
	})
}

func (s *Store) queryCountCommits(ctx context.Context, conn raw.DBTX, params CountCommitsParams) (int64, error) {
	if len(params.Range.CommitTypes) == 0 {
		return s.q.CountCommitsInRangeAll(ctx, conn, sqlcgen.CountCommitsInRangeAllParams{
			TenantID:         params.TenantID,
			AgentSessionID:   params.SessionID.UUID(),
			AfterCommitIndex: params.Range.AfterCommitIndex,
			UpToCommitIndex:  params.Range.UpToCommitIndex,
		})
	}
	return s.q.CountCommitsInRangeByTypes(ctx, conn, sqlcgen.CountCommitsInRangeByTypesParams{
		TenantID:         params.TenantID,
		AgentSessionID:   params.SessionID.UUID(),
		CommitTypes:      expandedCommitTypesToStrings(params.Range.CommitTypes),
		AfterCommitIndex: params.Range.AfterCommitIndex,
		UpToCommitIndex:  params.Range.UpToCommitIndex,
	})
}

func (s *Store) loadLatestCommitByType(
	ctx context.Context,
	conn raw.DBTX,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	ct domain.CommitType,
	upTo *int64,
) (optionalCommitResult, error) {
	row, qErr := s.q.GetLatestCommitByType(ctx, conn, sqlcgen.GetLatestCommitByTypeParams{
		TenantID:        tenantID,
		AgentSessionID:  sessionID.UUID(),
		CommitType:      string(ct),
		UpToCommitIndex: upTo,
	})
	if qErr != nil {
		if errors.Is(qErr, pgx.ErrNoRows) {
			return optionalCommitResult{}, nil
		}
		return optionalCommitResult{}, wrapStoreErr(ctx, qErr, "failed to load latest commit by type")
	}
	rec, decErr := decodeCommitRow(row)
	if decErr != nil {
		return optionalCommitResult{}, decErr
	}
	return optionalCommitResult{record: rec, found: true}, nil
}

func (s *Store) loadLatestPendingTools(
	ctx context.Context,
	conn raw.DBTX,
	tenantID uuid.UUID,
	sessionID public.SessionID,
) (domain.PendingToolsSnapshotPayload, error) {
	res, err := s.loadLatestCommitByType(ctx, conn, tenantID, sessionID, domain.CommitTypeSnapshotPendingTools, nil)
	if err != nil || !res.found {
		return domain.PendingToolsSnapshotPayload{}, err
	}
	snap, ok := res.record.Payload.(domain.PendingToolsSnapshotPayload)
	if !ok {
		return domain.PendingToolsSnapshotPayload{}, apperr.New(apperr.KindInternal, public.CodeInvalidPayload, "unexpected pending tools snapshot payload type")
	}
	return snap, nil
}

func (s *Store) fetchTopLevelPage(
	ctx context.Context,
	conn raw.DBTX,
	params ListTopLevelIndexParams,
	limit int32,
) (TopLevelIndexPage, error) {
	anchors, work := topLevelCommitTypeStrings, workCommitTypeStrings
	if params.ChatHistory {
		// Apply visibility before aggregation so hidden work cannot affect counts or bounds.
		anchors = chatHistoryAnchorTypeStrings
		work = []string{string(domain.CommitTypeWorkCompletedTool)}
	}
	if params.Before == nil {
		rows, err := s.q.ListTopLevelIndexFirst(ctx, conn, sqlcgen.ListTopLevelIndexFirstParams{
			PageLimit:           int64(limit),
			TenantID:            params.TenantID,
			AgentSessionID:      params.SessionID.UUID(),
			TopLevelCommitTypes: anchors,
			WorkCommitTypes:     work,
			ChatHistory:         params.ChatHistory,
			PageLimitPlusOne:    limit + 1,
		})
		if err != nil {
			return TopLevelIndexPage{}, wrapStoreErr(ctx, err, "failed to list top-level index")
		}
		return decodeTopLevelFirstPage(rows, limit)
	}
	rows, err := s.q.ListTopLevelIndexBefore(ctx, conn, sqlcgen.ListTopLevelIndexBeforeParams{
		PageLimit:           int64(limit),
		TenantID:            params.TenantID,
		AgentSessionID:      params.SessionID.UUID(),
		TopLevelCommitTypes: anchors,
		WorkCommitTypes:     work,
		ChatHistory:         params.ChatHistory,
		BeforeCommitIndex:   params.Before.CommitIndex,
		BeforePartIndex:     params.Before.PartIndex,
		PageLimitPlusOne:    limit + 1,
	})
	if err != nil {
		return TopLevelIndexPage{}, wrapStoreErr(ctx, err, "failed to list top-level index")
	}
	entries, hasMore, err := decodeTopLevelBeforeRows(rows, limit)
	if err != nil {
		return TopLevelIndexPage{}, err
	}
	return TopLevelIndexPage{
		Entries: entries,
		HasMore: hasMore,
	}, nil
}

func (s *Store) normalizePageLimit(limit int32) (int32, error) {
	if limit < 0 {
		return 0, invalidField("limit", apperr.ViolationMinValue, "limit must be non-negative")
	}
	if limit == 0 {
		return s.defaultPageSize, nil
	}
	if limit > s.maxPageSize {
		return s.maxPageSize, nil
	}
	return limit, nil
}

func hashLeaseToken(token string) string {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:])
}

func validateTenantAndSession(tenantID uuid.UUID, sessionID public.SessionID) error {
	if tenantID == uuid.Nil() {
		return invalidField("tenant_id", apperr.ViolationRequired, "tenant_id must not be nil")
	}
	if sessionID.IsZero() {
		return invalidField("session_id", apperr.ViolationRequired, "session_id must not be zero")
	}
	return nil
}

func validateSessionCursor(c SessionCursor) error {
	if c.ID.IsZero() {
		return invalidField("before.id", apperr.ViolationInvalidFormat, "before cursor id must not be zero")
	}
	if c.UpdatedAt.IsZero() {
		return invalidField("before.updated_at", apperr.ViolationInvalidFormat, "before cursor updated_at must not be zero")
	}
	return nil
}

func validateFencedMutation(tenantID uuid.UUID, sessionID public.SessionID, fence domain.SessionFence) error {
	if err := validateTenantAndSession(tenantID, sessionID); err != nil {
		return err
	}
	if fence.RevertClock < 0 {
		return invalidField("fence.revert_clock", apperr.ViolationMinValue, "revert_clock must be non-negative")
	}
	if fence.TurnClock < 0 {
		return invalidField("fence.turn_clock", apperr.ViolationMinValue, "turn_clock must be non-negative")
	}
	return nil
}

func validateAppendParams(params AppendCommitGroupParams) error {
	if err := validateFencedMutation(params.TenantID, params.SessionID, params.Fence); err != nil {
		return err
	}
	if params.ExpectedMainTrackIndex != nil && *params.ExpectedMainTrackIndex < 0 {
		return invalidField("expected_main_track_index", apperr.ViolationMinValue, "expected_main_track_index must be non-negative")
	}
	if len(params.Commits) == 0 {
		return invalidField("commits", apperr.ViolationRequired, "commits must contain at least one entry")
	}
	keyed, err := validateCommitInputSourceIDs(params.Commits)
	if err != nil {
		return err
	}
	if keyed > 0 && keyed < len(params.Commits) {
		return invalidField("commits.source_event_id", apperr.ViolationInvalidFormat, "source_event_id must be set on either all commits or none")
	}
	return nil
}

func validateSettlePendingParams(params SettlePendingToolsParams) error {
	if err := validateFencedMutation(params.TenantID, params.SessionID, params.Fence); err != nil {
		return err
	}
	if params.ExpectedMainTrackIndex != nil && *params.ExpectedMainTrackIndex < 0 {
		return invalidField("expected_main_track_index", apperr.ViolationMinValue, "expected_main_track_index must be non-negative")
	}
	if len(params.Settlements) == 0 {
		return invalidField("settlements", apperr.ViolationRequired, "settlements must contain at least one entry")
	}
	seen := make(map[string]struct{}, len(params.Settlements))
	for _, st := range params.Settlements {
		if err := st.ExpectedCall.Validate(); err != nil {
			return apperr.WrapFieldError(err, public.CodeInvalidPayload, "invalid expected pending tool", "settlements", apperr.ViolationInvalidFormat, "expected pending tool failed schema validation")
		}
		if _, dup := seen[st.ExpectedCall.InstanceID]; dup {
			return invalidField("settlements", apperr.ViolationInvalidFormat, "duplicate instance_id in settlements")
		}
		seen[st.ExpectedCall.InstanceID] = struct{}{}
		if err := st.Result.Validate(); err != nil {
			return apperr.WrapFieldError(err, public.CodeInvalidPayload, "invalid tool result payload", "settlements", apperr.ViolationInvalidFormat, "tool result payload failed schema validation")
		}
	}
	if err := validateForbiddenTrailingTypes(
		params.TrailingCommits,
		"trailing commits must not introduce extra tool settlements or pending snapshots",
		"trailing_commits must not include Snapshot.PendingTools or Work.CompletedTool",
		domain.CommitTypeSnapshotPendingTools,
		domain.CommitTypeWorkCompletedTool,
	); err != nil {
		return err
	}
	_, err := validateCommitInputSourceIDs(params.TrailingCommits)
	return err
}

func validateForbiddenTrailingTypes(inputs []CommitInput, errMsg, desc string, forbidden ...domain.CommitType) error {
	for _, in := range inputs {
		norm, err := domain.CanonicalizeCommitPayload(in.Payload)
		if err != nil {
			return invalidField("trailing_commits", apperr.ViolationRequired, "commit payload must not be nil")
		}
		if slices.Contains(forbidden, norm.CommitType()) {
			return apperr.FieldError(public.CodeInvalidPayload, errMsg, "trailing_commits", apperr.ViolationNotAllowed, desc)
		}
	}
	return nil
}

func validateReplacePendingParams(params ReplacePendingToolParams) error {
	if err := validateFencedMutation(params.TenantID, params.SessionID, params.Fence); err != nil {
		return err
	}
	if err := params.ExpectedCall.Validate(); err != nil {
		return apperr.WrapFieldError(err, public.CodeInvalidPayload, "invalid expected pending tool", "expected_call", apperr.ViolationInvalidFormat, "expected pending tool failed schema validation")
	}
	if err := params.NewCall.Validate(); err != nil {
		return apperr.WrapFieldError(err, public.CodeInvalidPayload, "invalid replacement pending tool", "new_call", apperr.ViolationInvalidFormat, "replacement pending tool failed schema validation")
	}
	anchored := params.ExpectedCall.IsExecutionAwait() && (len(params.ExpectedCall.AwaitMeta) != 0 || len(params.NewCall.AwaitMeta) != 0)
	if !params.ExpectedCall.SameInvocation(params.NewCall) ||
		(anchored && !domain.JSONValuesEqualLossless(params.ExpectedCall.AwaitMeta, params.NewCall.AwaitMeta)) {
		return apperr.FieldError(
			public.CodeInvalidPayload,
			"replacement pending tool must preserve invocation identity and payload",
			"new_call",
			apperr.ViolationInvalidFormat,
			"new_call may only update execution fields of expected_call",
		)
	}
	return nil
}

func validateRevertParams(params RevertToParams) error {
	if err := validateFencedMutation(params.TenantID, params.SessionID, params.Fence); err != nil {
		return err
	}
	if params.TargetCommitIndex < 1 {
		return apperr.FieldError(
			public.CodeInvalidCommitIndex,
			"target commit index must be at least 1",
			"target_commit_index",
			apperr.ViolationMinValue,
			"target_commit_index must be >= 1",
		)
	}
	_, err := validateCommitInputSourceIDs(params.TrailingCommits)
	return err
}

func validatePosSpanParams(params ListCommitsInPosSpanParams) error {
	if err := validateTenantAndSession(params.TenantID, params.SessionID); err != nil {
		return err
	}
	if err := validateOptionalRevertClock(params.ExpectedRevertClock); err != nil {
		return err
	}
	if params.Limit < 0 {
		return invalidField("limit", apperr.ViolationMinValue, "limit must be non-negative")
	}
	if params.FromPos != nil {
		if err := validateCommitPos("from_pos", *params.FromPos); err != nil {
			return err
		}
	}
	if params.ToPos != nil {
		if err := validateCommitPos("to_pos", *params.ToPos); err != nil {
			return err
		}
	}
	if params.FromPos != nil && params.ToPos != nil && compareCommitPos(*params.FromPos, *params.ToPos) > 0 {
		return invalidField("to_pos", apperr.ViolationMinValue, "to_pos must be >= from_pos")
	}
	return validateCommitTypeFilters(params.CommitTypes)
}

func validateCommitPos(field string, pos public.CommitPos) error {
	if pos.CommitIndex <= 0 {
		return invalidField(field+".commit_index", apperr.ViolationMinValue, "commit_index must be positive")
	}
	if pos.PartIndex < 0 {
		return invalidField(field+".part_index", apperr.ViolationMinValue, "part_index must be non-negative")
	}
	return nil
}

func compareCommitPos(a, b public.CommitPos) int {
	if a.CommitIndex != b.CommitIndex {
		if a.CommitIndex < b.CommitIndex {
			return -1
		}
		return 1
	}
	if a.PartIndex < b.PartIndex {
		return -1
	}
	if a.PartIndex > b.PartIndex {
		return 1
	}
	return 0
}

func validateCommitInputSourceIDs(inputs []CommitInput) (int, error) {
	seen := make(map[string]struct{}, len(inputs))
	for _, in := range inputs {
		if in.SourceEventID == "" {
			continue
		}
		trimmed := strings.TrimSpace(in.SourceEventID)
		if trimmed == "" {
			return 0, invalidField("commits.source_event_id", apperr.ViolationInvalidFormat, "source_event_id must not be whitespace-only")
		}
		if _, dup := seen[trimmed]; dup {
			return 0, invalidField("commits.source_event_id", apperr.ViolationInvalidFormat, "duplicate source_event_id within the same commit group")
		}
		seen[trimmed] = struct{}{}
	}
	return len(seen), nil
}

func validateCommitRange(r CommitRange) error {
	if r.AfterCommitIndex < 0 {
		return invalidField("range.after_commit_index", apperr.ViolationMinValue, "after_commit_index must be non-negative")
	}
	if r.UpToCommitIndex != nil && *r.UpToCommitIndex < r.AfterCommitIndex {
		return invalidField("range.up_to_commit_index", apperr.ViolationMinValue, "up_to_commit_index must be >= after_commit_index")
	}
	return validateCommitTypeFilters(r.CommitTypes)
}

func validateOptionalRevertClock(expected *int64) error {
	if expected != nil && *expected < 0 {
		return invalidField("expected_revert_clock", apperr.ViolationMinValue, "expected_revert_clock must be non-negative")
	}
	return nil
}

func validateCommitTypeFilters(types []domain.CommitType) error {
	for _, ct := range types {
		if !ct.IsValid() {
			return invalidField("commit_types", apperr.ViolationInvalidEnum, "commit_types contains an unrecognized value")
		}
	}
	return nil
}

func matchSettlementCommits(current []domain.PendingToolCall, params SettlePendingToolsParams) ([]CommitInput, bool) {
	remaining := slices.Clone(current)
	commits := make([]CommitInput, 0, len(params.Settlements)+1+len(params.TrailingCommits))
	for _, st := range params.Settlements {
		idx := slices.IndexFunc(remaining, func(c domain.PendingToolCall) bool { return c.Equal(st.ExpectedCall) })
		if idx < 0 {
			return nil, false
		}
		matched := remaining[idx]
		remaining = slices.Delete(remaining, idx, idx+1)
		commits = append(commits, CommitInput{
			ID: st.CompletedToolID,
			Payload: domain.CompletedToolPayload{
				Call:           matched.ToolCall(),
				Result:         st.Result,
				SettlementKind: st.SettlementKind,
			},
		})
	}
	commits = append(commits, CommitInput{
		ID:      params.SnapshotID,
		Payload: domain.PendingToolsSnapshotPayload{Calls: remaining},
	})
	commits = append(commits, params.TrailingCommits...)
	return commits, true
}

func buildSettlementCommits(current []domain.PendingToolCall, params SettlePendingToolsParams) ([]CommitInput, error) {
	commits, ok := matchSettlementCommits(current, params)
	if !ok {
		return nil, apperr.New(apperr.KindConflict, public.CodeClockConflict, "pending tool call record mismatch")
	}
	return commits, nil
}

func replacePendingToolExact(
	calls []domain.PendingToolCall,
	expected domain.PendingToolCall,
	replacement domain.PendingToolCall,
) ([]domain.PendingToolCall, bool) {
	idx := slices.IndexFunc(calls, func(c domain.PendingToolCall) bool { return c.Equal(expected) })
	if idx < 0 {
		return nil, false
	}
	for i, c := range calls {
		if i != idx && c.InstanceID == replacement.InstanceID {
			return nil, false
		}
	}
	updated := slices.Clone(calls)
	updated[idx] = replacement
	return updated, true
}

func collectSourceEventIDs(inputs []CommitInput) []string {
	var ids []string
	for _, in := range inputs {
		if trimmed := strings.TrimSpace(in.SourceEventID); trimmed != "" {
			ids = append(ids, trimmed)
		}
	}
	return ids
}

func allSameCommitIndex(rows []sqlcgen.GetCommitsBySourceEventIDsRow) bool {
	if len(rows) <= 1 {
		return true
	}
	first := rows[0].CommitIndex
	for _, r := range rows[1:] {
		if r.CommitIndex != first {
			return false
		}
	}
	return true
}

func collectToolInstanceIDs(payloads []domain.CommitPayload) []string {
	var ids []string
	for _, p := range payloads {
		switch v := p.(type) {
		case domain.PendingToolsSnapshotPayload:
			for _, call := range v.Calls {
				if strings.TrimSpace(call.InstanceID) != "" {
					ids = append(ids, call.InstanceID)
				}
			}
		case domain.CompletedToolPayload:
			ids = append(ids, v.Call.InstanceID)
		}
	}
	return ids
}

func countDistinctCommitGroups(rows []sqlcgen.AgentSessionCommit) int {
	count := 0
	var prev int64
	for i, row := range rows {
		if i == 0 || row.CommitIndex != prev {
			count++
			prev = row.CommitIndex
		}
	}
	return count
}

func mapBatchValidationError(err error) error {
	if errors.Is(err, domain.ErrPendingStateConflict) {
		return apperr.Wrap(err, apperr.KindConflict, public.CodeClockConflict, "commit batch conflicts with current pending tools state")
	}
	if errors.Is(err, domain.ErrBatchInvalid) {
		return apperr.WrapFieldError(err, public.CodeInvalidPayload, "invalid commit batch", "commits", apperr.ViolationInvalidFormat, "commit batch failed group invariants")
	}
	return err
}

func encodeCommitInputs(inputs []CommitInput) (encodedCommitBatch, error) {
	if len(inputs) > math.MaxInt32 {
		return encodedCommitBatch{}, invalidField("commits", apperr.ViolationMaxLength, "commits batch exceeds maximum part_index limit")
	}
	batch := encodedCommitBatch{
		ids:            make([]uuid.UUID, len(inputs)),
		partIndices:    make([]int32, len(inputs)),
		commitTypes:    make([]string, len(inputs)),
		payloads:       make([]string, len(inputs)),
		sourceEventIDs: make([]string, len(inputs)),
	}
	for idx := int32(0); int(idx) < len(inputs); idx++ {
		input := inputs[idx]
		commitType, rawPayload, err := domain.MarshalCommitPayload(input.Payload)
		if err != nil {
			return encodedCommitBatch{}, apperr.WrapFieldError(
				err,
				public.CodeInvalidPayload,
				"invalid commit payload",
				"commits",
				apperr.ViolationInvalidFormat,
				"commit payload failed schema validation",
			)
		}
		id := input.ID
		if id.IsZero() {
			id = domain.NewCommitID()
		}
		batch.ids[idx] = id.UUID()
		batch.partIndices[idx] = idx
		batch.commitTypes[idx] = string(commitType)
		batch.payloads[idx] = string(rawPayload)
		batch.sourceEventIDs[idx] = strings.TrimSpace(input.SourceEventID)
	}
	return batch, nil
}

func decodeCommitRows(rows []sqlcgen.AgentSessionCommit) ([]domain.CommitRecord, error) {
	records := make([]domain.CommitRecord, len(rows))
	for i, row := range rows {
		rec, err := decodeCommitRow(row)
		if err != nil {
			return nil, err
		}
		records[i] = rec
	}
	return records, nil
}

func decodeCommitRow(row sqlcgen.AgentSessionCommit) (domain.CommitRecord, error) {
	ct := domain.CommitType(row.CommitType)
	payload, err := domain.UnmarshalCommitPayload(ct, row.Payload)
	if err != nil {
		return domain.CommitRecord{}, apperr.Wrap(err, apperr.KindInternal, public.CodeInvalidPayload, "failed to decode persisted commit payload")
	}
	var sourceEventID string
	if row.SourceEventID != nil {
		sourceEventID = *row.SourceEventID
	}
	return domain.CommitRecord{
		ID:            domain.CommitIDFromUUID(row.ID),
		TenantID:      row.TenantID,
		SessionID:     public.SessionIDFromUUID(row.AgentSessionID),
		CommitIndex:   row.CommitIndex,
		PartIndex:     row.PartIndex,
		CommitType:    ct,
		Payload:       payload,
		SourceEventID: sourceEventID,
		CreatedAt:     row.CreatedAt.UTC(),
	}, nil
}

func projectStateSnapshotRows(rows []sqlcgen.GetStateSnapshotRow) (domain.AgentState, error) {
	var (
		sawSession         bool
		pendingSnap        domain.PendingToolsSnapshotPayload
		pendingCommitIndex int64
		group              []domain.CommitRecord
	)
	for _, row := range rows {
		if row.RowKind < 0 {
			sawSession = true
			continue
		}
		rec, err := decodeCommitRow(sqlcgen.AgentSessionCommit{
			ID:             row.ID,
			TenantID:       row.TenantID,
			AgentSessionID: row.AgentSessionID,
			CommitIndex:    row.CommitIndex,
			PartIndex:      row.PartIndex,
			CommitType:     row.CommitType,
			Payload:        row.Payload,
			SourceEventID:  row.SourceEventID,
			CreatedAt:      row.CreatedAt,
		})
		if err != nil {
			return domain.AgentState{}, err
		}
		if row.RowKind == 0 {
			snap, ok := rec.Payload.(domain.PendingToolsSnapshotPayload)
			if !ok {
				return domain.AgentState{}, apperr.New(apperr.KindInternal, public.CodeInvalidPayload, "unexpected pending tools snapshot payload type")
			}
			pendingSnap = snap
			pendingCommitIndex = rec.CommitIndex
			continue
		}
		group = append(group, rec)
	}
	if !sawSession {
		return domain.AgentState{}, apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, "agent session not found")
	}
	return domain.ProjectStateFromGroup(pendingSnap, pendingCommitIndex, group), nil
}

func decodeTurnSnapshotRows(rows []sqlcgen.GetTurnSnapshotRow) (TurnSnapshotResult, error) {
	var (
		out                TurnSnapshotResult
		sawSession         bool
		pendingSnap        domain.PendingToolsSnapshotPayload
		pendingCommitIndex int64
	)
	for _, row := range rows {
		if row.RowKind < 0 {
			sawSession = true
			out.Session = sessionFromTurnSnapshotRow(row)
			continue
		}
		if err := applyTurnSnapshotRow(&out, &pendingSnap, &pendingCommitIndex, row); err != nil {
			return TurnSnapshotResult{}, err
		}
	}
	if !sawSession {
		return TurnSnapshotResult{}, apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, "agent session not found")
	}
	out.State = domain.ProjectStateFromGroup(pendingSnap, pendingCommitIndex, out.StateGroup)
	return out, nil
}

func sessionFromTurnSnapshotRow(row sqlcgen.GetTurnSnapshotRow) domain.Session {
	sess := sessionFromModel(sqlcgen.AgentSession{
		ID:          row.ID,
		TenantID:    row.TenantID,
		RevertClock: row.RevertClock,
		TurnClock:   row.TurnClock,
		TurnOpen:    row.TurnOpen,
		CommitSeq:   row.CommitSeq,
		CreatedAt:   row.CreatedAt,
		UpdatedAt:   row.UpdatedAt,
	}, row.HeadCommitIndex, row.MainTrackCommitIndex)
	var meta struct {
		SessionType          string     `json:"session_type"`
		Title                string     `json:"title"`
		ConversationID       *uuid.UUID `json:"conversation_id"`
		ParentSessionID      *uuid.UUID `json:"parent_session_id"`
		RootSessionID        *uuid.UUID `json:"root_session_id"`
		ParentConversationID *uuid.UUID `json:"parent_conversation_id"`
		RootConversationID   *uuid.UUID `json:"root_conversation_id"`
	}
	if len(row.Payload) > 0 && json.Unmarshal(row.Payload, &meta) == nil {
		if meta.SessionType != "" {
			sess.SessionType = domain.SessionType(meta.SessionType)
		}
		sess.Title = meta.Title
		sess.ConversationID = conversationUUID(meta.ConversationID)
		sess.ParentSessionID = sessionIDPtrFromUUIDPtr(meta.ParentSessionID)
		sess.RootSessionID = sessionIDPtrFromUUIDPtr(meta.RootSessionID)
		sess.ParentConversationID = cloneUUIDPtr(meta.ParentConversationID)
		sess.RootConversationID = cloneUUIDPtr(meta.RootConversationID)
	}
	return sess
}

func applyTurnSnapshotRow(
	out *TurnSnapshotResult,
	pendingSnap *domain.PendingToolsSnapshotPayload,
	pendingCommitIndex *int64,
	row sqlcgen.GetTurnSnapshotRow,
) error {
	rec, err := decodeCommitRow(sqlcgen.AgentSessionCommit{
		ID:             row.ID,
		TenantID:       row.TenantID,
		AgentSessionID: row.AgentSessionID,
		CommitIndex:    row.CommitIndex,
		PartIndex:      row.PartIndex,
		CommitType:     row.CommitType,
		Payload:        row.Payload,
		SourceEventID:  row.SourceEventID,
		CreatedAt:      row.CreatedAt,
	})
	if err != nil {
		return err
	}
	switch row.RowKind {
	case 0:
		snap, ok := rec.Payload.(domain.PendingToolsSnapshotPayload)
		if !ok {
			return apperr.New(apperr.KindInternal, public.CodeInvalidPayload, "unexpected pending tools snapshot payload type")
		}
		*pendingSnap = snap
		*pendingCommitIndex = rec.CommitIndex
	case 1:
		out.StateGroup = append(out.StateGroup, rec)
	case 2:
		out.Settings = rec
		out.HasSettings = true
	case 3:
		out.Compaction = rec
	case 4:
		out.Continuation = rec
	case 5:
		out.Usage = rec
		out.HasUsage = true
	}
	return nil
}

func decodeTopLevelFirstPage(rows []sqlcgen.ListTopLevelIndexFirstRow, limit int32) (TopLevelIndexPage, error) {
	if len(rows) == 0 {
		return TopLevelIndexPage{}, nil
	}
	first := rows[0]
	trailing := buildWorkIntervalSummary(
		first.TrailingWorkCount,
		first.TrailingProgressNoteCount,
		first.TrailingReasoningCount,
		first.TrailingEventCount,
		first.TrailingFirstCommitIndex,
		first.TrailingFirstPartIndex,
		first.TrailingFirstCreatedAt,
		first.TrailingLastCommitIndex,
		first.TrailingLastPartIndex,
		first.TrailingLastCreatedAt,
	)
	if first.ID == nil {
		return TopLevelIndexPage{
			Entries:          []TopLevelIndexEntry{},
			TrailingWork:     trailing,
			OpenPendingCount: first.OpenPendingCount,
		}, nil
	}
	trimmed, hasMore := trimLeadingSentinel(rows, limit)
	entries, err := decodeTopLevelFirstEntries(trimmed)
	if err != nil {
		return TopLevelIndexPage{}, err
	}
	return TopLevelIndexPage{
		Entries:          entries,
		TrailingWork:     trailing,
		OpenPendingCount: first.OpenPendingCount,
		HasMore:          hasMore,
	}, nil
}

func decodeTopLevelFirstEntries(rows []sqlcgen.ListTopLevelIndexFirstRow) ([]TopLevelIndexEntry, error) {
	entries := make([]TopLevelIndexEntry, len(rows))
	for i, row := range rows {
		if row.ID == nil || row.TenantID == nil || row.AgentSessionID == nil || row.CommitIndex == nil ||
			row.PartIndex == nil || row.CommitType == nil || row.CreatedAt == nil {
			return nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "unexpected null columns in top-level index row")
		}
		rec, err := decodeCommitRow(sqlcgen.AgentSessionCommit{
			ID:             *row.ID,
			TenantID:       *row.TenantID,
			AgentSessionID: *row.AgentSessionID,
			CommitIndex:    *row.CommitIndex,
			PartIndex:      *row.PartIndex,
			CommitType:     *row.CommitType,
			Payload:        row.Payload,
			SourceEventID:  row.SourceEventID,
			CreatedAt:      *row.CreatedAt,
		})
		if err != nil {
			return nil, err
		}
		entries[i] = TopLevelIndexEntry{
			Record: rec,
			PrecedingWork: buildWorkIntervalSummary(
				row.PrecedingWorkCount,
				row.PrecedingProgressNoteCount,
				row.PrecedingReasoningCount,
				row.PrecedingEventCount,
				row.PrecedingFirstCommitIndex,
				row.PrecedingFirstPartIndex,
				row.PrecedingFirstCreatedAt,
				row.PrecedingLastCommitIndex,
				row.PrecedingLastPartIndex,
				row.PrecedingLastCreatedAt,
			),
		}
	}
	return entries, nil
}

func decodeTopLevelBeforeRows(rows []sqlcgen.ListTopLevelIndexBeforeRow, limit int32) ([]TopLevelIndexEntry, bool, error) {
	trimmed, hasMore := trimLeadingSentinel(rows, limit)
	entries := make([]TopLevelIndexEntry, len(trimmed))
	for i, row := range trimmed {
		rec, err := decodeCommitRow(sqlcgen.AgentSessionCommit{
			ID:             row.ID,
			TenantID:       row.TenantID,
			AgentSessionID: row.AgentSessionID,
			CommitIndex:    row.CommitIndex,
			PartIndex:      row.PartIndex,
			CommitType:     row.CommitType,
			Payload:        row.Payload,
			SourceEventID:  row.SourceEventID,
			CreatedAt:      row.CreatedAt,
		})
		if err != nil {
			return nil, false, err
		}
		entries[i] = TopLevelIndexEntry{
			Record: rec,
			PrecedingWork: buildWorkIntervalSummary(
				row.PrecedingWorkCount,
				row.PrecedingProgressNoteCount,
				row.PrecedingReasoningCount,
				row.PrecedingEventCount,
				row.PrecedingFirstCommitIndex,
				row.PrecedingFirstPartIndex,
				row.PrecedingFirstCreatedAt,
				row.PrecedingLastCommitIndex,
				row.PrecedingLastPartIndex,
				row.PrecedingLastCreatedAt,
			),
		}
	}
	return entries, hasMore, nil
}

func buildWorkIntervalSummary(
	workCount, progressNoteCount, reasoningCount, eventCount int64,
	firstCI int64, firstPI int32, firstCreatedAt time.Time,
	lastCI int64, lastPI int32, lastCreatedAt time.Time,
) WorkIntervalSummary {
	if workCount == 0 && progressNoteCount == 0 && reasoningCount == 0 && eventCount == 0 {
		return WorkIntervalSummary{}
	}
	summary := WorkIntervalSummary{
		WorkCount:         workCount,
		ProgressNoteCount: progressNoteCount,
		ReasoningCount:    reasoningCount,
		EventCount:        eventCount,
	}
	if firstCI > 0 && firstPI >= 0 {
		summary.FirstPos = &public.CommitPos{CommitIndex: firstCI, PartIndex: firstPI}
		if !firstCreatedAt.IsZero() {
			utc := firstCreatedAt.UTC()
			summary.FirstCreatedAt = &utc
		}
	}
	if lastCI > 0 && lastPI >= 0 {
		summary.LastPos = &public.CommitPos{CommitIndex: lastCI, PartIndex: lastPI}
		if !lastCreatedAt.IsZero() {
			utc := lastCreatedAt.UTC()
			summary.LastCreatedAt = &utc
		}
	}
	return summary
}

func trimLeadingSentinel[R any](rows []R, limit int32) ([]R, bool) {
	if len(rows) > int(limit) {
		return rows[1:], true
	}
	return rows, false
}

func conversationUUID(id *uuid.UUID) uuid.UUID {
	if id == nil {
		return uuid.Nil()
	}
	return *id
}

func sessionFromModel(m sqlcgen.AgentSession, headCommitIndex, mainTrackCommitIndex int64) domain.Session {
	var nextAwait *time.Time
	if m.NextAwaitTimeoutAt != nil && !m.NextAwaitTimeoutAt.IsZero() {
		utc := m.NextAwaitTimeoutAt.UTC()
		nextAwait = &utc
	}
	sessionType := domain.SessionType(m.SessionType)
	if sessionType == "" {
		sessionType = domain.SessionTypeRoot
	}
	return domain.Session{
		ID:                     public.SessionIDFromUUID(m.ID),
		TenantID:               m.TenantID,
		RevertClock:            m.RevertClock,
		TurnClock:              m.TurnClock,
		TurnOpen:               m.TurnOpen,
		HeadCommitIndex:        headCommitIndex,
		MainTrackCommitIndex:   mainTrackCommitIndex,
		NextAwaitTimeoutAt:     nextAwait,
		SystemOriginTurnClock:  cloneInt64Ptr(m.SystemOriginTurnClock),
		CommitSeq:              m.CommitSeq,
		CompletionSeq:          m.CompletionSeq,
		CompletionResetPending: m.CompletionResetPending,
		SessionType:            sessionType,
		ParentSessionID:        sessionIDPtrFromUUIDPtr(m.ParentSessionID),
		RootSessionID:          sessionIDPtrFromUUIDPtr(m.RootSessionID),
		Title:                  m.Title,
		ConversationID:         conversationUUID(m.ConversationID),
		CreatedAt:              m.CreatedAt.UTC(),
		UpdatedAt:              m.UpdatedAt.UTC(),
	}
}

func sessionFromGetRow(row sqlcgen.GetSessionRow) domain.Session {
	return sessionFromModel(sqlcgen.AgentSession{
		ID:                     row.ID,
		TenantID:               row.TenantID,
		RevertClock:            row.RevertClock,
		TurnClock:              row.TurnClock,
		TurnOpen:               row.TurnOpen,
		NextAwaitTimeoutAt:     row.NextAwaitTimeoutAt,
		SystemOriginTurnClock:  row.SystemOriginTurnClock,
		CommitSeq:              row.CommitSeq,
		CompletionSeq:          row.CompletionSeq,
		CompletionResetPending: row.CompletionResetPending,
		SessionType:            row.SessionType,
		ParentSessionID:        row.ParentSessionID,
		RootSessionID:          row.RootSessionID,
		Title:                  row.Title,
		ConversationID:         row.ConversationID,
		CreatedAt:              row.CreatedAt,
		UpdatedAt:              row.UpdatedAt,
	}, row.HeadCommitIndex, row.MainTrackCommitIndex)
}

func cloneUUIDPtr(v *uuid.UUID) *uuid.UUID {
	if v == nil || *v == uuid.Nil() {
		return nil
	}
	c := *v
	return &c
}

func sessionIDPtrFromUUIDPtr(v *uuid.UUID) *public.SessionID {
	if v == nil || *v == uuid.Nil() {
		return nil
	}
	sid := public.SessionIDFromUUID(*v)
	return &sid
}

func validateTurnOpenMode(mode TurnOpenMode) error {
	switch mode {
	case TurnOpenModeUser, TurnOpenModeSystemStart, TurnOpenModeSystemTakeover:
		return nil
	default:
		return invalidField("turn_open_mode", apperr.ViolationInvalidEnum, "unknown turn_open_mode")
	}
}

func cloneInt64Ptr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func equalInt64Ptr(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func commitTypesToStrings(types []domain.CommitType) []string {
	out := make([]string, len(types))
	for i, ct := range types {
		out[i] = string(ct)
	}
	return out
}

func expandedCommitTypesToStrings(types []domain.CommitType) []string {
	return commitTypesToStrings(domain.ExpandCommitTypes(types))
}

func resolveTimestamp(now time.Time) time.Time {
	if now.IsZero() {
		return time.Now().UTC().Truncate(time.Microsecond)
	}
	return now.UTC().Truncate(time.Microsecond)
}

func invalidField(field, reason, desc string) error {
	return apperr.FieldError(public.CodeInvalidInput, "invalid agentcore input", field, reason, desc)
}

func isPGCode(err error, codes ...string) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok {
		return false
	}
	return slices.Contains(codes, pgErr.Code)
}
