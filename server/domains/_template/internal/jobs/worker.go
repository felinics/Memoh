// Package jobs registers guarded background tasks for the template domain via kernel/jobs.
package jobs

import (
	"context"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/_template/internal/ports"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
)

const (
	defaultQueueWorkers = 8
	defaultSyncTimeout  = 2 * time.Minute
)

// SyncHandler processes asynchronous reconciliation for a single template item.
type SyncHandler interface {
	SyncItem(ctx context.Context, tenantID, itemID uuid.UUID) error
}

// Register mounts template domain queues and guarded background tasks onto reg.
func Register(reg *kerneljobs.Registry, handler SyncHandler) {
	if reg == nil || handler == nil {
		return
	}
	reg.DefineQueue(ports.QueueName, defaultQueueWorkers)
	kerneljobs.RegisterTask(reg, kerneljobs.TaskSpec[ports.SyncItemJobArgs]{
		Timeout: defaultSyncTimeout,
		Recovery: kerneljobs.Recovery{
			Kind:   kerneljobs.RecoveryDisposable,
			Reason: "reference template sync is best-effort and idempotent",
		},
		Handle: func(ctx context.Context, job kerneljobs.Job[ports.SyncItemJobArgs]) error {
			return handler.SyncItem(ctx, job.Args.TenantID, job.Args.ItemID)
		},
	})
}
