package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func TestWorkerEventPreflightBudget(t *testing.T) {
	cfg := DefaultAgentWorkerConfig()
	for _, worker := range []AgentWorkerConfig{cfg, DefaultAllInOneConfig().ToAgentWorkerConfig(), DefaultStandaloneConfig().ToAgentWorkerConfig()} {
		if worker.AgentWorker.EventPreflightTimeout != time.Minute {
			t.Fatal("dedicated and embedded workers must share the trial budget")
		}
	}
	for _, invalid := range []time.Duration{0, -time.Second} {
		settings := cfg.AgentWorker
		settings.EventPreflightTimeout = invalid
		if err := settings.Validate(); err == nil || !strings.Contains(err.Error(), "agent_worker.event_preflight_timeout") {
			t.Fatalf("invalid budget %s: %v", invalid, err)
		}
	}
	cfg.Env, cfg.Redis.Addrs = "local", []string{"localhost:6379"}
	cfg.DB.DSN = config.NewSecret("postgres://role_worker@primary/main")
	t.Setenv("TESTAE_AGENT_WORKER__EVENT_PREFLIGHT_TIMEOUT", "875ms")
	loaded, err := config.Load(cfg, nil, "TESTAE_")
	if err != nil || loaded.AgentWorker.EventPreflightTimeout != 875*time.Millisecond {
		t.Fatalf("budget override: %v, %v", loaded.AgentWorker.EventPreflightTimeout, err)
	}
}

func TestWorkerPreflightCannotCertifyLateResults(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cfg := DefaultAgentWorkerConfig()
		cfg.AgentEvents.Enabled = true
		cfg.AgentWorker.EventPreflightTimeout = 3 * time.Second
		for _, limit := range []time.Duration{time.Second, time.Minute} {
			parent, cancel := context.WithTimeout(t.Context(), limit)
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			start := time.Now()
			pool, owner, err := cfg.PreflightEvents(parent, nil, false, logger, func(ctx context.Context, _ db.PoolConfig) (*db.Pool, error) {
				<-ctx.Done()
				return nil, errors.New("private-driver-detail")
			})
			cancel()
			if pool != nil || owner || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != min(limit, cfg.AgentWorker.EventPreflightTimeout) {
				t.Fatalf("parent %s, elapsed %s: %v", limit, time.Since(start), err)
			}
			if !strings.Contains(err.Error(), "open_events") || strings.Contains(logs.String()+err.Error(), "private-driver-detail") ||
				!strings.Contains(logs.String(), "result=timeout") || !strings.Contains(logs.String(), "stage_elapsed=") {
				t.Fatalf("missing or unsafe diagnostics: %v, %s", err, logs.String())
			}
		}
	})
}

func TestEventPreflightChecksDeadlineAfterFinalDiagnostic(t *testing.T) {
	t.Parallel()
	for _, result := range []error{nil, errors.New("private-driver-detail")} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{
				ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
					if a.Key == "stage" {
						<-ctx.Done()
					}
					return a
				},
			}))
			p := eventPreflight{ctx: ctx, logger: logger, start: time.Now(), since: time.Now(), stage: "open_waits"}
			err := p.finish(result)
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "open_waits") ||
				!strings.Contains(logs.String(), "result=timeout") || strings.Contains(logs.String()+err.Error(), "private-driver-detail") {
				t.Fatalf("late diagnostics lost the rejection stage: %v, %s", err, logs.String())
			}
		})
	}
}

func TestAgentEventsAdmissionDomain(t *testing.T) {
	t.Parallel()
	cfg := DefaultAgentWorkerConfig()
	cfg.Env, cfg.Redis.Addrs = "local", []string{"localhost:6379"}
	cfg.DB.DSN = config.NewSecret("postgres://role_worker@localhost:5432/main")
	if cfg.AgentEvents.Enabled || cfg.AgentEvents.AcceptNewDynamicWaits != nil || cfg.AgentEvents.EffectiveAcceptNewDynamicWaits() {
		t.Fatal("events must be disabled by default")
	}
	cfg.AgentEvents.Enabled = true
	if err := cfg.Validate(); !errors.Is(err, errAgentEventsDSNRequired) {
		t.Fatalf("missing runtime DSN: %v", err)
	}
	cfg.AgentEvents.DB.DSN = config.NewSecret("postgres://role_worker@localhost:5433/events")
	for _, tc := range []struct {
		enabled bool
		accept  *bool
		admit   bool
		err     error
	}{
		{false, nil, false, nil},
		{false, new(false), false, nil},
		{false, new(true), false, errAgentEventsAcceptWithoutEnabled},
		{true, nil, true, nil},
		{true, new(false), false, nil},
		{true, new(true), true, nil},
	} {
		test := cfg
		test.AgentEvents.Enabled, test.AgentEvents.AcceptNewDynamicWaits = tc.enabled, tc.accept
		admit := test.AgentEvents.EffectiveAcceptNewDynamicWaits()
		if err := test.Validate(); admit != tc.admit || !errors.Is(err, tc.err) {
			t.Errorf("enabled=%t, expected admission=%t: got %t, %v", tc.enabled, tc.admit, admit, err)
		}
	}

	// Endpoint sets must be disjoint even when both overlaps are fallbacks.
	cfg.DB.DSN = config.NewSecret("postgres://role_worker@127.0.0.1:5432,127.0.0.1:5434/main")
	for _, events := range []string{
		"postgres://role_worker@127.0.0.1:5432/events",
		"postgres://role_worker@localhost:5432/events",
		"host=127.0.0.1 port=5432 dbname=events user=role_worker",
		"postgres://role_worker@127.0.0.1:5433,localhost:5432/events",
		"host=127.0.0.1,localhost port=5433,5434 dbname=events user=role_worker",
	} {
		cfg.AgentEvents.DB.DSN = config.NewSecret(events)
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "physically distinct") {
			t.Errorf("overlap %q: %v", events, err)
		}
	}
}

func TestAgentEventsDrainPreservesWorkerRequirements(t *testing.T) {
	t.Parallel()
	cfg := loadHardenedNonDevAllInOneConfig(t)
	cfg.AgentWorker.Enabled = true
	cfg.AgentWorkerDB.DSN = config.NewSecret("postgres://role_worker:prod-agent-secret@db.memoh.example/memoh?sslmode=verify-full")
	cfg.AgentEvents.Enabled = true
	cfg.AgentEvents.AcceptNewDynamicWaits = new(false)
	cfg.AgentEvents.DB.DSN = config.NewSecret("postgres://role_worker:prod-events-secret@events.example/events?sslmode=verify-full")
	cfg.AgentEventsMigrator.DSN = config.NewSecret("postgres://role_migrator:prod-events-mig-secret@events.example/events?sslmode=verify-full")
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	worker := cfg.ToAgentWorkerConfig()
	if !reflect.DeepEqual(worker.AgentEvents, cfg.AgentEvents) {
		t.Fatal("worker projection changed event admission or connection settings")
	}
	worker.DB.MaxConns = 11
	if err := worker.Validate(); err != nil {
		t.Fatal(err)
	}
	worker.DB.MaxConns--
	if err := worker.Validate(); err == nil || !strings.Contains(err.Error(), "minimum 11") {
		t.Fatalf("maintenance capacity during drain: %v", err)
	}
	worker.DB.MaxConns++
	worker.AgentEvents.DB.DSN = config.NewSecret("postgres://role_worker:prod-events-secret@events.example/events?sslmode=disable")
	if err := worker.Validate(); err == nil || !strings.Contains(err.Error(), "agent_events.db.dsn") {
		t.Fatalf("plaintext events transport: %v", err)
	}
	cfg.AgentWorker.Enabled = false
	if err := cfg.Validate(); !errors.Is(err, errAgentEventsRequiresAgentWorker) {
		t.Fatalf("missing worker: %v", err)
	}
	cfg.AgentWorker.Enabled = true
	cfg.AgentEventsMigrator.DSN = config.Secret{}
	if err := cfg.Validate(); !errors.Is(err, errAgentEventsMigratorDSNRequired) {
		t.Fatalf("missing migrator: %v", err)
	}
	for target, reason := range map[string]string{
		"db.memoh.example/events": "physically distinct",
		"events.example/other":    "same agent events database",
	} {
		cfg.AgentEventsMigrator.DSN = config.NewSecret("postgres://role_migrator:prod-events-mig-secret@" + target + "?sslmode=verify-full")
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), reason) {
			t.Errorf("migration target %s: %v", target, err)
		}
	}
}

func TestAgentEventsPoolHardeningIsIdempotent(t *testing.T) {
	t.Parallel()
	pool := db.DefaultPoolConfig()
	pool.ExtraResetGUCs = []string{"app.custom"}
	for env, strict := range map[string]bool{"production": true, "local": false} {
		once := ApplyAgentEventsPoolHardening(pool, env)
		if once.RequireRLSNonSuperuser != strict || !reflect.DeepEqual(once, ApplyAgentEventsPoolHardening(once, env)) {
			t.Errorf("unstable pool hardening or wrong role policy for %s", env)
		}
		for _, key := range append(DefaultExtraResetGUCs(), "app.custom") {
			if !slices.Contains(once.ExtraResetGUCs, key) {
				t.Errorf("missing reset key %s", key)
			}
		}
	}
}

func TestAgentEventsAdmissionOverrideEquivalence(t *testing.T) {
	base := DefaultAgentWorkerConfig()
	base.Env, base.Redis.Addrs = "local", []string{"localhost:6379"}
	base.DB.DSN = config.NewSecret("postgres://role_worker@primary/main")
	base.AgentEvents.DB.DSN = config.NewSecret("postgres://role_worker@events/events")
	dir := t.TempDir()
	enabled, drain := filepath.Join(dir, "enabled.yaml"), filepath.Join(dir, "drain.yaml")
	if err := os.WriteFile(enabled, []byte("agent_events:\n  enabled: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(drain, []byte("agent_events:\n  accept_new_dynamic_waits: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	load := func(paths ...string) AgentEventsConfig {
		t.Helper()
		cfg, err := config.Load(base, paths, "TESTAE_")
		if err != nil {
			t.Fatal(err)
		}
		return cfg.AgentEvents
	}
	if c := load(enabled); c.AcceptNewDynamicWaits != nil || !c.EffectiveAcceptNewDynamicWaits() {
		t.Fatal("omitted admission must inherit enabled")
	}
	yaml := load(enabled, drain)
	t.Setenv("TESTAE_AGENT_EVENTS__ACCEPT_NEW_DYNAMIC_WAITS", "false")
	if !yaml.Enabled || yaml.AcceptNewDynamicWaits == nil || *yaml.AcceptNewDynamicWaits ||
		yaml.EffectiveAcceptNewDynamicWaits() || !reflect.DeepEqual(yaml, load(enabled)) {
		t.Fatal("explicit false must preserve the pool and block admission in both sources")
	}
}
