package store

import (
	"context"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const (
	// DefaultAwaitScanLimit bounds one cross-tenant keyset page of due checks.
	DefaultAwaitScanLimit int32 = 128
	// MaxAwaitScanLimit caps cross-tenant scan pages.
	MaxAwaitScanLimit int32 = 1000
)

// A missing snapshot preserves the previous check; an empty one clears it.
// Mixed batches remain discoverable even while ordinary tools prevent parking.
type awaitProjection struct {
	update   bool
	deadline *time.Time
}

// AwaitTimeoutCursor identifies a strict keyset position on idx_agent_sessions_next_await_timeout.
type AwaitTimeoutCursor struct {
	NextAwaitTimeoutAt time.Time
	TenantID           uuid.UUID
	SessionID          public.SessionID
}

// OverdueAwaitSession identifies a candidate, not authority to wake or settle a wait.
type OverdueAwaitSession struct {
	TenantID           uuid.UUID
	SessionID          public.SessionID
	NextAwaitTimeoutAt time.Time
}

// SessionRef uniquely identifies one tenant-owned AgentSession row.
type SessionRef struct {
	TenantID  uuid.UUID
	SessionID public.SessionID
}

// ScanOverdueAwaitSessionsParams configures one cross-tenant overdue-session scan.
type ScanOverdueAwaitSessionsParams struct {
	Cutoff time.Time
	After  *AwaitTimeoutCursor
	Limit  int32
}

// AwaitClock uses the same primary clock that anchored the pending snapshot.
func (s *Store) AwaitClock(ctx context.Context, r db.Reader) (time.Time, error) {
	now, err := s.q.GetAwaitClock(ctx, raw.UnwrapReader(r))
	if err != nil {
		return time.Time{}, wrapStoreErr(ctx, err, "failed to read await clock")
	}
	return now.UTC(), nil
}

// ScanOverdueAwaitSessions reads open-turn recovery checks and parked deadlines from the same partial index.
func (s *Store) ScanOverdueAwaitSessions(
	ctx context.Context,
	r db.GlobalReader,
	params ScanOverdueAwaitSessionsParams,
) ([]OverdueAwaitSession, *AwaitTimeoutCursor, error) {
	return s.scanAwaitSessions(ctx, r, params.After, params.Limit, new(resolveTimestamp(params.Cutoff)))
}

// LockAwaitCandidate rechecks the index hint after locking the session. An
// unchanged check time can span multiple turns, so callers must use this head.
func (s *Store) LockAwaitCandidate(ctx context.Context, tx db.Tx, candidate OverdueAwaitSession) (domain.Session, bool, error) {
	locked, err := s.lockSessionForWrite(ctx, raw.UnwrapTx(tx), candidate.TenantID, candidate.SessionID)
	if err != nil {
		return domain.Session{}, false, err
	}
	session := locked.Session
	return session, session.NextAwaitTimeoutAt != nil && session.NextAwaitTimeoutAt.Equal(candidate.NextAwaitTimeoutAt), nil
}

// CanReadAwaitsAsOwner requires existing visibility. It never changes grants or RLS.
func (s *Store) CanReadAwaitsAsOwner(ctx context.Context, r db.GlobalReader) (bool, error) {
	allowed, err := s.q.CanReadAwaitsAsOwner(ctx, raw.UnwrapActiveGlobalTx(r))
	return allowed != nil && *allowed, err
}

// HasPendingCompletionIntents reports whether any unacknowledged completion relay intent
// remains in public.agent_session_completion_intents.
func (s *Store) HasPendingCompletionIntents(ctx context.Context, r db.GlobalReader) (bool, error) {
	conn := raw.UnwrapActiveGlobalTx(r)
	hasPending, err := s.q.HasPendingCompletionIntents(ctx, conn)
	if err != nil {
		return false, wrapStoreErr(ctx, err, "failed to check pending completion intents")
	}
	return hasPending, nil
}

// ScanParkedAwaitSessions reads one keyset-paginated batch of sessions with a non-null
// next_await_timeout_at projection, independent of deadline.
func (s *Store) ScanParkedAwaitSessions(
	ctx context.Context,
	r db.GlobalReader,
	after *AwaitTimeoutCursor,
	limit int32,
) ([]OverdueAwaitSession, *AwaitTimeoutCursor, error) {
	return s.scanAwaitSessions(ctx, r, after, limit, nil)
}

// A nil cutoff includes future checks for preflight.
func (s *Store) scanAwaitSessions(
	ctx context.Context, r db.GlobalReader, after *AwaitTimeoutCursor, limit int32, cutoff *time.Time,
) ([]OverdueAwaitSession, *AwaitTimeoutCursor, error) {
	lim, err := normalizeAwaitScanLimit(limit)
	if err != nil {
		return nil, nil, err
	}
	if after != nil && (after.NextAwaitTimeoutAt.IsZero() || after.TenantID == uuid.Nil() || after.SessionID.IsZero()) {
		return nil, nil, invalidField("after", apperr.ViolationInvalidFormat, "await timeout cursor requires next_await_timeout_at, tenant_id, and session_id")
	}
	conn := raw.UnwrapActiveGlobalTx(r)
	switch {
	case cutoff == nil && after == nil:
		rows, queryErr := s.q.ListParkedAwaitSessionsFirst(ctx, conn, lim+1)
		return awaitSessionPage(ctx, rows, lim, queryErr)
	case cutoff == nil:
		rows, queryErr := s.q.ListParkedAwaitSessionsAfter(ctx, conn, sqlcgen.ListParkedAwaitSessionsAfterParams{
			AfterNextAwaitTimeoutAt: after.NextAwaitTimeoutAt.UTC(),
			AfterTenantID:           after.TenantID,
			AfterID:                 after.SessionID.UUID(),
			PageLimit:               lim + 1,
		})
		return awaitSessionPage(ctx, rows, lim, queryErr)
	case after == nil:
		rows, queryErr := s.q.ListOverdueAwaitSessionsFirst(ctx, conn, sqlcgen.ListOverdueAwaitSessionsFirstParams{
			Cutoff:    *cutoff,
			PageLimit: lim + 1,
		})
		return awaitSessionPage(ctx, rows, lim, queryErr)
	default:
		rows, queryErr := s.q.ListOverdueAwaitSessionsAfter(ctx, conn, sqlcgen.ListOverdueAwaitSessionsAfterParams{
			Cutoff:                  *cutoff,
			AfterNextAwaitTimeoutAt: after.NextAwaitTimeoutAt.UTC(),
			AfterTenantID:           after.TenantID,
			AfterID:                 after.SessionID.UUID(),
			PageLimit:               lim + 1,
		})
		return awaitSessionPage(ctx, rows, lim, queryErr)
	}
}

func awaitSessionPage[R sqlcgen.ListParkedAwaitSessionsFirstRow | sqlcgen.ListParkedAwaitSessionsAfterRow |
	sqlcgen.ListOverdueAwaitSessionsFirstRow | sqlcgen.ListOverdueAwaitSessionsAfterRow](
	ctx context.Context, rows []R, limit int32, err error,
) ([]OverdueAwaitSession, *AwaitTimeoutCursor, error) {
	if err != nil {
		return nil, nil, wrapStoreErr(ctx, err, "failed to scan await sessions")
	}
	sessions := make([]OverdueAwaitSession, 0, len(rows))
	for _, item := range rows {
		row := sqlcgen.ListParkedAwaitSessionsFirstRow(item)
		if row.NextAwaitTimeoutAt != nil {
			sessions = append(sessions, OverdueAwaitSession{
				TenantID:           row.TenantID,
				SessionID:          public.SessionIDFromUUID(row.ID),
				NextAwaitTimeoutAt: row.NextAwaitTimeoutAt.UTC(),
			})
		}
	}
	if len(sessions) <= int(limit) {
		return sessions, nil, nil
	}
	last := sessions[limit-1]
	return sessions[:limit], &AwaitTimeoutCursor{
		NextAwaitTimeoutAt: last.NextAwaitTimeoutAt,
		TenantID:           last.TenantID,
		SessionID:          last.SessionID,
	}, nil
}

// ScanOpenTurnSessions includes pre-park dynamic waits in the disable check.
func (s *Store) ScanOpenTurnSessions(
	ctx context.Context,
	r db.GlobalReader,
	after *SessionRef,
	limit int32,
) ([]SessionRef, *SessionRef, error) {
	return scanSessionPage(
		ctx, r, after, limit,
		"open turn cursor requires tenant_id and session_id",
		"failed to scan open turn sessions",
		func(ctx context.Context, conn raw.DBTX, lim int32) ([]sqlcgen.ListOpenTurnSessionsFirstRow, error) {
			return s.q.ListOpenTurnSessionsFirst(ctx, conn, lim)
		},
		func(ctx context.Context, conn raw.DBTX, after SessionRef, lim int32) ([]sqlcgen.ListOpenTurnSessionsAfterRow, error) {
			return s.q.ListOpenTurnSessionsAfter(ctx, conn, sqlcgen.ListOpenTurnSessionsAfterParams{
				AfterTenantID: after.TenantID,
				AfterID:       after.SessionID.UUID(),
				PageLimit:     lim,
			})
		},
		func(row sqlcgen.ListOpenTurnSessionsFirstRow) (SessionRef, SessionRef) {
			ref := SessionRef{TenantID: row.TenantID, SessionID: public.SessionIDFromUUID(row.ID)}
			return ref, ref
		},
		func(row sqlcgen.ListOpenTurnSessionsAfterRow) (SessionRef, SessionRef) {
			ref := SessionRef{TenantID: row.TenantID, SessionID: public.SessionIDFromUUID(row.ID)}
			return ref, ref
		},
	)
}

func scanSessionPage[F, A, T any](
	ctx context.Context,
	r db.GlobalReader,
	after *SessionRef,
	limit int32,
	cursorMsg, errMsg string,
	first func(context.Context, raw.DBTX, int32) ([]F, error),
	next func(context.Context, raw.DBTX, SessionRef, int32) ([]A, error),
	convertFirst func(F) (T, SessionRef),
	convertNext func(A) (T, SessionRef),
) ([]T, *SessionRef, error) {
	lim, err := normalizeAwaitScanLimit(limit)
	if err != nil {
		return nil, nil, err
	}
	conn := raw.UnwrapActiveGlobalTx(r)
	if after == nil {
		rows, queryErr := first(ctx, conn, lim+1)
		return finishSessionPage(ctx, rows, lim, queryErr, errMsg, convertFirst)
	}
	if after.TenantID == uuid.Nil() || after.SessionID.IsZero() {
		return nil, nil, invalidField("after", apperr.ViolationInvalidFormat, cursorMsg)
	}
	rows, queryErr := next(ctx, conn, *after, lim+1)
	return finishSessionPage(ctx, rows, lim, queryErr, errMsg, convertNext)
}

func finishSessionPage[R, T any](
	ctx context.Context, rows []R, limit int32, err error, errMsg string, convert func(R) (T, SessionRef),
) ([]T, *SessionRef, error) {
	if err != nil {
		return nil, nil, wrapStoreErr(ctx, err, errMsg)
	}
	out := make([]T, min(len(rows), int(limit)))
	var last SessionRef
	for i := range out {
		out[i], last = convert(rows[i])
	}
	if len(rows) > len(out) {
		return out, &last, nil
	}
	return out, nil, nil
}

func resolveNextAwaitTimeoutUpdate(payloads []domain.CommitPayload) awaitProjection {
	var next awaitProjection
	for _, p := range payloads {
		switch v := p.(type) {
		case domain.PendingToolsSnapshotPayload:
			next = awaitProjection{update: true, deadline: domain.EarliestAwaitTimeout(v.Calls)}
		case domain.CompletedSuccessPayload, domain.CompletedFailurePayload:
			return awaitProjection{update: true}
		}
	}
	return next
}

func normalizeAwaitScanLimit(limit int32) (int32, error) {
	if limit < 0 {
		return 0, invalidField("limit", apperr.ViolationMinValue, "limit must be non-negative")
	}
	if limit == 0 {
		return DefaultAwaitScanLimit, nil
	}
	return min(limit, MaxAwaitScanLimit), nil
}
