package jobs

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const dueTimerColumns = `SELECT tenant_id, scope_id, id, trigger_at FROM public.sys_dynamic_schedules
	WHERE topic = $1 AND trigger_at <= statement_timestamp()`

// Due lists tenant-local candidates without reading business payloads.
func (s ScheduleService) Due(ctx context.Context, r db.Reader, tenant uuid.UUID, after *TimerCursor, limit int32) ([]DueTimer, error) {
	if tenant == uuid.Nil() {
		return nil, ErrScheduleInput
	}
	return s.scan(ctx, raw.UnwrapReader(r), tenant, after, limit)
}

// ScanDue is the privileged discovery path. Release the short read transaction
// before authorization, tenant locking or enqueueing. It never selects payloads.
func (s ScheduleService) ScanDue(ctx context.Context, reader db.SystemReadRunner, after *TimerCursor, limit int32) ([]DueTimer, error) {
	var page []DueTimer
	err := reader.WithinSystemRead(ctx, func(ctx context.Context, r db.GlobalReader) error {
		var readErr error
		page, readErr = s.scan(ctx, raw.UnwrapGlobalReader(r), uuid.Nil(), after, limit)
		return readErr
	})
	return page, err
}

func (s ScheduleService) scan(ctx context.Context, r raw.DBTX, tenant uuid.UUID, after *TimerCursor, limit int32) ([]DueTimer, error) {
	if s.Topic == "" || limit < 1 {
		return nil, ErrScheduleInput
	}
	query := "-- name: DynamicDue :many\n" + dueTimerColumns
	args := []any{s.Topic, limit}
	if after != nil {
		if after.TriggerAt.IsZero() || after.ID == uuid.Nil() {
			return nil, ErrScheduleInput
		}
		query += ` AND (trigger_at, id) > ($3, $4)`
		args = append(args, after.TriggerAt, after.ID)
	}
	if tenant != uuid.Nil() {
		if after == nil {
			query += ` AND tenant_id = $3`
		} else {
			query += ` AND tenant_id = $5`
		}
		args = append(args, tenant)
	}
	rows, err := r.Query(ctx, query+` ORDER BY trigger_at, id LIMIT $2`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (DueTimer, error) {
		var d DueTimer
		err := row.Scan(&d.TenantID, &d.ResourceID, &d.ID, &d.TriggerAt)
		d.TriggerAt = d.TriggerAt.UTC()
		return d, err
	})
}

// RegisterIsolatedScan binds one River ticker per topic, never one per timer.
// The consumer reauthorizes the resource before calling FireTx in tenant scope.
// Failed candidates remain due. Complete the page to avoid starving unrelated tenants.
func (s ScheduleService) RegisterIsolatedScan(reg *Registry, reader db.SystemReadRunner, queue string, interval, timeout time.Duration, limit int32, visit func(context.Context, DueTimer) error) {
	RegisterIsolatedTicker(reg, "dynamic."+s.Topic, queue, interval, timeout, func(ctx context.Context, cursor *TimerCursor) (bool, error) {
		var after *TimerCursor
		if !cursor.TriggerAt.IsZero() {
			after = cursor
		}
		page, err := s.ScanDue(ctx, reader, after, limit)
		if err != nil {
			return false, err
		}
		var failures []error
		for _, key := range page {
			if err = ctx.Err(); err != nil {
				return false, err
			}
			if err = visit(ctx, key); err != nil {
				failures = append(failures, err)
			}
			*cursor = key.TimerCursor
		}
		return len(page) == int(limit), errors.Join(failures...)
	})
}
