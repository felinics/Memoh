// Package jobs registers IAM background tasks, periodic recovery sweepers, and periodic maintenance cleanup
// strictly through the kernel/jobs facade (zero direct river imports).
package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
)

const (
	defaultPurgeTimeout         = 30 * time.Second
	defaultAvatarDeleteTimeout  = 30 * time.Second
	defaultPurgeSweeperInterval = 15 * time.Minute
	defaultPurgeSweeperTimeout  = 30 * time.Second
	defaultPurgeSweeperPageSize = 100
	defaultPurgeSweeperMaxEmit  = 500
	defaultCleanupInterval      = time.Hour
	defaultCleanupTimeout       = 30 * time.Second
	defaultCleanupBatchLimit    = 2000
	defaultCleanupMaxBatches    = 10
)

var (
	errTenantPurgeSweeperEnqueuerUnconfigured = errors.New("iam: tenant purge sweeper enqueuer is not configured")
	errAvatarDeleteStorageUnconfigured        = errors.New("iam: avatar storage is not configured on worker")
)

// AvatarDeleter idempotently deletes a superseded or erased avatar object from dedicated IAM storage.
type AvatarDeleter interface {
	Delete(ctx context.Context, key string) error
}

// TenantPurger finalizes a scheduled tenant deletion after its grace period expires and scans overdue tenants for recovery.
type TenantPurger interface {
	PurgeExpiredTenant(ctx context.Context, tenantID public.TenantID) error
	ScanExpiredPendingDeletionTenants(ctx context.Context, now time.Time, cursor domain.TenantPurgeCursor, limit int) ([]public.TenantID, domain.TenantPurgeCursor, bool, error)
}

// OperationalCleaner deletes one bounded batch of expired ephemeral IAM auth artifacts.
type OperationalCleaner interface {
	PurgeExpiredOperationalStateBatch(ctx context.Context, now time.Time, limit int) (int64, error)
}

// Options configures IAM background task, periodic sweeper, and periodic cleanup scheduling.
type Options struct {
	Enqueuer             kerneljobs.Enqueuer
	Avatars              AvatarDeleter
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
	return kerneljobs.InsertResult{}, errTenantPurgeSweeperEnqueuerUnconfigured
}

func (unconfiguredEnqueuer) InsertTx(context.Context, db.WriteTx, kerneljobs.JobArgs, *kerneljobs.InsertOpts) (kerneljobs.InsertResult, error) {
	return kerneljobs.InsertResult{}, errTenantPurgeSweeperEnqueuerUnconfigured
}

func (unconfiguredEnqueuer) InsertMany(context.Context, []kerneljobs.BatchItem) (kerneljobs.BatchResult, error) {
	return kerneljobs.BatchResult{}, errTenantPurgeSweeperEnqueuerUnconfigured
}

func (unconfiguredEnqueuer) InsertManyTx(context.Context, db.WriteTx, []kerneljobs.BatchItem) (kerneljobs.BatchResult, error) {
	return kerneljobs.BatchResult{}, errTenantPurgeSweeperEnqueuerUnconfigured
}

// Register mounts IAM's tenant purge task on the default queue, its Type 3 periodic recovery sweeper
// on the scheduler queue, and Type 2 batched operational artifact cleanup on the maintenance queue.
func Register(reg *kerneljobs.Registry, purger TenantPurger, cleaner OperationalCleaner, opts Options) {
	if reg == nil {
		return
	}
	app.RegisterStandardQueues(reg)
	kerneljobs.RegisterTask(reg, kerneljobs.TaskSpec[shared.AvatarDeleteJobArgs]{
		Timeout: defaultAvatarDeleteTimeout,
		Recovery: kerneljobs.Recovery{
			Kind:   kerneljobs.RecoveryDisposable,
			Reason: "database avatar_object_key is already cleared or superseded in the committing transaction; failed deletes retry up to 12 attempts before discard. Active avatars and crash-window orphans share the users/ and tenants/ prefixes, so blind bucket TTL rules must not expire them; any blob left unreferenced after retry exhaustion requires out-of-band reconciliation against database references.",
		},
		Handle: func(ctx context.Context, job kerneljobs.Job[shared.AvatarDeleteJobArgs]) error {
			if opts.Avatars == nil {
				return errAvatarDeleteStorageUnconfigured
			}
			return opts.Avatars.Delete(ctx, job.Args.ObjectKey)
		},
	})
	if purger != nil {
		kerneljobs.RegisterTask(reg, kerneljobs.TaskSpec[shared.TenantPurgeJobArgs]{
			Timeout: defaultPurgeTimeout,
			Recovery: kerneljobs.Recovery{
				Kind:      kerneljobs.RecoverySweeper,
				ScannerID: shared.TenantPurgeSweeperID,
			},
			Handle: func(ctx context.Context, job kerneljobs.Job[shared.TenantPurgeJobArgs]) error {
				return purger.PurgeExpiredTenant(ctx, public.TenantIDFromUUID(job.Args.TenantID))
			},
		})
		kerneljobs.RegisterFanoutScanner(reg, BuildTenantPurgeSweeperSpec(purger, opts))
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
		ID:          shared.CleanupJobID,
		Queue:       app.QueueMaintenance,
		Interval:    interval,
		Timeout:     timeout,
		BatchLimit:  batchLimit,
		MaxBatches:  maxBatches,
		Now:         opts.Now,
		DeleteBatch: cleaner.PurgeExpiredOperationalStateBatch,
	})
}

// BuildTenantPurgeSweeperSpec constructs the Type 3 periodic FanoutSpec that scans overdue PENDING_DELETION tenants
// and re-enqueues deduplicated TenantPurgeJobArgs recovery jobs.
func BuildTenantPurgeSweeperSpec(
	purger TenantPurger,
	opts Options,
) kerneljobs.FanoutSpec[domain.TenantPurgeCursor, public.TenantID, shared.TenantPurgeJobArgs] {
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
	return kerneljobs.FanoutSpec[domain.TenantPurgeCursor, public.TenantID, shared.TenantPurgeJobArgs]{
		ID:       shared.TenantPurgeSweeperID,
		Queue:    app.QueueScheduler,
		Interval: interval,
		Timeout:  timeout,
		PageSize: pageSize,
		MaxEmit:  maxEmit,
		Enqueuer: enqueuer,
		Now:      opts.Now,
		ScanPage: purger.ScanExpiredPendingDeletionTenants,
		BuildJob: func(tenantID public.TenantID) (shared.TenantPurgeJobArgs, *kerneljobs.InsertOpts) {
			return shared.TenantPurgeJobArgs{TenantID: tenantID.UUID()}, nil
		},
	}
}
