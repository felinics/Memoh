package app_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

func TestRegisterStandardQueuesIdempotentAndPreservesCustomQueueConfig(t *testing.T) {
	t.Parallel()

	// Nil registry is a safe no-op.
	if got := app.RegisterStandardQueues(nil); !got.Default.IsZero() || !got.EventRelay.IsZero() || !got.DomainEvents.IsZero() {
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
		std.EventRelay.Name() != app.QueueEventRelay ||
		std.DomainEvents.Name() != app.QueueDomainEvents {
		t.Fatalf("unexpected StandardQueues handles: %+v", std)
	}

	wantCaps := app.StandardQueueCapacities()
	gotCaps := reg.Queues()
	totalSlots := 0
	for name, want := range wantCaps {
		if gotCaps[name] != want {
			t.Fatalf("queue %q workers = %d, want %d", name, gotCaps[name], want)
		}
		totalSlots += want
	}
	if totalSlots != 24 {
		t.Fatalf("total standard queue slots = %d, want 24 (event_relay:4 + domain_events:8 keeps pool budget invariant)", totalSlots)
	}
	if relayCfg := reg.QueueConfigs()[app.QueueEventRelay]; relayCfg.MaxWorkers != 4 ||
		relayCfg.FetchPollInterval != events.DefaultRelayFetchPollInterval ||
		relayCfg.FetchCooldown != events.DefaultRelayFetchCooldown {
		t.Fatalf("unexpected default event_relay QueueConfig: %+v", relayCfg)
	}

	// Overriding capacity and per-queue polling must survive subsequent RegisterStandardQueues calls,
	// and RegisterStandardQueues must still return valid non-zero Queue handles for all 5 queues.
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
		std2.EventRelay.IsZero() || std2.EventRelay.Name() != app.QueueEventRelay ||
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

func TestMigrateRiverSchemasValidation(t *testing.T) {
	t.Parallel()

	validMig := db.DefaultMigrateConfig()
	validMig.DSN = config.NewSecret("postgres://role_migrator:pw@127.0.0.1:5432/app?sslmode=disable")

	if err := app.MigrateRiverSchemas(t.Context(), validMig); err != nil {
		t.Fatalf("MigrateRiverSchemas with no targets = %v, want nil", err)
	}

	cases := []struct {
		name    string
		mig     db.MigrateConfig
		targets []app.RiverSchemaTarget
		wantErr string
	}{
		{
			name: "rejects_duplicate_explicit_schema",
			mig:  validMig,
			targets: []app.RiverSchemaTarget{
				{Name: "primary", Options: app.RiverMigrateOptions()},
				{Name: "secondary", Options: jobs.MigrateOptions{Schema: "public"}},
			},
			wantErr: `duplicate river migration schema "public"`,
		},
		{
			name: "rejects_implicit_public_collision",
			mig:  validMig,
			targets: []app.RiverSchemaTarget{
				{Options: jobs.MigrateOptions{}},
				{Name: "explicit_public", Options: jobs.MigrateOptions{Schema: "public"}},
			},
			wantErr: `duplicate river migration schema "public"`,
		},
		{
			name: "rejects_whitespace_padded_collision",
			mig:  validMig,
			targets: []app.RiverSchemaTarget{
				{Name: "first", Options: jobs.MigrateOptions{Schema: "isolated_jobs"}},
				{Name: "second", Options: jobs.MigrateOptions{Schema: " isolated_jobs "}},
			},
			wantErr: `duplicate river migration schema "isolated_jobs"`,
		},
		{
			name: "rejects_invalid_target_options_up_front",
			mig:  validMig,
			targets: []app.RiverSchemaTarget{
				{Name: "primary", Options: app.RiverMigrateOptions()},
				{Name: "bad", Options: jobs.MigrateOptions{Schema: "Bad-Schema"}},
			},
			wantErr: `migrate river schema "Bad-Schema" (bad)`,
		},
		{
			name: "rejects_invalid_migrate_config",
			mig:  db.DefaultMigrateConfig(),
			targets: []app.RiverSchemaTarget{
				{Name: "primary", Options: app.RiverMigrateOptions()},
			},
			wantErr: "dsn",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := app.MigrateRiverSchemas(t.Context(), tc.mig, tc.targets...)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantErr)) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestRiverMigrationFingerprintStability(t *testing.T) {
	t.Parallel()

	if got := app.RiverMigrationFingerprint(); got != "" {
		t.Fatalf("RiverMigrationFingerprint() = %q, want empty string", got)
	}

	primary := app.RiverMigrateOptions()
	isolated := jobs.MigrateOptions{
		Schema:        "isolated_jobs",
		LockNamespace: app.RiverLockNamespace,
		WorkerRoles:   []string{"role_worker"},
		EnqueuerRoles: []string{"role_app_tenant"},
		ReadOnlyRoles: []string{"role_admin_ro", "role_system_ro"},
	}

	if got, want := app.RiverMigrationFingerprint(primary), jobs.MigrateOptionsFingerprint(primary); got != want {
		t.Fatalf("single target fingerprint = %q, want %q", got, want)
	}

	fpAB := app.RiverMigrationFingerprint(primary, isolated)
	fpBA := app.RiverMigrationFingerprint(isolated, primary)
	if fpAB != fpBA {
		t.Fatalf("fingerprint must be order-independent: %q != %q", fpAB, fpBA)
	}
	if !strings.Contains(fpAB, ":") {
		t.Fatalf("expected multi-target fingerprint to combine parts, got %q", fpAB)
	}
	if got := app.RiverMigrationFingerprint(primary, primary); got != jobs.MigrateOptionsFingerprint(primary) {
		t.Fatalf("duplicate target fingerprint = %q, want deduplicated %q", got, jobs.MigrateOptionsFingerprint(primary))
	}

	modified := isolated
	modified.EnqueuerRoles = []string{"role_app_tenant", "role_admin_rw"}
	if fpMod := app.RiverMigrationFingerprint(primary, modified); fpMod == fpAB {
		t.Fatalf("role grant change must change fingerprint: both %q", fpMod)
	}
}
