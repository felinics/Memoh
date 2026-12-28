package jobs

import (
	"context"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/schedule"
)

// TimerEntry is a payload-free row in a resource directory.
type TimerEntry struct {
	// ID identifies the timer within the topic.
	ID uuid.UUID
	// ResourceID must be checked against the business owner before hydration.
	ResourceID uuid.UUID
	// CreatedAt is the time of registration.
	CreatedAt time.Time
	// Time includes the original rule and current eligibility.
	Time schedule.ScheduleTime
}

// Directory pages across resources by next trigger and ID, with paused timers
// ordered last by ID. Read content in the same repeatable-read snapshot.
func (s ScheduleService) Directory(ctx context.Context, r db.Reader, tenant, directory uuid.UUID, cur *pagination.Cursor, limit int32) ([]TimerEntry, error) {
	if s.Topic == "" || tenant == uuid.Nil() || directory == uuid.Nil() || limit < 1 || limit > pagination.MaxPageSize+1 {
		return nil, ErrScheduleInput
	}
	const base = `SELECT id, scope_id, created_at, once_at, cron, trigger_at FROM public.sys_dynamic_schedules
		WHERE tenant_id = $1 AND topic = $2 AND directory_id = $3`
	const active = base + ` AND trigger_at IS NOT NULL`
	const paused = base + ` AND trigger_at IS NULL`
	query := func(sql string, n int32, extra ...any) ([]TimerEntry, error) {
		args := append([]any{tenant, s.Topic, directory, n}, extra...)
		rows, err := raw.UnwrapReader(r).Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, scanTimerEntry)
	}
	return pagination.DispatchNullableAxis(pagination.SortAsc, pagination.SortAsc, cur, limit, pagination.NullableAxisQueries[TimerEntry, uuid.UUID, time.Time, uuid.UUID]{
		KeyOf:          func(row TimerEntry) uuid.UUID { return row.ID },
		ExtractNonNull: pagination.ExtractTimeUUID, ExtractNull: pagination.ExtractUUID,
		NonNullAscFirst: func(n int32) ([]TimerEntry, error) {
			return query("-- name: TimerDirectoryFirst :many\n"+active+` ORDER BY trigger_at, id LIMIT $4`, n)
		},
		NonNullDescFirst: func(n int32) ([]TimerEntry, error) {
			return query(active+` ORDER BY trigger_at DESC, id DESC LIMIT $4`, n)
		},
		NonNullAscSeek: func(at time.Time, id uuid.UUID, n int32) ([]TimerEntry, error) {
			return query(active+` AND (trigger_at,id) > ($5,$6) ORDER BY trigger_at,id LIMIT $4`, n, at, id)
		},
		NonNullDescSeek: func(at time.Time, id uuid.UUID, n int32) ([]TimerEntry, error) {
			return query(active+` AND (trigger_at,id) < ($5,$6) ORDER BY trigger_at DESC,id DESC LIMIT $4`, n, at, id)
		},
		NullAscFirst: func(n int32) ([]TimerEntry, error) {
			return query("-- name: TimerDirectoryPaused :many\n"+paused+` ORDER BY id LIMIT $4`, n)
		},
		NullDescFirst: func(n int32) ([]TimerEntry, error) { return query(paused+` ORDER BY id DESC LIMIT $4`, n) },
		NullAscSeek: func(id uuid.UUID, n int32) ([]TimerEntry, error) {
			return query("-- name: TimerDirectoryPausedSeek :many\n"+paused+` AND id > $5 ORDER BY id LIMIT $4`, n, id)
		},
		NullDescSeek: func(id uuid.UUID, n int32) ([]TimerEntry, error) {
			return query(paused+` AND id < $5 ORDER BY id DESC LIMIT $4`, n, id)
		},
	})
}

func scanTimerEntry(row pgx.CollectableRow) (TimerEntry, error) {
	var t TimerEntry
	var once, next *time.Time
	if err := row.Scan(&t.ID, &t.ResourceID, &t.CreatedAt, &once, &t.Time.Cron, &next); err != nil {
		return TimerEntry{}, err
	}
	t.CreatedAt = t.CreatedAt.UTC()
	if once != nil {
		t.Time.At = once.UTC()
	}
	if next != nil {
		t.Time.TriggerAt = next.UTC()
	}
	return t, nil
}
