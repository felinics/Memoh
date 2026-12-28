package schedule

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

// Worker discovers routing metadata outside tenant transactions. The
// authorizer is supplied only by assemblies supporting background user input.
type Worker struct {
	Reader    db.SystemReadRunner
	Pool      db.TenantTransactor
	Store     *store.Store
	Authorize func(ctx context.Context, tenant, owner, conversation uuid.UUID) error
}

func (w *Worker) Register(reg *jobs.Registry) {
	const queue = "agentcore_schedule"
	reg.DefineQueueIfAbsent(queue, 1)
	timers := jobs.ScheduleService{Topic: store.ScheduleTopic}
	timers.RegisterIsolatedScan(reg, w.Reader, queue, time.Second, 30*time.Second, 64, w.Visit)
}

func (w *Worker) Visit(ctx context.Context, key jobs.DueTimer) error {
	if w.Authorize == nil {
		return errors.New("schedule authorization unavailable")
	}
	var targets []store.ScheduleCandidate
	err := w.Pool.WithinTenantRead(ctx, key.TenantID, func(ctx context.Context, r db.Reader) error {
		var readErr error
		targets, readErr = w.Store.ScheduleCandidates(ctx, r, key.TenantID, []jobs.DueTimer{key})
		return readErr
	})
	if err != nil {
		return err
	}
	target := targets[0].Target
	// Missing owners can only enter the locked orphan-cleanup branch.
	if target.Owner != uuid.Nil() {
		if err = w.Authorize(ctx, target.Tenant, target.Owner, target.Conversation); err != nil {
			return err
		}
	}
	return w.Pool.WithinTenantTx(ctx, target.Tenant, nil, func(ctx context.Context, tx db.Tx) error {
		_, fireErr := w.Store.FireSchedule(ctx, tx, targets[0])
		return fireErr
	})
}
