package store

import (
	"context"
	"encoding/json/v2"
	"errors"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	eventssqlc "github.com/felinics/memoh/v2/server/domains/agentsession/internal/store/sqlcgen/events"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const (
	DefaultEventScanLimit int32 = DefaultAwaitScanLimit
	MaxEventScanLimit     int32 = MaxAwaitScanLimit
)

// EventListenerCursor follows the event index and resumes within its boundary row.
type EventListenerCursor struct {
	CreatedAt time.Time
	TenantID  uuid.UUID
	EventID   string
	Key       string
}

type ScanListenersParams struct {
	Now   time.Time
	After *EventListenerCursor
	Limit int32
}

type ExpiredEventCursor struct {
	Deadline time.Time
	TenantID uuid.UUID
	EventID  string
}

type ScanExpiredEventsParams struct {
	Now   time.Time
	After *ExpiredEventCursor
	Limit int32
}

type ReclaimExpiredEventsReport struct {
	NormalDeleted     int64
	CompletionCleared int64
}

func (r ReclaimExpiredEventsReport) Total() int64 {
	return r.NormalDeleted + r.CompletionCleared
}

func ScanClock(ctx context.Context, r db.GlobalReader) (time.Time, error) {
	return eventssqlc.New().GetStatementTimestamp(ctx, raw.UnwrapActiveGlobalTx(r))
}

func ListenerCursor(l domain.EventListener) *EventListenerCursor {
	return &EventListenerCursor{
		CreatedAt: l.EventCreatedAt, TenantID: l.TenantID, EventID: l.EventID,
		Key: listenerKey(l.ListenerSessionID, l.InstanceID),
	}
}

func (s *EventStore) ScanListeners(ctx context.Context, r db.GlobalReader, params ScanListenersParams) ([]domain.EventListener, *EventListenerCursor, error) {
	limit, err := normalizeAwaitScanLimit(params.Limit)
	if err != nil {
		return nil, nil, err
	}
	// The zero cursor precedes every valid event creation time.
	var after EventListenerCursor
	if params.After != nil {
		after = *params.After
		if err = validateScanPosition(after.CreatedAt, after.TenantID, after.EventID); err != nil {
			return nil, nil, err
		}
	}
	// Allow one exhausted boundary row and one lookahead.
	rows, err := s.q.ListEventListeners(ctx, raw.UnwrapActiveGlobalTx(r), eventssqlc.ListEventListenersParams{
		Cutoff: resolveTimestamp(params.Now), PageLimit: limit + 2, AfterCreatedAt: after.CreatedAt,
		AfterTenantID: after.TenantID, AfterEventID: after.EventID, AfterKey: after.Key,
	})
	if err != nil {
		return nil, nil, wrapEventStoreErr(err, "failed to scan listening events")
	}
	out := make([]domain.EventListener, 0, limit)
	for _, row := range rows {
		if row.ListenerKey == "" {
			continue
		}
		if len(out) == int(limit) {
			return out, ListenerCursor(out[limit-1]), nil
		}
		var entry listener
		if err := json.Unmarshal(row.Entry, &entry); err != nil {
			return nil, nil, wrapEventStoreErr(err, "invalid listener metadata")
		}
		candidate, candidateErr := entry.candidate(row.TenantID, row.EventID, row.ListenerKey)
		if candidateErr != nil {
			return nil, nil, candidateErr
		}
		candidate.EventCreatedAt = row.CreatedAt.UTC()
		out = append(out, candidate)
	}
	if len(rows) == int(limit)+2 {
		row := rows[len(rows)-1]
		return out, &EventListenerCursor{CreatedAt: row.CreatedAt.UTC(), TenantID: row.TenantID, EventID: row.EventID, Key: row.ListenerKey}, nil
	}
	return out, nil, nil
}

// ListenerCompletionSource reads only the current or frozen source in the tenant scope.
func (s *EventStore) ListenerCompletionSource(ctx context.Context, r db.Reader, l domain.EventListener) (string, error) {
	source, err := s.q.GetListenerCompletionSource(ctx, raw.UnwrapReader(r), eventssqlc.GetListenerCompletionSourceParams{
		TenantID: l.TenantID, EventID: l.EventID, ListenerKey: listenerKey(l.ListenerSessionID, l.InstanceID),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", wrapEventStoreErr(err, "failed to read listener completion source")
	}
	return source, nil
}

func (s *EventStore) ScanExpiredEvents(ctx context.Context, r db.GlobalReader, params ScanExpiredEventsParams) ([]ExpiredEventCursor, *ExpiredEventCursor, error) {
	limit, err := normalizeAwaitScanLimit(params.Limit)
	if err != nil {
		return nil, nil, err
	}
	after, now := params.After, resolveTimestamp(params.Now)
	conn := raw.UnwrapActiveGlobalTx(r)
	if after == nil {
		rows, queryErr := s.q.ListExpiredEventsFirst(ctx, conn, eventssqlc.ListExpiredEventsFirstParams{Now: &now, PageLimit: limit + 1})
		return expiredEventPage(rows, limit, queryErr)
	}
	if err = validateScanPosition(after.Deadline, after.TenantID, after.EventID); err != nil {
		return nil, nil, err
	}
	rows, err := s.q.ListExpiredEventsAfter(ctx, conn, eventssqlc.ListExpiredEventsAfterParams{
		Now: &now, AfterDeadline: after.Deadline, AfterTenantID: after.TenantID, AfterEventID: after.EventID, PageLimit: limit + 1,
	})
	return expiredEventPage(rows, limit, err)
}

func expiredEventPage[R eventssqlc.ListExpiredEventsFirstRow | eventssqlc.ListExpiredEventsAfterRow](
	rows []R, limit int32, err error,
) ([]ExpiredEventCursor, *ExpiredEventCursor, error) {
	if err != nil {
		return nil, nil, wrapEventStoreErr(err, "failed to scan expired events")
	}
	out := make([]ExpiredEventCursor, min(len(rows), int(limit)))
	for i := range out {
		row := eventssqlc.ListExpiredEventsFirstRow(rows[i])
		out[i] = ExpiredEventCursor{TenantID: row.TenantID, EventID: row.EventID, Deadline: row.Deadline.UTC()}
	}
	if len(rows) > len(out) {
		return out, new(out[len(out)-1]), nil
	}
	return out, nil, nil
}

func (s *EventStore) ReclaimExpiredEventsByIDs(ctx context.Context, tx db.Tx, tenantID uuid.UUID, eventIDs []string, now time.Time) (ReclaimExpiredEventsReport, error) {
	var report ReclaimExpiredEventsReport
	if tenantID == uuid.Nil() {
		return report, invalidField("tenant_id", apperr.ViolationRequired, "tenant_id must not be nil")
	}
	ids, err := normalizeStoreEventIDs(eventIDs)
	if err != nil || len(ids) == 0 {
		return report, err
	}
	cutoff := resolveTimestamp(now)
	conn := raw.UnwrapTx(tx)
	rows, err := s.q.LockExpiredEventsByIDsForGC(ctx, conn, eventssqlc.LockExpiredEventsByIDsForGCParams{
		TenantID: tenantID, EventIds: ids, Now: &cutoff,
	})
	if err != nil {
		return report, wrapEventStoreErr(err, "failed to lock expired events")
	}
	var normal, completions []string
	for _, row := range rows {
		if row.CompletionSeq == nil {
			normal = append(normal, row.EventID)
		} else {
			completions = append(completions, row.EventID)
		}
	}
	if len(normal) != 0 {
		report.NormalDeleted, err = s.q.DeleteExpiredNormalEventsByIDs(ctx, conn, eventssqlc.DeleteExpiredNormalEventsByIDsParams{TenantID: tenantID, EventIds: normal})
		if err != nil {
			return report, wrapEventStoreErr(err, "failed to delete expired events")
		}
	}
	if len(completions) != 0 {
		report.CompletionCleared, err = s.q.RetireCompletions(ctx, conn, eventssqlc.RetireCompletionsParams{
			TenantID: tenantID, EventIds: completions, Now: cutoff,
		})
		if err != nil {
			return report, wrapEventStoreErr(err, "failed to retire expired completions")
		}
	}
	return report, nil
}

func clockOverride(now time.Time) *time.Time {
	if now.IsZero() {
		return nil
	}
	return new(now.UTC().Truncate(time.Microsecond))
}

func validateScanPosition(at time.Time, tenant uuid.UUID, id string) error {
	if at.IsZero() || tenant == uuid.Nil() {
		return invalidField("after", apperr.ViolationRequired, "cursor requires a time and tenant")
	}
	_, err := normalizeStoreEventID(id)
	return err
}
