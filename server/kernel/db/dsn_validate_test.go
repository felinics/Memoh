package db_test

import (
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func TestValidateDistinctPostgresDSNs(t *testing.T) {
	t.Parallel()

	primary := config.NewSecret("postgres://role_worker@127.0.0.1:5432,127.0.0.1:5434/main")
	for _, allowed := range []string{
		"postgres://role_worker@127.0.0.1:5432/events",
		"postgres://role_worker@localhost:5432/events",
		"host=127.0.0.1 port=5432 dbname=events user=role_worker",
		"postgres://role_worker@127.0.0.1:5433,localhost:5432/events",
		"host=127.0.0.1,localhost port=5433,5434 dbname=events user=role_worker",
		"postgres://role_worker@127.0.0.1:5433/main",
		"postgres://role_worker@127.0.0.1:5433",
	} {
		if err := db.ValidateDistinctPostgresDSNs("db.dsn", primary, "events.dsn", config.NewSecret(allowed)); err != nil {
			t.Errorf("distinct database or cluster %q rejected: %v", allowed, err)
		}
	}

	for _, rejected := range []string{
		"postgres://role_worker@127.0.0.1:5432/main",
		"postgres://role_worker@localhost:5432/main",
		"host=127.0.0.1 port=5432 dbname=main user=role_worker",
		"postgres://role_worker@127.0.0.1:5433,localhost:5432/main",
		"host=127.0.0.1,localhost port=5433,5434 dbname=main user=role_worker",
		"postgres://role_worker@127.0.0.1:5432",
		"host=127.0.0.1 port=5432 user=role_worker",
		"postgres://role_worker@127.0.0.1:5433,localhost:5432",
	} {
		err := db.ValidateDistinctPostgresDSNs("db.dsn", primary, "events.dsn", config.NewSecret(rejected))
		if err == nil || !strings.Contains(err.Error(), "distinct PostgreSQL databases") {
			t.Errorf("same-database or empty-database overlap %q: %v", rejected, err)
		}
	}

	emptyPrimary := config.NewSecret("postgres://role_worker@127.0.0.1:5432")
	if err := db.ValidateDistinctPostgresDSNs("db.dsn", emptyPrimary, "events.dsn", config.NewSecret("postgres://role_worker@127.0.0.1:5432/events")); err == nil {
		t.Fatal("expected empty primary database name on overlapping host to fail closed")
	}
	if err := db.ValidateDistinctPostgresDSNs("db.dsn", emptyPrimary, "events.dsn", config.NewSecret("postgres://role_worker@127.0.0.1:5433/events")); err != nil {
		t.Fatalf("empty primary database on distinct host failed: %v", err)
	}
}

func TestValidateSamePostgresDatabaseName(t *testing.T) {
	t.Parallel()

	runtime := config.NewSecret("postgres://role_worker@events.example/events")
	same := config.NewSecret("postgres://role_migrator@events.example/events")
	diff := config.NewSecret("postgres://role_migrator@events.example/other")
	if err := db.ValidateSamePostgresDatabaseName("runtime.dsn", runtime, "migrator.dsn", same); err != nil {
		t.Fatalf("matching database names failed: %v", err)
	}
	if err := db.ValidateSamePostgresDatabaseName("runtime.dsn", runtime, "migrator.dsn", diff); err == nil || !strings.Contains(err.Error(), "same database") {
		t.Fatalf("mismatched database names = %v", err)
	}
}
