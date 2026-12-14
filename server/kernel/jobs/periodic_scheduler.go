package jobs

import (
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// Supported periodic job kinds persisted in sys_periodic_schedules.
const (
	// PeriodicKindFanout marks a state-driven keyset fanout scanner.
	PeriodicKindFanout PeriodicKind = "fanout"
	// PeriodicKindCleanup marks a bounded batch deletion task.
	PeriodicKindCleanup PeriodicKind = "cleanup"
	// PeriodicKindTicker marks a periodic ticker or UTC cron job.
	PeriodicKindTicker PeriodicKind = "ticker"
)

// Supported missed-run recovery policies for durable periodic schedules.
const (
	// MissedRunSkip coalesces overdue runs into a single dispatch and advances next_run_at strictly past now.
	MissedRunSkip MissedRunPolicy = "skip"
	// MissedRunCatchUp dispatches each missed logical run timestamp sequentially up to MaxCatchUpPerTick per pass.
	MissedRunCatchUp MissedRunPolicy = "catch_up"
)

const (
	defaultMaxCatchUpPerTick       = 10
	maxAllowedCatchUpPerTick       = 100
	defaultSchedulerPollInterval   = time.Second
	schedulerMinPollInterval       = 50 * time.Millisecond
	schedulerPollJitterMax         = 100 * time.Millisecond
	schedulerQueryTimeout          = 15 * time.Second
	periodicClaimBatchLimit        = 64
	periodicListMaxRows            = 200
	defaultPeriodicRunHistoryLimit = 20
	maxPeriodicRunHistoryLimit     = 50
	maxAdvanceScheduleIterations   = 100_000
	scheduleSpecCustom             = "custom"

	tmplSyncPeriodicSchedule = `
INSERT INTO %s (
    id,
    kind,
    queue,
    schedule_spec,
    missed_run_policy,
    next_run_at,
    updated_at
)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (id) DO UPDATE SET
    kind = EXCLUDED.kind,
    queue = EXCLUDED.queue,
    schedule_spec = EXCLUDED.schedule_spec,
    missed_run_policy = EXCLUDED.missed_run_policy,
    next_run_at = CASE
        WHEN %s.schedule_spec IS DISTINCT FROM EXCLUDED.schedule_spec
         AND %s.next_run_at > EXCLUDED.next_run_at + INTERVAL '1 second'
        THEN EXCLUDED.next_run_at
        ELSE %s.next_run_at
    END,
    updated_at = EXCLUDED.updated_at`

	tmplClaimDueOrTriggered = `
WITH due_ids AS (
    (
        SELECT id
        FROM %s
        WHERE paused_at IS NULL
          AND id = ANY($1::text[])
          AND next_run_at <= $2
        ORDER BY next_run_at ASC, id ASC
        LIMIT $3
    )
    UNION
    (
        SELECT id
        FROM %s
        WHERE trigger_requested_at IS NOT NULL
          AND id = ANY($1::text[])
        ORDER BY trigger_requested_at ASC, id ASC
        LIMIT $3
    )
)
SELECT s.id, s.next_run_at, s.paused_at, s.trigger_requested_at
FROM %s s
JOIN due_ids d ON d.id = s.id
ORDER BY s.next_run_at ASC, s.id ASC
LIMIT $3
FOR UPDATE OF s SKIP LOCKED`

	tmplUpdateClaimedSchedule = `
UPDATE %s
SET next_run_at = $2,
    trigger_requested_at = CASE WHEN $3 THEN NULL ELSE trigger_requested_at END,
    last_enqueued_at = CASE WHEN $4 THEN $5 ELSE last_enqueued_at END,
    last_logical_run_at = COALESCE($6, last_logical_run_at),
    last_enqueued_job_id = COALESCE($7, last_enqueued_job_id),
    updated_at = $5
WHERE id = $1`

	tmplNextDueTimestamp = `
SELECT min(next_run_at)
FROM %s
WHERE paused_at IS NULL
  AND id = ANY($1::text[])`

	tmplListPeriodicSchedules = `
SELECT
    s.id,
    s.kind,
    s.queue,
    s.schedule_spec,
    s.missed_run_policy,
    s.next_run_at,
    s.paused_at,
    s.trigger_requested_at,
    s.last_enqueued_at,
    s.last_logical_run_at,
    s.last_enqueued_job_id,
    COALESCE(j.state::text, '') AS last_job_state,
    COALESCE(j.attempt, 0)::int AS last_job_attempt,
    j.attempted_at AS last_job_attempted_at,
    j.finalized_at AS last_job_finalized_at,
    COALESCE(j.errors[array_length(j.errors, 1)]->>'error', '') AS last_job_error,
    q.paused_at AS queue_paused_at,
    q.updated_at AS queue_updated_at,
    s.updated_at
FROM %s s
LEFT JOIN %s j ON j.id = s.last_enqueued_job_id
LEFT JOIN %s q ON q.name = s.queue
ORDER BY s.id ASC
LIMIT $1`

	tmplGetPeriodicSchedule = `
SELECT
    s.id,
    s.kind,
    s.queue,
    s.schedule_spec,
    s.missed_run_policy,
    s.next_run_at,
    s.paused_at,
    s.trigger_requested_at,
    s.last_enqueued_at,
    s.last_logical_run_at,
    s.last_enqueued_job_id,
    COALESCE(j.state::text, '') AS last_job_state,
    COALESCE(j.attempt, 0)::int AS last_job_attempt,
    j.attempted_at AS last_job_attempted_at,
    j.finalized_at AS last_job_finalized_at,
    COALESCE(j.errors[array_length(j.errors, 1)]->>'error', '') AS last_job_error,
    q.paused_at AS queue_paused_at,
    q.updated_at AS queue_updated_at,
    s.updated_at
FROM %s s
LEFT JOIN %s j ON j.id = s.last_enqueued_job_id
LEFT JOIN %s q ON q.name = s.queue
WHERE s.id = $1`

	tmplListPeriodicJobRuns = `
SELECT
    id,
    state::text,
    attempt::int,
    max_attempts::int,
    created_at,
    scheduled_at,
    attempted_at,
    finalized_at,
    COALESCE(args->>'logical_run_at', '') AS logical_run_at,
    attempted_by,
    errors
FROM %s
WHERE kind = $1
  AND args @> $2::jsonb
ORDER BY id DESC
LIMIT $3`

	tmplSetSchedulePaused = `
UPDATE %s
SET paused_at = CASE
        WHEN $2 THEN COALESCE(paused_at, $3)
        ELSE NULL
    END,
    updated_at = $3
WHERE id = $1
RETURNING id`

	tmplRequestScheduleTrigger = `
UPDATE %s
SET trigger_requested_at = $2,
    updated_at = $2
WHERE id = $1
RETURNING id`
)

// ErrPeriodicScheduleNotFound is returned when a periodic schedule ID does not exist in sys_periodic_schedules.
var ErrPeriodicScheduleNotFound = errors.New("jobs: periodic schedule not found")

// PeriodicKind classifies the execution shape of a durable periodic schedule.
type PeriodicKind string

// MissedRunPolicy controls how the durable scheduler advances overdue schedules after downtime.
type MissedRunPolicy string

// PeriodicOption customizes durable periodic schedule queries and mutations.
type PeriodicOption func(*periodicQueryOptions)

// PeriodicScheduleRecord represents a persisted durable periodic schedule row enriched with
// live River execution state from the most recently enqueued job (when still retained).
type PeriodicScheduleRecord struct {
	// ID uniquely identifies the periodic job across the worker Registry.
	ID string
	// Kind classifies the periodic primitive (fanout, cleanup, or ticker).
	Kind PeriodicKind
	// Queue names the River queue targeted by dispatched runs.
	Queue string
	// ScheduleSpec describes the configured cadence (e.g. "every 5m0s", "cron 0 8 * * *", or "custom").
	ScheduleSpec string
	// MissedRunPolicy specifies whether overdue ticks are coalesced (skip) or replayed (catch_up).
	MissedRunPolicy MissedRunPolicy
	// NextRunAt is the next scheduled UTC dispatch timestamp.
	NextRunAt time.Time
	// PausedAt is non-nil when operators have paused automatic periodic dispatch.
	PausedAt *time.Time
	// TriggerRequestedAt is non-nil while a manual out-of-band run request is pending worker claim.
	TriggerRequestedAt *time.Time
	// LastEnqueuedAt records when a worker last committed a River job for this schedule.
	LastEnqueuedAt *time.Time
	// LastLogicalRunAt records the logical scheduled timestamp of the last scheduled dispatch.
	LastLogicalRunAt *time.Time
	// LastEnqueuedJobID holds the River job ID created by the last dispatch, if any.
	LastEnqueuedJobID *int64
	// LastJobState holds the live River state of LastEnqueuedJobID when the job row is still retained.
	LastJobState JobState
	// LastJobAttempt holds the attempt count of LastEnqueuedJobID when retained.
	LastJobAttempt int
	// LastJobAttemptedAt holds the most recent attempt start timestamp of LastEnqueuedJobID when retained.
	LastJobAttemptedAt *time.Time
	// LastJobFinalizedAt holds the finalization timestamp of LastEnqueuedJobID when retained and finalized.
	LastJobFinalizedAt *time.Time
	// LastJobError holds the most recent attempt error message of LastEnqueuedJobID when retained and failed.
	LastJobError string
	// QueuePausedAt is non-nil when the schedule's target River queue is currently paused.
	QueuePausedAt *time.Time
	// QueueUpdatedAt holds the last heartbeat update timestamp of the schedule's target River queue, if registered.
	QueueUpdatedAt *time.Time
	// UpdatedAt records the last schedule state or metadata update timestamp.
	UpdatedAt time.Time
}

// PeriodicJobRun represents a single retained River job execution row associated with a durable periodic schedule.
type PeriodicJobRun struct {
	// JobID is the unique River job identifier.
	JobID int64
	// State is the current River lifecycle state of the job.
	State JobState
	// Attempt is the number of execution attempts performed so far.
	Attempt int
	// MaxAttempts is the total attempt budget configured on the job.
	MaxAttempts int
	// CreatedAt is the UTC timestamp when the job was inserted.
	CreatedAt time.Time
	// ScheduledAt is the UTC timestamp when the job became eligible to run.
	ScheduledAt time.Time
	// AttemptedAt is the UTC timestamp when the most recent attempt started, if any.
	AttemptedAt *time.Time
	// FinalizedAt is the UTC timestamp when the job reached a terminal state, if finalized.
	FinalizedAt *time.Time
	// LogicalRunAt is the UTC logical schedule timestamp encoded in args.logical_run_at, if present.
	LogicalRunAt *time.Time
	// AttemptedBy lists the River worker client IDs that attempted this job.
	AttemptedBy []string
	// Errors lists per-attempt failure records in chronological order.
	Errors []AttemptError
}

type (
	periodicQueryOptions struct {
		periodicSchema string
		riverSchema    string
	}

	periodicSQL struct {
		syncSchedule          string
		claimDueOrTriggered   string
		updateClaimedSchedule string
		nextDueTimestamp      string
		listSchedules         string
		getSchedule           string
		listRuns              string
		setSchedulePaused     string
		requestTrigger        string
	}

	periodicScheduleEntry struct {
		id              string
		kind            PeriodicKind
		queue           string
		scheduleSpec    string
		interval        time.Duration
		schedule        river.PeriodicSchedule
		missedRunPolicy MissedRunPolicy
		maxCatchUp      int
		runOnStart      bool
		buildScheduled  func(logicalRunAt *time.Time) (JobArgs, *river.InsertOpts)
		buildManual     func() (JobArgs, *river.InsertOpts)
	}

	periodicScheduler struct {
		pool         *db.Pool
		river        *river.Client[pgx.Tx]
		queries      periodicSQL
		entriesByID  map[string]periodicScheduleEntry
		sortedIDs    []string
		metrics      *periodicMetricsRecorder
		logger       *slog.Logger
		nowFn        func() time.Time
		pollInterval time.Duration

		mu      sync.Mutex
		running bool
		cancel  context.CancelFunc
		done    chan struct{}
	}

	claimedScheduleRow struct {
		id                 string
		nextRunAt          time.Time
		pausedAt           *time.Time
		triggerRequestedAt *time.Time
	}

	plannedDispatchEntry struct {
		periodicID   string
		periodicKind PeriodicKind
		trigger      string
	}

	plannedScheduleUpdate struct {
		id               string
		nextRunAt        time.Time
		clearTrigger     bool
		lastEnqueuedAt   time.Time
		lastLogicalRunAt *time.Time
		lastJobParamIdx  int
		enqueued         bool
	}

	periodicRowScanner interface {
		Scan(dest ...any) error
	}

	periodicRowQuerier interface {
		QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	}
)

// WithPeriodicSchema targets the PostgreSQL schema containing sys_periodic_schedules
// (defaults to "public" when empty).
func WithPeriodicSchema(schema string) PeriodicOption {
	return func(o *periodicQueryOptions) {
		o.periodicSchema = schema
	}
}

// WithRiverSchema targets the PostgreSQL schema containing river_job for live execution
// state enrichment joins (defaults to "public" when empty).
func WithRiverSchema(schema string) PeriodicOption {
	return func(o *periodicQueryOptions) {
		o.riverSchema = schema
	}
}

// ListPeriodicSchedules returns the bounded catalog of durable periodic schedules ordered by ID,
// enriched with live River state for each schedule's most recently enqueued job.
func ListPeriodicSchedules(
	ctx context.Context,
	reader db.GlobalReader,
	opts ...PeriodicOption,
) ([]PeriodicScheduleRecord, error) {
	if reader == nil {
		return nil, errors.New("jobs: ListPeriodicSchedules requires a non-nil reader")
	}
	periodicSchema, riverSchema, err := resolvePeriodicSchemas(opts...)
	if err != nil {
		return nil, err
	}
	q := buildPeriodicSQL(periodicSchema, riverSchema)
	rows, err := raw.UnwrapGlobalReader(reader).Query(ctx, q.listSchedules, periodicListMaxRows)
	if err != nil {
		return nil, fmt.Errorf("jobs: query periodic schedules: %w", err)
	}
	defer rows.Close()

	var out []PeriodicScheduleRecord
	for rows.Next() {
		rec, sErr := scanPeriodicScheduleRow(rows)
		if sErr != nil {
			return nil, fmt.Errorf("jobs: scan periodic schedule: %w", sErr)
		}
		out = append(out, rec)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, fmt.Errorf("jobs: iterate periodic schedules: %w", rowsErr)
	}
	return out, nil
}

// GetPeriodicSchedule fetches a single durable periodic schedule by ID, returning ErrPeriodicScheduleNotFound if absent.
func GetPeriodicSchedule(
	ctx context.Context,
	reader db.GlobalReader,
	id string,
	opts ...PeriodicOption,
) (PeriodicScheduleRecord, error) {
	if reader == nil {
		return PeriodicScheduleRecord{}, errors.New("jobs: GetPeriodicSchedule requires a non-nil reader")
	}
	periodicSchema, riverSchema, err := resolvePeriodicSchemas(opts...)
	if err != nil {
		return PeriodicScheduleRecord{}, err
	}
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return PeriodicScheduleRecord{}, ErrPeriodicScheduleNotFound
	}
	q := buildPeriodicSQL(periodicSchema, riverSchema)
	return getPeriodicScheduleFromQuerier(ctx, raw.UnwrapGlobalReader(reader), q.getSchedule, trimmed)
}

// ListPeriodicJobRuns returns the schedule metadata and its bounded recent retained River job runs
// ordered newest-first (by job ID descending). limit defaults to 20 when <= 0 and is capped at 50.
func ListPeriodicJobRuns(
	ctx context.Context,
	reader db.GlobalReader,
	id string,
	limit int,
	opts ...PeriodicOption,
) (PeriodicScheduleRecord, []PeriodicJobRun, error) {
	rec, err := GetPeriodicSchedule(ctx, reader, id, opts...)
	if err != nil {
		return PeriodicScheduleRecord{}, nil, err
	}
	riverKind, argKey, err := periodicKindToRiverFilter(rec.Kind)
	if err != nil {
		return PeriodicScheduleRecord{}, nil, fmt.Errorf("jobs: list periodic job runs (%s): %w", rec.ID, err)
	}
	filterJSON, err := json.Marshal(map[string]string{argKey: rec.ID})
	if err != nil {
		return PeriodicScheduleRecord{}, nil, fmt.Errorf("jobs: encode periodic job run filter (%s): %w", rec.ID, err)
	}
	periodicSchema, riverSchema, err := resolvePeriodicSchemas(opts...)
	if err != nil {
		return PeriodicScheduleRecord{}, nil, err
	}
	q := buildPeriodicSQL(periodicSchema, riverSchema)
	rows, err := raw.UnwrapGlobalReader(reader).Query(
		ctx,
		q.listRuns,
		riverKind,
		string(filterJSON),
		normalizePeriodicRunLimit(limit),
	)
	if err != nil {
		return PeriodicScheduleRecord{}, nil, fmt.Errorf("jobs: query periodic job runs (%s): %w", rec.ID, err)
	}
	defer rows.Close()

	runs, err := collectPeriodicJobRuns(rows)
	if err != nil {
		return PeriodicScheduleRecord{}, nil, fmt.Errorf("jobs: scan periodic job runs (%s): %w", rec.ID, err)
	}
	return rec, runs, nil
}

// SetPeriodicSchedulePausedTx pauses or resumes automatic dispatch for a durable periodic schedule inside tx.
// Only paused_at and updated_at are mutated, matching column-level admin write grants.
func SetPeriodicSchedulePausedTx(
	ctx context.Context,
	tx db.GlobalTx,
	id string,
	paused bool,
	now time.Time,
	opts ...PeriodicOption,
) (PeriodicScheduleRecord, error) {
	periodicSchema, riverSchema, err := resolvePeriodicSchemas(opts...)
	if err != nil {
		return PeriodicScheduleRecord{}, err
	}
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return PeriodicScheduleRecord{}, ErrPeriodicScheduleNotFound
	}
	q := buildPeriodicSQL(periodicSchema, riverSchema)
	ts := normalizeUTCClock(now)
	pgTx := raw.UnwrapGlobalTx(tx)
	var updatedID string
	if err := pgTx.QueryRow(ctx, q.setSchedulePaused, trimmed, paused, ts).Scan(&updatedID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return PeriodicScheduleRecord{}, ErrPeriodicScheduleNotFound
		}
		return PeriodicScheduleRecord{}, fmt.Errorf("jobs: set periodic schedule paused (%s): %w", trimmed, err)
	}
	return getPeriodicScheduleFromQuerier(ctx, pgTx, q.getSchedule, updatedID)
}

// RequestPeriodicScheduleTriggerTx marks a durable periodic schedule for an immediate out-of-band run inside tx
// without shifting next_run_at. Only trigger_requested_at and updated_at are mutated.
func RequestPeriodicScheduleTriggerTx(
	ctx context.Context,
	tx db.GlobalTx,
	id string,
	now time.Time,
	opts ...PeriodicOption,
) (PeriodicScheduleRecord, error) {
	periodicSchema, riverSchema, err := resolvePeriodicSchemas(opts...)
	if err != nil {
		return PeriodicScheduleRecord{}, err
	}
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return PeriodicScheduleRecord{}, ErrPeriodicScheduleNotFound
	}
	q := buildPeriodicSQL(periodicSchema, riverSchema)
	ts := normalizeUTCClock(now)
	pgTx := raw.UnwrapGlobalTx(tx)
	var updatedID string
	if err := pgTx.QueryRow(ctx, q.requestTrigger, trimmed, ts).Scan(&updatedID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return PeriodicScheduleRecord{}, ErrPeriodicScheduleNotFound
		}
		return PeriodicScheduleRecord{}, fmt.Errorf("jobs: request periodic schedule trigger (%s): %w", trimmed, err)
	}
	return getPeriodicScheduleFromQuerier(ctx, pgTx, q.getSchedule, updatedID)
}

func resolvePeriodicSchemas(opts ...PeriodicOption) (string, string, error) {
	var qo periodicQueryOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&qo)
		}
	}
	periodicSchema, err := validateSchemaName(qo.periodicSchema)
	if err != nil {
		return "", "", fmt.Errorf("jobs: periodic_schema: %w", err)
	}
	riverSchema, err := validateSchemaName(qo.riverSchema)
	if err != nil {
		return "", "", fmt.Errorf("jobs: river_schema: %w", err)
	}
	return periodicSchema, riverSchema, nil
}

func buildPeriodicSQL(periodicSchema, riverSchema string) periodicSQL {
	schedTable := pgx.Identifier{periodicSchema, "sys_periodic_schedules"}.Sanitize()
	jobTable := pgx.Identifier{riverSchema, "river_job"}.Sanitize()
	queueTable := pgx.Identifier{riverSchema, "river_queue"}.Sanitize()
	return periodicSQL{
		syncSchedule:          fmt.Sprintf(tmplSyncPeriodicSchedule, schedTable, schedTable, schedTable, schedTable),
		claimDueOrTriggered:   fmt.Sprintf(tmplClaimDueOrTriggered, schedTable, schedTable, schedTable),
		updateClaimedSchedule: fmt.Sprintf(tmplUpdateClaimedSchedule, schedTable),
		nextDueTimestamp:      fmt.Sprintf(tmplNextDueTimestamp, schedTable),
		listSchedules:         fmt.Sprintf(tmplListPeriodicSchedules, schedTable, jobTable, queueTable),
		getSchedule:           fmt.Sprintf(tmplGetPeriodicSchedule, schedTable, jobTable, queueTable),
		listRuns:              fmt.Sprintf(tmplListPeriodicJobRuns, jobTable),
		setSchedulePaused:     fmt.Sprintf(tmplSetSchedulePaused, schedTable),
		requestTrigger:        fmt.Sprintf(tmplRequestScheduleTrigger, schedTable),
	}
}

func normalizePeriodicRunLimit(limit int) int {
	if limit <= 0 {
		return defaultPeriodicRunHistoryLimit
	}
	return min(limit, maxPeriodicRunHistoryLimit)
}

func periodicKindToRiverFilter(kind PeriodicKind) (string, string, error) {
	switch kind {
	case PeriodicKindFanout:
		return fanoutScanJobKind, "scanner_id", nil
	case PeriodicKindCleanup:
		return periodicCleanupJobKind, "cleanup_id", nil
	case PeriodicKindTicker:
		return periodicTickerJobKind, "ticker_id", nil
	default:
		return "", "", fmt.Errorf("unsupported periodic kind %q", kind)
	}
}

func collectPeriodicJobRuns(rows pgx.Rows) ([]PeriodicJobRun, error) {
	var out []PeriodicJobRun
	for rows.Next() {
		run, err := scanPeriodicJobRunRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, run)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func scanPeriodicJobRunRow(row periodicRowScanner) (PeriodicJobRun, error) {
	var (
		run            PeriodicJobRun
		state          string
		rawLogicalRun  string
		attemptedBy    []string
		rawErrorValues [][]byte
	)
	err := row.Scan(
		&run.JobID,
		&state,
		&run.Attempt,
		&run.MaxAttempts,
		&run.CreatedAt,
		&run.ScheduledAt,
		&run.AttemptedAt,
		&run.FinalizedAt,
		&rawLogicalRun,
		&attemptedBy,
		&rawErrorValues,
	)
	if err != nil {
		return PeriodicJobRun{}, err
	}
	parsedErrors, err := parsePeriodicJobErrors(rawErrorValues)
	if err != nil {
		return PeriodicJobRun{}, err
	}
	run.State = JobState(state)
	run.CreatedAt = run.CreatedAt.UTC()
	run.ScheduledAt = run.ScheduledAt.UTC()
	run.AttemptedAt = normalizeOptionalUTC(run.AttemptedAt)
	run.FinalizedAt = normalizeOptionalUTC(run.FinalizedAt)
	run.LogicalRunAt = parseOptionalLogicalRunAt(rawLogicalRun)
	if len(attemptedBy) > 0 {
		run.AttemptedBy = attemptedBy
	}
	run.Errors = parsedErrors
	return run, nil
}

func parseOptionalLogicalRunAt(rawVal string) *time.Time {
	trimmed := strings.TrimSpace(rawVal)
	if trimmed == "" {
		return nil
	}
	if parsed, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		u := parsed.UTC()
		return &u
	}
	if parsed, err := time.Parse(time.RFC3339, trimmed); err == nil {
		u := parsed.UTC()
		return &u
	}
	return nil
}

func parsePeriodicJobErrors(rawItems [][]byte) ([]AttemptError, error) {
	if len(rawItems) == 0 {
		return nil, nil
	}
	out := make([]AttemptError, 0, len(rawItems))
	for _, rawItem := range rawItems {
		if len(rawItem) == 0 {
			continue
		}
		var ae AttemptError
		if err := json.Unmarshal(rawItem, &ae); err != nil {
			return nil, fmt.Errorf("unmarshal attempt error: %w", err)
		}
		if !ae.At.IsZero() {
			ae.At = ae.At.UTC()
		}
		out = append(out, ae)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func getPeriodicScheduleFromQuerier(ctx context.Context, q periodicRowQuerier, querySQL, id string) (PeriodicScheduleRecord, error) {
	rec, err := scanPeriodicScheduleRow(q.QueryRow(ctx, querySQL, id))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return PeriodicScheduleRecord{}, ErrPeriodicScheduleNotFound
		}
		return PeriodicScheduleRecord{}, fmt.Errorf("jobs: get periodic schedule (%s): %w", id, err)
	}
	return rec, nil
}

func scanPeriodicScheduleRow(row periodicRowScanner) (PeriodicScheduleRecord, error) {
	var (
		rec             PeriodicScheduleRecord
		kind            string
		missedRunPolicy string
		lastJobState    string
	)
	err := row.Scan(
		&rec.ID,
		&kind,
		&rec.Queue,
		&rec.ScheduleSpec,
		&missedRunPolicy,
		&rec.NextRunAt,
		&rec.PausedAt,
		&rec.TriggerRequestedAt,
		&rec.LastEnqueuedAt,
		&rec.LastLogicalRunAt,
		&rec.LastEnqueuedJobID,
		&lastJobState,
		&rec.LastJobAttempt,
		&rec.LastJobAttemptedAt,
		&rec.LastJobFinalizedAt,
		&rec.LastJobError,
		&rec.QueuePausedAt,
		&rec.QueueUpdatedAt,
		&rec.UpdatedAt,
	)
	if err != nil {
		return PeriodicScheduleRecord{}, err
	}
	rec.Kind = PeriodicKind(kind)
	rec.MissedRunPolicy = MissedRunPolicy(missedRunPolicy)
	rec.NextRunAt = rec.NextRunAt.UTC()
	rec.UpdatedAt = rec.UpdatedAt.UTC()
	rec.PausedAt = normalizeOptionalUTC(rec.PausedAt)
	rec.TriggerRequestedAt = normalizeOptionalUTC(rec.TriggerRequestedAt)
	rec.LastEnqueuedAt = normalizeOptionalUTC(rec.LastEnqueuedAt)
	rec.LastLogicalRunAt = normalizeOptionalUTC(rec.LastLogicalRunAt)
	rec.LastJobAttemptedAt = normalizeOptionalUTC(rec.LastJobAttemptedAt)
	rec.LastJobFinalizedAt = normalizeOptionalUTC(rec.LastJobFinalizedAt)
	rec.QueuePausedAt = normalizeOptionalUTC(rec.QueuePausedAt)
	rec.QueueUpdatedAt = normalizeOptionalUTC(rec.QueueUpdatedAt)
	if lastJobState != "" {
		rec.LastJobState = JobState(lastJobState)
	}
	return rec, nil
}

func normalizeOptionalUTC(ts *time.Time) *time.Time {
	if ts == nil {
		return nil
	}
	u := ts.UTC()
	return &u
}

func normalizeUTCClock(now time.Time) time.Time {
	if now.IsZero() {
		return time.Now().UTC()
	}
	return now.UTC()
}

func normalizeMissedRunPolicy(policy MissedRunPolicy) (MissedRunPolicy, error) {
	switch policy {
	case "", MissedRunSkip:
		return MissedRunSkip, nil
	case MissedRunCatchUp:
		return MissedRunCatchUp, nil
	default:
		return "", fmt.Errorf("invalid missed_run_policy %q (must be %q or %q)", policy, MissedRunSkip, MissedRunCatchUp)
	}
}

func normalizeMaxCatchUp(policy MissedRunPolicy, maxCatchUp int) (int, error) {
	if maxCatchUp < 0 || maxCatchUp > maxAllowedCatchUpPerTick {
		return 0, fmt.Errorf("max_catch_up_per_tick must be between 0 and %d (got %d)", maxAllowedCatchUpPerTick, maxCatchUp)
	}
	if policy != MissedRunCatchUp {
		return 0, nil
	}
	if maxCatchUp == 0 {
		return defaultMaxCatchUpPerTick, nil
	}
	return maxCatchUp, nil
}

func formatIntervalScheduleSpec(interval time.Duration) string {
	return "every " + interval.String()
}

func formatCronScheduleSpec(expr string) string {
	return "cron " + strings.Join(strings.Fields(expr), " ")
}

func activeStateUniqueOpts() river.UniqueOpts {
	return river.UniqueOpts{
		ByArgs: true,
		ByState: []rivertype.JobState{
			rivertype.JobStateAvailable,
			rivertype.JobStatePending,
			rivertype.JobStateRunning,
			rivertype.JobStateRetryable,
			rivertype.JobStateScheduled,
		},
	}
}

func newPeriodicScheduler(
	pool *db.Pool,
	riverClient *river.Client[pgx.Tx],
	periodicSchema, riverSchema string,
	entries []periodicScheduleEntry,
	metrics *periodicMetricsRecorder,
	logger *slog.Logger,
	nowFn func() time.Time,
) *periodicScheduler {
	if pool == nil || riverClient == nil || len(entries) == 0 {
		return nil
	}
	if strings.TrimSpace(periodicSchema) == "" {
		periodicSchema = defaultSchemaName
	}
	if strings.TrimSpace(riverSchema) == "" {
		riverSchema = defaultSchemaName
	}
	byID := make(map[string]periodicScheduleEntry, len(entries))
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		byID[entry.id] = entry
		ids = append(ids, entry.id)
	}
	slices.Sort(ids)
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &periodicScheduler{
		pool:         pool,
		river:        riverClient,
		queries:      buildPeriodicSQL(periodicSchema, riverSchema),
		entriesByID:  byID,
		sortedIDs:    ids,
		metrics:      metrics,
		logger:       logger,
		nowFn:        nowFn,
		pollInterval: defaultSchedulerPollInterval,
	}
}

// Sync idempotently registers all compiled periodic entries in <periodic_schema>.sys_periodic_schedules
// while preserving persisted next_run_at, pause state, and manual trigger requests across restarts.
func (s *periodicScheduler) Sync(ctx context.Context) error {
	if s == nil || len(s.sortedIDs) == 0 {
		return nil
	}
	syncCtx, cancel := context.WithTimeout(ctx, schedulerQueryTimeout)
	defer cancel()

	tx, err := s.pool.RawPool().Begin(syncCtx)
	if err != nil {
		return fmt.Errorf("jobs: begin periodic schedule sync tx: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(syncCtx)) }()

	now := s.nowFn().UTC()
	for _, id := range s.sortedIDs {
		entry := s.entriesByID[id]
		initialNext := initialNextRunAt(entry, now)
		if _, execErr := tx.Exec(
			syncCtx,
			s.queries.syncSchedule,
			entry.id,
			string(entry.kind),
			entry.queue,
			entry.scheduleSpec,
			string(entry.missedRunPolicy),
			initialNext,
			now,
		); execErr != nil {
			return fmt.Errorf("jobs: sync periodic schedule %q: %w", entry.id, execErr)
		}
	}
	if err := tx.Commit(syncCtx); err != nil {
		return fmt.Errorf("jobs: commit periodic schedule sync: %w", err)
	}
	return nil
}

// StartLoop launches the background durable schedule polling loop.
func (s *periodicScheduler) StartLoop(ctx context.Context) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return
	}
	loopCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	s.running = true
	s.cancel = cancel
	s.done = done
	s.mu.Unlock()

	go s.runLoop(loopCtx, done)
}

// Stop terminates the background polling loop and waits for any in-flight tick transaction to finish.
func (s *periodicScheduler) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return
	}
	cancel := s.cancel
	done := s.done
	s.running = false
	s.cancel = nil
	s.done = nil
	s.mu.Unlock()

	cancel()
	<-done
}

// TickOnce claims due or manually triggered schedules and atomically inserts their River jobs
// and updates <periodic_schema>.sys_periodic_schedules inside one PostgreSQL transaction.
func (s *periodicScheduler) TickOnce(ctx context.Context) (int, error) {
	processed, _, err := s.tickOnce(ctx)
	return processed, err
}

func (s *periodicScheduler) runLoop(ctx context.Context, done chan struct{}) {
	defer close(done)

	for {
		processed, hasMore, err := s.safeTickOnce(ctx)
		if err != nil && ctx.Err() == nil && s.logger != nil {
			s.logger.ErrorContext(ctx, "jobs_periodic_scheduler_tick_failed", slog.String("error", err.Error()))
		}
		if ctx.Err() != nil {
			return
		}
		wait := s.nextWaitDuration(ctx, processed > 0 && hasMore)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return
		case <-timer.C:
		}
	}
}

func (s *periodicScheduler) safeTickOnce(ctx context.Context) (int, bool, error) {
	var (
		processed int
		hasMore   bool
		err       error
	)
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				if s.logger != nil {
					s.logger.ErrorContext(
						context.WithoutCancel(ctx),
						"jobs_periodic_scheduler_tick_panicked",
						slog.String("panic", fmt.Sprint(rec)),
						slog.String("stack", string(debug.Stack())),
					)
				}
				processed = 0
				hasMore = false
				err = nil
			}
		}()
		processed, hasMore, err = s.tickOnce(ctx)
	}()
	return processed, hasMore, err
}

func (s *periodicScheduler) nextWaitDuration(ctx context.Context, immediateFollowUp bool) time.Duration {
	if immediateFollowUp {
		return schedulerMinPollInterval
	}
	maxWait := s.pollInterval
	if maxWait <= 0 {
		maxWait = defaultSchedulerPollInterval
	}
	if dueWait, ok := s.queryNextDueWait(ctx, maxWait); ok {
		return dueWait
	}
	return maxWait + randomPollJitter(schedulerPollJitterMax)
}

func (s *periodicScheduler) queryNextDueWait(ctx context.Context, maxWait time.Duration) (time.Duration, bool) {
	if s.pool == nil {
		return 0, false
	}
	queryCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var nextDue *time.Time
	if err := s.pool.RawPool().QueryRow(queryCtx, s.queries.nextDueTimestamp, s.sortedIDs).Scan(&nextDue); err != nil || nextDue == nil {
		return 0, false
	}
	until := nextDue.UTC().Sub(s.nowFn().UTC())
	if until <= 0 {
		return schedulerMinPollInterval, true
	}
	if until < maxWait {
		return max(until, schedulerMinPollInterval), true
	}
	return 0, false
}

func randomPollJitter(maxJitter time.Duration) time.Duration {
	if maxJitter <= 0 {
		return 0
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(maxJitter)))
	if err != nil {
		return 0
	}
	return time.Duration(n.Int64())
}

func (s *periodicScheduler) tickOnce(ctx context.Context) (int, bool, error) {
	if s == nil || len(s.sortedIDs) == 0 {
		return 0, false, nil
	}
	txCtx, cancel := context.WithTimeout(ctx, schedulerQueryTimeout)
	defer cancel()

	tx, err := s.pool.RawPool().Begin(txCtx)
	if err != nil {
		return 0, false, fmt.Errorf("jobs: begin periodic tick tx: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(txCtx)) }()

	now := s.nowFn().UTC()
	claimed, err := queryClaimedSchedules(txCtx, tx, s.queries.claimDueOrTriggered, s.sortedIDs, now)
	if err != nil || len(claimed) == 0 {
		return 0, false, err
	}

	insertParams, dispatches, updates, hasMoreCatchUp := s.planClaimedDispatches(claimed, now)
	insertResults, err := s.insertPlannedDispatches(txCtx, tx, insertParams)
	if err != nil {
		return 0, false, err
	}
	if err := applyClaimedScheduleUpdates(txCtx, tx, s.queries.updateClaimedSchedule, updates, insertResults); err != nil {
		return 0, false, err
	}
	if err := tx.Commit(txCtx); err != nil {
		return 0, false, fmt.Errorf("jobs: commit periodic tick tx: %w", err)
	}
	s.recordDispatchedMetrics(ctx, dispatches, insertResults)
	return len(insertParams), hasMoreCatchUp || len(claimed) >= periodicClaimBatchLimit, nil
}

func (s *periodicScheduler) recordDispatchedMetrics(
	ctx context.Context,
	dispatches []plannedDispatchEntry,
	insertResults []*rivertype.JobInsertResult,
) {
	if s == nil || s.metrics == nil {
		return
	}
	for i, d := range dispatches {
		if i < len(insertResults) && insertResults[i] != nil && insertResults[i].UniqueSkippedAsDuplicate {
			continue
		}
		s.metrics.recordDispatched(ctx, d.periodicID, d.periodicKind, d.trigger, 1)
	}
}

func (s *periodicScheduler) insertPlannedDispatches(
	ctx context.Context,
	tx pgx.Tx,
	insertParams []river.InsertManyParams,
) ([]*rivertype.JobInsertResult, error) {
	if len(insertParams) == 0 {
		return nil, nil
	}
	results, err := s.river.InsertManyTx(ctx, tx, insertParams)
	if err != nil {
		return nil, fmt.Errorf("jobs: insert periodic batch (%d jobs): %w", len(insertParams), err)
	}
	return results, nil
}

func applyClaimedScheduleUpdates(
	ctx context.Context,
	tx pgx.Tx,
	updateSQL string,
	updates []plannedScheduleUpdate,
	insertResults []*rivertype.JobInsertResult,
) error {
	for _, upd := range updates {
		lastJobID := extractInsertedJobID(insertResults, upd.lastJobParamIdx)
		if _, err := tx.Exec(
			ctx,
			updateSQL,
			upd.id,
			upd.nextRunAt,
			upd.clearTrigger,
			upd.enqueued,
			upd.lastEnqueuedAt,
			upd.lastLogicalRunAt,
			lastJobID,
		); err != nil {
			return fmt.Errorf("jobs: update periodic schedule %q: %w", upd.id, err)
		}
	}
	return nil
}

func extractInsertedJobID(insertResults []*rivertype.JobInsertResult, idx int) *int64 {
	if idx < 0 || idx >= len(insertResults) || insertResults[idx] == nil || insertResults[idx].Job == nil {
		return nil
	}
	jid := insertResults[idx].Job.ID
	return &jid
}

func queryClaimedSchedules(ctx context.Context, tx pgx.Tx, querySQL string, ids []string, now time.Time) ([]claimedScheduleRow, error) {
	rows, err := tx.Query(ctx, querySQL, ids, now, periodicClaimBatchLimit)
	if err != nil {
		return nil, fmt.Errorf("jobs: claim due periodic schedules: %w", err)
	}
	defer rows.Close()

	var claimed []claimedScheduleRow
	for rows.Next() {
		var r claimedScheduleRow
		if scanErr := rows.Scan(&r.id, &r.nextRunAt, &r.pausedAt, &r.triggerRequestedAt); scanErr != nil {
			return nil, fmt.Errorf("jobs: scan claimed periodic schedule: %w", scanErr)
		}
		r.nextRunAt = r.nextRunAt.UTC()
		claimed = append(claimed, r)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, fmt.Errorf("jobs: iterate claimed periodic schedules: %w", rowsErr)
	}
	return claimed, nil
}

func (s *periodicScheduler) planClaimedDispatches(
	claimed []claimedScheduleRow,
	now time.Time,
) ([]river.InsertManyParams, []plannedDispatchEntry, []plannedScheduleUpdate, bool) {
	insertParams := make([]river.InsertManyParams, 0, len(claimed))
	dispatches := make([]plannedDispatchEntry, 0, len(claimed))
	updates := make([]plannedScheduleUpdate, 0, len(claimed))
	hasMore := false

	for _, row := range claimed {
		entry, ok := s.entriesByID[row.id]
		if !ok {
			continue
		}
		upd, rowHasMore := planSingleClaimedSchedule(entry, row, now, &insertParams, &dispatches)
		if rowHasMore {
			hasMore = true
		}
		updates = append(updates, upd)
	}
	return insertParams, dispatches, updates, hasMore
}

func planSingleClaimedSchedule(
	entry periodicScheduleEntry,
	row claimedScheduleRow,
	now time.Time,
	insertParams *[]river.InsertManyParams,
	dispatches *[]plannedDispatchEntry,
) (plannedScheduleUpdate, bool) {
	upd := plannedScheduleUpdate{
		id:              row.id,
		nextRunAt:       row.nextRunAt,
		lastEnqueuedAt:  now,
		lastJobParamIdx: -1,
	}
	if row.triggerRequestedAt != nil {
		args, rOpts := entry.buildManual()
		*insertParams = append(*insertParams, river.InsertManyParams{Args: args, InsertOpts: rOpts})
		*dispatches = append(*dispatches, plannedDispatchEntry{
			periodicID:   entry.id,
			periodicKind: entry.kind,
			trigger:      periodicTriggerManual,
		})
		upd.clearTrigger = true
		upd.enqueued = true
		upd.lastJobParamIdx = len(*insertParams) - 1
	}
	if row.pausedAt != nil || row.nextRunAt.After(now) {
		return upd, false
	}
	if entry.missedRunPolicy == MissedRunCatchUp {
		nextCur, lastLogical, more := planCatchUpDispatches(entry, row.nextRunAt, now, insertParams, dispatches)
		upd.nextRunAt = nextCur
		upd.lastLogicalRunAt = lastLogical
		if lastLogical != nil {
			upd.enqueued = true
			upd.lastJobParamIdx = len(*insertParams) - 1
		}
		return upd, more
	}
	args, rOpts := entry.buildScheduled(nil)
	*insertParams = append(*insertParams, river.InsertManyParams{Args: args, InsertOpts: rOpts})
	*dispatches = append(*dispatches, plannedDispatchEntry{
		periodicID:   entry.id,
		periodicKind: entry.kind,
		trigger:      periodicTriggerScheduled,
	})
	logical := row.nextRunAt
	upd.nextRunAt = advanceNextRunPast(entry, row.nextRunAt, now)
	upd.lastLogicalRunAt = &logical
	upd.enqueued = true
	upd.lastJobParamIdx = len(*insertParams) - 1
	return upd, false
}

func planCatchUpDispatches(
	entry periodicScheduleEntry,
	startAt, now time.Time,
	insertParams *[]river.InsertManyParams,
	dispatches *[]plannedDispatchEntry,
) (time.Time, *time.Time, bool) {
	limit := entry.maxCatchUp
	if limit <= 0 {
		limit = defaultMaxCatchUpPerTick
	}
	cur := startAt.UTC()
	var lastLogical *time.Time
	for emitted := 0; emitted < limit && !cur.After(now); emitted++ {
		tick := cur
		args, rOpts := entry.buildScheduled(&tick)
		*insertParams = append(*insertParams, river.InsertManyParams{
			Args:       args,
			InsertOpts: rOpts,
		})
		*dispatches = append(*dispatches, plannedDispatchEntry{
			periodicID:   entry.id,
			periodicKind: entry.kind,
			trigger:      periodicTriggerCatchUp,
		})
		lastLogical = &tick
		next := nextTickStrictlyAfter(entry, cur, now)
		if next.IsZero() {
			return advanceNextRunPast(entry, cur, now), lastLogical, false
		}
		cur = next
	}
	return cur, lastLogical, !cur.After(now)
}

func initialNextRunAt(entry periodicScheduleEntry, now time.Time) time.Time {
	if entry.runOnStart {
		return now
	}
	next := entry.schedule.Next(now)
	if next.IsZero() || !next.After(now) {
		return now.Add(time.Minute)
	}
	return next.UTC()
}

func advanceNextRunPast(entry periodicScheduleEntry, current, now time.Time) time.Time {
	if entry.interval > 0 {
		if !current.After(now) {
			intervalNS := int64(entry.interval)
			steps := int64(now.Sub(current))/intervalNS + 1
			return current.Add(time.Duration(steps * intervalNS)).UTC()
		}
		return current.Add(entry.interval).UTC()
	}

	cur := current.UTC()
	for range maxAdvanceScheduleIterations {
		next := entry.schedule.Next(cur).UTC()
		if next.IsZero() || !next.After(cur) {
			break
		}
		cur = next
		if cur.After(now) {
			return cur
		}
	}
	fallback := entry.schedule.Next(now).UTC()
	if !fallback.IsZero() && fallback.After(now) {
		return fallback
	}
	return now.Add(time.Minute).UTC()
}

func nextTickStrictlyAfter(entry periodicScheduleEntry, current, now time.Time) time.Time {
	next := entry.schedule.Next(current).UTC()
	if !next.IsZero() && next.After(current) {
		return next
	}
	if entry.interval > 0 {
		return current.Add(entry.interval).UTC()
	}
	fallback := entry.schedule.Next(now).UTC()
	if !fallback.IsZero() && fallback.After(now) {
		return fallback
	}
	return time.Time{}
}

func resolveExecutionClock(nowFn func() time.Time, logicalRunAt *time.Time) time.Time {
	if logicalRunAt != nil && !logicalRunAt.IsZero() {
		return logicalRunAt.UTC()
	}
	if nowFn != nil {
		return nowFn().UTC()
	}
	return time.Now().UTC()
}
