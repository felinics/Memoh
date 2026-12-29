package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/kernel/config"
)

func TestAgentEventsMaintenanceTargets(t *testing.T) {
	t.Setenv("TESTTARGET_ENV", "test")
	t.Setenv("TESTTARGET_AGENT_EVENTS_MIGRATOR__DSN", "postgres://role_migrator@events/ledger")
	t.Setenv("TESTTARGET_AGENT_EVENTS__DB__DSN", "postgres://role_worker@events/ledger")
	t.Setenv("TESTTARGET_DB__DSN", "postgres://role_app_tenant@main/primary")
	t.Setenv("TESTTARGET_WORKER_DB__DSN", "postgres://role_worker@shared/primary")
	t.Setenv("TESTTARGET_AGENT_WORKER_DB__DSN", "postgres://role_worker@dedicated/primary")
	cfg, err := LoadAgentEventsMigrateConfig(DefaultAgentEventsMigrateConfig(), nil, "TESTTARGET_")
	if err != nil {
		t.Fatal(err)
	}
	drain := cfg.AgentEventsDrainConfig
	for _, tc := range []struct {
		field string
		host  string
		dsn   *config.Secret
	}{
		{"agent_worker_db.dsn", "dedicated", &drain.AgentWorkerDB.DSN},
		{"worker_db.dsn", "shared", &drain.WorkerDB.DSN},
		{"db.dsn", "main", &drain.DB.DSN},
	} {
		field, pool := drain.EffectivePrimaryPool()
		if field != tc.field || !strings.Contains(pool.DSN.ExposeSecret(), "@"+tc.host+"/primary") {
			t.Fatalf("primary field = %s, want %s on %s", field, tc.field, tc.host)
		}
		if err := drain.Validate(); err != nil {
			t.Fatal(err)
		}
		*tc.dsn = config.Secret{}
	}
	if err := drain.Validate(); !errors.Is(err, errAgentEventsDrainPrimaryRequired) {
		t.Fatalf("missing primary: %v", err)
	}
	drain = cfg.AgentEventsDrainConfig
	drain.AgentEvents.DB.DSN = config.Secret{}
	if err := drain.Validate(); !errors.Is(err, errAgentEventsDrainEventsRequired) {
		t.Fatalf("missing events: %v", err)
	}
	for _, tc := range []struct{ runtime, migrator, reason string }{
		{"events/other", "events/ledger", "same agent events database"},
		{"dedicated/primary", "events/primary", "distinct PostgreSQL databases"},
		{"", "dedicated/primary", "distinct PostgreSQL databases"},
		{"dedicated", "events/ledger", "distinct PostgreSQL databases"},
		{"", "dedicated", "distinct PostgreSQL databases"},
	} {
		bad := cfg
		bad.AgentEvents.DB.DSN = config.Secret{}
		if tc.runtime != "" {
			bad.AgentEvents.DB.DSN = config.NewSecret("postgres://role_worker@" + tc.runtime)
		}
		bad.AgentEventsMigrator.DSN = config.NewSecret("postgres://role_migrator@" + tc.migrator)
		if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), tc.reason) {
			t.Errorf("migration targets %v: %v", tc, err)
		}
	}
	for _, tc := range []struct{ runtime, migrator string }{
		{"dedicated/ledger", "dedicated/ledger"},
		{"", "dedicated/ledger"},
		{"events/primary", "events/primary"},
	} {
		okCfg := cfg
		okCfg.AgentEvents.DB.DSN = config.Secret{}
		if tc.runtime != "" {
			okCfg.AgentEvents.DB.DSN = config.NewSecret("postgres://role_worker@" + tc.runtime)
		}
		okCfg.AgentEventsMigrator.DSN = config.NewSecret("postgres://role_migrator@" + tc.migrator)
		if err := okCfg.Validate(); err != nil {
			t.Errorf("valid distinct migration targets %v: %v", tc, err)
		}
	}
}

func TestDrainRequiresPositiveBudgetAndValidArguments(t *testing.T) {
	t.Parallel()
	opts := DrainAgentEventsCommandOptions{RepeatableConfig: true}
	for _, args := range [][]string{{"extra"}, {"-unknown"}, {"-config", " "}, {"-timeout", "0s"}, {"-timeout", "-1ns"}} {
		if _, _, ok := parseDrainAgentEventsArgs(args, io.Discard, opts); ok {
			t.Errorf("accepted %q", args)
		}
	}
	if _, budget, ok := parseDrainAgentEventsArgs([]string{"-timeout", "1ns"}, io.Discard, opts); !ok || budget != time.Nanosecond {
		t.Errorf("minimum positive budget: %v, %t", budget, ok)
	}
}

func TestDrainCannotCertifyAnExpiredOperation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// Even an uninterruptible dependency that eventually succeeds cannot
		// turn an expired budget into evidence of a safe shutdown.
		release := make(chan struct{})
		defer close(release)
		cfg := DefaultAgentEventsDrainConfig()
		cfg.Env = "test"
		cfg.DB.DSN = config.NewSecret("postgres://role_worker@primary/main")
		cfg.AgentEvents.DB.DSN = config.NewSecret("postgres://role_worker@events/ledger")
		started := make(chan struct{})
		opts := DrainAgentEventsCommandOptions{
			Defaults: cfg,
			Drain: func(context.Context, AgentEventsDrainConfig) (agentsession.DrainAgentEventsReport, error) {
				report := agentsession.DrainAgentEventsReport{
					IntentsApplied: 4, IntentsAcked: 2, RelayCounted: true, IntentsCounted: true, ListenersCounted: true,
				}
				close(started)
				<-release
				return report, nil
			},
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if result := runDrainPipelineWithHardTimeout(ctx, nil, opts); !errors.Is(result.err, context.Canceled) {
			t.Errorf("canceled drain: %v", result.err)
		}
		ctx, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		start := time.Now()
		result := runDrainPipelineWithHardTimeout(ctx, nil, opts)
		if !errors.Is(result.err, context.DeadlineExceeded) || result.stage != drainStageDrain || time.Since(start) != time.Second {
			t.Errorf("expired drain: %v", result.err)
		}
		requireDrainFailure(t, result, "applied=unknown acked=unknown remaining_intents=unknown remaining_listeners=unknown")
		<-started
	})
}

func requireDrainFailure(t *testing.T, result drainPipelineOutcome, want string) {
	t.Helper()
	var out, diag bytes.Buffer
	if code := writeDrainAgentEventsOutcome(&out, &diag, result); code != 1 || out.Len() != 0 ||
		!strings.Contains(diag.String(), want) || strings.Contains(diag.String(), "safe to disable") {
		t.Fatalf("exit %d, stdout=%q stderr=%q", code, out.String(), diag.String())
	}
}

func TestDrainCounterEvidence(t *testing.T) {
	t.Parallel()
	const unknown = "applied=unknown acked=unknown remaining_intents=unknown remaining_listeners=unknown"
	err := errors.New("preflight failed")
	requireDrainFailure(t, drainPipelineOutcome{stage: drainStageDrain, err: err}, unknown)
	requireDrainFailure(t, drainPipelineOutcome{stage: drainStageDrain}, unknown)
	r := agentsession.DrainAgentEventsReport{IntentsApplied: 4, IntentsAcked: 2, RelayCounted: true}
	for _, tc := range []struct {
		intents, listeners bool
		want               string
	}{
		{false, false, "remaining_intents=unknown remaining_listeners=unknown"},
		{true, false, "remaining_intents=0 remaining_listeners=unknown"},
		{false, true, "remaining_intents=unknown remaining_listeners=0"},
		{true, true, "remaining_intents=0 remaining_listeners=0"},
	} {
		r.IntentsCounted, r.ListenersCounted = tc.intents, tc.listeners
		requireDrainFailure(t, drainPipelineOutcome{stage: drainStageDrain, report: r, err: context.Canceled}, "applied=4 acked=2 "+tc.want)
	}
	r.RemainingListeners = 1
	requireDrainFailure(t, drainPipelineOutcome{stage: drainStageDrain, report: r}, "remaining_listeners=1")
	r.RemainingListeners = 0
	var out, diag bytes.Buffer
	if code := writeDrainAgentEventsOutcome(&out, &diag, drainPipelineOutcome{stage: drainStageDrain, report: r}); code != 0 ||
		diag.Len() != 0 || !strings.Contains(out.String(), "applied=4, acked=2, remaining_intents=0, remaining_listeners=0); safe to disable") {
		t.Fatalf("verified drain: exit %d, %q, %q", code, out.String(), diag.String())
	}
}

func TestDrainCancellationWinsOverLateSuccess(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		opts := DrainAgentEventsCommandOptions{
			Load:     func([]string) (AgentEventsDrainConfig, error) { return DefaultAgentEventsDrainConfig(), nil },
			Validate: func(AgentEventsDrainConfig) error { return nil },
			Drain: func(context.Context, AgentEventsDrainConfig) (agentsession.DrainAgentEventsReport, error) {
				cancel()
				return agentsession.DrainAgentEventsReport{RelayCounted: true, IntentsCounted: true, ListenersCounted: true}, nil
			},
		}
		result := runDrainPipelineWithHardTimeout(ctx, nil, opts)
		if result.stage != drainStageDrain || !errors.Is(result.err, context.Canceled) {
			t.Fatalf("cancellation lost: %+v", result)
		}
		requireDrainFailure(t, result, "context canceled")
	})
}
