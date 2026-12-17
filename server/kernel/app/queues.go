package app

import (
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

// Standard application River queue names, default worker capacities, and migration lock namespace.
const (
	// QueueDefault is the general-purpose fallback River queue.
	QueueDefault = jobs.QueueDefault
	// QueueScheduler is the isolated queue for lightweight read-only fanout scanners and periodic tickers.
	QueueScheduler = "scheduler"
	// QueueMaintenance is the isolated low-priority queue for bounded batch cleanup tasks.
	QueueMaintenance = "maintenance"
	// QueueEventRelay is the fast-polling queue for 1-to-1 transactional domain event outbox relay jobs.
	QueueEventRelay = events.QueueEventRelay
	// QueueDomainEvents is the dedicated queue for isolated per-subscriber and per-peer domain event deliveries.
	QueueDomainEvents = events.DefaultQueue

	// DefaultQueueWorkers is the default worker capacity for QueueDefault.
	DefaultQueueWorkers = 8
	// DefaultSchedulerQueueWorkers is the default worker capacity for QueueScheduler.
	DefaultSchedulerQueueWorkers = 2
	// DefaultMaintenanceQueueWorkers is the default worker capacity for QueueMaintenance.
	DefaultMaintenanceQueueWorkers = 2
	// DefaultEventRelayQueueWorkers is the default worker capacity for QueueEventRelay.
	DefaultEventRelayQueueWorkers = events.DefaultRelayQueueWorkers
	// DefaultDomainEventsQueueWorkers is the default worker capacity for QueueDomainEvents.
	DefaultDomainEventsQueueWorkers = events.DefaultDeliverQueueWorkers

	// RiverLockNamespace is the advisory lock namespace used during River schema migrations.
	RiverLockNamespace = "memoh.migrate.river"

	roleAppTenant = "role_app_tenant"
	roleAdminRW   = "role_admin_rw"
	roleAdminRO   = "role_admin_ro"
	roleSystemRO  = "role_system_ro"
	roleWorker    = "role_worker"
)

// StandardQueues holds strongly-typed jobs.Queue handles for the standard application queues.
type StandardQueues struct {
	// Default is the general-purpose fallback queue.
	Default jobs.Queue
	// Scheduler is the isolated queue for fanout scanners and periodic tickers.
	Scheduler jobs.Queue
	// Maintenance is the isolated low-priority queue for bounded batch cleanup tasks.
	Maintenance jobs.Queue
	// EventRelay is the fast-polling queue for canonical single-job transactional outbox relay.
	EventRelay jobs.Queue
	// DomainEvents is the queue for isolated per-subscriber and per-peer domain event deliveries.
	DomainEvents jobs.Queue
}

// StandardQueueCapacities returns a fresh copy of the default worker capacities for standard application queues.
func StandardQueueCapacities() map[string]int {
	return map[string]int{
		QueueDefault:      DefaultQueueWorkers,
		QueueScheduler:    DefaultSchedulerQueueWorkers,
		QueueMaintenance:  DefaultMaintenanceQueueWorkers,
		QueueEventRelay:   DefaultEventRelayQueueWorkers,
		QueueDomainEvents: DefaultDomainEventsQueueWorkers,
	}
}

// RegisterStandardQueues idempotently ensures the standard application queues
// (default, scheduler, maintenance, event_relay, domain_events) exist on reg without overwriting
// already-defined capacities or per-queue polling configs, and returns their valid Queue handles.
func RegisterStandardQueues(reg *jobs.Registry) StandardQueues {
	if reg == nil {
		return StandardQueues{}
	}
	return StandardQueues{
		Default:     reg.DefineQueueIfAbsent(QueueDefault, DefaultQueueWorkers),
		Scheduler:   reg.DefineQueueIfAbsent(QueueScheduler, DefaultSchedulerQueueWorkers),
		Maintenance: reg.DefineQueueIfAbsent(QueueMaintenance, DefaultMaintenanceQueueWorkers),
		EventRelay: reg.DefineQueueWithConfigIfAbsent(QueueEventRelay, jobs.QueueConfig{
			MaxWorkers:        DefaultEventRelayQueueWorkers,
			FetchPollInterval: events.DefaultRelayFetchPollInterval,
			FetchCooldown:     events.DefaultRelayFetchCooldown,
		}),
		DomainEvents: reg.DefineQueueIfAbsent(QueueDomainEvents, DefaultDomainEventsQueueWorkers),
	}
}

// RiverMigrateOptions returns the default OSS River migration options supporting both
// separated worker_db deployments (role_worker) and single-DSN self-hosted deployments
// where an embedded River worker runs on role_app_tenant.
// role_admin_rw also receives read-only grants on auxiliary river_* tables (such as river_queue)
// matching role_admin_ro while staying enqueue-only on river_job.
func RiverMigrateOptions() jobs.MigrateOptions {
	return jobs.MigrateOptions{
		Schema:        "public",
		LockNamespace: RiverLockNamespace,
		WorkerRoles:   []string{roleWorker, roleAppTenant},
		EnqueuerRoles: []string{roleAdminRW},
		ReadOnlyRoles: []string{roleAdminRO, roleAdminRW, roleSystemRO},
	}
}

// IsolatedWorkerRiverMigrateOptions returns least-privilege River migration options for
// strictly separated deployments where only role_worker runs River workers,
// role_app_tenant is restricted to enqueue-only privileges on river_job, and
// role_admin_rw pairs enqueue-only river_job writes with read-only inspection on auxiliary river_* tables.
func IsolatedWorkerRiverMigrateOptions() jobs.MigrateOptions {
	return jobs.MigrateOptions{
		Schema:        "public",
		LockNamespace: RiverLockNamespace,
		WorkerRoles:   []string{roleWorker},
		EnqueuerRoles: []string{roleAppTenant, roleAdminRW},
		ReadOnlyRoles: []string{roleAdminRO, roleAdminRW, roleSystemRO},
	}
}
