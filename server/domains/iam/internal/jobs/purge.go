// Package jobs registers IAM background tasks, periodic recovery sweepers, and periodic maintenance cleanup
// strictly through the kernel/jobs facade (zero direct river imports).
package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
)

const (
	defaultPurgeTimeout         = 30 * time.Second
	defaultPurgeSweeperInterval = 15 * time.Minute
	defaultPurgeSweeperTimeout  = 30 * time.Second
	defaultPurgeSweeperPageSize = 100
	defaultPurgeSweeperMaxEmit  = 500
	defaultCleanupInterval      = time.Hour
	defaultCleanupTimeout       = 30 * time.Second
	defaultCleanupBatchLimit    = 2000
	defaultCleanupMaxBatches    = 10
)

var errTeamPurgeSweeperEnqueuerUnconfigured = errors.New("iam: team purge sweeper enqueuer is not configured")

// TeamPurger finalizes a scheduled team deletion after its grace period expires and scans overdue teams for recovery.
type TeamPurger interface {
	PurgeExpiredTeam(ctx context.Context, teamID public.TeamID) error
	ScanExpiredPendingDeletionTeams(ctx context.Context, now time.Time, cursor ports.TeamPurgeCursor, limit int) ([]public.TeamID, ports.TeamPurgeCursor, bool, error)
}

// OperationalCleaner deletes one bounded batch of expired ephemeral IAM auth artifacts.
type OperationalCleaner interface {
	PurgeExpiredOperationalStateBatch(ctx context.Context, now time.Time, limit int) (int64, error)
}

// Options configures IAM background task, periodic sweeper, and periodic cleanup scheduling.
type Options struct {
	Enqueuer             kerneljobs.Enqueuer
	PurgeSweeperInterval time.Duration
	PurgeSweeperTimeout  time.Duration
	PurgeSweeperPageSize int
	PurgeSweeperMaxEmit  int
	CleanupInterval      time.Duration
	CleanupTimeout       time.Duration
	CleanupBatchLimit    int
	CleanupMaxBatches    int
	Now                  func() time.Time
}

type unconfiguredEnqueuer struct{}

func (unconfiguredEnqueuer) Insert(context.Context, kerneljobs.JobArgs, *kerneljobs.InsertOpts) (kerneljobs.InsertResult, error) {
	return kerneljobs.InsertResult{}, errTeamPurgeSweeperEnqueuerUnconfigured
}

func (unconfiguredEnqueuer) InsertTx(context.Context, db.WriteTx, kerneljobs.JobArgs, *kerneljobs.InsertOpts) (kerneljobs.InsertResult, error) {
	return kerneljobs.InsertResult{}, errTeamPurgeSweeperEnqueuerUnconfigured
}

func (unconfiguredEnqueuer) InsertMany(context.Context, []kerneljobs.BatchItem) (kerneljobs.BatchResult, error) {
	return kerneljobs.BatchResult{}, errTeamPurgeSweeperEnqueuerUnconfigured
}

func (unconfiguredEnqueuer) InsertManyTx(context.Context, db.WriteTx, []kerneljobs.BatchItem) (kerneljobs.BatchResult, error) {
	return kerneljobs.BatchResult{}, errTeamPurgeSweeperEnqueuerUnconfigured
}

// Register mounts IAM's team purge task on the default queue, its Type 3 periodic recovery sweeper
// on the scheduler queue, and Type 2 batched operational artifact cleanup on the maintenance queue.
func Register(reg *kerneljobs.Registry, purger TeamPurger, cleaner OperationalCleaner, opts Options) {
	if reg == nil {
		return
	}
	app.RegisterStandardQueues(reg)
	if purger != nil {
		kerneljobs.RegisterTask(reg, kerneljobs.TaskSpec[ports.TeamPurgeJobArgs]{
			Timeout: defaultPurgeTimeout,
			Recovery: kerneljobs.Recovery{
				Kind:      kerneljobs.RecoverySweeper,
				ScannerID: ports.TeamPurgeSweeperID,
			},
			Handle: func(ctx context.Context, job kerneljobs.Job[ports.TeamPurgeJobArgs]) error {
				return purger.PurgeExpiredTeam(ctx, public.TeamIDFromUUID(job.Args.TeamID))
			},
		})
		kerneljobs.RegisterFanoutScanner(reg, BuildTeamPurgeSweeperSpec(purger, opts))
	}
	if cleaner == nil {
		return
	}
	interval := opts.CleanupInterval
	if interval <= 0 {
		interval = defaultCleanupInterval
	}
	timeout := opts.CleanupTimeout
	if timeout <= 0 {
		timeout = defaultCleanupTimeout
	}
	batchLimit := opts.CleanupBatchLimit
	if batchLimit <= 0 {
		batchLimit = defaultCleanupBatchLimit
	}
	maxBatches := opts.CleanupMaxBatches
	if maxBatches <= 0 {
		maxBatches = defaultCleanupMaxBatches
	}
	kerneljobs.RegisterPeriodicCleanup(reg, kerneljobs.CleanupSpec{
		ID:          ports.CleanupJobID,
		Queue:       app.QueueMaintenance,
		Interval:    interval,
		Timeout:     timeout,
		BatchLimit:  batchLimit,
		MaxBatches:  maxBatches,
		Now:         opts.Now,
		DeleteBatch: cleaner.PurgeExpiredOperationalStateBatch,
	})
}

// BuildTeamPurgeSweeperSpec constructs the Type 3 periodic FanoutSpec that scans overdue PENDING_DELETION teams
// and re-enqueues deduplicated TeamPurgeJobArgs recovery jobs.
func BuildTeamPurgeSweeperSpec(
	purger TeamPurger,
	opts Options,
) kerneljobs.FanoutSpec[ports.TeamPurgeCursor, public.TeamID, ports.TeamPurgeJobArgs] {
	interval := opts.PurgeSweeperInterval
	if interval <= 0 {
		interval = defaultPurgeSweeperInterval
	}
	timeout := opts.PurgeSweeperTimeout
	if timeout <= 0 {
		timeout = defaultPurgeSweeperTimeout
	}
	pageSize := opts.PurgeSweeperPageSize
	if pageSize <= 0 {
		pageSize = defaultPurgeSweeperPageSize
	}
	maxEmit := opts.PurgeSweeperMaxEmit
	if maxEmit <= 0 {
		maxEmit = defaultPurgeSweeperMaxEmit
	}
	enqueuer := opts.Enqueuer
	if enqueuer == nil {
		enqueuer = unconfiguredEnqueuer{}
	}
	return kerneljobs.FanoutSpec[ports.TeamPurgeCursor, public.TeamID, ports.TeamPurgeJobArgs]{
		ID:       ports.TeamPurgeSweeperID,
		Queue:    app.QueueScheduler,
		Interval: interval,
		Timeout:  timeout,
		PageSize: pageSize,
		MaxEmit:  maxEmit,
		Enqueuer: enqueuer,
		Now:      opts.Now,
		ScanPage: purger.ScanExpiredPendingDeletionTeams,
		BuildJob: func(teamID public.TeamID) (ports.TeamPurgeJobArgs, *kerneljobs.InsertOpts) {
			return ports.TeamPurgeJobArgs{TeamID: teamID.UUID()}, nil
		},
	}
}
