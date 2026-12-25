package app

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/kernel/db"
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

	defaultRiverSchema = "public"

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

// RiverSchemaTarget pairs an optional descriptive label with River migration options for one schema.
type RiverSchemaTarget struct {
	// Name identifies this target in migration error messages (defaults to the canonical schema name when empty).
	Name string
	// Options configures the target PostgreSQL schema, advisory lock namespace, and role grants.
	Options jobs.MigrateOptions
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
		Schema:        defaultRiverSchema,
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
		Schema:        defaultRiverSchema,
		LockNamespace: RiverLockNamespace,
		WorkerRoles:   []string{roleWorker},
		EnqueuerRoles: []string{roleAppTenant, roleAdminRW},
		ReadOnlyRoles: []string{roleAdminRO, roleAdminRW, roleSystemRO},
	}
}

// MigrateRiverSchemas validates all targets up front (rejecting colliding schemas and
// invalid migration options before opening any database connection) and runs River schema
// migrations sequentially in target order.
func MigrateRiverSchemas(ctx context.Context, mainMig db.MigrateConfig, targets ...RiverSchemaTarget) error {
	if len(targets) == 0 {
		return nil
	}
	if err := validateRiverSchemaTargets(targets); err != nil {
		return err
	}
	if err := mainMig.Validate(); err != nil {
		return err
	}
	for _, target := range targets {
		if err := jobs.MigrateWithConfig(ctx, mainMig, target.Options); err != nil {
			return formatRiverMigrateTargetErr(target, err)
		}
	}
	return nil
}

// RiverMigrationFingerprint computes a deterministic, order-independent fingerprint
// across one or more River migration option sets for content-addressed test template keys.
func RiverMigrationFingerprint(targets ...jobs.MigrateOptions) string {
	if len(targets) == 0 {
		return ""
	}
	parts := make([]string, len(targets))
	for i, opts := range targets {
		parts[i] = jobs.MigrateOptionsFingerprint(opts)
	}
	slices.Sort(parts)
	parts = slices.Compact(parts)
	return strings.Join(parts, ":")
}

func validateRiverSchemaTargets(targets []RiverSchemaTarget) error {
	seen := make(map[string]string, len(targets))
	for i, target := range targets {
		if err := target.Options.Validate(); err != nil {
			return formatRiverMigrateTargetErr(target, err)
		}
		schema := canonicalRiverSchema(target.Options.Schema)
		label := strings.TrimSpace(target.Name)
		if label == "" {
			label = fmt.Sprintf("target[%d]", i)
		}
		if prev, dup := seen[schema]; dup {
			return fmt.Errorf("app: duplicate river migration schema %q across targets %q and %q", schema, prev, label)
		}
		seen[schema] = label
	}
	return nil
}

func canonicalRiverSchema(schema string) string {
	trimmed := strings.TrimSpace(schema)
	if trimmed == "" {
		return defaultRiverSchema
	}
	return trimmed
}

func formatRiverMigrateTargetErr(target RiverSchemaTarget, err error) error {
	schema := canonicalRiverSchema(target.Options.Schema)
	if name := strings.TrimSpace(target.Name); name != "" {
		return fmt.Errorf("app: migrate river schema %q (%s): %w", schema, name, err)
	}
	return fmt.Errorf("app: migrate river schema %q: %w", schema, err)
}
