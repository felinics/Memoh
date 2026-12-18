package jobs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const defaultListQueuesLimit = 100

var (
	// ErrJobNotFound is returned when a job lookup or mutation targets an ID that does not exist.
	ErrJobNotFound = errors.New("jobs: job not found")
	// ErrQueueNotFound is returned when a queue lookup or control call targets a queue that does not exist.
	ErrQueueNotFound = errors.New("jobs: queue not found")
)

// JobInfo is a read-only snapshot of a persisted River job row without exposing River types.
type JobInfo struct {
	// ID is the unique River job identifier.
	ID int64
	// Kind is the River job kind.
	Kind string
	// Queue is the River queue name.
	Queue string
	// State is the current River lifecycle state.
	State JobState
	// Priority is the scheduling priority (1 highest .. 4 lowest).
	Priority int
	// Attempt is the number of execution attempts made so far.
	Attempt int
	// MaxAttempts is the total attempt budget before discard.
	MaxAttempts int
	// CreatedAt is when the job was inserted.
	CreatedAt time.Time
	// ScheduledAt is when the job is eligible to run.
	ScheduledAt time.Time
	// AttemptedAt is when the job was last attempted, if ever.
	AttemptedAt *time.Time
	// FinalizedAt is when the job reached a terminal state, if finalized.
	FinalizedAt *time.Time
	// AttemptedBy lists River client IDs that have attempted this job.
	AttemptedBy []string
	// Tags holds River filter tags attached to the job.
	Tags []string
	// EncodedArgs holds the raw JSON-encoded job arguments.
	EncodedArgs []byte
	// Metadata holds the raw JSON metadata object.
	Metadata []byte
	// Errors records per-attempt failure details in chronological order.
	Errors []AttemptError
}

// QueueInfo is a read-only snapshot of a persisted River queue row without exposing River types.
type QueueInfo struct {
	// Name is the River queue name.
	Name string
	// CreatedAt is when the queue row was created.
	CreatedAt time.Time
	// UpdatedAt is when the queue row was last refreshed by an active worker.
	UpdatedAt time.Time
	// PausedAt is non-nil when the queue is currently paused.
	PausedAt *time.Time
}

// GetJob fetches a persisted River job row by ID, returning ErrJobNotFound if absent.
func (c *Client) GetJob(ctx context.Context, jobID int64) (JobInfo, error) {
	if c == nil || c.river == nil {
		return JobInfo{}, errors.New("jobs: GetJob requires a non-nil client")
	}
	row, err := c.river.JobGet(ctx, jobID)
	if err != nil {
		return JobInfo{}, mapJobErr("GetJob", jobID, err)
	}
	return jobInfoFromRow(row), nil
}

// GetJobTx fetches a persisted River job row by ID inside tx, returning ErrJobNotFound if absent.
func (c *Client) GetJobTx(ctx context.Context, tx db.WriteTx, jobID int64) (JobInfo, error) {
	if c == nil || c.river == nil {
		return JobInfo{}, errors.New("jobs: GetJobTx requires a non-nil client")
	}
	row, err := c.river.JobGetTx(ctx, raw.UnwrapWriteTx(tx), jobID)
	if err != nil {
		return JobInfo{}, mapJobErr("GetJobTx", jobID, err)
	}
	return jobInfoFromRow(row), nil
}

// CancelJob cancels a job by ID (or marks a running job for cancellation), returning ErrJobNotFound if absent.
func (c *Client) CancelJob(ctx context.Context, jobID int64) (JobInfo, error) {
	if c == nil || c.river == nil {
		return JobInfo{}, errors.New("jobs: CancelJob requires a non-nil client")
	}
	row, err := c.river.JobCancel(ctx, jobID)
	if err != nil {
		return JobInfo{}, mapJobErr("CancelJob", jobID, err)
	}
	return jobInfoFromRow(row), nil
}

// CancelJobTx cancels a job by ID inside tx, returning ErrJobNotFound if absent.
func (c *Client) CancelJobTx(ctx context.Context, tx db.WriteTx, jobID int64) (JobInfo, error) {
	if c == nil || c.river == nil {
		return JobInfo{}, errors.New("jobs: CancelJobTx requires a non-nil client")
	}
	row, err := c.river.JobCancelTx(ctx, raw.UnwrapWriteTx(tx), jobID)
	if err != nil {
		return JobInfo{}, mapJobErr("CancelJobTx", jobID, err)
	}
	return jobInfoFromRow(row), nil
}

// RetryJob marks a non-running job immediately available for retry, clearing any prior discard
// reconciliation metadata atomically, and returning ErrJobNotFound if absent.
func (c *Client) RetryJob(ctx context.Context, jobID int64) (JobInfo, error) {
	if c == nil || c.river == nil {
		return JobInfo{}, errors.New("jobs: RetryJob requires a non-nil client")
	}
	if c.pool == nil {
		row, err := c.river.JobRetry(ctx, jobID)
		if err != nil {
			return JobInfo{}, mapJobErr("RetryJob", jobID, err)
		}
		return jobInfoFromRow(row), nil
	}
	tx, err := c.pool.RawPool().Begin(ctx)
	if err != nil {
		return JobInfo{}, fmt.Errorf("jobs: RetryJob (%d): begin tx: %w", jobID, err)
	}
	defer rollbackTx(ctx, tx)
	row, err := c.retryJobPgxTx(ctx, tx, "RetryJob", jobID)
	if err != nil {
		return JobInfo{}, err
	}
	if commitErr := tx.Commit(ctx); commitErr != nil {
		return JobInfo{}, fmt.Errorf("jobs: RetryJob (%d): commit tx: %w", jobID, commitErr)
	}
	return jobInfoFromRow(row), nil
}

// RetryJobTx marks a non-running job immediately available for retry inside tx, clearing any prior
// discard reconciliation metadata atomically, and returning ErrJobNotFound if absent.
func (c *Client) RetryJobTx(ctx context.Context, tx db.WriteTx, jobID int64) (JobInfo, error) {
	if c == nil || c.river == nil {
		return JobInfo{}, errors.New("jobs: RetryJobTx requires a non-nil client")
	}
	pgxTx := raw.UnwrapWriteTx(tx)
	if pgxTx == nil {
		return JobInfo{}, errors.New("jobs: RetryJobTx requires a non-nil tx")
	}
	row, err := c.retryJobPgxTx(ctx, pgxTx, "RetryJobTx", jobID)
	if err != nil {
		return JobInfo{}, err
	}
	return jobInfoFromRow(row), nil
}

// PauseQueue pauses fetching on the named queue (or "*" for all queues), returning ErrQueueNotFound if absent.
func (c *Client) PauseQueue(ctx context.Context, name string) error {
	if c == nil || c.river == nil {
		return errors.New("jobs: PauseQueue requires a non-nil client")
	}
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return errors.New("jobs: PauseQueue requires a non-empty queue name")
	}
	if err := c.river.QueuePause(ctx, trimmed, nil); err != nil {
		return mapQueueErr("PauseQueue", trimmed, err)
	}
	return nil
}

// ResumeQueue resumes fetching on the named queue (or "*" for all queues), returning ErrQueueNotFound if absent.
func (c *Client) ResumeQueue(ctx context.Context, name string) error {
	if c == nil || c.river == nil {
		return errors.New("jobs: ResumeQueue requires a non-nil client")
	}
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return errors.New("jobs: ResumeQueue requires a non-empty queue name")
	}
	if err := c.river.QueueResume(ctx, trimmed, nil); err != nil {
		return mapQueueErr("ResumeQueue", trimmed, err)
	}
	return nil
}

// GetQueue fetches queue metadata and pause status by name, returning ErrQueueNotFound if absent.
func (c *Client) GetQueue(ctx context.Context, name string) (QueueInfo, error) {
	if c == nil || c.river == nil {
		return QueueInfo{}, errors.New("jobs: GetQueue requires a non-nil client")
	}
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return QueueInfo{}, errors.New("jobs: GetQueue requires a non-empty queue name")
	}
	q, err := c.river.QueueGet(ctx, trimmed)
	if err != nil {
		return QueueInfo{}, mapQueueErr("GetQueue", trimmed, err)
	}
	return queueInfoFromRiver(q), nil
}

// ListQueues lists active River queues up to limit (defaults to 100 when limit <= 0).
func (c *Client) ListQueues(ctx context.Context, limit int) ([]QueueInfo, error) {
	if c == nil || c.river == nil {
		return nil, errors.New("jobs: ListQueues requires a non-nil client")
	}
	if limit <= 0 {
		limit = defaultListQueuesLimit
	}
	res, err := c.river.QueueList(ctx, river.NewQueueListParams().First(limit))
	if err != nil {
		return nil, fmt.Errorf("jobs: ListQueues: %w", err)
	}
	out := make([]QueueInfo, len(res.Queues))
	for i, q := range res.Queues {
		out[i] = queueInfoFromRiver(q)
	}
	return out, nil
}

func (c *Client) retryJobPgxTx(ctx context.Context, tx pgx.Tx, op string, jobID int64) (*rivertype.JobRow, error) {
	row, err := c.river.JobRetryTx(ctx, tx, jobID)
	if err != nil {
		return nil, mapJobErr(op, jobID, err)
	}
	if row.State != rivertype.JobStateAvailable || !hasDiscardReconcileMetadata(row.Metadata) {
		return row, nil
	}
	schema := strings.TrimSpace(c.schema)
	if schema == "" {
		schema = defaultSchemaName
	}
	jobTable := pgx.Identifier{schema, riverJobTableName}.Sanitize()
	var updatedMeta []byte
	if scanErr := tx.QueryRow(ctx, fmt.Sprintf(tmplClearOnDiscardMetadata, jobTable), row.ID).Scan(&updatedMeta); scanErr != nil {
		return nil, fmt.Errorf("jobs: %s (%d): clear discard metadata: %w", op, jobID, scanErr)
	}
	row.Metadata = updatedMeta
	return row, nil
}

func mapJobErr(op string, jobID int64, err error) error {
	if errors.Is(err, rivertype.ErrNotFound) {
		return fmt.Errorf("jobs: %s (%d): %w", op, jobID, ErrJobNotFound)
	}
	return fmt.Errorf("jobs: %s (%d): %w", op, jobID, err)
}

func mapQueueErr(op, name string, err error) error {
	if errors.Is(err, rivertype.ErrNotFound) {
		return fmt.Errorf("jobs: %s (%q): %w", op, name, ErrQueueNotFound)
	}
	return fmt.Errorf("jobs: %s (%q): %w", op, name, err)
}

func jobInfoFromRow(row *rivertype.JobRow) JobInfo {
	if row == nil {
		return JobInfo{}
	}
	return JobInfo{
		ID:          row.ID,
		Kind:        row.Kind,
		Queue:       row.Queue,
		State:       JobState(row.State),
		Priority:    row.Priority,
		Attempt:     row.Attempt,
		MaxAttempts: row.MaxAttempts,
		CreatedAt:   row.CreatedAt.UTC(),
		ScheduledAt: row.ScheduledAt.UTC(),
		AttemptedAt: normalizeOptionalUTC(row.AttemptedAt),
		FinalizedAt: normalizeOptionalUTC(row.FinalizedAt),
		AttemptedBy: slices.Clone(row.AttemptedBy),
		Tags:        slices.Clone(row.Tags),
		EncodedArgs: slices.Clone(row.EncodedArgs),
		Metadata:    slices.Clone(row.Metadata),
		Errors:      convertAttemptErrors(row.Errors),
	}
}

func queueInfoFromRiver(q *rivertype.Queue) QueueInfo {
	if q == nil {
		return QueueInfo{}
	}
	return QueueInfo{
		Name:      q.Name,
		CreatedAt: q.CreatedAt.UTC(),
		UpdatedAt: q.UpdatedAt.UTC(),
		PausedAt:  normalizeOptionalUTC(q.PausedAt),
	}
}

func convertAttemptErrors(src []rivertype.AttemptError) []AttemptError {
	if len(src) == 0 {
		return nil
	}
	out := make([]AttemptError, len(src))
	for i, ae := range src {
		out[i] = AttemptError{
			At:      ae.At.UTC(),
			Attempt: ae.Attempt,
			Error:   ae.Error,
			Trace:   ae.Trace,
		}
	}
	return out
}
