package jobs

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river/rivertype"

	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	metadataKeyOnDiscardDone       = "memoh_on_discard_done"
	metadataKeyOnDiscardPending    = "memoh_on_discard_pending"
	metadataKeyOnDiscardAt         = "memoh_on_discard_at"
	metadataKeyOnDiscardAttempts   = "memoh_on_discard_attempts"
	metadataKeyOnDiscardLeaseUntil = "memoh_on_discard_lease_until"
	metadataKeyCancelAttemptedAt   = "cancel_attempted_at"

	riverRescuerErrorMessage           = "Stuck job rescued by JobRescuer"
	defaultDiscardReconcileInterval    = 30 * time.Second
	defaultDiscardReconcileLookback    = 7 * 24 * time.Hour
	defaultDiscardReconcileBatchSize   = 10
	discardReconcileLeaseHeadroom      = 20 * time.Second
	defaultDiscardReconcileLease       = time.Duration(defaultDiscardReconcileBatchSize)*(defaultDiscardTimeout+discardMetadataUpdateTimeout) + discardReconcileLeaseHeadroom
	defaultDiscardReconcileMaxAttempts = 5
	discardReconcileQueryTimeout       = 15 * time.Second
	discardMetadataUpdateTimeout       = 5 * time.Second

	tmplClaimUnreconciledDiscards = `
WITH candidates AS (
    (
        SELECT id, finalized_at
        FROM %s
        WHERE state = 'discarded'
          AND finalized_at IS NOT NULL
          AND finalized_at >= $1
          AND kind = ANY($2::text[])
          AND NOT (metadata ? 'memoh_on_discard_done')
          AND (
              metadata ? 'memoh_on_discard_pending'
              OR (
                  array_length(errors, 1) >= 1
                  AND errors[array_length(errors, 1)]->>'error' = $3
              )
          )
          AND COALESCE((metadata->>'memoh_on_discard_attempts')::int, 0) < $4
          AND (
              NOT (metadata ? 'memoh_on_discard_lease_until')
              OR NULLIF(metadata->>'memoh_on_discard_lease_until', '')::timestamptz <= $5
          )
        ORDER BY finalized_at ASC, id ASC
        LIMIT $6
    )
    UNION ALL
    (
        SELECT id, finalized_at
        FROM %s
        WHERE state = 'cancelled'
          AND finalized_at IS NOT NULL
          AND finalized_at >= $1
          AND kind = ANY($2::text[])
          AND NOT (metadata ? 'memoh_on_discard_done')
          AND (
              metadata ? 'memoh_on_discard_pending'
              OR metadata ? 'cancel_attempted_at'
              OR (
                  array_length(errors, 1) >= 1
                  AND errors[array_length(errors, 1)]->>'error' = $3
              )
          )
          AND COALESCE((metadata->>'memoh_on_discard_attempts')::int, 0) < $4
          AND (
              NOT (metadata ? 'memoh_on_discard_lease_until')
              OR NULLIF(metadata->>'memoh_on_discard_lease_until', '')::timestamptz <= $5
          )
        ORDER BY finalized_at ASC, id ASC
        LIMIT $6
    )
),
locked AS (
    SELECT j.id
    FROM %s j
    JOIN candidates c ON c.id = j.id
    WHERE j.state IN ('discarded', 'cancelled')
      AND j.finalized_at IS NOT NULL
      AND NOT (j.metadata ? 'memoh_on_discard_done')
      AND (
          j.metadata ? 'memoh_on_discard_pending'
          OR (j.state = 'cancelled' AND j.metadata ? 'cancel_attempted_at')
          OR (
              array_length(j.errors, 1) >= 1
              AND j.errors[array_length(j.errors, 1)]->>'error' = $3
          )
      )
      AND COALESCE((j.metadata->>'memoh_on_discard_attempts')::int, 0) < $4
      AND (
          NOT (j.metadata ? 'memoh_on_discard_lease_until')
          OR NULLIF(j.metadata->>'memoh_on_discard_lease_until', '')::timestamptz <= $5
      )
    ORDER BY c.finalized_at ASC, j.id ASC
    LIMIT $6
    FOR UPDATE OF j SKIP LOCKED
)
UPDATE %s j
SET metadata = j.metadata || jsonb_build_object(
    'memoh_on_discard_attempts', COALESCE((j.metadata->>'memoh_on_discard_attempts')::int, 0) + 1,
    'memoh_on_discard_lease_until', $7::text
)
FROM locked l
WHERE j.id = l.id
RETURNING j.id, j.kind, j.queue, j.attempt, j.max_attempts, j.args,
          j.created_at, j.scheduled_at, j.attempted_at, j.finalized_at, j.tags, j.metadata, j.errors`

	tmplMarkOnDiscardDone = `
UPDATE %s
SET metadata = (metadata - 'memoh_on_discard_lease_until' - 'memoh_on_discard_pending')
    || jsonb_build_object('memoh_on_discard_done', true, 'memoh_on_discard_at', $2::text)
WHERE id = $1`

	tmplMarkOnDiscardDoneFenced = `
UPDATE %s
SET metadata = (metadata - 'memoh_on_discard_lease_until' - 'memoh_on_discard_pending')
    || jsonb_build_object('memoh_on_discard_done', true, 'memoh_on_discard_at', $2::text)
WHERE id = $1
  AND state IN ('discarded', 'cancelled')
  AND finalized_at = $3
  AND metadata->>'memoh_on_discard_lease_until' = $4`

	tmplMarkOnDiscardPending = `
UPDATE %s
SET metadata = metadata || jsonb_build_object('memoh_on_discard_pending', true)
WHERE id = $1`

	tmplClearOnDiscardMetadata = `
UPDATE %s
SET metadata = metadata
    - 'memoh_on_discard_done'
    - 'memoh_on_discard_pending'
    - 'memoh_on_discard_at'
    - 'memoh_on_discard_attempts'
    - 'memoh_on_discard_lease_until'
WHERE id = $1
  AND state = 'available'
RETURNING metadata`
)

type discardReconciler struct {
	pool        *db.Pool
	reg         *Registry
	kinds       []string
	claimSQL    string
	completeSQL string
	lookback    time.Duration
	interval    time.Duration
	lease       time.Duration
	batchSize   int
	maxAttempts int
	logger      *slog.Logger
	nowFn       func() time.Time

	mu      sync.Mutex
	running bool
	cancel  context.CancelFunc
	done    chan struct{}
}

func resolveDiscardLookback(retention time.Duration) time.Duration {
	if retention > 0 {
		return retention
	}
	return defaultDiscardReconcileLookback
}

func newDiscardReconciler(
	pool *db.Pool,
	reg *Registry,
	riverSchema string,
	lookback time.Duration,
	logger *slog.Logger,
	nowFn func() time.Time,
) *discardReconciler {
	if pool == nil || reg == nil {
		return nil
	}
	kinds := reg.discardKinds()
	if len(kinds) == 0 {
		return nil
	}
	if strings.TrimSpace(riverSchema) == "" {
		riverSchema = defaultSchemaName
	}
	if lookback <= 0 {
		lookback = defaultDiscardReconcileLookback
	}
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	jobTable := pgx.Identifier{riverSchema, riverJobTableName}.Sanitize()
	return &discardReconciler{
		pool:        pool,
		reg:         reg,
		kinds:       kinds,
		claimSQL:    fmt.Sprintf(tmplClaimUnreconciledDiscards, jobTable, jobTable, jobTable, jobTable),
		completeSQL: fmt.Sprintf(tmplMarkOnDiscardDoneFenced, jobTable),
		lookback:    lookback,
		interval:    defaultDiscardReconcileInterval,
		lease:       defaultDiscardReconcileLease,
		batchSize:   defaultDiscardReconcileBatchSize,
		maxAttempts: defaultDiscardReconcileMaxAttempts,
		logger:      logger,
		nowFn:       nowFn,
	}
}

// StartLoop launches the background reconciler that invokes OnDiscard for jobs rescued directly
// to discarded or cancelled by River JobRescuer or whose prior in-process OnDiscard failed transiently.
func (r *discardReconciler) StartLoop(ctx context.Context) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return
	}
	loopCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	r.running = true
	r.cancel = cancel
	r.done = done
	r.mu.Unlock()

	go r.runLoop(loopCtx, done)
}

// Stop terminates the background reconciler loop and waits for any in-flight batch to finish.
func (r *discardReconciler) Stop() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if !r.running {
		r.mu.Unlock()
		return
	}
	cancel := r.cancel
	done := r.done
	r.running = false
	r.cancel = nil
	r.done = nil
	r.mu.Unlock()

	cancel()
	<-done
}

// ReconcileOnce claims one bounded batch of unreconciled discarded or rescued-cancelled River jobs
// using short-lived row locks, runs each task's OnDiscard callback outside the claim transaction,
// and marks completed jobs so concurrent or subsequent passes skip them.
func (r *discardReconciler) ReconcileOnce(ctx context.Context) (int, error) {
	if r == nil || r.pool == nil || r.reg == nil || len(r.kinds) == 0 {
		return 0, nil
	}
	claimed, leaseUntil, err := r.claimBatch(ctx)
	if err != nil {
		return 0, err
	}
	if len(claimed) == 0 {
		return 0, nil
	}

	reconciled := 0
	for _, row := range claimed {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return reconciled, ctxErr
		}
		lastErr := extractLastAttemptError(row.Errors, row.Metadata)
		handled, discardErr := r.reg.invokeErrorDiscard(ctx, row, lastErr)
		if handled && discardErr != nil {
			if r.logger != nil {
				r.logger.ErrorContext(context.WithoutCancel(ctx), "jobs_on_discard_reconcile_failed",
					slog.String("job_kind", row.Kind),
					slog.Int64("job_id", row.ID),
					slog.Int("attempt", row.Attempt),
					slog.String("error", discardErr.Error()),
				)
			}
			continue
		}
		marked, markErr := r.markDone(ctx, row.ID, row.FinalizedAt, leaseUntil)
		if markErr != nil {
			if r.logger != nil {
				r.logger.WarnContext(context.WithoutCancel(ctx), "jobs_on_discard_metadata_mark_failed",
					slog.String("job_kind", row.Kind),
					slog.Int64("job_id", row.ID),
					slog.String("error", markErr.Error()),
				)
			}
			continue
		}
		if marked {
			reconciled++
		}
	}
	return reconciled, nil
}

func (r *discardReconciler) runLoop(ctx context.Context, done chan struct{}) {
	defer close(done)

	r.runPass(ctx)
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.runPass(ctx)
		}
	}
}

func (r *discardReconciler) runPass(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	if _, err := r.ReconcileOnce(ctx); err != nil && ctx.Err() == nil && r.logger != nil {
		r.logger.ErrorContext(ctx, "jobs_discard_reconciler_pass_failed",
			slog.String("error", err.Error()),
		)
	}
}

func (r *discardReconciler) claimBatch(ctx context.Context) ([]*rivertype.JobRow, string, error) {
	claimCtx, cancel := context.WithTimeout(ctx, discardReconcileQueryTimeout)
	defer cancel()

	tx, err := r.pool.RawPool().Begin(claimCtx)
	if err != nil {
		return nil, "", fmt.Errorf("jobs: begin discard reconcile claim tx: %w", err)
	}
	defer rollbackTx(claimCtx, tx)

	now := r.nowFn().UTC()
	cutoff := now.Add(-r.lookback)
	leaseUntil := now.Add(r.lease).Format(time.RFC3339Nano)

	rows, err := tx.Query(
		claimCtx,
		r.claimSQL,
		cutoff,
		r.kinds,
		riverRescuerErrorMessage,
		r.maxAttempts,
		now,
		r.batchSize,
		leaseUntil,
	)
	if err != nil {
		return nil, "", fmt.Errorf("jobs: query unreconciled discarded jobs: %w", err)
	}

	claimed, scanErr := scanDiscardedJobRows(rows)
	rows.Close()
	if scanErr != nil {
		return nil, "", scanErr
	}
	if err := tx.Commit(claimCtx); err != nil {
		return nil, "", fmt.Errorf("jobs: commit discard reconcile claim tx: %w", err)
	}
	return claimed, leaseUntil, nil
}

func (r *discardReconciler) markDone(ctx context.Context, jobID int64, finalizedAt *time.Time, leaseUntil string) (bool, error) {
	if finalizedAt == nil || leaseUntil == "" {
		return false, nil
	}
	markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discardMetadataUpdateTimeout)
	defer cancel()
	tag, err := r.pool.RawPool().Exec(
		markCtx,
		r.completeSQL,
		jobID,
		r.nowFn().UTC().Format(time.RFC3339Nano),
		finalizedAt.UTC(),
		leaseUntil,
	)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func scanDiscardedJobRows(rows pgx.Rows) ([]*rivertype.JobRow, error) {
	var out []*rivertype.JobRow
	for rows.Next() {
		var (
			row         rivertype.JobRow
			attempt     int32
			maxAttempts int32
			rawErrors   [][]byte
		)
		if err := rows.Scan(
			&row.ID,
			&row.Kind,
			&row.Queue,
			&attempt,
			&maxAttempts,
			&row.EncodedArgs,
			&row.CreatedAt,
			&row.ScheduledAt,
			&row.AttemptedAt,
			&row.FinalizedAt,
			&row.Tags,
			&row.Metadata,
			&rawErrors,
		); err != nil {
			return nil, fmt.Errorf("jobs: scan unreconciled discarded job: %w", err)
		}
		row.Attempt = int(attempt)
		row.MaxAttempts = int(maxAttempts)
		row.CreatedAt = row.CreatedAt.UTC()
		row.ScheduledAt = row.ScheduledAt.UTC()
		row.AttemptedAt = normalizeOptionalUTC(row.AttemptedAt)
		row.FinalizedAt = normalizeOptionalUTC(row.FinalizedAt)
		parsedErrors, err := parseRiverAttemptErrors(rawErrors)
		if err != nil {
			return nil, fmt.Errorf("jobs: parse discarded job errors (id=%d): %w", row.ID, err)
		}
		row.Errors = parsedErrors
		out = append(out, &row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("jobs: iterate unreconciled discarded jobs: %w", err)
	}
	return out, nil
}

func parseRiverAttemptErrors(rawItems [][]byte) ([]rivertype.AttemptError, error) {
	if len(rawItems) == 0 {
		return nil, nil
	}
	out := make([]rivertype.AttemptError, 0, len(rawItems))
	for _, rawItem := range rawItems {
		if len(rawItem) == 0 {
			continue
		}
		var ae rivertype.AttemptError
		if err := json.Unmarshal(rawItem, &ae); err != nil {
			return nil, err
		}
		if !ae.At.IsZero() {
			ae.At = ae.At.UTC()
		}
		out = append(out, ae)
	}
	return out, nil
}

func extractLastAttemptError(attemptErrs []rivertype.AttemptError, rawMeta []byte) error {
	for _, ae := range slices.Backward(attemptErrs) {
		if msg := strings.TrimSpace(ae.Error); msg != "" {
			return errors.New(msg)
		}
	}
	if metadataHasKey(rawMeta, metadataKeyCancelAttemptedAt) {
		return rivertype.ErrJobCancelledRemotely
	}
	return errors.New("jobs: job discarded after exhausting attempts")
}

func hasDiscardReconcileMetadata(rawMeta []byte) bool {
	return metadataHasKey(
		rawMeta,
		metadataKeyOnDiscardDone,
		metadataKeyOnDiscardPending,
		metadataKeyOnDiscardAt,
		metadataKeyOnDiscardAttempts,
		metadataKeyOnDiscardLeaseUntil,
	)
}

func metadataHasKey(rawMeta []byte, keys ...string) bool {
	if len(rawMeta) == 0 || len(keys) == 0 {
		return false
	}
	var obj map[string]jsontext.Value
	if err := json.Unmarshal(rawMeta, &obj); err != nil {
		return false
	}
	for _, key := range keys {
		if _, ok := obj[key]; ok {
			return true
		}
	}
	return false
}

func markRiverJobDiscardMetadata(ctx context.Context, pool *db.Pool, riverSchema string, jobID int64, discardErr error) error {
	if pool == nil || jobID <= 0 {
		return nil
	}
	if strings.TrimSpace(riverSchema) == "" {
		riverSchema = defaultSchemaName
	}
	jobTable := pgx.Identifier{riverSchema, riverJobTableName}.Sanitize()
	markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discardMetadataUpdateTimeout)
	defer cancel()
	if discardErr == nil {
		_, err := pool.RawPool().Exec(
			markCtx,
			fmt.Sprintf(tmplMarkOnDiscardDone, jobTable),
			jobID,
			time.Now().UTC().Format(time.RFC3339Nano),
		)
		return err
	}
	_, err := pool.RawPool().Exec(markCtx, fmt.Sprintf(tmplMarkOnDiscardPending, jobTable), jobID)
	return err
}
