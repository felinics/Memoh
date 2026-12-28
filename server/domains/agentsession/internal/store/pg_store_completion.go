package store

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const completionSnapshotError = "failed to load completion state snapshot"

// CompletionIntentCursor identifies a strict keyset position on idx_agent_session_completion_intents_created.
type CompletionIntentCursor struct {
	CreatedAt time.Time
	TenantID  uuid.UUID
	SessionID public.SessionID
	Seq       int64
}

// PendingCompletionIntentRef holds metadata-only identity of an unacknowledged primary completion intent
// discovered under role_system_ro (never carrying immutable_result or source_event_id).
type PendingCompletionIntentRef struct {
	TenantID  uuid.UUID
	SessionID public.SessionID
	Seq       int64
	Operation domain.CompletionOperation
	CreatedAt time.Time
}

// ScanPendingCompletionIntentsParams configures a bounded cross-tenant sweep under role_system_ro.
type ScanPendingCompletionIntentsParams struct {
	Cutoff time.Time
	After  *CompletionIntentCursor
	Limit  int32
}

// AckedCompletionWatermark gives the acknowledged prefix, possibly zero, of a positive session sequence.
type AckedCompletionWatermark struct {
	TenantID    uuid.UUID
	SessionID   public.SessionID
	MinAckedSeq int64
}

// AppliedCompletionWatermark is a positive completion sequence in the events database.
type AppliedCompletionWatermark struct {
	TenantID   uuid.UUID
	SessionID  public.SessionID
	AppliedSeq int64
}

func (s *Store) triggerCompletionRelayTx(ctx context.Context, tx db.Tx, tenantID uuid.UUID, sessionID public.SessionID) error {
	if s == nil || s.completionRelayTrigger == nil {
		return nil
	}
	return s.completionRelayTrigger(ctx, tx, tenantID, sessionID)
}

// CountPendingCompletionIntents returns the total number of unacknowledged primary completion
// intents under role_system_ro.
func (s *Store) CountPendingCompletionIntents(ctx context.Context, r db.GlobalReader) (int64, error) {
	conn := raw.UnwrapActiveGlobalTx(r)
	count, err := s.q.CountPendingCompletionIntents(ctx, conn)
	if err != nil {
		return 0, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to count pending completion intents")
	}
	return count, nil
}

// CheckAppliedCompletionWatermarks checks a page of positive event watermarks against a fresh primary snapshot.
func (s *Store) CheckAppliedCompletionWatermarks(ctx context.Context, r db.GlobalReader, page []AppliedCompletionWatermark) error {
	params := sqlcgen.GetAheadCompletionWatermarkParams{
		TenantIds:   make([]uuid.UUID, len(page)),
		SessionIds:  make([]uuid.UUID, len(page)),
		AppliedSeqs: make([]int64, len(page)),
	}
	for i, item := range page {
		params.TenantIds[i], params.SessionIds[i], params.AppliedSeqs[i] = item.TenantID, item.SessionID.UUID(), item.AppliedSeq
	}
	row, err := s.q.GetAheadCompletionWatermark(ctx, raw.UnwrapActiveGlobalTx(r), params)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to read primary completion watermarks")
	}
	return fmt.Errorf("events database is ahead of primary completion watermark: tenant=%s session=%s applied_seq=%d primary_completion_seq=%d",
		row.TenantID, public.SessionIDFromUUID(row.SessionID), row.AppliedSeq, row.PrimarySeq)
}

// ScanAckedCompletionWatermarks reads the acknowledged prefixes for one page of positive session sequences.
func (s *Store) ScanAckedCompletionWatermarks(
	ctx context.Context,
	r db.GlobalReader,
	after *SessionRef,
	limit int32,
) ([]AckedCompletionWatermark, *SessionRef, error) {
	lim, err := normalizeAwaitScanLimit(limit)
	if err != nil {
		return nil, nil, err
	}
	conn := raw.UnwrapActiveGlobalTx(r)
	if after == nil {
		rows, queryErr := s.q.ListAckedCompletionWatermarksFirst(ctx, conn, lim+1)
		return ackedWatermarkPage(rows, lim, queryErr)
	}
	if after.TenantID == uuid.Nil() || after.SessionID.IsZero() {
		return nil, nil, invalidField("after", apperr.ViolationInvalidFormat, "watermark cursor requires tenant_id and session_id")
	}
	rows, err := s.q.ListAckedCompletionWatermarksAfter(ctx, conn, sqlcgen.ListAckedCompletionWatermarksAfterParams{
		AfterTenantID: after.TenantID,
		AfterID:       after.SessionID.UUID(),
		PageLimit:     lim + 1,
	})
	return ackedWatermarkPage(rows, lim, err)
}

func ackedWatermarkPage[R sqlcgen.ListAckedCompletionWatermarksFirstRow | sqlcgen.ListAckedCompletionWatermarksAfterRow](
	rows []R, limit int32, err error,
) ([]AckedCompletionWatermark, *SessionRef, error) {
	if err != nil {
		return nil, nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to list acknowledged completion watermarks")
	}
	out := make([]AckedCompletionWatermark, min(len(rows), int(limit)))
	for i := range out {
		row := sqlcgen.ListAckedCompletionWatermarksFirstRow(rows[i])
		out[i] = AckedCompletionWatermark{
			TenantID:    row.TenantID,
			SessionID:   public.SessionIDFromUUID(row.ID),
			MinAckedSeq: row.MinAckedSeq,
		}
	}
	var next *SessionRef
	if len(rows) > len(out) {
		last := out[len(out)-1]
		next = &SessionRef{TenantID: last.TenantID, SessionID: last.SessionID}
	}
	return out, next, nil
}

// ReconcilePendingCompletionReset atomically materializes reconciling completion intents for a
// session whose completion state changed while the dedicated events database was disabled.
// Under FOR UPDATE it emits Reset(seq+1) (and Complete(seq+2) if the session is currently terminal),
// clears completion_reset_pending, and triggers the transactional completion relay job.
func (s *Store) ReconcilePendingCompletionReset(
	ctx context.Context,
	tx db.Tx,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	now time.Time,
) (int64, bool, error) {
	if err := validateTenantAndSession(tenantID, sessionID); err != nil {
		return 0, false, err
	}
	if !s.completionIntentsEnabled {
		return 0, false, apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "completion intents are disabled")
	}
	conn := raw.UnwrapTx(tx)
	resolvedNow := resolveTimestamp(now)
	locked, err := s.lockSessionForWrite(ctx, conn, tenantID, sessionID)
	if err != nil {
		return 0, false, err
	}
	if !locked.Session.CompletionResetPending {
		return locked.Session.CompletionSeq, false, nil
	}
	if locked.Session.CompletionSeq == 0 {
		if clrErr := s.q.ClearSessionCompletionResetPending(ctx, conn, sqlcgen.ClearSessionCompletionResetPendingParams{
			Now:      resolvedNow,
			TenantID: tenantID,
			ID:       sessionID.UUID(),
		}); clrErr != nil {
			return 0, false, apperr.Wrap(clrErr, apperr.KindInternal, public.CodeStoreFailed, "failed to clear stale completion_reset_pending flag")
		}
		return 0, false, nil
	}

	if err = s.syncCompletionLocked(ctx, tx, &locked.Session, nil, resolvedNow); err != nil {
		return 0, false, err
	}
	return locked.Session.CompletionSeq, true, nil
}

// GetEarliestCompletionIntent loads the lowest-seq unacknowledged lifecycle intent for one session.
func (s *Store) GetEarliestCompletionIntent(
	ctx context.Context,
	r db.Reader,
	tenantID uuid.UUID,
	sessionID public.SessionID,
) (domain.CompletionIntent, bool, error) {
	if err := validateTenantAndSession(tenantID, sessionID); err != nil {
		return domain.CompletionIntent{}, false, err
	}
	row, err := s.q.GetEarliestCompletionIntent(ctx, raw.UnwrapReader(r), sqlcgen.GetEarliestCompletionIntentParams{
		TenantID:  tenantID,
		SessionID: sessionID.UUID(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.CompletionIntent{}, false, nil
	}
	if err != nil {
		return domain.CompletionIntent{}, false, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to load earliest completion intent")
	}
	return completionIntentFromModel(row), true, nil
}

// AckCompletionIntent deletes the exact (tenant_id, session_id, seq) intent after it has been
// durably applied to the dedicated events database.
func (s *Store) AckCompletionIntent(
	ctx context.Context,
	tx db.Tx,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	seq int64,
) (bool, error) {
	if err := validateTenantAndSession(tenantID, sessionID); err != nil {
		return false, err
	}
	if seq <= 0 {
		return false, invalidField("seq", apperr.ViolationMinValue, "completion intent seq must be positive")
	}
	deleted, err := s.q.AckCompletionIntent(ctx, raw.UnwrapTx(tx), sqlcgen.AckCompletionIntentParams{
		TenantID:  tenantID,
		SessionID: sessionID.UUID(),
		Seq:       seq,
	})
	if err != nil {
		return false, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to acknowledge completion intent")
	}
	return deleted > 0, nil
}

// ScanPendingCompletionIntents reads one bounded keyset page of unacknowledged completion intent
// references via WithinSystemRead under role_system_ro without reading immutable_result.
func (s *Store) ScanPendingCompletionIntents(
	ctx context.Context,
	r db.GlobalReader,
	params ScanPendingCompletionIntentsParams,
) ([]PendingCompletionIntentRef, *CompletionIntentCursor, error) {
	limit, err := normalizeAwaitScanLimit(params.Limit)
	if err != nil {
		return nil, nil, err
	}
	cutoff := resolveTimestamp(params.Cutoff)
	conn := raw.UnwrapActiveGlobalTx(r)

	after := params.After
	if after == nil {
		rows, queryErr := s.q.ListPendingCompletionIntentsFirst(ctx, conn, sqlcgen.ListPendingCompletionIntentsFirstParams{
			Cutoff:    cutoff,
			PageLimit: limit + 1,
		})
		return pendingIntentPage(rows, limit, queryErr)
	}
	if after.CreatedAt.IsZero() || after.TenantID == uuid.Nil() || after.SessionID.IsZero() || after.Seq <= 0 {
		return nil, nil, invalidField("after", apperr.ViolationInvalidFormat, "completion intent cursor requires created_at, tenant_id, session_id, and positive seq")
	}
	rows, err := s.q.ListPendingCompletionIntentsAfter(ctx, conn, sqlcgen.ListPendingCompletionIntentsAfterParams{
		Cutoff:         cutoff,
		AfterCreatedAt: after.CreatedAt.UTC(),
		AfterTenantID:  after.TenantID,
		AfterSessionID: after.SessionID.UUID(),
		AfterSeq:       after.Seq,
		PageLimit:      limit + 1,
	})
	return pendingIntentPage(rows, limit, err)
}

func pendingIntentPage[R sqlcgen.ListPendingCompletionIntentsFirstRow | sqlcgen.ListPendingCompletionIntentsAfterRow](
	rows []R, limit int32, err error,
) ([]PendingCompletionIntentRef, *CompletionIntentCursor, error) {
	if err != nil {
		return nil, nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to scan pending completion intents")
	}
	out := make([]PendingCompletionIntentRef, min(len(rows), int(limit)))
	for i := range out {
		row := sqlcgen.ListPendingCompletionIntentsFirstRow(rows[i])
		out[i] = PendingCompletionIntentRef{
			TenantID:  row.TenantID,
			SessionID: public.SessionIDFromUUID(row.SessionID),
			Seq:       row.Seq,
			Operation: domain.CompletionOperation(row.Operation),
			CreatedAt: row.CreatedAt.UTC(),
		}
	}
	var next *CompletionIntentCursor
	if len(rows) > len(out) {
		last := out[len(out)-1]
		next = &CompletionIntentCursor{CreatedAt: last.CreatedAt, TenantID: last.TenantID, SessionID: last.SessionID, Seq: last.Seq}
	}
	return out, next, nil
}

// A nil terminal writes a reset. Only a persisted terminal record can supply
// a completion's source and result.
func (s *Store) appendCompletionIntentLocked(
	ctx context.Context,
	conn raw.DBTX,
	session *domain.Session,
	terminal *domain.CommitRecord,
	now time.Time,
) (domain.CompletionIntent, error) {
	args := sqlcgen.InsertCompletionIntentParams{
		TenantID:  session.TenantID,
		SessionID: session.ID.UUID(),
		Operation: string(domain.CompletionOpReset),
	}
	if terminal != nil {
		source, payload, err := buildCompletionPayloadFromRecord(session.ID, session.RevertClock, *terminal)
		if err != nil {
			return domain.CompletionIntent{}, err
		}
		args.Operation = string(domain.CompletionOpComplete)
		args.SourceEventID = &source
		args.ImmutableResult, err = domain.NormalizeEventPayload(payload)
		if err != nil {
			return domain.CompletionIntent{}, invalidField("immutable_result", apperr.ViolationInvalidFormat, "complete intent requires valid non-null JSON immutable_result")
		}
	}

	seq, err := s.q.IncrementSessionCompletionSeq(ctx, conn, sqlcgen.IncrementSessionCompletionSeqParams{
		Now:      now,
		TenantID: session.TenantID,
		ID:       session.ID.UUID(),
	})
	if err != nil {
		return domain.CompletionIntent{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to increment session completion_seq")
	}
	args.Seq = seq
	row, err := s.q.InsertCompletionIntent(ctx, conn, args)
	if err != nil {
		return domain.CompletionIntent{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to insert session completion intent")
	}
	session.CompletionSeq = seq
	session.CompletionResetPending = false
	return completionIntentFromModel(row), nil
}

func (s *Store) tracksCompletion(session *domain.Session) bool {
	return s.completionIntentsEnabled || (session.CompletionSeq > 0 && !session.CompletionResetPending)
}

// Append, revert and re-enable all make the same transition: an optional
// reset followed by an optional terminal result, in the session transaction.
func (s *Store) writeCompletionLocked(
	ctx context.Context,
	conn raw.DBTX,
	session *domain.Session,
	reset bool,
	terminal *domain.CommitRecord,
	now time.Time,
) ([]domain.CompletionIntent, error) {
	if !s.completionIntentsEnabled {
		if err := s.q.MarkSessionCompletionResetPending(ctx, conn, sqlcgen.MarkSessionCompletionResetPendingParams{
			Now:      now,
			TenantID: session.TenantID,
			ID:       session.ID.UUID(),
		}); err != nil {
			return nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to mark session completion_reset_pending")
		}
		session.CompletionResetPending = true
		return nil, nil
	}
	var intents []domain.CompletionIntent
	if reset {
		intent, err := s.appendCompletionIntentLocked(ctx, conn, session, nil, now)
		if err != nil {
			return nil, err
		}
		intents = append(intents, intent)
	}
	if terminal != nil {
		intent, err := s.appendCompletionIntentLocked(ctx, conn, session, terminal, now)
		if err != nil {
			return nil, err
		}
		intents = append(intents, intent)
	}
	return intents, nil
}

func classifyBatchCompletionTransition(records []domain.CommitRecord) (*domain.CommitRecord, bool, bool) {
	var (
		termRec       *domain.CommitRecord
		restartsCycle bool
		hasCompaction bool
	)
	for i := range records {
		rec := &records[i]
		switch p := rec.Payload.(type) {
		case domain.CompletedSuccessPayload, domain.CompletedFailurePayload:
			termRec = rec
		case domain.ResumePayload:
			if p.Reason != domain.ResumeReasonRecovery {
				restartsCycle = true
			}
		default:
			switch rec.CommitType {
			case domain.CommitTypeIndexEventSteer:
				restartsCycle = true
			case domain.CommitTypeCompactionPoint:
				hasCompaction = true
			default:
			}
		}
	}
	return termRec, restartsCycle, hasCompaction
}

func (s *Store) syncCompletionLocked(
	ctx context.Context,
	tx db.Tx,
	session *domain.Session,
	prior *sqlcgen.GetStateSnapshotRow,
	now time.Time,
) error {
	if !s.tracksCompletion(session) {
		return nil
	}
	conn := raw.UnwrapTx(tx)
	_, current, err := s.loadLockedProjection(ctx, conn, session.TenantID, session.ID, session.HeadCommitIndex, completionSnapshotError)
	if err != nil {
		return err
	}
	same := prior == current || (prior != nil && current != nil && prior.ID == current.ID)
	if same && !session.CompletionResetPending {
		return nil
	}
	var terminal *domain.CommitRecord
	if current != nil && s.completionIntentsEnabled {
		rec, decodeErr := decodeCommitRow(sqlcgen.AgentSessionCommit{
			ID: current.ID, TenantID: session.TenantID, AgentSessionID: session.ID.UUID(),
			CommitIndex: current.CommitIndex, PartIndex: current.PartIndex,
			CommitType: current.CommitType, Payload: current.Payload,
		})
		if decodeErr != nil {
			return decodeErr
		}
		terminal = &rec
	}
	intents, err := s.writeCompletionLocked(ctx, conn, session, prior != nil || session.CompletionResetPending, terminal, now)
	if err != nil || len(intents) == 0 {
		return err
	}
	return s.triggerCompletionRelayTx(ctx, tx, session.TenantID, session.ID)
}

// The projected state determines both pending deadlines and whether a
// terminal record in the same snapshot is still authoritative.
func (s *Store) loadLockedProjection(
	ctx context.Context,
	conn raw.DBTX,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	upToCommitIndex int64,
	readFailure string,
) (domain.AgentState, *sqlcgen.GetStateSnapshotRow, error) {
	if upToCommitIndex <= 0 {
		return domain.AgentState{Stage: domain.StateStageEmpty}, nil, nil
	}
	rows, err := s.q.GetStateSnapshot(ctx, conn, sqlcgen.GetStateSnapshotParams{
		TenantID:         tenantID,
		AgentSessionID:   sessionID.UUID(),
		UpToCommitIndex:  upToCommitIndex,
		StateCommitTypes: stateHistoryCommitTypeStrings,
	})
	if err != nil {
		return domain.AgentState{}, nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, readFailure)
	}
	state, err := projectStateSnapshotRows(rows)
	if err != nil {
		return domain.AgentState{}, nil, err
	}
	if state.Stage != domain.StateStageCompletedSuccess && state.Stage != domain.StateStageCompletedFailure {
		return state, nil, nil
	}
	for _, row := range slices.Backward(rows) {
		ct := domain.CommitType(row.CommitType)
		if ct == domain.CommitTypeCompletedSuccess || ct == domain.CommitTypeCompletedFailure {
			return state, &row, nil
		}
	}
	return domain.AgentState{}, nil, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "missing terminal commit for completed state")
}

func batchMayTransitionCompletion(payloads []domain.CommitPayload) bool {
	for _, p := range payloads {
		switch v := p.(type) {
		case domain.CompletedSuccessPayload, domain.CompletedFailurePayload:
			return true
		case domain.ResumePayload:
			if v.Reason != domain.ResumeReasonRecovery {
				return true
			}
		default:
			if p.CommitType() == domain.CommitTypeIndexEventSteer {
				return true
			}
		}
	}
	return false
}

func buildCompletionPayloadFromRecord(
	sessionID public.SessionID,
	revertClock int64,
	rec domain.CommitRecord,
) (string, jsontext.Value, error) {
	srcID := fmt.Sprintf("completion:%s:%d:%s", sessionID.String(), revertClock, rec.ID.String())
	res := domain.CompletionImmutableResult{
		RevertClock: revertClock,
		CommitIndex: rec.CommitIndex,
	}
	switch p := rec.Payload.(type) {
	case domain.CompletedSuccessPayload:
		res.Outcome = domain.CompletionOutcomeSuccess
	case domain.CompletedFailurePayload:
		res.Outcome = domain.CompletionOutcomeFailure
		res.Kind = p.Kind
		res.AbortReason = p.AbortReason
		res.Message = p.Message
	default:
		return "", nil, apperr.New(apperr.KindInternal, public.CodeInvalidPayload, "unexpected non-terminal payload for completion intent")
	}
	rawJSON, err := json.Marshal(res)
	if err != nil {
		return "", nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to marshal completion immutable result")
	}
	return srcID, jsontext.Value(rawJSON), nil
}

func completionIntentFromModel(row sqlcgen.AgentSessionCompletionIntent) domain.CompletionIntent {
	var srcID string
	if row.SourceEventID != nil {
		srcID = *row.SourceEventID
	}
	var res jsontext.Value
	if len(row.ImmutableResult) > 0 {
		res = jsontext.Value(slices.Clone(row.ImmutableResult))
	}
	return domain.CompletionIntent{
		TenantID:        row.TenantID,
		SessionID:       public.SessionIDFromUUID(row.SessionID),
		Seq:             row.Seq,
		Operation:       domain.CompletionOperation(row.Operation),
		SourceEventID:   srcID,
		ImmutableResult: res,
		CreatedAt:       row.CreatedAt.UTC(),
	}
}
