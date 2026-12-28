package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/bootstrap"
)

const (
	testMigrationDSN = "postgres://role_migrator:MigrationSecret2026@events/ledger?sslmode=disable"
	testPrimaryDSN   = "postgres://role_worker:PrimarySecret2026@primary/main?sslmode=disable"
	testEventsDSN    = "postgres://role_worker:EventsSecret2026@events/ledger?sslmode=disable"
)

func requireMaintenanceResult(t *testing.T, got, want int, out, diag *bytes.Buffer) {
	t.Helper()
	if got != want || (want != 0 && out.Len() != 0) || strings.Contains(out.String()+diag.String(), "Secret2026") {
		t.Errorf("unsafe maintenance result: exit=%d want=%d, stdout bytes=%d", got, want, out.Len())
	}
}

func TestMigrationRequiresOnlyAnIsolatedMigrator(t *testing.T) {
	clearMemohEnv(t)
	check := func(want int, failure error, args ...string) {
		t.Helper()
		var out, diag bytes.Buffer
		code := runMigrateAgentEventsWithRunner(t.Context(), args, &out, &diag, func(_ context.Context, cfg bootstrap.AgentEventsMigrateConfig) error {
			if cfg.AgentEventsMigrator.DSN.ExposeSecret() != testMigrationDSN {
				t.Error("wrong migration target")
			}
			if len(args) > 0 && cfg.DB.DSN.ExposeSecret() != testPrimaryDSN {
				t.Error("migration lost the primary isolation target")
			}
			return failure
		})
		requireMaintenanceResult(t, code, want, &out, &diag)
	}
	check(1, nil)
	t.Setenv("MEMOH_AGENT_EVENTS_MIGRATOR__DSN", testMigrationDSN)
	check(0, nil)
	check(2, nil, "extra")
	check(1, errors.New("unavailable"))

	file := filepath.Join(t.TempDir(), "config.yaml")
	body := "db:\n  dsn: " + testPrimaryDSN + "\nagent_events_migrator:\n  dsn: " + testMigrationDSN + "\n"
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	clearMemohEnv(t)
	check(0, nil, "-config", file)
}
