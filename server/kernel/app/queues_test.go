package app_test

import (
	"slices"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

func TestRegisterStandardQueuesIdempotentAndPreservesCustomQueueConfig(t *testing.T) {
	t.Parallel()

	// Nil registry is a safe no-op.
	if got := app.RegisterStandardQueues(nil); !got.Default.IsZero() || !got.DomainEvents.IsZero() {
		t.Fatalf("RegisterStandardQueues(nil) = %+v, want zero StandardQueues", got)
	}

	reg := jobs.NewRegistry()
	if len(reg.Queues()) != 0 {
		t.Fatalf("expected empty initial registry, got %v", reg.Queues())
	}

	std := app.RegisterStandardQueues(reg)
	if std.Default.Name() != app.QueueDefault ||
		std.Scheduler.Name() != app.QueueScheduler ||
		std.Maintenance.Name() != app.QueueMaintenance ||
		std.DomainEvents.Name() != app.QueueDomainEvents {
		t.Fatalf("unexpected StandardQueues handles: %+v", std)
	}

	wantCaps := app.StandardQueueCapacities()
	gotCaps := reg.Queues()
	for name, want := range wantCaps {
		if gotCaps[name] != want {
			t.Fatalf("queue %q workers = %d, want %d", name, gotCaps[name], want)
		}
	}

	// Overriding capacity and per-queue polling must survive subsequent RegisterStandardQueues calls,
	// and RegisterStandardQueues must still return valid non-zero Queue handles for all 4 queues.
	customCfg := jobs.QueueConfig{
		MaxWorkers:        24,
		FetchPollInterval: 50 * time.Millisecond,
		FetchCooldown:     10 * time.Millisecond,
	}
	reg.DefineQueueWithConfig(app.QueueDomainEvents, customCfg)
	std2 := app.RegisterStandardQueues(reg)
	if std2.Default.IsZero() || std2.Default.Name() != app.QueueDefault ||
		std2.Scheduler.IsZero() || std2.Scheduler.Name() != app.QueueScheduler ||
		std2.Maintenance.IsZero() || std2.Maintenance.Name() != app.QueueMaintenance ||
		std2.DomainEvents.IsZero() || std2.DomainEvents.Name() != app.QueueDomainEvents {
		t.Fatalf("second RegisterStandardQueues returned invalid handles: %+v", std2)
	}

	if got := reg.QueueConfigs()[app.QueueDomainEvents]; got != customCfg {
		t.Fatalf("RegisterStandardQueues clobbered custom QueueConfig: got %+v, want %+v", got, customCfg)
	}
}

func TestRiverMigrateOptionsLeastPrivilegeSplit(t *testing.T) {
	t.Parallel()

	ossOpts := app.RiverMigrateOptions()
	if ossOpts.Schema != "public" || ossOpts.LockNamespace != app.RiverLockNamespace {
		t.Fatalf("unexpected OSS migrate header: %+v", ossOpts)
	}
	if !slices.Equal(ossOpts.WorkerRoles, []string{"role_worker", "role_app_tenant"}) ||
		!slices.Equal(ossOpts.EnqueuerRoles, []string{"role_admin_rw"}) ||
		!slices.Equal(ossOpts.ReadOnlyRoles, []string{"role_admin_ro", "role_admin_rw", "role_system_ro"}) {
		t.Fatalf("unexpected OSS migrate roles: %+v", ossOpts)
	}

	isoOpts := app.IsolatedWorkerRiverMigrateOptions()
	if isoOpts.Schema != "public" || isoOpts.LockNamespace != app.RiverLockNamespace {
		t.Fatalf("unexpected isolated migrate header: %+v", isoOpts)
	}
	if !slices.Equal(isoOpts.WorkerRoles, []string{"role_worker"}) ||
		!slices.Equal(isoOpts.EnqueuerRoles, []string{"role_app_tenant", "role_admin_rw"}) ||
		!slices.Equal(isoOpts.ReadOnlyRoles, []string{"role_admin_ro", "role_admin_rw", "role_system_ro"}) {
		t.Fatalf("unexpected isolated migrate roles: %+v", isoOpts)
	}
}
