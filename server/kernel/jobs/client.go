package jobs

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"
	"go.opentelemetry.io/otel/propagation"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

const (
	traceParentHeader         = "traceparent"
	traceStateHeader          = "tracestate"
	requestIDMetadataKey      = "request_id"
	riverMigrateUnlockTimeout = 10 * time.Second
	migratorPoolMaxConns      = int32(2)
	migratorPoolName          = "migrator"

	riverRoleGrantsSQL = `
DO $$
DECLARE
    tbl RECORD;
    seq RECORD;
    rw_role TEXT;
BEGIN
    FOR tbl IN
        SELECT tablename FROM pg_tables WHERE schemaname = 'public' AND tablename LIKE 'river_%'
    LOOP
        FOREACH rw_role IN ARRAY ARRAY['role_app_tenant', 'role_admin_rw', 'role_worker']
        LOOP
            IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = rw_role) THEN
                EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.%I TO %I', tbl.tablename, rw_role);
            END IF;
        END LOOP;
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
            EXECUTE format('GRANT SELECT ON TABLE public.%I TO role_admin_ro', tbl.tablename);
        END IF;
    END LOOP;

    FOR seq IN
        SELECT sequencename FROM pg_sequences WHERE schemaname = 'public' AND sequencename LIKE 'river_%'
    LOOP
        FOREACH rw_role IN ARRAY ARRAY['role_app_tenant', 'role_admin_rw', 'role_worker']
        LOOP
            IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = rw_role) THEN
                EXECUTE format('GRANT USAGE, SELECT ON SEQUENCE public.%I TO %I', seq.sequencename, rw_role);
            END IF;
        END LOOP;
    END LOOP;
END
$$;`
)

// MigrateSchema applies River's internal schema migrations using migratorPool
// and grants least-privilege River table/sequence access to non-superuser runtime roles.
func MigrateSchema(ctx context.Context, migratorPool *pgxpool.Pool) error {
	lockConn, err := migratorPool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("jobs: acquire river migration lock conn: %w", err)
	}
	defer lockConn.Release()

	var lockID int64
	if qErr := lockConn.QueryRow(ctx, "SELECT hashtextextended('memoh.migrate.river', 0)").Scan(&lockID); qErr != nil {
		return fmt.Errorf("jobs: compute river migration lock key: %w", qErr)
	}
	if _, execErr := lockConn.Exec(ctx, "SELECT pg_advisory_lock($1)", lockID); execErr != nil {
		return fmt.Errorf("jobs: acquire river migration advisory lock: %w", execErr)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), riverMigrateUnlockTimeout)
		defer cancel()
		// Best-effort explicit unlock; migratorPool teardown also releases session advisory locks on disconnect.
		_, _ = lockConn.Exec(unlockCtx, "SELECT pg_advisory_unlock($1)", lockID)
	}()

	migrator, err := rivermigrate.New(riverpgxv5.New(migratorPool), nil)
	if err != nil {
		return fmt.Errorf("jobs: create river migrator: %w", err)
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		return fmt.Errorf("jobs: migrate river schema: %w", err)
	}
	if _, err := migratorPool.Exec(ctx, riverRoleGrantsSQL); err != nil {
		return fmt.Errorf("jobs: grant river runtime privileges: %w", err)
	}
	return nil
}

// MigrateWithConfig validates cfg, opens a short-lived migrator pool (MaxConns=2, MinConns=0,
// PoolName="migrator", DisablePoolStats=true), runs MigrateSchema, and closes the pool before returning.
func MigrateWithConfig(ctx context.Context, cfg db.MigrateConfig) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	migPool, err := db.Open(ctx, buildMigratorPoolConfig(cfg))
	if err != nil {
		return fmt.Errorf("jobs: open migrator pool: %w", err)
	}
	defer migPool.Close()
	return MigrateSchema(ctx, migPool.RawPool())
}

// Start begins background River polling.
func (c *Client) Start(ctx context.Context) error {
	return c.river.Start(ctx)
}

// Stop drains in-flight jobs within the configured DrainTimeout using context.WithoutCancel
// so SIGTERM does not abort graceful drain prematurely.
func (c *Client) Stop(ctx context.Context) error {
	if _, hasDeadline := ctx.Deadline(); hasDeadline && ctx.Err() == nil {
		return c.river.Stop(ctx)
	}
	budget := c.drainTimeout
	if budget <= 0 {
		budget = DefaultWorkerConfig().DrainTimeout
	}
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
	defer cancel()
	return c.river.Stop(drainCtx)
}

// Insert enqueues a single River job outside an explicit caller transaction.
func (c *Client) Insert(ctx context.Context, args JobArgs, opts *InsertOpts) error {
	if args == nil {
		return errors.New("jobs: Insert: args must not be nil")
	}
	rOpts := c.buildRiverInsertOpts(ctx, args, opts)
	if _, err := c.river.Insert(ctx, args, rOpts); err != nil {
		return fmt.Errorf("jobs: Insert (%s): %w", args.Kind(), err)
	}
	return nil
}

// InsertTx enqueues a River job inside the caller's active read-write transaction (db.Tx or db.GlobalTx).
func (c *Client) InsertTx(ctx context.Context, tx db.WriteTx, args JobArgs, opts *InsertOpts) error {
	return c.insertPgxTx(ctx, raw.UnwrapWriteTx(tx), "InsertTx", args, opts)
}

// InsertMany enqueues a batch of jobs outside an explicit caller transaction and reports inserted vs deduplicated counts.
func (c *Client) InsertMany(ctx context.Context, items []BatchItem) (BatchResult, error) {
	if len(items) == 0 {
		return BatchResult{}, nil
	}
	params, err := c.buildRiverInsertManyParams(ctx, items)
	if err != nil {
		return BatchResult{}, fmt.Errorf("jobs: InsertMany: %w", err)
	}
	results, err := c.river.InsertMany(ctx, params)
	if err != nil {
		return BatchResult{}, fmt.Errorf("jobs: InsertMany (%d items): %w", len(items), err)
	}
	var out BatchResult
	for _, res := range results {
		if res != nil && res.UniqueSkippedAsDuplicate {
			out.Deduplicated++
		} else {
			out.Inserted++
		}
	}
	return out, nil
}

// InsertManyTx enqueues a batch of River jobs inside the caller's active read-write transaction (db.Tx or db.GlobalTx).
func (c *Client) InsertManyTx(ctx context.Context, tx db.WriteTx, items []BatchItem) error {
	if len(items) == 0 {
		return nil
	}
	if len(items) == 1 {
		return c.InsertTx(ctx, tx, items[0].Args, items[0].Opts)
	}
	return c.insertManyPgxTx(ctx, raw.UnwrapWriteTx(tx), "InsertManyTx", items)
}

// WaitUntilIdle blocks until no available or running jobs remain in River, using River's
// native event subscription instead of fixed sleeps.
func (c *Client) WaitUntilIdle(ctx context.Context, timeout time.Duration) error {
	if c == nil || c.river == nil {
		return errors.New("jobs: WaitUntilIdle requires a non-nil client")
	}
	if timeout <= 0 {
		timeout = defaultWaitIdleTimeout
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	subCh, cancelSub := c.river.Subscribe(
		river.EventKindJobCompleted,
		river.EventKindJobFailed,
		river.EventKindJobCancelled,
		river.EventKindJobSnoozed,
		river.EventKindJobInterrupted,
	)
	defer cancelSub()

	ticker := time.NewTicker(defaultIdleRecheckInterval)
	defer ticker.Stop()

	for {
		busy, err := c.hasActiveJobs(waitCtx)
		if err != nil {
			return fmt.Errorf("jobs: WaitUntilIdle check: %w", err)
		}
		if !busy {
			return nil
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("jobs: WaitUntilIdle timed out: %w", waitCtx.Err())
		case <-subCh:
		case <-ticker.C:
		}
	}
}

// RetryJob marks a non-running job immediately available for retry via River's official JobRetry API.
func (c *Client) RetryJob(ctx context.Context, jobID int64) error {
	if c == nil || c.river == nil {
		return errors.New("jobs: RetryJob requires a non-nil client")
	}
	if _, err := c.river.JobRetry(ctx, jobID); err != nil {
		return fmt.Errorf("jobs: RetryJob (%d): %w", jobID, err)
	}
	return nil
}

// JobIDsByKind lists job IDs matching kind and optional states via River's official JobList API.
func (c *Client) JobIDsByKind(ctx context.Context, kind string, states ...JobState) ([]int64, error) {
	if c == nil || c.river == nil {
		return nil, errors.New("jobs: JobIDsByKind requires a non-nil client")
	}
	params := river.NewJobListParams().First(1000)
	if trimmed := strings.TrimSpace(kind); trimmed != "" {
		params = params.Kinds(trimmed)
	}
	if len(states) > 0 {
		rStates := make([]rivertype.JobState, len(states))
		for i, st := range states {
			rStates[i] = rivertype.JobState(st)
		}
		params = params.States(rStates...)
	}
	res, err := c.river.JobList(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("jobs: JobIDsByKind (%s): %w", kind, err)
	}
	ids := make([]int64, len(res.Jobs))
	for i, j := range res.Jobs {
		ids[i] = j.ID
	}
	return ids, nil
}

func (c *Client) hasActiveJobs(ctx context.Context) (bool, error) {
	params := river.NewJobListParams().
		States(rivertype.JobStateAvailable, rivertype.JobStateRunning).
		First(1)
	res, err := c.river.JobList(ctx, params)
	if err != nil {
		return false, err
	}
	return len(res.Jobs) > 0, nil
}

func (c *Client) insertPgxTx(ctx context.Context, pgxTx pgx.Tx, method string, args JobArgs, opts *InsertOpts) error {
	if args == nil {
		return fmt.Errorf("jobs: %s: args must not be nil", method)
	}
	rOpts := c.buildRiverInsertOpts(ctx, args, opts)
	if _, err := c.river.InsertTx(ctx, pgxTx, args, rOpts); err != nil {
		return fmt.Errorf("jobs: %s (%s): %w", method, args.Kind(), err)
	}
	return nil
}

func (c *Client) insertManyPgxTx(ctx context.Context, pgxTx pgx.Tx, method string, items []BatchItem) error {
	params, err := c.buildRiverInsertManyParams(ctx, items)
	if err != nil {
		return fmt.Errorf("jobs: %s: %w", method, err)
	}
	if _, err := c.river.InsertManyTx(ctx, pgxTx, params); err != nil {
		return fmt.Errorf("jobs: %s (%d items): %w", method, len(items), err)
	}
	return nil
}

func (c *Client) buildRiverInsertManyParams(ctx context.Context, items []BatchItem) ([]river.InsertManyParams, error) {
	meta := traceMetadataFromContext(ctx)
	params := make([]river.InsertManyParams, len(items))
	for i, item := range items {
		if item.Args == nil {
			return nil, fmt.Errorf("item[%d] args must not be nil", i)
		}
		merged := mergeTaskInsertOpts(item.Args, item.Opts)
		params[i] = river.InsertManyParams{
			Args:       item.Args,
			InsertOpts: toRiverInsertOpts(merged, meta),
		}
	}
	return params, nil
}

func (*Client) buildRiverInsertOpts(ctx context.Context, args JobArgs, opts *InsertOpts) *river.InsertOpts {
	merged := mergeTaskInsertOpts(args, opts)
	return toRiverInsertOpts(merged, traceMetadataFromContext(ctx))
}

func mergeTaskInsertOpts(args JobArgs, opts *InsertOpts) *InsertOpts {
	out := args.InsertPolicy()
	out.Tags = slices.Clone(out.Tags)
	out.Unique = cloneUniqueOpts(out.Unique)
	if opts == nil {
		return &out
	}
	if opts.Queue != "" {
		out.Queue = opts.Queue
	}
	if opts.Priority != 0 {
		out.Priority = opts.Priority
	}
	if opts.MaxAttempts > 0 {
		out.MaxAttempts = opts.MaxAttempts
	}
	if !opts.ScheduledAt.IsZero() {
		out.ScheduledAt = opts.ScheduledAt
	}
	if len(opts.Tags) > 0 {
		out.Tags = slices.Clone(opts.Tags)
	}
	if opts.Unique != nil {
		out.Unique = cloneUniqueOpts(opts.Unique)
	}
	return &out
}

func toRiverInsertOpts(opts *InsertOpts, metadata []byte) *river.InsertOpts {
	if opts == nil && len(metadata) == 0 {
		return nil
	}
	out := &river.InsertOpts{Metadata: metadata}
	if opts == nil {
		return out
	}
	out.Queue = opts.Queue
	out.MaxAttempts = opts.MaxAttempts
	out.Priority = opts.Priority
	out.ScheduledAt = opts.ScheduledAt
	out.Tags = slices.Clone(opts.Tags)
	if opts.Unique != nil {
		out.UniqueOpts = toRiverUniqueOpts(opts.Unique)
	}
	return out
}

func toRiverUniqueOpts(u *UniqueOpts) river.UniqueOpts {
	if u == nil {
		return river.UniqueOpts{}
	}
	out := river.UniqueOpts{
		ByArgs:   u.ByArgs,
		ByPeriod: u.ByPeriod,
		ByQueue:  u.ByQueue,
	}
	if len(u.ByState) > 0 {
		states := make([]rivertype.JobState, len(u.ByState))
		for i, st := range u.ByState {
			states[i] = rivertype.JobState(st)
		}
		out.ByState = states
	}
	return out
}

func cloneUniqueOpts(u *UniqueOpts) *UniqueOpts {
	if u == nil {
		return nil
	}
	cp := *u
	if len(u.ByState) > 0 {
		cp.ByState = append([]JobState(nil), u.ByState...)
	}
	return &cp
}

func traceMetadataFromContext(ctx context.Context) []byte {
	if ctx == nil {
		return nil
	}
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)
	tp := strings.TrimSpace(carrier.Get(traceParentHeader))
	reqID := strings.TrimSpace(telemetry.RequestIDFromContext(ctx))
	if tp == "" && reqID == "" {
		return nil
	}
	meta := make(map[string]string, 3)
	if tp != "" {
		meta[traceParentHeader] = tp
		if ts := strings.TrimSpace(carrier.Get(traceStateHeader)); ts != "" {
			meta[traceStateHeader] = ts
		}
	}
	if reqID != "" {
		meta[requestIDMetadataKey] = reqID
	}
	encoded, err := json.Marshal(meta)
	if err != nil {
		return nil
	}
	return encoded
}

func buildMigratorPoolConfig(cfg db.MigrateConfig) db.PoolConfig {
	poolCfg := db.DefaultPoolConfig()
	poolCfg.DSN = cfg.DSN
	poolCfg.MaxConns = migratorPoolMaxConns
	poolCfg.MinConns = 0
	poolCfg.ConnectTimeout = cfg.ConnectTimeout
	poolCfg.LockTimeout = cfg.LockTimeout
	poolCfg.StatementTimeout = cfg.StatementTimeout
	poolCfg.TLSAllowTLS12 = cfg.TLSAllowTLS12
	poolCfg.PoolName = migratorPoolName
	poolCfg.DisablePoolStats = true
	return poolCfg
}
