package store

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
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

const (
	completionSnapshotError        = "failed to load completion state snapshot"
	completionSourcePrefix         = "completion:"
	subagentCompletionSourcePrefix = "subagent_completed:"
)

type effectiveCompletion struct {
	Terminal domain.CommitRecord
	SourceID string
	Outcome  domain.CompletionOutcome
}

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

// formatCompletionSourceID builds the canonical occurrence identity shared by
// completion intents and parent subagent completion notifications.
func formatCompletionSourceID(sessionID public.SessionID, revertClock int64, terminalRecordID domain.CommitID) string {
	return fmt.Sprintf("%s%s:%d:%s", completionSourcePrefix, sessionID.String(), revertClock, terminalRecordID.String())
}

// SubagentNotificationSourceIDFromCompletion derives the durable parent notification
// key from a canonical completion occurrence source ID.
func SubagentNotificationSourceIDFromCompletion(completionSourceID string) (string, bool) {
	sessionID, revertClock, termID, ok := ParseCompletionSourceID(completionSourceID)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("%s%s:%d:%s", subagentCompletionSourcePrefix, sessionID.String(), revertClock, termID.String()), true
}

// CompletionSourceIDFromSubagentNotification maps a parent notification key back to
// its canonical completion occurrence source ID after strict structure validation.
func CompletionSourceIDFromSubagentNotification(notifSourceID string) (string, bool) {
	rest, ok := strings.CutPrefix(notifSourceID, subagentCompletionSourcePrefix)
	if !ok || rest == "" {
		return "", false
	}
	candidate := completionSourcePrefix + rest
	if _, _, _, valid := ParseCompletionSourceID(candidate); !valid {
		return "", false
	}
	return candidate, true
}

// ParseCompletionSourceID strictly parses "completion:<session_id>:<revert_clock>:<terminal_record_id>".
func ParseCompletionSourceID(sourceID string) (public.SessionID, int64, domain.CommitID, bool) {
	rest, ok := strings.CutPrefix(sourceID, completionSourcePrefix)
	if !ok || rest == "" {
		return public.SessionID{}, 0, domain.CommitID{}, false
	}
	parts := strings.Split(rest, ":")
	if len(parts) != 3 {
		return public.SessionID{}, 0, domain.CommitID{}, false
	}
	sid, err := public.ParseSessionID(parts[0])
	if err != nil {
		return public.SessionID{}, 0, domain.CommitID{}, false
	}
	clock, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || clock < 0 || strconv.FormatInt(clock, 10) != parts[1] {
		return public.SessionID{}, 0, domain.CommitID{}, false
	}
	termID, err := domain.ParseCommitID(parts[2])
	if err != nil {
		return public.SessionID{}, 0, domain.CommitID{}, false
	}
	return sid, clock, termID, true
}

// ResetsCompletion reports whether session carries an unpublished completion transition
// awaiting turn close or reconciliation.
func (s *Store) ResetsCompletion(session domain.Session) bool {
	return session.CompletionResetPending
}

// OwesOpenCompletion reports whether an open session baseline holds a deferred
// terminal commit waiting for turn close settlement.
func (s *Store) OwesOpenCompletion(b SessionBaseline) bool {
	return b.TurnOpen && b.CompletionResetPending
}

// IsEffectiveCompletion checks whether (revertClock, termID) is still the child
// session's active effective terminal commit. It returns reverted=true when the
// session is missing or has moved to a different revert clock.
func (s *Store) IsEffectiveCompletion(
	ctx context.Context,
	r db.Reader,
	tenantID uuid.UUID,
	sessionID public.SessionID,
	revertClock int64,
	termID domain.CommitID,
) (bool, bool, error) {
	child, err := s.GetSession(ctx, r, tenantID, sessionID)
	if err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == public.CodeSessionNotFound {
			return false, true, nil
		}
		return false, false, err
	}
	if child.RevertClock != revertClock {
		return false, true, nil
	}
	_, termRow, err := s.loadLockedProjection(ctx, raw.UnwrapReader(r), tenantID, sessionID, child.HeadCommitIndex, completionSnapshotError)
	if err != nil {
		return false, false, err
	}
	return termRow != nil && domain.CommitIDFromUUID(termRow.ID) == termID, false, nil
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
		return 0, wrapStoreErr(ctx, err, "failed to count pending completion intents")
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
		return wrapStoreErr(ctx, err, "failed to read primary completion watermarks")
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
	return scanSessionPage(
		ctx, r, after, limit,
		"watermark cursor requires tenant_id and session_id",
		"failed to list acknowledged completion watermarks",
		func(ctx context.Context, conn raw.DBTX, lim int32) ([]sqlcgen.ListAckedCompletionWatermarksFirstRow, error) {
			return s.q.ListAckedCompletionWatermarksFirst(ctx, conn, lim)
		},
		func(ctx context.Context, conn raw.DBTX, after SessionRef, lim int32) ([]sqlcgen.ListAckedCompletionWatermarksAfterRow, error) {
			return s.q.ListAckedCompletionWatermarksAfter(ctx, conn, sqlcgen.ListAckedCompletionWatermarksAfterParams{
				AfterTenantID: after.TenantID,
				AfterID:       after.SessionID.UUID(),
				PageLimit:     lim,
			})
		},
		func(row sqlcgen.ListAckedCompletionWatermarksFirstRow) (AckedCompletionWatermark, SessionRef) {
			wm := AckedCompletionWatermark{
				TenantID:    row.TenantID,
				SessionID:   public.SessionIDFromUUID(row.ID),
				MinAckedSeq: row.MinAckedSeq,
			}
			return wm, SessionRef{TenantID: wm.TenantID, SessionID: wm.SessionID}
		},
		func(row sqlcgen.ListAckedCompletionWatermarksAfterRow) (AckedCompletionWatermark, SessionRef) {
			wm := AckedCompletionWatermark{
				TenantID:    row.TenantID,
				SessionID:   public.SessionIDFromUUID(row.ID),
				MinAckedSeq: row.MinAckedSeq,
			}
			return wm, SessionRef{TenantID: wm.TenantID, SessionID: wm.SessionID}
		},
	)
}

// RecordedControlSources checks steering inputs and control receipts together
// without loading message bodies, tool results or attachments.
func (s *Store) RecordedControlSources(ctx context.Context, r db.Reader, tenantID uuid.UUID, sessionID public.SessionID, sources []string) (map[string]bool, error) {
	if err := validateTenantAndSession(tenantID, sessionID); err != nil {
		return nil, err
	}
	rows, err := s.q.GetCommitsBySourceEventIDs(ctx, raw.UnwrapReader(r), sqlcgen.GetCommitsBySourceEventIDsParams{
		TenantID: tenantID, AgentSessionID: sessionID.UUID(), SourceEventIds: sources,
	})
	if err != nil {
		return nil, wrapStoreErr(ctx, err, "failed to check admitted control sources")
	}
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		seen[*row.SourceEventID] = true
	}
	return seen, nil
}

// ReconcilePendingCompletionReset repairs the watermark after an events outage.
// An open terminal head can still be superseded. Only its closing transaction
// may publish it and notify the parent.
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
	prevSeq := locked.Session.CompletionSeq
	if err = s.syncCompletionLocked(ctx, tx, &locked.Session, nil, resolvedNow); err != nil {
		return 0, false, err
	}
	if locked.Session.CompletionResetPending {
		return locked.Session.CompletionSeq, false, ErrProjectionBehind
	}
	return locked.Session.CompletionSeq, locked.Session.CompletionSeq > prevSeq, nil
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
		return domain.CompletionIntent{}, false, wrapStoreErr(ctx, err, "failed to load earliest completion intent")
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
		return false, wrapStoreErr(ctx, err, "failed to acknowledge completion intent")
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
		return pendingIntentPage(ctx, rows, limit, queryErr)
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
	return pendingIntentPage(ctx, rows, limit, err)
}

func pendingIntentPage[R sqlcgen.ListPendingCompletionIntentsFirstRow | sqlcgen.ListPendingCompletionIntentsAfterRow](
	ctx context.Context, rows []R, limit int32, err error,
) ([]PendingCompletionIntentRef, *CompletionIntentCursor, error) {
	if err != nil {
		return nil, nil, wrapStoreErr(ctx, err, "failed to scan pending completion intents")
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
		return domain.CompletionIntent{}, wrapStoreErr(ctx, err, "failed to increment session completion_seq")
	}
	args.Seq = seq
	row, err := s.q.InsertCompletionIntent(ctx, conn, args)
	if err != nil {
		return domain.CompletionIntent{}, wrapStoreErr(ctx, err, "failed to insert session completion intent")
	}
	session.CompletionSeq = seq
	session.CompletionResetPending = false
	return completionIntentFromModel(row), nil
}

func (s *Store) tracksCompletion(session *domain.Session) bool {
	return s.completionIntentsEnabled || (session.CompletionSeq > 0 && !session.CompletionResetPending)
}

func (s *Store) markCompletionResetPendingLocked(ctx context.Context, conn raw.DBTX, session *domain.Session, now time.Time) error {
	if session.CompletionResetPending {
		return nil
	}
	if err := s.q.MarkSessionCompletionResetPending(ctx, conn, sqlcgen.MarkSessionCompletionResetPendingParams{
		Now:      now,
		TenantID: session.TenantID,
		ID:       session.ID.UUID(),
	}); err != nil {
		return wrapStoreErr(ctx, err, "failed to mark session completion_reset_pending")
	}
	session.CompletionResetPending = true
	return nil
}

func (s *Store) clearCompletionResetPendingLocked(ctx context.Context, conn raw.DBTX, session *domain.Session, now time.Time) error {
	if !session.CompletionResetPending {
		return nil
	}
	if err := s.q.ClearSessionCompletionResetPending(ctx, conn, sqlcgen.ClearSessionCompletionResetPendingParams{
		Now:      now,
		TenantID: session.TenantID,
		ID:       session.ID.UUID(),
	}); err != nil {
		return wrapStoreErr(ctx, err, "failed to clear session completion_reset_pending")
	}
	session.CompletionResetPending = false
	return nil
}

// deferOpenTerminalCompletionLocked marks an open turn's terminal commit as pending
// publication until turn close resolves whether that terminal remains authoritative.
func (s *Store) deferOpenTerminalCompletionLocked(
	ctx context.Context,
	conn raw.DBTX,
	session *domain.Session,
	terminal bool,
	closeTurn bool,
	now time.Time,
) (bool, error) {
	if !terminal || closeTurn || !session.TurnOpen {
		return false, nil
	}
	if err := s.markCompletionResetPendingLocked(ctx, conn, session, now); err != nil {
		return false, err
	}
	return true, nil
}

// settleClosedCompletionLocked settles a deferred completion when an open turn closes.
// It publishes completion intents when the events database is enabled and records the
// parent subagent notification whenever the closing turn's terminal remains authoritative.
func (s *Store) settleClosedCompletionLocked(
	ctx context.Context,
	tx db.Tx,
	session *domain.Session,
	now time.Time,
) error {
	conn := raw.UnwrapTx(tx)
	_, termRow, err := s.loadLockedProjection(ctx, conn, session.TenantID, session.ID, session.HeadCommitIndex, completionSnapshotError)
	if err != nil {
		return err
	}
	if termRow == nil {
		if session.CompletionSeq == 0 {
			return s.clearCompletionResetPendingLocked(ctx, conn, session, now)
		}
		if !s.completionIntentsEnabled {
			return nil
		}
		intents, writeErr := s.writeCompletionLocked(ctx, conn, session, true, nil, now)
		if writeErr != nil || len(intents) == 0 {
			return writeErr
		}
		return s.triggerCompletionRelayTx(ctx, tx, session.TenantID, session.ID)
	}
	termRec, err := s.decodeTerminalSnapshotRow(*session, *termRow)
	if err != nil {
		return err
	}
	if s.completionIntentsEnabled {
		intents, writeErr := s.writeCompletionLocked(ctx, conn, session, session.CompletionSeq > 0, &termRec, now)
		if writeErr != nil {
			return writeErr
		}
		if len(intents) > 0 {
			if err := s.triggerCompletionRelayTx(ctx, tx, session.TenantID, session.ID); err != nil {
				return err
			}
		}
	}
	if termRec.CommitIndex != session.MainTrackCommitIndex {
		return nil
	}
	return s.finalizeClosedCompletionTx(ctx, tx, *session, termRec, nil, session.ParentSessionID != nil, now)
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
		if err := s.markCompletionResetPendingLocked(ctx, conn, session, now); err != nil {
			return nil, err
		}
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

// restartsCompletionCycle reports whether payload makes a completed session run
// again, so its next completion needs a preceding reset.
func restartsCompletionCycle(payload domain.CommitPayload) bool {
	switch p := payload.(type) {
	case domain.ResumePayload:
		return p.Reason != domain.ResumeReasonRecovery
	case domain.ExecutionUpdatedPayload:
		return true
	default:
		return payload.CommitType().IsIndexEventSteer()
	}
}

func classifyBatchCompletionTransition(records []domain.CommitRecord) (*domain.CommitRecord, bool, bool) {
	var (
		termRec       *domain.CommitRecord
		restartsCycle bool
		hasCompaction bool
	)
	for i := range records {
		rec := &records[i]
		switch rec.Payload.(type) {
		case domain.CompletedSuccessPayload, domain.CompletedFailurePayload:
			termRec = rec
		default:
			if restartsCompletionCycle(rec.Payload) {
				restartsCycle = true
			} else if rec.CommitType == domain.CommitTypeCompactionPoint {
				hasCompaction = true
			}
		}
	}
	return termRec, restartsCycle, hasCompaction
}

func (s *Store) decodeTerminalSnapshotRow(session domain.Session, row sqlcgen.GetStateSnapshotRow) (domain.CommitRecord, error) {
	return decodeCommitRow(sqlcgen.AgentSessionCommit{
		ID: row.ID, TenantID: session.TenantID, AgentSessionID: session.ID.UUID(),
		CommitIndex: row.CommitIndex, PartIndex: row.PartIndex,
		CommitType: row.CommitType, Payload: row.Payload,
	})
}

func (s *Store) syncCompletionLocked(
	ctx context.Context,
	tx db.Tx,
	session *domain.Session,
	prior *sqlcgen.GetStateSnapshotRow,
	now time.Time,
) error {
	conn := raw.UnwrapTx(tx)
	_, current, err := s.loadLockedProjection(ctx, conn, session.TenantID, session.ID, session.HeadCommitIndex, completionSnapshotError)
	if err != nil {
		return err
	}
	if !s.tracksCompletion(session) && current == nil {
		return nil
	}
	if !session.CompletionResetPending && (prior == current || (prior != nil && current != nil && prior.ID == current.ID)) {
		return nil
	}
	if current != nil && session.TurnOpen {
		return s.markCompletionResetPendingLocked(ctx, conn, session, now)
	}
	if current == nil && session.CompletionSeq == 0 {
		return s.clearCompletionResetPendingLocked(ctx, conn, session, now)
	}
	return s.emitSyncedCompletionLocked(ctx, tx, session, prior != nil, current, now)
}

func (s *Store) emitSyncedCompletionLocked(
	ctx context.Context,
	tx db.Tx,
	session *domain.Session,
	hadPrior bool,
	current *sqlcgen.GetStateSnapshotRow,
	now time.Time,
) error {
	var terminal *domain.CommitRecord
	if s.completionIntentsEnabled && current != nil {
		rec, err := s.decodeTerminalSnapshotRow(*session, *current)
		if err != nil {
			return err
		}
		terminal = &rec
	}
	reset := hadPrior || (session.CompletionResetPending && session.CompletionSeq > 0)
	intents, err := s.writeCompletionLocked(ctx, raw.UnwrapTx(tx), session, reset, terminal, now)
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
		return domain.AgentState{}, nil, wrapStoreErr(ctx, err, readFailure)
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
		switch p.(type) {
		case domain.CompletedSuccessPayload, domain.CompletedFailurePayload:
			return true
		default:
			if restartsCompletionCycle(p) {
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
	srcID := formatCompletionSourceID(sessionID, revertClock, rec.ID)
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
