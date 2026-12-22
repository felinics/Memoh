package integration_test

import (
	"context"
	"encoding/json/v2"
	"os"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/_template/internal/service"
	"github.com/felinics/memoh/v2/server/domains/_template/internal/store"
	"github.com/felinics/memoh/v2/server/domains/_template/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

var templateCluster = dbtest.NewManagedCluster(dbtest.ClusterSpec{
	TemplateKey: dbtest.MigrationFingerprint("oss_sql", "", migrations.FS),
	Migrate: func(mCtx context.Context, cfg db.MigrateConfig) error {
		return db.MigrateUp(mCtx, cfg, migrations.FS)
	},
})

func TestMain(m *testing.M) {
	os.Exit(templateCluster.RunMain(m))
}

// TestTemplateServiceLifecycleOnPostgres demonstrates the single-cluster PostgreSQL 18 integration pattern:
// wire concrete *store.Store directly into *service.Service against role_app_tenant pools cloned from the
// package-wide ManagedCluster. Concrete domains extend this test to assert FORCE RLS isolation, constraints,
// quota enforcement, and lock ordering once their migration and sqlcgen queries are added.
func TestTemplateServiceLifecycleOnPostgres(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	pools := templateCluster.NewDatabase(t).OpenRolePools(t)
	prov := telemetrytest.NewProviders(t)
	pub := &eventstest.FakePublisher{}
	enq := &jobstest.FakeEnqueuer{}
	flagStore := flags.NewStore(nil, []flags.ReleaseRule{
		{Key: service.FlagEnableTemplateWrites, Scope: flags.ScopeTenant, Enabled: true, RolloutBasisPt: flags.MaxRolloutBasisPoints},
	})
	fixedNow := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)

	svc := service.New(
		service.Options{MaxItemsPerTenant: 10},
		service.Dependencies{
			TenantTx:       pools.App,
			Store:          store.New(),
			Events:         pub,
			Jobs:           enq,
			Flags:          flagStore,
			MeterProvider:  prov.MeterProvider,
			TracerProvider: prov.TracerProvider,
			Now:            func() time.Time { return fixedNow },
		},
	)

	tenantID := uuid.NewV7()
	actorID := uuid.NewV7()

	created, err := svc.CreateItem(ctx, public.CreateItemInput{
		TenantID: tenantID,
		ActorID:  actorID,
		Name:     "  Starter Agent  ",
	})
	if err != nil {
		t.Fatalf("CreateItem failed: %v", err)
	}
	if created.Name != "Starter Agent" || created.ID.IsZero() || !created.CreatedAt.Equal(fixedNow) {
		t.Fatalf("unexpected created item: %+v", created)
	}
	if got := prov.CounterInt64(t, "template.items.created"); got != 1 {
		t.Fatalf("template.items.created = %d, want 1", got)
	}
	if len(pub.Events) != 1 || pub.Events[0].Type != public.EventItemCreatedV1 {
		t.Fatalf("expected published event %s, got %+v", public.EventItemCreatedV1, pub.Events)
	}
	if len(enq.Items) != 1 || enq.Items[0].Opts.Queue != service.QueueName {
		t.Fatalf("expected 1 enqueued job on %s, got %+v", service.QueueName, enq.Items)
	}

	if _, listErr := svc.ListItems(ctx, tenantID, 20); listErr != nil {
		t.Fatalf("ListItems failed: %v", listErr)
	}
	if syncErr := svc.SyncItem(ctx, tenantID, created.ID.UUID()); syncErr != nil {
		t.Fatalf("SyncItem failed: %v", syncErr)
	}

	payload, err := json.Marshal(public.ItemCreatedV1{
		ItemID:    created.ID.UUID(),
		TenantID:  tenantID,
		Name:      created.Name,
		CreatedBy: actorID,
		CreatedAt: fixedNow,
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	if txErr := pools.App.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		return svc.HandleItemCreatedTx(txCtx, tx, events.StoredEvent{
			ID:       uuid.NewV7(),
			Type:     public.EventItemCreatedV1,
			TenantID: tenantID,
			Payload:  payload,
		})
	}); txErr != nil {
		t.Fatalf("HandleItemCreatedTx failed: %v", txErr)
	}
}
