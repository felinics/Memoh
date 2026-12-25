// Package jobs registers the workspace domain's background tasks.
package jobs

import (
	"context"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

const (
	// retentionID identifies the periodic deletion of old terminals.
	retentionID         = "workspace.terminal.retention"
	retentionInterval   = time.Hour
	retentionTimeout    = 30 * time.Second
	retentionBatchLimit = 500
	retentionMaxBatches = 20
)

// ExpiredTerminalDeleter deletes one batch of terminals that finished long ago.
type ExpiredTerminalDeleter interface {
	DeleteExpired(ctx context.Context, now time.Time, limit int) (int64, error)
}

// RegisterRetention registers the periodic deletion of old terminals. It can run in any worker process.
func RegisterRetention(reg *jobs.Registry, terminals ExpiredTerminalDeleter) {
	reg.DefineQueueIfAbsent(app.QueueMaintenance, app.DefaultMaintenanceQueueWorkers)
	jobs.RegisterPeriodicCleanup(reg, jobs.CleanupSpec{
		ID: retentionID, Queue: app.QueueMaintenance, Interval: retentionInterval, Timeout: retentionTimeout,
		BatchLimit: retentionBatchLimit, MaxBatches: retentionMaxBatches, DeleteBatch: terminals.DeleteExpired,
	})
}
