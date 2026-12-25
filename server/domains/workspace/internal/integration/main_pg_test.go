package integration_test

import (
	"context"
	"os"
	"testing"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

var workspaceCluster = dbtest.NewManagedCluster(dbtest.ClusterSpec{
	TemplateKey: dbtest.MigrationFingerprint("oss_full", jobs.MigrateOptionsFingerprint(app.RiverMigrateOptions()), migrations.FS),
	Migrate: func(mCtx context.Context, cfg db.MigrateConfig) error {
		if err := db.MigrateUp(mCtx, cfg, migrations.FS); err != nil {
			return err
		}
		return jobs.MigrateWithConfig(mCtx, cfg, app.RiverMigrateOptions())
	},
})

func TestMain(m *testing.M) { os.Exit(workspaceCluster.RunMain(m)) }
