package db_test

import (
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func TestClusterExclusionRequiresLessEvidenceThanTargetEquality(t *testing.T) {
	t.Parallel()
	check := func(a, b db.ClusterIdentity, cluster, target bool) {
		t.Helper()
		if db.SameCluster(a, b) != cluster || db.SameCluster(b, a) != cluster ||
			db.SameDatabaseTarget(a, b) != target || db.SameDatabaseTarget(b, a) != target {
			t.Errorf("%+v vs %+v: want symmetric cluster=%t target=%t", a, b, cluster, target)
		}
	}

	// An authoritative identifier overrides even identical fallback metadata.
	start := time.Unix(1, 0)
	later := start.Add(time.Microsecond)
	a := db.ClusterIdentity{
		SystemIdentifier: "1", DatabaseName: "events", ServerAddr: "10.0.0.1", ServerPort: 5432,
		PostmasterStartTime: start, ConfLoadTime: start, ServerVersion: "18.1",
	}
	check(a, db.ClusterIdentity{SystemIdentifier: "1", DatabaseName: "events"}, true, true)
	check(a, db.ClusterIdentity{SystemIdentifier: "1", DatabaseName: "other"}, true, false)
	b := a
	b.SystemIdentifier = "2"
	check(a, b, false, false)

	// A managed server may expose the identifier on only one connection.
	socket := db.ClusterIdentity{DatabaseName: "events", PostmasterStartTime: start, ConfLoadTime: start, ServerVersion: "18.1"}
	check(a, socket, true, true)
	a.SystemIdentifier = ""
	check(a, socket, true, true)
	check(socket, db.ClusterIdentity{DatabaseName: "events"}, false, false)
	check(socket, db.ClusterIdentity{DatabaseName: "events", PostmasterStartTime: start}, true, false)
	b = socket
	b.ConfLoadTime = time.Time{}
	check(b, b, true, false)
	b = socket
	b.ServerVersion = "18.2"
	check(socket, b, false, false)
	b = socket
	b.PostmasterStartTime = later
	check(socket, b, false, false)
	b = socket
	b.DatabaseName = "other"
	check(a, b, true, false)
	b.ServerAddr, b.ServerPort = "10.0.0.2", 5432
	check(a, b, true, false)
	b.ConfLoadTime = later
	check(a, b, false, false)
	b.ServerAddr = a.ServerAddr
	check(a, b, true, false)
	b.ServerPort++
	check(a, b, false, false)
}

func TestRequiredMigrationVersionsFormANonemptySortedSet(t *testing.T) {
	t.Parallel()
	files := fstest.MapFS{"README.txt": {}}
	for _, invalid := range []string{"", "0_zero.sql", "bad.sql", "x_bad.sql"} {
		if invalid != "" {
			files[invalid] = &fstest.MapFile{}
		}
		if _, err := db.RequiredMigrationVersions(files); err == nil {
			t.Errorf("accepted migration set %v", files)
		}
		delete(files, invalid)
	}
	files["10_last.sql"], files["2_first.sql"] = &fstest.MapFile{}, &fstest.MapFile{}
	if got, err := db.RequiredMigrationVersions(files); err != nil || !slices.Equal(got, []int64{2, 10}) {
		t.Fatalf("versions = %v, %v", got, err)
	}
	files["2_duplicate.sql"] = &fstest.MapFile{}
	if _, err := db.RequiredMigrationVersions(files); err == nil {
		t.Fatal("duplicate migration version")
	}
}

func TestPreflightIdentityAndAuthorityPostgres18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)
	ctx := t.Context()
	database := kernelDBCluster.NewEmptyDatabase(t)
	worker := database.OpenRolePool(t, dbtest.RoleWorker, 1)
	app := database.OpenRolePool(t, dbtest.RoleAppTenant, 1)
	id, err := worker.InspectClusterIdentity(ctx)
	if err != nil || id.DatabaseName != database.Name || id.SystemIdentifier == "" ||
		id.PostmasterStartTime.IsZero() || id.ConfLoadTime.IsZero() || id.ServerVersion == "" {
		t.Fatalf("worker identity = %+v, %v", id, err)
	}
	if db.VerifyDistinctClusters(ctx, app, worker) == nil {
		t.Fatal("changing roles cannot isolate clusters")
	}
	if err := db.VerifyDistinctDatabases(ctx, app, worker); err == nil || !strings.Contains(err.Error(), "same PostgreSQL cluster and database") {
		t.Fatalf("changing roles on same database must fail VerifyDistinctDatabases: %v", err)
	}
	otherDB := kernelDBCluster.NewEmptyDatabase(t)
	otherWorker := otherDB.OpenRolePool(t, dbtest.RoleWorker, 1)
	if db.VerifyDistinctClusters(ctx, worker, otherWorker) == nil {
		t.Fatal("distinct databases on the same cluster must still fail VerifyDistinctClusters")
	}
	if err := db.VerifyDistinctDatabases(ctx, worker, otherWorker); err != nil {
		t.Fatalf("distinct databases on the same cluster must pass VerifyDistinctDatabases: %v", err)
	}
	if err := worker.VerifySystemReadRole(ctx); err != nil {
		t.Fatal(err)
	}
	if app.VerifySystemReadRole(ctx) == nil {
		t.Fatal("tenant role can assume system read privileges")
	}
	for relation, want := range map[string]bool{"pg_catalog.pg_class": true, "public.absent": false} {
		if got, err := worker.HasRelation(ctx, relation); err != nil || got != want {
			t.Errorf("%s: exists=%t, %v", relation, got, err)
		}
	}
}
