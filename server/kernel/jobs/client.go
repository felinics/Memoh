package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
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
	defaultSchemaName         = "public"
	defaultMigrateLockNS      = "river.migrate"
	riverMigrationTableName   = "river_migration"
	riverJobTableName         = "river_job"
	riverJobIDSeqName         = "river_job_id_seq"
	traceParentHeader         = "traceparent"
	traceStateHeader          = "tracestate"
	requestIDMetadataKey      = "request_id"
	riverMigrateUnlockTimeout = 10 * time.Second
	txRollbackTimeout         = 5 * time.Second
	migratorPoolMaxConns      = int32(1)
	migratorPoolName          = "migrator"
)

var pgIdentifierRegex = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// MigrateOptions configures target PostgreSQL schema, advisory lock namespace, and optional
// least-privilege role grants for MigrateWithConfig.
type MigrateOptions struct {
	// Schema names the target PostgreSQL schema for River tables (defaults to "public" when empty).
	Schema string
	// LockNamespace prefixes the advisory lock key "<LockNamespace>.<Schema>"
	// (defaults to "river.migrate" when empty).
	LockNamespace string
	// WorkerRoles lists non-superuser worker roles granted SELECT/INSERT/UPDATE/DELETE
	// on runtime river_* tables (excluding river_migration, which receives SELECT only)
	// and USAGE/SELECT on all river_* sequences.
	WorkerRoles []string
	// EnqueuerRoles lists non-superuser enqueue/control roles granted SELECT/INSERT/UPDATE
	// on river_job and USAGE/SELECT on river_job_id_seq, plus SELECT-only on river_migration.
	// EnqueuerRoles receive NO DELETE privileges and NO access to river_leader, river_queue, or river_client.
	EnqueuerRoles []string
	// ReadOnlyRoles lists non-superuser read-only roles granted SELECT on all river_* tables.
	ReadOnlyRoles []string
}

type validatedMigrateOptions struct {
	schema        string
	lockKey       string
	workerRoles   []string
	enqueuerRoles []string
	readOnlyRoles []string
	allRoles      []string
	hasGrants     bool
}

// Validate checks that Schema and all configured role names are valid PostgreSQL identifiers.
func (o MigrateOptions) Validate() error {
	_, err := validateMigrateOptions(o)
	return err
}

// MigrateWithConfig validates cfg and opts, acquires a PostgreSQL session advisory lock on a
// dedicated connection, lazily opens a single-connection migrator pool (MaxConns=1, MinConns=0,
// PoolName="migrator", DisablePoolStats=true) strictly for River schema migrations, applies
// optional least-privilege role grants on the lock session, and closes all connections before returning.
func MigrateWithConfig(ctx context.Context, cfg db.MigrateConfig, opts MigrateOptions) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	vOpts, err := validateMigrateOptions(opts)
	if err != nil {
		return err
	}
	migPool, err := db.Open(ctx, buildMigratorPoolConfig(cfg))
	if err != nil {
		return fmt.Errorf("jobs: open migrator pool: %w", err)
	}
	defer migPool.Close()

	lockConn, err := openMigrationLockConn(ctx, migPool.RawPool())
	if err != nil {
		return err
	}
	defer closeMigrationLockConn(ctx, lockConn)

	lockID, err := acquireMigrationAdvisoryLock(ctx, lockConn, vOpts.lockKey)
	if err != nil {
		return err
	}
	defer releaseMigrationAdvisoryLock(ctx, lockConn, lockID)

	if schemaErr := ensureMigrationSchemaExists(ctx, lockConn, vOpts.schema); schemaErr != nil {
		return schemaErr
	}
	if err := runRiverMigrations(ctx, migPool, vOpts.schema); err != nil {
		return err
	}
	if !vOpts.hasGrants {
		return nil
	}
	return applyRiverRoleGrants(ctx, lockConn, vOpts)
}

// MigrateOptionsFingerprint computes a stable deterministic digest over opts (schema, lock namespace,
// and canonicalized sorted role grants) for content-addressed test template database keys.
func MigrateOptionsFingerprint(opts MigrateOptions) string {
	schema := strings.TrimSpace(opts.Schema)
	if schema == "" {
		schema = defaultSchemaName
	}
	lockNS := strings.TrimSpace(opts.LockNamespace)
	if lockNS == "" {
		lockNS = defaultMigrateLockNS
	}
	workerRoles := sortedUniqueRoles(opts.WorkerRoles)
	enqueuerRoles := sortedUniqueRoles(opts.EnqueuerRoles)
	readOnlyRoles := sortedUniqueRoles(opts.ReadOnlyRoles)

	h := sha256.New()
	_, _ = h.Write([]byte("river-migrate-opts-v1\x00" + schema + "\x00" + lockNS + "\x00"))
	_, _ = h.Write([]byte("w:" + strings.Join(workerRoles, ",") + "\x00"))
	_, _ = h.Write([]byte("e:" + strings.Join(enqueuerRoles, ",") + "\x00"))
	_, _ = h.Write([]byte("r:" + strings.Join(readOnlyRoles, ",") + "\x00"))
	return hex.EncodeToString(h.Sum(nil)[:8])
}

func sortedUniqueRoles(roles []string) []string {
	out := make([]string, 0, len(roles))
	for _, r := range roles {
		if trimmed := strings.TrimSpace(r); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Start syncs durable periodic schedules (when registered), begins background River polling,
// and starts the PostgreSQL-backed periodic schedule dispatch loop.
func (c *Client) Start(ctx context.Context) error {
	if c == nil || c.river == nil {
		return errors.New("jobs: Start requires a non-nil client")
	}
	if c.scheduler != nil {
		if err := c.scheduler.Sync(ctx); err != nil {
			return err
		}
	}
	if err := c.river.Start(ctx); err != nil {
		return err
	}
	if c.scheduler != nil {
		c.scheduler.StartLoop(ctx)
	}
	if c.reconciler != nil {
		c.reconciler.StartLoop(ctx)
	}
	return nil
}

// ReconcileDiscardedOnce runs one bounded pass reconciling discarded or rescued-cancelled jobs
// whose OnDiscard callback was bypassed (for example by River JobRescuer after worker crash)
// or previously failed transiently.
func (c *Client) ReconcileDiscardedOnce(ctx context.Context) (int, error) {
	if c == nil || c.reconciler == nil {
		return 0, nil
	}
	return c.reconciler.ReconcileOnce(ctx)
}

// Stop halts durable periodic dispatch and discard reconciliation first and then drains in-flight jobs
// within the configured DrainTimeout using context.WithoutCancel so SIGTERM does not abort graceful drain prematurely.
func (c *Client) Stop(ctx context.Context) error {
	if c == nil || c.river == nil {
		return errors.New("jobs: Stop requires a non-nil client")
	}
	if c.scheduler != nil {
		c.scheduler.Stop()
	}
	if c.reconciler != nil {
		c.reconciler.Stop()
	}
	stopCtx, cancel := c.stopContext(ctx)
	defer cancel()
	return c.river.Stop(stopCtx)
}

// StopAndCancel halts durable periodic dispatch and discard reconciliation first and then cancels all
// in-flight River job contexts immediately while waiting up to DrainTimeout for workers to exit.
func (c *Client) StopAndCancel(ctx context.Context) error {
	if c == nil || c.river == nil {
		return errors.New("jobs: StopAndCancel requires a non-nil client")
	}
	if c.scheduler != nil {
		c.scheduler.Stop()
	}
	if c.reconciler != nil {
		c.reconciler.Stop()
	}
	stopCtx, cancel := c.stopContext(ctx)
	defer cancel()
	return c.river.StopAndCancel(stopCtx)
}

// Stopped returns a channel closed once the underlying River client has completely stopped.
func (c *Client) Stopped() <-chan struct{} {
	if c == nil || c.river == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return c.river.Stopped()
}

// Insert enqueues a single River job outside an explicit caller transaction.
func (c *Client) Insert(ctx context.Context, args JobArgs, opts *InsertOpts) (InsertResult, error) {
	if c == nil || c.river == nil {
		return InsertResult{}, errors.New("jobs: Insert requires a non-nil client")
	}
	if args == nil {
		return InsertResult{}, errors.New("jobs: Insert: args must not be nil")
	}
	rOpts, postpone := c.buildRiverInsertOpts(ctx, args, opts)
	if postpone {
		return InsertResult{}, errPostponeRequiresTx
	}
	res, err := c.river.Insert(ctx, args, rOpts)
	if err != nil {
		return InsertResult{}, fmt.Errorf("jobs: Insert (%s): %w", args.Kind(), err)
	}
	return insertResultFromRiver(res), nil
}

// InsertTx enqueues a River job inside the caller's active read-write transaction (db.Tx or db.GlobalTx).
func (c *Client) InsertTx(ctx context.Context, tx db.WriteTx, args JobArgs, opts *InsertOpts) (InsertResult, error) {
	if c == nil || c.river == nil {
		return InsertResult{}, errors.New("jobs: InsertTx requires a non-nil client")
	}
	return c.insertPgxTx(ctx, raw.UnwrapWriteTx(tx), "InsertTx", args, opts)
}

// InsertMany enqueues a batch of jobs outside an explicit caller transaction and reports per-item results.
func (c *Client) InsertMany(ctx context.Context, items []BatchItem) (BatchResult, error) {
	if c == nil || c.river == nil {
		return BatchResult{}, errors.New("jobs: InsertMany requires a non-nil client")
	}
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
	return batchResultFromRiver(results), nil
}

// InsertManyTx enqueues a batch of River jobs inside the caller's active read-write transaction (db.Tx or db.GlobalTx).
func (c *Client) InsertManyTx(ctx context.Context, tx db.WriteTx, items []BatchItem) (BatchResult, error) {
	if c == nil || c.river == nil {
		return BatchResult{}, errors.New("jobs: InsertManyTx requires a non-nil client")
	}
	if len(items) == 0 {
		return BatchResult{}, nil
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
		case _, ok := <-subCh:
			if !ok {
				subCh = nil
			}
		case <-ticker.C:
		}
	}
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

func (c *Client) stopContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if hasActiveOrExpiredDeadline(ctx) {
		return ctx, func() {}
	}
	budget := c.drainTimeout
	if budget <= 0 {
		budget = DefaultWorkerConfig().DrainTimeout
	}
	return context.WithTimeout(context.WithoutCancel(ctx), budget)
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

func (c *Client) insertPgxTx(ctx context.Context, pgxTx pgx.Tx, method string, args JobArgs, opts *InsertOpts) (InsertResult, error) {
	if args == nil {
		return InsertResult{}, fmt.Errorf("jobs: %s: args must not be nil", method)
	}
	rOpts, postpone := c.buildRiverInsertOpts(ctx, args, opts)
	if postpone && (rOpts.ScheduledAt.IsZero() || !rOpts.UniqueOpts.ByArgs || !rOpts.UniqueOpts.ByQueue) {
		return InsertResult{}, errors.New("jobs: postponing a duplicate requires ScheduledAt and uniqueness by arguments and queue")
	}
	res, err := c.river.InsertTx(ctx, pgxTx, args, rOpts)
	if err != nil {
		return InsertResult{}, fmt.Errorf("jobs: %s (%s): %w", method, args.Kind(), err)
	}
	if postpone && res != nil && res.UniqueSkippedAsDuplicate {
		if err := c.postponeUnclaimed(ctx, pgxTx, res.Job, rOpts.ScheduledAt); err != nil {
			return InsertResult{}, fmt.Errorf("jobs: postpone scheduled duplicate (%s): %w", args.Kind(), err)
		}
	}
	return insertResultFromRiver(res), nil
}

// River can promote a future job to available before it is due. Both states
// honor scheduled_at. A snooze restores attempt but not attempted_at.
func (c *Client) postponeUnclaimed(ctx context.Context, tx pgx.Tx, job *rivertype.JobRow, at time.Time) error {
	if job == nil {
		return errors.New("jobs: missing duplicate job")
	}
	if job.AttemptedAt != nil || !job.ScheduledAt.Before(at) {
		return nil
	}
	table := pgx.Identifier{c.schema, riverJobTableName}.Sanitize()
	_, err := tx.Exec(ctx, `UPDATE `+table+` SET scheduled_at = $2
		WHERE id = $1 AND unique_key = $3 AND scheduled_at = $4 AND scheduled_at < $2
		  AND state IN ('scheduled', 'available') AND attempt = 0 AND attempted_at IS NULL`,
		job.ID, at, job.UniqueKey, job.ScheduledAt)
	return err
}

func (c *Client) insertManyPgxTx(ctx context.Context, pgxTx pgx.Tx, method string, items []BatchItem) (BatchResult, error) {
	params, err := c.buildRiverInsertManyParams(ctx, items)
	if err != nil {
		return BatchResult{}, fmt.Errorf("jobs: %s: %w", method, err)
	}
	if len(params) == 1 {
		res, insertErr := c.river.InsertTx(ctx, pgxTx, params[0].Args, params[0].InsertOpts)
		if insertErr != nil {
			return BatchResult{}, fmt.Errorf("jobs: %s: %w", method, insertErr)
		}
		return singleBatchResult(insertResultFromRiver(res)), nil
	}
	results, err := c.river.InsertManyTx(ctx, pgxTx, params)
	if err != nil {
		return BatchResult{}, fmt.Errorf("jobs: %s (%d items): %w", method, len(items), err)
	}
	return batchResultFromRiver(results), nil
}

func (c *Client) buildRiverInsertManyParams(ctx context.Context, items []BatchItem) ([]river.InsertManyParams, error) {
	meta := traceMetadataFromContext(ctx)
	params := make([]river.InsertManyParams, len(items))
	for i, item := range items {
		if item.Args == nil {
			return nil, fmt.Errorf("item[%d] args must not be nil", i)
		}
		merged := mergeTaskInsertOpts(item.Args, item.Opts)
		if merged.PostponeScheduledDuplicate {
			return nil, fmt.Errorf("item[%d]: %w", i, errPostponeRequiresTx)
		}
		params[i] = river.InsertManyParams{
			Args:       item.Args,
			InsertOpts: toRiverInsertOpts(merged, meta),
		}
	}
	return params, nil
}

func (*Client) buildRiverInsertOpts(ctx context.Context, args JobArgs, opts *InsertOpts) (*river.InsertOpts, bool) {
	merged := mergeTaskInsertOpts(args, opts)
	return toRiverInsertOpts(merged, traceMetadataFromContext(ctx)), merged.PostponeScheduledDuplicate
}

func validateSchemaName(schema string) (string, error) {
	trimmed := strings.TrimSpace(schema)
	if trimmed == "" {
		return defaultSchemaName, nil
	}
	if !pgIdentifierRegex.MatchString(trimmed) {
		return "", fmt.Errorf("jobs: invalid PostgreSQL schema name %q", schema)
	}
	return trimmed, nil
}

func validateMigrateOptions(opts MigrateOptions) (validatedMigrateOptions, error) {
	schema, err := validateSchemaName(opts.Schema)
	if err != nil {
		return validatedMigrateOptions{}, err
	}
	lockNS := strings.TrimSpace(opts.LockNamespace)
	if lockNS == "" {
		lockNS = defaultMigrateLockNS
	}
	workerRoles, err := validateRoleList("worker_role", opts.WorkerRoles)
	if err != nil {
		return validatedMigrateOptions{}, err
	}
	enqueuerRoles, err := validateRoleList("enqueuer_role", opts.EnqueuerRoles)
	if err != nil {
		return validatedMigrateOptions{}, err
	}
	readOnlyRoles, err := validateRoleList("read_only_role", opts.ReadOnlyRoles)
	if err != nil {
		return validatedMigrateOptions{}, err
	}
	allRoles := dedupeRoleLists(workerRoles, enqueuerRoles, readOnlyRoles)
	return validatedMigrateOptions{
		schema:        schema,
		lockKey:       lockNS + "." + schema,
		workerRoles:   workerRoles,
		enqueuerRoles: enqueuerRoles,
		readOnlyRoles: readOnlyRoles,
		allRoles:      allRoles,
		hasGrants:     len(allRoles) > 0,
	}, nil
}

func validateRoleList(label string, roles []string) ([]string, error) {
	if len(roles) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(roles))
	seen := make(map[string]bool, len(roles))
	for _, rawRole := range roles {
		trimmed := strings.TrimSpace(rawRole)
		if !pgIdentifierRegex.MatchString(trimmed) {
			return nil, fmt.Errorf("jobs: invalid PostgreSQL %s name %q", label, rawRole)
		}
		if seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	return out, nil
}

func dedupeRoleLists(lists ...[]string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, list := range lists {
		for _, r := range list {
			if !seen[r] {
				seen[r] = true
				out = append(out, r)
			}
		}
	}
	return out
}

// openMigrationLockConn dials a dedicated short-lived session from migratorPool's validated
// ConnConfig so waiting migrators hold only this lock session and never open or starve migratorPool.
func openMigrationLockConn(ctx context.Context, migratorPool *pgxpool.Pool) (*pgx.Conn, error) {
	poolCfg := migratorPool.Config()
	if poolCfg == nil || poolCfg.ConnConfig == nil {
		return nil, errors.New("jobs: migratorPool has nil config")
	}
	connCfg := poolCfg.ConnConfig.Copy()
	if poolCfg.BeforeConnect != nil {
		if err := poolCfg.BeforeConnect(ctx, connCfg); err != nil {
			return nil, fmt.Errorf("jobs: prepare river migration lock conn: %w", err)
		}
	}
	conn, err := pgx.ConnectConfig(ctx, connCfg)
	if err != nil {
		return nil, fmt.Errorf("jobs: connect river migration lock conn: %w", err)
	}
	if poolCfg.AfterConnect != nil {
		if err := poolCfg.AfterConnect(ctx, conn); err != nil {
			closeMigrationLockConn(ctx, conn)
			return nil, fmt.Errorf("jobs: initialize river migration lock conn: %w", err)
		}
	}
	return conn, nil
}

func closeMigrationLockConn(ctx context.Context, conn *pgx.Conn) {
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), riverMigrateUnlockTimeout)
	defer cancel()
	_ = conn.Close(closeCtx)
}

func acquireMigrationAdvisoryLock(ctx context.Context, conn *pgx.Conn, lockKey string) (int64, error) {
	var lockID int64
	if err := conn.QueryRow(ctx, "SELECT hashtextextended($1, 0)", lockKey).Scan(&lockID); err != nil {
		return 0, fmt.Errorf("jobs: compute river migration lock key: %w", err)
	}
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", lockID); err != nil {
		return 0, fmt.Errorf("jobs: acquire river migration advisory lock: %w", err)
	}
	return lockID, nil
}

func releaseMigrationAdvisoryLock(ctx context.Context, conn *pgx.Conn, lockID int64) {
	unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), riverMigrateUnlockTimeout)
	defer cancel()
	// Best-effort explicit unlock; closing the dedicated connection also releases session advisory locks.
	_, _ = conn.Exec(unlockCtx, "SELECT pg_advisory_unlock($1)", lockID)
}

func ensureMigrationSchemaExists(ctx context.Context, conn *pgx.Conn, schema string) error {
	if schema == defaultSchemaName {
		return nil
	}
	var exists bool
	if err := conn.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_namespace WHERE nspname = $1)", schema).Scan(&exists); err != nil {
		return fmt.Errorf("jobs: check schema %q existence: %w", schema, err)
	}
	if exists {
		return nil
	}
	ddl := "CREATE SCHEMA IF NOT EXISTS " + pgx.Identifier{schema}.Sanitize()
	if _, err := conn.Exec(ctx, ddl); err != nil {
		return fmt.Errorf("jobs: create river schema %q: %w", schema, err)
	}
	return nil
}

func runRiverMigrations(ctx context.Context, migPool *db.Pool, schema string) error {
	// Close the single-connection River migration pool before releasing the advisory lock
	// so waiting migrators never overlap with idle pool connections.
	defer migPool.Close()

	migrator, err := rivermigrate.New(riverpgxv5.New(migPool.RawPool()), &rivermigrate.Config{
		Schema: schema,
	})
	if err != nil {
		return fmt.Errorf("jobs: create river migrator: %w", err)
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		return fmt.Errorf("jobs: migrate river schema %q: %w", schema, err)
	}
	return nil
}

func rollbackTx(ctx context.Context, tx pgx.Tx) {
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), txRollbackTimeout)
	defer cancel()
	_ = tx.Rollback(rbCtx)
}

func applyRiverRoleGrants(ctx context.Context, conn *pgx.Conn, opts validatedMigrateOptions) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("jobs: begin river grant tx: %w", err)
	}
	defer rollbackTx(ctx, tx)

	existingRoles, err := queryExistingPGRoles(ctx, tx, opts.allRoles)
	if err != nil {
		return err
	}
	if len(existingRoles) == 0 {
		return nil
	}

	workerRoles := filterExistingRoles(opts.workerRoles, existingRoles)
	enqueuerRoles := filterExistingRoles(opts.enqueuerRoles, existingRoles)
	readOnlyRoles := filterExistingRoles(opts.readOnlyRoles, existingRoles)
	allExisting := filterExistingRoles(opts.allRoles, existingRoles)

	if err := grantSchemaUsageIfNonPublic(ctx, tx, opts.schema, allExisting); err != nil {
		return err
	}
	if err := grantRiverTables(ctx, tx, opts.schema, workerRoles, enqueuerRoles, readOnlyRoles, allExisting); err != nil {
		return err
	}
	if err := grantRiverSequences(ctx, tx, opts.schema, workerRoles, enqueuerRoles); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("jobs: commit river runtime grants: %w", err)
	}
	return nil
}

func queryExistingPGRoles(ctx context.Context, tx pgx.Tx, roles []string) (map[string]bool, error) {
	rows, err := tx.Query(ctx, "SELECT rolname FROM pg_roles WHERE rolname = ANY($1::text[])", roles)
	if err != nil {
		return nil, fmt.Errorf("jobs: query pg_roles: %w", err)
	}
	defer rows.Close()

	existing := make(map[string]bool, len(roles))
	for rows.Next() {
		var name string
		if scanErr := rows.Scan(&name); scanErr != nil {
			return nil, fmt.Errorf("jobs: scan pg_roles: %w", scanErr)
		}
		existing[name] = true
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, fmt.Errorf("jobs: iterate pg_roles: %w", rowsErr)
	}
	return existing, nil
}

func filterExistingRoles(roles []string, existing map[string]bool) []string {
	out := make([]string, 0, len(roles))
	for _, r := range roles {
		if existing[r] {
			out = append(out, r)
		}
	}
	return out
}

func grantSchemaUsageIfNonPublic(ctx context.Context, tx pgx.Tx, schema string, roles []string) error {
	if schema == defaultSchemaName || len(roles) == 0 {
		return nil
	}
	stmt := "GRANT USAGE ON SCHEMA " + pgx.Identifier{schema}.Sanitize() + " TO " + sanitizeRoleList(roles)
	if _, err := tx.Exec(ctx, stmt); err != nil {
		return fmt.Errorf("jobs: grant schema %q usage: %w", schema, err)
	}
	return nil
}

func grantRiverTables(
	ctx context.Context,
	tx pgx.Tx,
	schema string,
	workerRoles, enqueuerRoles, readOnlyRoles, allRoles []string,
) error {
	tables, err := querySchemaObjectNames(
		ctx,
		tx,
		`SELECT tablename FROM pg_tables WHERE schemaname = $1 AND tablename LIKE 'river\_%' ESCAPE '\' ORDER BY tablename`,
		schema,
	)
	if err != nil {
		return fmt.Errorf("jobs: list river tables in schema %q: %w", schema, err)
	}
	for _, tbl := range tables {
		if err := grantSingleRiverTable(ctx, tx, schema, tbl, workerRoles, enqueuerRoles, readOnlyRoles, allRoles); err != nil {
			return err
		}
	}
	return nil
}

func grantSingleRiverTable(
	ctx context.Context,
	tx pgx.Tx,
	schema, tbl string,
	workerRoles, enqueuerRoles, readOnlyRoles, allRoles []string,
) error {
	qual := pgx.Identifier{schema, tbl}.Sanitize()
	if tbl == riverMigrationTableName {
		return execGrantStmt(ctx, tx, "GRANT SELECT ON TABLE "+qual+" TO "+sanitizeRoleList(allRoles), tbl)
	}
	if len(workerRoles) > 0 {
		if err := execGrantStmt(ctx, tx, "GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE "+qual+" TO "+sanitizeRoleList(workerRoles), tbl); err != nil {
			return err
		}
	}
	if tbl == riverJobTableName && len(enqueuerRoles) > 0 {
		if err := execGrantStmt(ctx, tx, "GRANT SELECT, INSERT, UPDATE ON TABLE "+qual+" TO "+sanitizeRoleList(enqueuerRoles), tbl); err != nil {
			return err
		}
	}
	if len(readOnlyRoles) > 0 {
		if err := execGrantStmt(ctx, tx, "GRANT SELECT ON TABLE "+qual+" TO "+sanitizeRoleList(readOnlyRoles), tbl); err != nil {
			return err
		}
	}
	return nil
}

func grantRiverSequences(ctx context.Context, tx pgx.Tx, schema string, workerRoles, enqueuerRoles []string) error {
	if len(workerRoles) == 0 && len(enqueuerRoles) == 0 {
		return nil
	}
	seqs, err := querySchemaObjectNames(
		ctx,
		tx,
		`SELECT sequencename FROM pg_sequences WHERE schemaname = $1 AND sequencename LIKE 'river\_%' ESCAPE '\' ORDER BY sequencename`,
		schema,
	)
	if err != nil {
		return fmt.Errorf("jobs: list river sequences in schema %q: %w", schema, err)
	}
	for _, seq := range seqs {
		qual := pgx.Identifier{schema, seq}.Sanitize()
		if len(workerRoles) > 0 {
			if err := execGrantStmt(ctx, tx, "GRANT USAGE, SELECT ON SEQUENCE "+qual+" TO "+sanitizeRoleList(workerRoles), seq); err != nil {
				return err
			}
		}
		if seq == riverJobIDSeqName && len(enqueuerRoles) > 0 {
			if err := execGrantStmt(ctx, tx, "GRANT USAGE, SELECT ON SEQUENCE "+qual+" TO "+sanitizeRoleList(enqueuerRoles), seq); err != nil {
				return err
			}
		}
	}
	return nil
}

func querySchemaObjectNames(ctx context.Context, tx pgx.Tx, query, schema string) ([]string, error) {
	rows, err := tx.Query(ctx, query, schema)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var names []string
	for rows.Next() {
		var name string
		if scanErr := rows.Scan(&name); scanErr != nil {
			return nil, scanErr
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func execGrantStmt(ctx context.Context, tx pgx.Tx, stmt, obj string) error {
	if _, err := tx.Exec(ctx, stmt); err != nil {
		return fmt.Errorf("jobs: grant river runtime privileges on %q: %w", obj, err)
	}
	return nil
}

func sanitizeRoleList(roles []string) string {
	parts := make([]string, len(roles))
	for i, r := range roles {
		parts[i] = pgx.Identifier{r}.Sanitize()
	}
	return strings.Join(parts, ", ")
}

func insertResultFromRiver(res *rivertype.JobInsertResult) InsertResult {
	if res == nil {
		return InsertResult{}
	}
	out := InsertResult{Deduplicated: res.UniqueSkippedAsDuplicate}
	if res.Job != nil {
		out.JobID = res.Job.ID
		out.State = JobState(res.Job.State)
	}
	return out
}

func batchResultFromRiver(results []*rivertype.JobInsertResult) BatchResult {
	out := BatchResult{
		Results: make([]InsertResult, len(results)),
	}
	for i, res := range results {
		ir := insertResultFromRiver(res)
		out.Results[i] = ir
		if ir.Deduplicated {
			out.Deduplicated++
		} else {
			out.Inserted++
		}
	}
	return out
}

func singleBatchResult(res InsertResult) BatchResult {
	out := BatchResult{Results: []InsertResult{res}}
	if res.Deduplicated {
		out.Deduplicated = 1
	} else {
		out.Inserted = 1
	}
	return out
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
	out.PostponeScheduledDuplicate = out.PostponeScheduledDuplicate || opts.PostponeScheduledDuplicate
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
