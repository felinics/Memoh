package integration_test

import (
	"context"
	"log/slog"
	"os"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/db/migrations"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/service"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/store"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/templates"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	notifspi "github.com/felinics/memoh/v2/server/domains/notifications/spi"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/pagination/paginationtest"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

var notifCluster = dbtest.NewManagedCluster(dbtest.ClusterSpec{
	TemplateKey: dbtest.MigrationFingerprint("oss_sql", "", migrations.FS),
	Migrate: func(mCtx context.Context, cfg db.MigrateConfig) error {
		return db.MigrateUp(mCtx, cfg, migrations.FS)
	},
})

type pgHarnessOptions struct {
	users                   iampub.DirectoryReader
	tenants                 iampub.TenantReader
	extraChannels           []notifspi.PreferenceChannel
	logger                  *slog.Logger
	now                     func() time.Time
	inboxRetention          time.Duration
	tenantCleanupBatchLimit int32
}

type pgHarness struct {
	pools dbtest.RolePools
	store *store.Store
	svc   *service.Service
	prov  *telemetrytest.Providers
}

func TestMain(m *testing.M) {
	os.Exit(notifCluster.RunMain(m))
}

func newPGHarness(t *testing.T, opts pgHarnessOptions) *pgHarness {
	t.Helper()
	dbtest.RequirePostgres(t)

	pools := notifCluster.NewDatabase(t).OpenRolePools(t)
	st := store.New()
	eng, err := templates.NewEngine(templates.Options{AppName: "Memoh"})
	if err != nil {
		t.Fatalf("templates.NewEngine: %v", err)
	}
	channels, err := domain.NewChannelRegistry(opts.extraChannels...)
	if err != nil {
		t.Fatalf("NewChannelRegistry: %v", err)
	}
	prov := telemetrytest.NewProviders(t)
	rec := metrics.New(metrics.Options{
		MeterProvider: prov.MeterProvider,
		Logger:        opts.logger,
	})

	nowFn := opts.now
	if nowFn == nil {
		fixed := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
		nowFn = func() time.Time { return fixed }
	}

	svc := service.New(
		service.Options{
			DefaultPageSize:         10,
			MaxPageSize:             50,
			InboxRetention:          opts.inboxRetention,
			TenantCleanupBatchLimit: opts.tenantCleanupBatchLimit,
		},
		service.Dependencies{
			GlobalTx:     pools.App,
			ActorRead:    pools.App,
			WorkerTx:     pools.Worker,
			Store:        st,
			Templates:    eng,
			Categories:   domain.MustDefaultCategoryRegistry(),
			Channels:     channels,
			Metrics:      rec,
			Users:        opts.users,
			Tenants:      opts.tenants,
			CursorSealer: paginationtest.NewSealer(),
			Logger:       opts.logger,
			Now:          nowFn,
		},
	)
	return &pgHarness{
		pools: pools,
		store: st,
		svc:   svc,
		prov:  prov,
	}
}

func seedUserInboxAndPrefs(
	ctx context.Context,
	t *testing.T,
	pools dbtest.RolePools,
	st *store.Store,
	uid uuid.UUID,
	items []store.StoredInboxItem,
	prefs []public.ChannelPreferenceEntry,
) {
	t.Helper()
	if err := pools.App.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return db.WithActorScope(txCtx, tx, uid, func(aCtx context.Context) error {
			for _, item := range items {
				if _, _, insErr := st.InsertInboxItem(aCtx, tx, item, ""); insErr != nil {
					return insErr
				}
			}
			for _, pref := range prefs {
				if _, upErr := st.UpsertChannelPreference(aCtx, tx, pref); upErr != nil {
					return upErr
				}
			}
			return nil
		})
	}); err != nil {
		t.Fatalf("seed user %s: %v", uid, err)
	}
}
