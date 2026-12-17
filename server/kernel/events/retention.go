package events

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

const (
	// PeriodicPurgeInboxID is the canonical periodic cleanup ID pruning aged sys_event_inbox rows.
	PeriodicPurgeInboxID = "kernel.events.purge_inbox"

	defaultRetentionWindow     = 90 * 24 * time.Hour
	defaultRetentionInterval   = time.Hour
	defaultRetentionTimeout    = 2 * time.Minute
	defaultRetentionBatchLimit = 2000
	defaultRetentionMaxBatches = 25

	tmplDeleteExpiredEventInboxBatch = `
WITH doomed AS (
    SELECT consumer_name, event_id
    FROM %s
    WHERE processed_at < $1
    ORDER BY processed_at ASC
    LIMIT $2
)
DELETE FROM %s AS i
USING doomed AS d
WHERE i.consumer_name = d.consumer_name
  AND i.event_id = d.event_id`
)

// ErrRetentionNotConfigured indicates a retention cleanup call was invoked without a db.Transactor.
var ErrRetentionNotConfigured = errors.New("events: retention cleanup requires a non-nil transactor")

// RetentionOption customizes periodic sys_event_inbox retention cleanup.
type RetentionOption func(*retentionConfig)

type retentionConfig struct {
	queue       string
	inboxSchema string
	retention   time.Duration
	interval    time.Duration
	timeout     time.Duration
	batchLimit  int
	maxBatches  int
	now         func() time.Time
}

// WithRetentionQueue overrides the River queue on which periodic sys_event_inbox retention cleanup executes.
func WithRetentionQueue(queue string) RetentionOption {
	return func(c *retentionConfig) {
		if trimmed := strings.TrimSpace(queue); trimmed != "" {
			c.queue = trimmed
		}
	}
}

// WithRetentionInboxSchema overrides the PostgreSQL schema containing sys_event_inbox for retention cleanup.
// Panics on invalid SQL identifiers during startup configuration.
func WithRetentionInboxSchema(schema string) RetentionOption {
	validated, err := validateSchemaName(schema)
	if err != nil {
		panic(err.Error())
	}
	return func(c *retentionConfig) {
		c.inboxSchema = validated
	}
}

// WithRetentionWindow overrides how long processed sys_event_inbox rows are retained.
func WithRetentionWindow(d time.Duration) RetentionOption {
	return func(c *retentionConfig) {
		if d > 0 {
			c.retention = d
		}
	}
}

// WithRetentionInterval overrides the periodic cleanup cadence.
func WithRetentionInterval(d time.Duration) RetentionOption {
	return func(c *retentionConfig) {
		if d > 0 {
			c.interval = d
		}
	}
}

// WithRetentionClock overrides the clock used to compute retention cutoffs.
func WithRetentionClock(nowFn func() time.Time) RetentionOption {
	return func(c *retentionConfig) {
		if nowFn != nil {
			c.now = nowFn
		}
	}
}

// RegisterRetentionCleanup registers a bounded Type 2 periodic cleanup job to prune aged sys_event_inbox rows
// so the idempotency table does not grow unboundedly.
// RunOnStart defaults to true (deduplicated per interval bucket via River UniqueOpts) so frequent worker
// restarts never starve retention pruning.
func RegisterRetentionCleanup(reg *jobs.Registry, transactor db.Transactor, opts ...RetentionOption) {
	if reg == nil {
		return
	}
	jobs.RegisterPeriodicCleanup(reg, retentionCleanupSpec(transactor, opts...))
}

// PurgeEventInboxBatch deletes up to limit rows from public.sys_event_inbox with processed_at strictly before cutoff.
func PurgeEventInboxBatch(ctx context.Context, transactor db.Transactor, cutoff time.Time, limit int) (int64, error) {
	return PurgeEventInboxBatchInSchema(ctx, transactor, defaultInboxSchema, cutoff, limit)
}

// PurgeEventInboxBatchInSchema deletes up to limit rows from <schema>.sys_event_inbox with processed_at strictly before cutoff.
func PurgeEventInboxBatchInSchema(
	ctx context.Context,
	transactor db.Transactor,
	schema string,
	cutoff time.Time,
	limit int,
) (int64, error) {
	if transactor == nil {
		return 0, ErrRetentionNotConfigured
	}
	validSchema, err := validateSchemaName(schema)
	if err != nil {
		return 0, err
	}
	if limit <= 0 {
		limit = defaultRetentionBatchLimit
	}
	tableRef := inboxTableRef(validSchema)
	query := fmt.Sprintf(tmplDeleteExpiredEventInboxBatch, tableRef, tableRef)

	var deleted int64
	err = transactor.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		tag, execErr := raw.UnwrapGlobalTx(tx).Exec(txCtx, query, cutoff.UTC(), limit)
		if execErr != nil {
			return execErr
		}
		deleted = tag.RowsAffected()
		return nil
	})
	return deleted, err
}

func retentionCleanupSpec(transactor db.Transactor, opts ...RetentionOption) jobs.CleanupSpec {
	cfg := retentionConfig{
		inboxSchema: defaultInboxSchema,
		retention:   defaultRetentionWindow,
		interval:    defaultRetentionInterval,
		timeout:     defaultRetentionTimeout,
		batchLimit:  defaultRetentionBatchLimit,
		maxBatches:  defaultRetentionMaxBatches,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return jobs.CleanupSpec{
		ID:         PeriodicPurgeInboxID,
		Queue:      cfg.queue,
		Interval:   cfg.interval,
		Timeout:    cfg.timeout,
		BatchLimit: cfg.batchLimit,
		MaxBatches: cfg.maxBatches,
		Now:        cfg.now,
		DeleteBatch: func(ctx context.Context, now time.Time, limit int) (int64, error) {
			return PurgeEventInboxBatchInSchema(ctx, transactor, cfg.inboxSchema, now.UTC().Add(-cfg.retention), limit)
		},
	}
}
