package db

import (
	"strings"
	"testing"
	"time"
)

func TestCheckDistinctDatabaseIdentities(t *testing.T) {
	t.Parallel()
	start := time.Unix(1, 0)
	base := ClusterIdentity{
		SystemIdentifier:    "sys-1",
		DatabaseName:        "ragdoll",
		ServerAddr:          "10.0.0.1",
		ServerPort:          5432,
		PostmasterStartTime: start,
		ConfLoadTime:        start,
		ServerVersion:       "18.1",
	}

	t.Run("allows_distinct_databases_on_same_cluster", func(t *testing.T) {
		t.Parallel()
		events := base
		events.DatabaseName = "ragdoll_agent_events"
		if err := checkDistinctDatabaseIdentities(base, events, "isolated secondary database"); err != nil {
			t.Fatalf("expected same cluster with distinct non-empty databases to pass, got %v", err)
		}
	})

	t.Run("allows_same_database_name_on_distinct_clusters", func(t *testing.T) {
		t.Parallel()
		events := base
		events.SystemIdentifier = "sys-2"
		if err := checkDistinctDatabaseIdentities(base, events, "isolated secondary database"); err != nil {
			t.Fatalf("expected distinct clusters with same database name to pass, got %v", err)
		}
	})

	t.Run("rejects_same_cluster_and_same_database", func(t *testing.T) {
		t.Parallel()
		err := checkDistinctDatabaseIdentities(base, base, "isolated secondary database")
		if err == nil || !strings.Contains(err.Error(), "same PostgreSQL cluster and database") {
			t.Fatalf("expected same cluster/database rejection, got %v", err)
		}
	})

	t.Run("fails_closed_on_same_cluster_with_empty_database_name", func(t *testing.T) {
		t.Parallel()
		noPrimaryName := base
		noPrimaryName.DatabaseName = ""
		events := base
		events.DatabaseName = "ragdoll_agent_events"
		if err := checkDistinctDatabaseIdentities(noPrimaryName, events, "isolated secondary database"); err == nil || !strings.Contains(err.Error(), "without distinct database names") {
			t.Fatalf("expected empty primary db name rejection, got %v", err)
		}
		noEventsName := base
		noEventsName.DatabaseName = ""
		if err := checkDistinctDatabaseIdentities(base, noEventsName, "isolated secondary database"); err == nil || !strings.Contains(err.Error(), "without distinct database names") {
			t.Fatalf("expected empty secondary db name rejection, got %v", err)
		}
	})

	t.Run("allows_distinct_databases_when_system_identifier_is_revoked", func(t *testing.T) {
		t.Parallel()
		a := base
		a.SystemIdentifier = ""
		b := a
		b.DatabaseName = "ragdoll_agent_events"
		if !SameCluster(a, b) {
			t.Fatal("expected SameCluster fallback to treat identical postmaster metadata as same cluster")
		}
		if err := checkDistinctDatabaseIdentities(a, b, "isolated secondary database"); err != nil {
			t.Fatalf("expected revoked system identifier on same cluster with distinct databases to pass, got %v", err)
		}
		if err := checkDistinctDatabaseIdentities(a, a, "isolated secondary database"); err == nil || !strings.Contains(err.Error(), "same PostgreSQL cluster and database") {
			t.Fatalf("expected revoked system identifier on same database to fail, got %v", err)
		}
	})

	t.Run("rejects_nil_pools", func(t *testing.T) {
		t.Parallel()
		if err := VerifyDistinctDatabases(t.Context(), nil, &Pool{}); err == nil {
			t.Fatal("expected nil primary pool error")
		}
		if err := VerifyDistinctDatabases(t.Context(), &Pool{}, nil); err == nil {
			t.Fatal("expected nil secondary pool error")
		}
	})
}
