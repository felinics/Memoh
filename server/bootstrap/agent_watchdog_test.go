package bootstrap_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/domains/agentsession"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/config"
)

func TestAgentWatchdogConfigValidationAndLeastPrivilege(t *testing.T) {
	t.Parallel()

	def := bootstrap.DefaultAgentWatchdogConfig()
	if def.ProbeHTTP.Addr != ":18092" {
		t.Fatalf("ProbeHTTP.Addr = %q, want :18092", def.ProbeHTTP.Addr)
	}
	if def.DB.MaxConns != 4 {
		t.Fatalf("DB.MaxConns = %d, want 4", def.DB.MaxConns)
	}
	if def.Telemetry.ServiceName != "memoh-agent-watchdog" {
		t.Fatalf("Telemetry.ServiceName = %q, want memoh-agent-watchdog", def.Telemetry.ServiceName)
	}
	if def.Diagnostics.PprofEnabled {
		t.Fatal("expected Diagnostics.PprofEnabled = false by default")
	}
	if sessionpub.DefaultWakeupRiverSchema != "agentcore_jobs" || bootstrap.DefaultAgentWorkerConfig().AgentWorker.WakeupRiverSchema != sessionpub.DefaultWakeupRiverSchema {
		t.Fatal("watchdog and worker must share the isolated agentcore_jobs schema")
	}
	if def.AgentWatchdog.ClaimTTL != 15*time.Second || def.AgentWatchdog.ClaimTTL <= def.AgentWatchdog.ProbeTimeout {
		t.Fatalf("unexpected claim and probe defaults: %+v", def.AgentWatchdog)
	}
	for field := range reflect.TypeOf(def.Security).Fields() {
		if field.Name != "TransportMode" {
			t.Fatalf("watchdog security must only accept transport policy, got %s", field.Name)
		}
	}
	if def.AgentWatchdog.BaseBackoff != 15*time.Second {
		t.Fatalf("BaseBackoff = %v, want 15s", def.AgentWatchdog.BaseBackoff)
	}

	// Structural proof: AgentWatchdogDeps does not accept an arbitrary WakeupEnqueuer.
	depsType := reflect.TypeFor[bootstrap.AgentWatchdogDeps]()
	for f := range depsType.Fields() {
		if strings.Contains(strings.ToLower(f.Name), "enqueuer") {
			t.Fatalf("AgentWatchdogDeps must not expose %q; AssembleAgentWatchdog must construct an isolated-schema enqueuer", f.Name)
		}
	}

	// Production watchdog succeeds without security.secret_key or any LLM encryption key.
	prod := bootstrap.DefaultAgentWatchdogConfig()
	prod.Env = "production"
	prod.Security.TransportMode = bootstrap.TransportModeStrictTLS
	prod.DB.DSN = config.NewSecret("postgres://role_worker:StrongProdPass-2026@db.memoh.example:5432/memoh?sslmode=require")
	prod.Redis.Addrs = []string{"redis.memoh.example:6379"}
	prod.Redis.TLSEnabled = true
	if err := prod.Validate(); err != nil {
		t.Fatalf("expected least-privilege production AgentWatchdogConfig without secret_key to pass, got %v", err)
	}

	// Dev watchdog succeeds with private_network and no secret keys.
	dev := bootstrap.DefaultAgentWatchdogConfig()
	dev.Env = "local"
	dev.Security.TransportMode = bootstrap.TransportModePrivateNetwork
	dev.DB.DSN = config.NewSecret("postgres://role_worker:worker_dev@127.0.0.1:15432/memoh?sslmode=disable")
	dev.Redis.Addrs = []string{"127.0.0.1:16379"}
	if err := dev.Validate(); err != nil {
		t.Fatalf("expected dev AgentWatchdogConfig to pass, got %v", err)
	}

	// Rejects missing Redis.
	noRedis := dev
	noRedis.Redis.Addrs = nil
	if err := noRedis.Validate(); err == nil || !strings.Contains(err.Error(), "redis.addrs") {
		t.Fatalf("expected missing redis.addrs error, got %v", err)
	}

	// Rejects missing DB DSN.
	noDB := dev
	noDB.DB.DSN = config.Secret{}
	if err := noDB.Validate(); err == nil || !strings.Contains(err.Error(), "dsn") {
		t.Fatalf("expected missing db.dsn error, got %v", err)
	}

	// Reject invalid backoff, claim and drain bounds together.
	badBounds := dev
	badBounds.AgentWatchdog.BaseBackoff = 10 * time.Second
	badBounds.AgentWatchdog.MaxBackoff = 5 * time.Second
	badBounds.AgentWatchdog.ClaimTTL = badBounds.AgentWatchdog.ProbeTimeout
	badBounds.AgentWatchdog.DrainTimeout = 0
	if err := badBounds.Validate(); err == nil ||
		!strings.Contains(err.Error(), "max_backoff") ||
		!strings.Contains(err.Error(), "claim_ttl") ||
		!strings.Contains(err.Error(), "drain_timeout") {
		t.Fatalf("expected invalid watchdog bounds errors, got %v", err)
	}

	// Rejects non-dev plaintext Postgres DSN under strict_tls.
	badProdDSN := prod
	badProdDSN.DB.DSN = config.NewSecret("postgres://role_worker:StrongProdPass-2026@db.memoh.example:5432/memoh?sslmode=disable")
	if err := badProdDSN.Validate(); err == nil {
		t.Fatal("expected non-dev sslmode=disable DSN under strict_tls to fail")
	}

	// Backoff and claim windows must not exceed half of the session safety TTL.
	tooLongBackoff := dev
	tooLongBackoff.AgentWatchdog.MaxBackoff = 3 * time.Hour
	if err := tooLongBackoff.Validate(); err == nil || !strings.Contains(err.Error(), "max_backoff") {
		t.Fatalf("expected 3h max_backoff to fail validation, got %v", err)
	}
	tooLongClaim := dev
	tooLongClaim.AgentWatchdog.ClaimTTL = 3 * time.Hour
	if err := tooLongClaim.Validate(); err == nil || !strings.Contains(err.Error(), "claim_ttl") {
		t.Fatalf("expected 3h claim_ttl to fail validation, got %v", err)
	}
}

func TestNewOrderedAgentDrainStopStrictlySerializesWatchdogBeforeWorker(t *testing.T) {
	t.Parallel()

	t.Run("normal_path_serializes_within_shared_budget", func(t *testing.T) {
		t.Parallel()

		wdEntered := make(chan struct{})
		releaseWD := make(chan struct{})
		var wdFinished atomic.Bool
		var agentStarted atomic.Bool
		var agentStartedBeforeWDDone atomic.Bool
		var agentDeadline time.Time

		wdErrSentinel := errors.New("watchdog drain notice")
		agentErrSentinel := errors.New("agent drain notice")

		wdStop := func(context.Context) error {
			close(wdEntered)
			<-releaseWD
			wdFinished.Store(true)
			return wdErrSentinel
		}
		agentStop := func(stopCtx context.Context) error {
			agentStarted.Store(true)
			if !wdFinished.Load() {
				agentStartedBeforeWDDone.Store(true)
			}
			agentDeadline, _ = stopCtx.Deadline()
			return agentErrSentinel
		}

		const sharedBudget = 300 * time.Millisecond
		start := time.Now()
		ordered := agentsession.NewOrderedAgentDrainStop(wdStop, agentStop, sharedBudget, nil)
		ordered.Start(t.Context())

		select {
		case <-wdEntered:
		case <-time.After(time.Second):
			t.Fatal("watchdog drain did not start")
		}
		time.Sleep(30 * time.Millisecond)
		if agentStarted.Load() {
			t.Fatal("agent-worker drain started while Watchdog drain was still running")
		}
		close(releaseWD)

		err := ordered.Wait(t.Context())
		if !errors.Is(err, wdErrSentinel) || !errors.Is(err, agentErrSentinel) {
			t.Fatalf("ordered.Wait = %v, want both %v and %v", err, wdErrSentinel, agentErrSentinel)
		}
		if agentStartedBeforeWDDone.Load() || !agentStarted.Load() {
			t.Fatalf("expected strict Watchdog-before-AgentWorker serialization, started=%t beforeDone=%t", agentStarted.Load(), agentStartedBeforeWDDone.Load())
		}
		if agentDeadline.IsZero() || agentDeadline.After(start.Add(sharedBudget+75*time.Millisecond)) {
			t.Fatalf("agent-worker deadline %v exceeded shared budget %v from start %v", agentDeadline, sharedBudget, start)
		}
	})

	t.Run("shared_budget_exhausted_still_serializes_and_awaits_worker_hard_cancel", func(t *testing.T) {
		t.Parallel()

		var wdFinished atomic.Bool
		var agentFinished atomic.Bool
		var agentStartedBeforeWDDone atomic.Bool
		var agentSawExpired atomic.Bool
		agentErrSentinel := errors.New("agent hard cancel completed")

		wdStop := func(stopCtx context.Context) error {
			<-stopCtx.Done()
			// Simulate post-deadline cleanup in watchdogStop before it returns.
			time.Sleep(35 * time.Millisecond)
			wdFinished.Store(true)
			return stopCtx.Err()
		}
		agentStop := func(stopCtx context.Context) error {
			if !wdFinished.Load() {
				agentStartedBeforeWDDone.Store(true)
			}
			if errors.Is(stopCtx.Err(), context.DeadlineExceeded) {
				agentSawExpired.Store(true)
			}
			time.Sleep(25 * time.Millisecond)
			agentFinished.Store(true)
			return agentErrSentinel
		}

		// Mirror SIGTERM signal-canceled caller context (no caller deadline; bounded by sharedBudget).
		sigCtx, cancelSig := context.WithCancel(t.Context())
		cancelSig()

		ordered := agentsession.NewOrderedAgentDrainStop(wdStop, agentStop, 40*time.Millisecond, nil)
		err := ordered.Wait(sigCtx)
		if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, agentErrSentinel) {
			t.Fatalf("ordered.Wait on exhausted budget = %v, want DeadlineExceeded + %v", err, agentErrSentinel)
		}
		if agentStartedBeforeWDDone.Load() {
			t.Fatal("agentStop started concurrently before watchdogStop returned on exhausted budget")
		}
		if !wdFinished.Load() || !agentFinished.Load() {
			t.Fatalf("ordered.Wait returned prematurely: wdFinished=%t agentFinished=%t", wdFinished.Load(), agentFinished.Load())
		}
		if !agentSawExpired.Load() {
			t.Fatal("expected agentStop to receive DeadlineExceeded stopCtx after shared budget exhaustion")
		}
	})
}

func TestAgentWatchdogOfflineAssemblyAndAllInOneProjection(t *testing.T) {
	t.Parallel()

	all := bootstrap.DefaultAllInOneConfig()
	all.Env = "local"
	all.DB.DSN = config.NewSecret("postgres://role_app:dev@127.0.0.1:15432/memoh?sslmode=disable")
	all.WorkerDB.DSN = config.NewSecret("postgres://role_worker:dev@127.0.0.1:15432/memoh?sslmode=disable")
	all.AgentWorkerDB.DSN = config.NewSecret("postgres://role_worker:agent@127.0.0.1:15432/memoh?sslmode=disable")
	all.Redis.Addrs = []string{"127.0.0.1:16379"}
	if got := all.ToAgentWatchdogConfig().AgentWatchdog.WakeupMaxAttempts; got != sessionpub.DefaultWakeupMaxAttempts {
		t.Fatalf("default watchdog attempts = %d, want %d", got, sessionpub.DefaultWakeupMaxAttempts)
	}
	all.LLMRequests.WakeupMaxAttempts = 3
	if got := all.ToAgentWatchdogConfig().AgentWatchdog.WakeupMaxAttempts; got != 3 {
		t.Fatalf("watchdog attempts = %d, want the producer budget of 3", got)
	}
	all.LLMRequests.WakeupMaxAttempts = 0
	all.AgentWorker.WakeupMaxAttempts = new(7)
	all.AgentWorker.DrainTimeout = 20 * time.Second

	wdCfg := all.ToAgentWatchdogConfig()
	if wdCfg.DB.DSN.ExposeSecret() != all.AgentWorkerDB.DSN.ExposeSecret() {
		t.Fatal("expected ToAgentWatchdogConfig to prefer AgentWorkerDB")
	}
	if wdCfg.AgentWatchdog.WakeupMaxAttempts != 7 || wdCfg.AgentWatchdog.DrainTimeout != 20*time.Second {
		t.Fatalf("expected WakeupMaxAttempts=7 and DrainTimeout=20s, got %+v", wdCfg.AgentWatchdog)
	}
	if wdCfg.ProbeHTTP.Addr != ":18092" {
		t.Fatalf("ProbeHTTP.Addr = %q, want :18092", wdCfg.ProbeHTTP.Addr)
	}

	// Fallback chain: AgentWorkerDB -> WorkerDB -> DB.
	all.AgentWorkerDB.DSN = config.Secret{}
	if got := all.ToAgentWatchdogConfig().DB.DSN.ExposeSecret(); got != all.WorkerDB.DSN.ExposeSecret() {
		t.Fatal("expected ToAgentWatchdogConfig to fall back to WorkerDB")
	}
	all.WorkerDB.DSN = config.Secret{}
	if got := all.ToAgentWatchdogConfig().DB.DSN.ExposeSecret(); got != all.DB.DSN.ExposeSecret() {
		t.Fatal("expected ToAgentWatchdogConfig to fall back to DB")
	}

	// Offline assembly succeeds without LLM keys and Start fails closed without live deps.
	asm, err := bootstrap.AssembleAgentWatchdog(wdCfg, bootstrap.AgentWatchdogDeps{})
	if err != nil {
		t.Fatalf("AssembleAgentWatchdog offline: %v", err)
	}
	if asm.Watchdog == nil || asm.Watchdog.Configured() {
		t.Fatalf("expected non-nil unconfigured Watchdog module in offline assembly, got %+v", asm.Watchdog)
	}
	if asm.Watchdog.Ready() {
		t.Fatal("offline recovery loop must not be ready")
	}
	worker, err := bootstrap.AssembleAgentWorker(all.ToAgentWorkerConfig(), bootstrap.AgentWorkerDeps{})
	if err != nil {
		t.Fatalf("AssembleAgentWorker offline: %v", err)
	}
	t.Cleanup(func() { _ = worker.Close() })
	for _, wd := range []*bootstrap.AgentWatchdogAssembly{nil, asm} {
		if _, startErr := worker.StartWithWatchdog(t.Context(), wd); startErr == nil {
			t.Fatal("embedded startup must reject a missing or unconfigured watchdog")
		}
	}
	if _, startErr := asm.Start(t.Context()); startErr == nil {
		t.Fatal("expected offline AgentWatchdogAssembly.Start to fail when Pool/Redis are absent")
	}
	if closeErr := asm.Close(); closeErr != nil {
		t.Fatalf("AgentWatchdogAssembly.Close: %v", closeErr)
	}
}
