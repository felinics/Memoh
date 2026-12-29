package jobs

import (
	"context"
	"errors"
	"strings"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/schedule"
)

const (
	timerColumns = `id, created_at, once_at, cron, trigger_at, fire_seq, payload`
	timerScope   = ` FROM public.sys_dynamic_schedules WHERE tenant_id = $1 AND topic = $2 AND scope_id = $3`
	timerKey     = ` WHERE tenant_id = $1 AND topic = $2 AND scope_id = $3 AND id = $4`
)

var (
	// ErrScheduleMissing covers both retired timers and inaccessible keys.
	ErrScheduleMissing = errors.New("schedule not found")
	// ErrScheduleInput indicates an invalid scope, topic or operation.
	ErrScheduleInput = errors.New("invalid dynamic schedule request")
)

// ScheduleService binds a trusted job topic, not a caller-provided queue or RPC.
// Each instance uses tenant transactions and the database clock. Unlike periodic
// tasks registered at startup, its timers can be created or cancelled at runtime.
type ScheduleService struct {
	// Topic selects a fixed consumer namespace shared across its replicas.
	Topic string
}

// ScheduleScope partitions a topic's timers by tenant and owning resource.
type ScheduleScope struct {
	// TenantID must match the tenant attached to the transaction.
	TenantID uuid.UUID
	// ResourceID is the owning domain's stable resource key.
	ResourceID uuid.UUID
	// DirectoryID optionally groups resources for listing. It does not authorize access.
	DirectoryID uuid.UUID
}

// Timer is the durable rule and its current eligibility. Payload is opaque to jobs.
type Timer struct {
	// ID survives edits, pauses and resumes.
	ID uuid.UUID
	// CreatedAt is set by the database clock at registration.
	CreatedAt time.Time
	// Time contains the rule and current eligibility.
	Time schedule.ScheduleTime
	// Sequence counts committed occurrences of this timer.
	Sequence int64
	// Payload is caller-owned data, never included in scan metadata.
	Payload []byte
}

// TimerCursor resumes a resource listing. A zero TriggerAt denotes the paused partition.
type TimerCursor struct {
	// TriggerAt is the last instant visited, zero for a paused timer.
	TriggerAt time.Time
	// ID breaks ties at the same instant.
	ID uuid.UUID
}

// ScheduleEdit replaces only supplied fields. Empty payload and absent payload differ.
type ScheduleEdit struct {
	// Trigger replaces the previous rule, including its time zone.
	Trigger *schedule.Trigger
	// Enabled pauses or resumes without replacing the original rule.
	Enabled *bool
	// Payload replaces the opaque bytes without advancing time.
	Payload *[]byte
}

// DueTimer contains routing metadata only. Never trust a scan as a claim.
type DueTimer struct {
	// ScheduleScope locates the owner of this candidate.
	ScheduleScope
	// TimerCursor records the precise occurrence observed by the scan.
	TimerCursor
}

// Occurrence is a single stable firing. Sequence is monotonic across edits and resumes.
type Occurrence struct {
	// DueTimer identifies the eligible timer and its scheduled time.
	DueTimer
	// OneShot means the timer is retired in this transaction.
	OneShot bool
	// Sequence identifies this occurrence across retries.
	Sequence int64
	// Payload is read under lock, not copied from a discovery result.
	Payload []byte
}

// ScheduleHandler runs in the firing transaction. Return an error to roll back.
// Use InsertTx or a local transactional write, never a network call.
type ScheduleHandler func(context.Context, db.Tx, Occurrence) error

func timerTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func timerNow(ctx context.Context, tx db.Tx) (time.Time, error) {
	var now time.Time
	err := raw.UnwrapTx(tx).QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now)
	return now.UTC(), err
}

func scanTimer(row pgx.Row) (Timer, error) {
	var t Timer
	var once, next *time.Time
	err := row.Scan(&t.ID, &t.CreatedAt, &once, &t.Time.Cron, &next, &t.Sequence, &t.Payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return Timer{}, ErrScheduleMissing
	}
	if err != nil {
		return Timer{}, err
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

// ScheduleTx creates an enabled timer atomically with the caller's business write.
func (s ScheduleService) ScheduleTx(ctx context.Context, tx db.Tx, scope ScheduleScope, trigger schedule.Trigger, payload []byte) (Timer, error) {
	if !s.valid(scope) {
		return Timer{}, ErrScheduleInput
	}
	now, err := timerNow(ctx, tx)
	if err != nil {
		return Timer{}, err
	}
	rule, err := trigger.Resolve(now)
	if err != nil {
		return Timer{}, err
	}
	t := Timer{ID: uuid.NewV7(), CreatedAt: now, Time: rule, Payload: append([]byte{}, payload...)}
	_, err = raw.UnwrapTx(tx).Exec(ctx, `INSERT INTO public.sys_dynamic_schedules
		(tenant_id, topic, scope_id, id, created_at, once_at, cron, trigger_at, payload, directory_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NULLIF($10::uuid, '00000000-0000-0000-0000-000000000000'::uuid))`,
		scope.TenantID, s.Topic, scope.ResourceID, t.ID, now, timerTime(rule.At), rule.Cron, rule.TriggerAt, t.Payload, scope.DirectoryID)
	return t, err
}

// UpdateTx edits the current locked timer. Editing just its payload does not move a deadline.
func (s ScheduleService) UpdateTx(ctx context.Context, tx db.Tx, scope ScheduleScope, id uuid.UUID, edit ScheduleEdit) (Timer, error) {
	t, err := s.lock(ctx, tx, scope, id)
	if err != nil {
		return Timer{}, err
	}
	if edit.Trigger == nil && edit.Enabled == nil && edit.Payload == nil {
		return t, nil
	}
	now, err := timerNow(ctx, tx)
	if err != nil {
		return Timer{}, err
	}
	t.Time, err = t.Time.Change(now, edit.Trigger, edit.Enabled)
	if err != nil {
		return Timer{}, err
	}
	if edit.Payload != nil {
		t.Payload = append([]byte{}, (*edit.Payload)...)
	}
	return t, s.save(ctx, tx, scope, t)
}

// CancelTx retires only the definition, returning its final snapshot.
func (s ScheduleService) CancelTx(ctx context.Context, tx db.Tx, scope ScheduleScope, id uuid.UUID) (Timer, error) {
	if !s.valid(scope) || id == uuid.Nil() {
		return Timer{}, ErrScheduleInput
	}
	return scanTimer(raw.UnwrapTx(tx).QueryRow(ctx, `DELETE FROM public.sys_dynamic_schedules`+timerKey+` RETURNING `+timerColumns,
		scope.TenantID, s.Topic, scope.ResourceID, id))
}

// CancelScopeTx removes enabled and paused timers when their owner is removed.
// Callers must lock the owning resource before removing it and its timers.
func (s ScheduleService) CancelScopeTx(ctx context.Context, tx db.Tx, scope ScheduleScope) error {
	if !s.valid(scope) {
		return ErrScheduleInput
	}
	_, err := raw.UnwrapTx(tx).Exec(ctx, `DELETE`+timerScope, scope.TenantID, s.Topic, scope.ResourceID)
	return err
}

// FireTx rechecks a scanned key under lock. The handler and advancement commit
// together. The caller must propagate any error out of the enclosing transaction.
func (s ScheduleService) FireTx(ctx context.Context, tx db.Tx, due DueTimer, handle ScheduleHandler) (bool, error) {
	if handle == nil || due.TriggerAt.IsZero() {
		return false, ErrScheduleInput
	}
	t, err := s.lock(ctx, tx, due.ScheduleScope, due.ID)
	if errors.Is(err, ErrScheduleMissing) {
		return false, nil
	}
	if err != nil || !t.Time.TriggerAt.Equal(due.TriggerAt) {
		return false, err
	}
	now, err := timerNow(ctx, tx)
	if err != nil || now.Before(t.Time.TriggerAt) {
		return false, err
	}
	t.Sequence++
	if t.Time.Cron == "" {
		_, err = s.CancelTx(ctx, tx, due.ScheduleScope, t.ID)
	} else {
		// An exhausted calendar pauses the rule but does not suppress this occurrence.
		next, nextErr := t.Time.Resume(now)
		if nextErr != nil {
			t.Time.TriggerAt = time.Time{}
		} else {
			t.Time = next
		}
		err = s.save(ctx, tx, due.ScheduleScope, t)
	}
	if err != nil {
		return false, err
	}
	err = handle(ctx, tx, Occurrence{DueTimer: due, OneShot: t.Time.Cron == "", Sequence: t.Sequence, Payload: t.Payload})
	return err == nil, err
}

// List returns enabled timers by next instant and ID, then paused timers by ID.
// Use a repeatable-read snapshot when a page can span both partitions.
func (s ScheduleService) List(ctx context.Context, r db.Reader, scope ScheduleScope, after *TimerCursor, limit int32) ([]Timer, error) {
	if !s.valid(scope) || limit < 1 {
		return nil, ErrScheduleInput
	}
	query := func(sql string, extra ...any) ([]Timer, error) {
		args := append([]any{scope.TenantID, s.Topic, scope.ResourceID, limit}, extra...)
		rows, err := raw.UnwrapReader(r).Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Timer, error) { return scanTimer(row) })
	}
	const active = `SELECT ` + timerColumns + timerScope + ` AND trigger_at IS NOT NULL`
	const paused = `SELECT ` + timerColumns + timerScope + ` AND trigger_at IS NULL`
	if after != nil && after.TriggerAt.IsZero() {
		return query("-- name: DynamicPausedSeek :many\n"+paused+` AND id > $5 ORDER BY id LIMIT $4`, after.ID)
	}
	return pagination.ExecTwoStep(limit, func(t Timer) uuid.UUID { return t.ID },
		func(_ int32) ([]Timer, error) {
			if after == nil {
				return query("-- name: DynamicActiveFirst :many\n" + active + ` ORDER BY trigger_at, id LIMIT $4`)
			}
			return query("-- name: DynamicActiveSeek :many\n"+active+` AND (trigger_at, id) > ($5, $6) ORDER BY trigger_at, id LIMIT $4`, after.TriggerAt, after.ID)
		}, func(_ int32) ([]Timer, error) {
			return query("-- name: DynamicPausedFirst :many\n" + paused + ` ORDER BY id LIMIT $4`)
		})
}

func (s ScheduleService) valid(scope ScheduleScope) bool {
	return s.Topic != "" && strings.TrimSpace(s.Topic) == s.Topic &&
		scope.TenantID != uuid.Nil() && scope.ResourceID != uuid.Nil()
}

func (s ScheduleService) lock(ctx context.Context, tx db.Tx, scope ScheduleScope, id uuid.UUID) (Timer, error) {
	if !s.valid(scope) || id == uuid.Nil() {
		return Timer{}, ErrScheduleInput
	}
	return scanTimer(raw.UnwrapTx(tx).QueryRow(ctx, `SELECT `+timerColumns+timerScope+` AND id = $4 FOR UPDATE`,
		scope.TenantID, s.Topic, scope.ResourceID, id))
}

func (s ScheduleService) save(ctx context.Context, tx db.Tx, scope ScheduleScope, t Timer) error {
	_, err := raw.UnwrapTx(tx).Exec(ctx, `UPDATE public.sys_dynamic_schedules
		SET once_at = $5, cron = $6, trigger_at = $7, fire_seq = $8, payload = $9`+timerKey,
		scope.TenantID, s.Topic, scope.ResourceID, t.ID, timerTime(t.Time.At), t.Time.Cron,
		timerTime(t.Time.TriggerAt), t.Sequence, t.Payload)
	return err
}
