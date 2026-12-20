package benchlib

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	notifv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const (
	// BenchOriginHeader is the local trusted Origin header used for session-authenticated requests.
	BenchOriginHeader = "http://127.0.0.1:3000"

	s1InvalidTokenPct     = 5
	s1SessionPct          = 35
	s1PATPct              = 60
	s1TenantKeyHeaderPct  = 80
	s4MinDrainWait        = 15 * time.Second
	s5ActiveTenantTarget  = 10
	s5ScannerSweepCadence = 600 * time.Millisecond
)

// S1Workload executes mixed Session, PAT, Tenant API Key (with and without X-Memoh-Tenant-ID),
// and 5% invalid-token Redis negative-cache requests following a Zipfian tenant distribution.
type S1Workload struct {
	seed         OSSTenantSeed
	zipf         *Zipfian
	cookieName   string
	tenantClient iamv1connect.TenantServiceClient
	notifClient  notificationsv1connect.NotificationServiceClient
}

// S4Workload executes authenticated TenantService.UpdateTenant writes enqueuing River
// OutboxEventJobArgs on the live PollOnly worker.
type S4Workload struct {
	seed         OSSTenantSeed
	zipf         *Zipfian
	tenantClient iamv1connect.TenantServiceClient
}

// S5Config configures the Multi-Tenant Idle Background Scan Interference scenario (S5).
type S5Config struct {
	// Options holds shared CLI load parameters.
	Options CLIOptions
	// BaseURL is the target public API base URL.
	BaseURL string
	// SuperDSN is the PostgreSQL superuser DSN for seeding and telemetry.
	SuperDSN string
	// Telemetry is the initialized TelemetryCollector.
	Telemetry *TelemetryCollector
	// SeedColdExtra optionally seeds additional host-module idle rows for cold tenants before the scan test.
	SeedColdExtra func(ctx context.Context, coldTenants []SeededTenant) error
	// TriggerScanners invokes one full periodic background maintenance / scanner sweep.
	// When nil (external mode), S5 measures online baseline vs sustained steady traffic.
	TriggerScanners func(ctx context.Context) (int, error)
	// ExtraAssertions optionally appends domain-specific P1 checks to S5.
	ExtraAssertions []DomainAssertion
}

// ScenarioSpec defines all parameters and hooks for ExecuteScenario.
type ScenarioSpec struct {
	// ID is the scenario code ("S1".."S6").
	ID string
	// Name is the human-readable scenario title.
	Name string
	// Options holds shared CLI load configuration.
	Options CLIOptions
	// Tenants is the effective tenant count recorded in Fingerprint.
	Tenants int
	// ZipfSOverride overrides Options.ZipfS in Fingerprint when positive.
	ZipfSOverride float64
	// Telemetry is the PostgreSQL/River/Go telemetry collector.
	Telemetry *TelemetryCollector
	// Op is the open-loop operation callback.
	Op OpFunc
	// OnSteadyStart optionally runs immediately before steady-state measurement starts.
	OnSteadyStart func(ctx context.Context) error
	// OnSteadyEnd optionally runs immediately after steady-state completes and before cooldown/drain.
	OnSteadyEnd func(ctx context.Context) error
	// RiverDrainWait optionally waits up to this duration for public.river_job to drain before capturing final telemetry.
	RiverDrainWait time.Duration
	// ExtraAssertions lists domain-specific P1 checks appended to the default P1 gate.
	ExtraAssertions []DomainAssertion
	// Details holds optional initial scenario-specific metadata.
	Details map[string]any
}

// NewS1Workload constructs an S1 hot-path read workload over seed and baseURL.
func NewS1Workload(baseURL string, httpClient *http.Client, seed OSSTenantSeed, zipfS float64) (*S1Workload, error) {
	z, err := NewZipfian(len(seed.Tenants), zipfS, DefaultZipfSeed^0x51)
	if err != nil {
		return nil, err
	}
	rpcClient := rpckit.NewClient(httpClient, baseURL)
	return &S1Workload{
		seed:         seed,
		zipf:         z,
		cookieName:   SessionCookieNameForURL(baseURL),
		tenantClient: iamv1connect.NewTenantServiceClient(rpcClient),
		notifClient:  notificationsv1connect.NewNotificationServiceClient(rpcClient),
	}, nil
}

// Execute runs a single Zipfian-weighted S1 auth & RLS hot-path read request.
func (w *S1Workload) Execute(ctx context.Context, item WorkItem) OpResult {
	bucket := item.RNG.IntN(100)
	if bucket < s1InvalidTokenPct {
		return w.callInvalidToken(ctx, item)
	}
	tenant := w.seed.Tenants[w.zipf.Intn(item.RNG)]
	switch {
	case bucket < s1SessionPct:
		return w.callWithSession(ctx, tenant, item.Seq%2 == 0)
	case bucket < s1PATPct:
		return w.callWithBearer(ctx, tenant.PATToken, tenant.TenantIDStr)
	case bucket < s1TenantKeyHeaderPct:
		return w.callWithBearer(ctx, tenant.TenantKeyToken, tenant.TenantIDStr)
	default:
		return w.callWithBearer(ctx, tenant.TenantKeyToken, "")
	}
}

func (w *S1Workload) callInvalidToken(ctx context.Context, item WorkItem) OpResult {
	tok := w.seed.InvalidTokens[item.RNG.IntN(len(w.seed.InvalidTokens))]
	callCtx, info := connect.NewClientContext(ctx)
	info.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer "+tok)
	_, err := w.tenantClient.GetCurrentTenant(callCtx, &iamv1.GetCurrentTenantRequest{})
	if err == nil {
		return OpResult{Class: OutcomeUnexpectedErr, ErrorSample: "invalid token unexpectedly succeeded"}
	}
	if connect.CodeOf(err) == connect.CodeUnauthenticated {
		return OpResult{Class: OutcomeExpected4xx}
	}
	return ClassifyConnectError(err)
}

func (w *S1Workload) callWithSession(ctx context.Context, tenant SeededTenant, unread bool) OpResult {
	cookieVal := w.cookieName + "=" + tenant.SessionToken
	if unread {
		callCtx, info := connect.NewClientContext(ctx)
		info.RequestHeader().Set(httpkit.HeaderCookie, cookieVal)
		_, err := w.notifClient.GetUnreadCount(callCtx, &notifv1.GetUnreadCountRequest{ScopeTenantId: &tenant.TenantIDStr})
		return ClassifyConnectError(err)
	}
	callCtx, info := connect.NewClientContext(ctx)
	info.RequestHeader().Set(httpkit.HeaderCookie, cookieVal)
	info.RequestHeader().Set(httpkit.DefaultTenantHeader, tenant.TenantIDStr)
	_, err := w.tenantClient.GetCurrentTenant(callCtx, &iamv1.GetCurrentTenantRequest{})
	return ClassifyConnectError(err)
}

func (w *S1Workload) callWithBearer(ctx context.Context, token, tenantID string) OpResult {
	callCtx, info := connect.NewClientContext(ctx)
	info.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer "+token)
	if tenantID != "" {
		info.RequestHeader().Set(httpkit.DefaultTenantHeader, tenantID)
	}
	_, err := w.tenantClient.GetCurrentTenant(callCtx, &iamv1.GetCurrentTenantRequest{})
	return ClassifyConnectError(err)
}

// NewS4Workload constructs an S4 outbox + River domain-event publish workload over seed and baseURL.
func NewS4Workload(baseURL string, httpClient *http.Client, seed OSSTenantSeed, zipfS float64) (*S4Workload, error) {
	z, err := NewZipfian(len(seed.Tenants), zipfS, DefaultZipfSeed^0x54)
	if err != nil {
		return nil, err
	}
	return &S4Workload{
		seed:         seed,
		zipf:         z,
		tenantClient: iamv1connect.NewTenantServiceClient(rpckit.NewClient(httpClient, baseURL)),
	}, nil
}

// Execute issues one authenticated UpdateTenant RPC enqueuing River OutboxEventJobArgs.
func (w *S4Workload) Execute(ctx context.Context, item WorkItem) OpResult {
	tenant := w.seed.Tenants[w.zipf.Intn(item.RNG)]
	displayName := fmt.Sprintf("Bench Tenant %s #%d", tenant.Slug, item.Seq)
	callCtx, info := connect.NewClientContext(ctx)
	info.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer "+tenant.PATToken)
	info.RequestHeader().Set(httpkit.DefaultTenantHeader, tenant.TenantIDStr)
	_, err := w.tenantClient.UpdateTenant(callCtx, &iamv1.UpdateTenantRequest{
		DisplayName: &displayName,
	})
	return ClassifyConnectError(err)
}

// RunS1 executes Scenario S1 (Auth & RLS Read Hot Path) and returns its ScenarioResult.
func RunS1(
	ctx context.Context,
	opts CLIOptions,
	baseURL string,
	httpClient *http.Client,
	tc *TelemetryCollector,
	seed OSSTenantSeed,
	extraAssertions ...DomainAssertion,
) (ScenarioResult, error) {
	w, err := NewS1Workload(baseURL, httpClient, seed, opts.ZipfS)
	if err != nil {
		return ScenarioResult{}, err
	}
	return ExecuteScenario(ctx, ScenarioSpec{
		ID:              "S1",
		Name:            "Auth & RLS Read Hot Path",
		Options:         opts,
		Tenants:         len(seed.Tenants),
		Telemetry:       tc,
		Op:              w.Execute,
		ExtraAssertions: extraAssertions,
		Details: map[string]any{
			"active_credentials": seed.ActiveCredentialCount,
			"invalid_token_pool": len(seed.InvalidTokens),
			"top1pct_share":      round3(w.zipf.TopKShare(max(len(seed.Tenants)/100, 1))),
		},
	})
}

// RunS4 executes Scenario S4 (Outbox + River PollOnly 250ms Queue Throughput & Lag).
func RunS4(
	ctx context.Context,
	opts CLIOptions,
	baseURL string,
	httpClient *http.Client,
	tc *TelemetryCollector,
	seed OSSTenantSeed,
	extraAssertions ...DomainAssertion,
) (ScenarioResult, error) {
	w, err := NewS4Workload(baseURL, httpClient, seed, opts.ZipfS)
	if err != nil {
		return ScenarioResult{}, err
	}
	var steadyStart time.Time
	res, err := ExecuteScenario(ctx, ScenarioSpec{
		ID:              "S4",
		Name:            "Outbox + River PollOnly Queue Lag",
		Options:         opts,
		Tenants:         len(seed.Tenants),
		Telemetry:       tc,
		Op:              w.Execute,
		RiverDrainWait:  max(opts.Cooldown, s4MinDrainWait),
		ExtraAssertions: extraAssertions,
		OnSteadyStart: func(context.Context) error {
			steadyStart = time.Now().UTC()
			return nil
		},
	})
	if err != nil {
		return res, err
	}
	if !steadyStart.IsZero() && tc != nil {
		lag, lagErr := tc.QueryEventDeliveryLag(ctx, steadyStart, events.OutboxEventJobKind, events.DeliverEventJobKind)
		if lagErr == nil && lag.Count > 0 {
			res.QueueLag = &lag
		}
		enrichS4Details(ctx, tc, &res)
	}
	return res, nil
}

// RunS5 executes Scenario S5 (Multi-Tenant Idle Background Scan Interference).
func RunS5(ctx context.Context, cfg S5Config) (ScenarioResult, error) {
	totalTenants := cfg.Options.EffectiveTenants("S5")
	activeCount := min(s5ActiveTenantTarget, max(totalTenants/5, 1))
	coldCount := max(totalTenants-activeCount, 1)

	seed, err := seedS5Tenants(ctx, cfg, coldCount, activeCount)
	if err != nil {
		return ScenarioResult{}, err
	}
	activeSeed := OSSTenantSeed{
		Tenants:               seed.Tenants[coldCount:],
		InvalidTokens:         seed.InvalidTokens,
		ActiveCredentialCount: len(seed.Tenants[coldCount:]) * 3,
	}
	httpClient := NewBenchmarkHTTPClient(cfg.Options.Workers)
	defer httpClient.CloseIdleConnections()
	w, err := NewS1Workload(cfg.BaseURL, httpClient, activeSeed, cfg.Options.ZipfS)
	if err != nil {
		return ScenarioResult{}, err
	}

	idleWrites, idleSweeps, err := measureIsolatedIdleSweep(ctx, cfg.Telemetry, cfg.TriggerScanners)
	if err != nil {
		return ScenarioResult{}, err
	}

	baseOpts := cfg.Options
	baseOpts.Cooldown = 0
	baseRes, err := runS5BaselinePhase(ctx, baseOpts, w)
	if err != nil {
		return ScenarioResult{}, err
	}

	res, sweepsDuringLoad, err := runS5InterferencePhase(ctx, cfg, w, coldCount, activeCount, idleSweeps, idleWrites, baseRes)
	if err != nil {
		return res, err
	}
	if res.Details == nil {
		res.Details = map[string]any{}
	}
	res.Details["sweeps_during_online_load"] = sweepsDuringLoad
	return res, nil
}

// ExecuteScenario runs one full OpenLoopRunner lifecycle wrapped in before/after TelemetryCollector snapshots
// and evaluates P1Assertions.
func ExecuteScenario(ctx context.Context, spec ScenarioSpec) (ScenarioResult, error) {
	opts := spec.Options
	if spec.ZipfSOverride > 0 {
		opts.ZipfS = spec.ZipfSOverride
	}
	fp, err := spec.Telemetry.Fingerprint(ctx, opts, spec.Tenants)
	if err != nil {
		return ScenarioResult{}, err
	}
	beforeSnap, stats, err := runScenarioOpenLoop(ctx, opts, spec)
	if err != nil {
		return ScenarioResult{}, err
	}
	return finalizeScenarioResult(ctx, spec, fp, beforeSnap, stats)
}

func runScenarioOpenLoop(ctx context.Context, opts CLIOptions, spec ScenarioSpec) (TelemetrySnapshot, OpenLoopStats, error) {
	var beforeSnap TelemetrySnapshot
	runner, err := NewOpenLoopRunner(OpenLoopConfig{
		Rate:     opts.Rate,
		Workers:  opts.Workers,
		Warmup:   opts.Warmup,
		Duration: opts.Duration,
		Cooldown: opts.Cooldown,
		Seed:     DefaultZipfSeed ^ hashScenarioID(spec.ID),
		OnSteadyStart: func(sCtx context.Context) error {
			if spec.OnSteadyStart != nil {
				if startErr := spec.OnSteadyStart(sCtx); startErr != nil {
					return startErr
				}
			}
			var capErr error
			beforeSnap, capErr = spec.Telemetry.Capture(sCtx)
			return capErr
		},
		OnSteadyEnd: spec.OnSteadyEnd,
	})
	if err != nil {
		return TelemetrySnapshot{}, OpenLoopStats{}, err
	}
	stats, err := runner.Run(ctx, spec.Op)
	return beforeSnap, stats, err
}

func finalizeScenarioResult(
	ctx context.Context,
	spec ScenarioSpec,
	fp ConfigFingerprint,
	beforeSnap TelemetrySnapshot,
	stats OpenLoopStats,
) (ScenarioResult, error) {
	if spec.RiverDrainWait > 0 && spec.Telemetry != nil {
		if _, drainErr := spec.Telemetry.WaitRiverDrain(ctx, spec.RiverDrainWait); drainErr != nil {
			return ScenarioResult{}, drainErr
		}
	}
	afterSnap, err := spec.Telemetry.Capture(ctx)
	if err != nil {
		return ScenarioResult{}, err
	}
	telDelta, err := spec.Telemetry.Diff(ctx, beforeSnap, afterSnap)
	if err != nil {
		return ScenarioResult{}, err
	}
	if telDelta.Database.Deadlocks > stats.SQLStates.Deadlock40P01 {
		stats.SQLStates.Deadlock40P01 = telDelta.Database.Deadlocks
	}
	res := ScenarioResult{
		ID:          spec.ID,
		Name:        spec.Name,
		Fingerprint: fp,
		Stats:       stats,
		Telemetry:   telDelta,
		Details:     spec.Details,
	}
	_ = DefaultP1Assertions(spec.ExtraAssertions...).Evaluate(ctx, spec.Telemetry, &res)
	return res, nil
}

// SessionCookieNameForURL returns the active Memoh session cookie name for plain HTTP vs HTTPS base URLs.
func SessionCookieNameForURL(baseURL string) string {
	isLocalPlain := !strings.HasPrefix(strings.ToLower(strings.TrimSpace(baseURL)), "https://")
	return iampub.SessionCookieName("__Host-memoh_sid", isLocalPlain)
}

// ClassifyConnectError maps ConnectRPC errors into clean RED OutcomeClass buckets without mixing 4xx/5xx into OK.
func ClassifyConnectError(err error) OpResult {
	if err == nil {
		return OpResult{Class: OutcomeOK}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return OpResult{Class: OutcomeUnexpectedErr, ErrorSample: err.Error()}
	}
	sqlState := ExtractSQLState(err)
	code := connect.CodeOf(err)
	if code == connect.CodeResourceExhausted {
		return OpResult{Class: OutcomeExpected4xx, RateLimited: true, SQLState: sqlState}
	}
	if sqlState == "" {
		sqlState = detectSQLStateFromMessage(err.Error())
	}
	return OpResult{
		Class:       OutcomeUnexpectedErr,
		SQLState:    sqlState,
		ErrorSample: fmt.Sprintf("connect %v: %s", code, err.Error()),
	}
}

func detectSQLStateFromMessage(msg string) string {
	switch {
	case strings.Contains(msg, SQLStateSerializationFailure):
		return SQLStateSerializationFailure
	case strings.Contains(msg, SQLStateDeadlockDetected):
		return SQLStateDeadlockDetected
	case strings.Contains(msg, SQLStateLockNotAvailable):
		return SQLStateLockNotAvailable
	default:
		return ""
	}
}

func seedS5Tenants(ctx context.Context, cfg S5Config, coldCount, activeCount int) (OSSTenantSeed, error) {
	seed, err := SeedOSSTenants(ctx, cfg.SuperDSN, OSSSeedConfig{
		Prefix:                  "s5-" + strings.ReplaceAll(uuidSuffix(), "-", ""),
		TenantCount:             coldCount + activeCount,
		MinActiveCredentials:    (coldCount + activeCount) * 3,
		SeedInboxItems:          true,
		SeedIdleMaintenanceRows: true,
	})
	if err != nil {
		return OSSTenantSeed{}, err
	}
	if cfg.SeedColdExtra != nil {
		if err := cfg.SeedColdExtra(ctx, seed.Tenants[:coldCount]); err != nil {
			return OSSTenantSeed{}, err
		}
	}
	return seed, nil
}

func measureIsolatedIdleSweep(
	ctx context.Context,
	tc *TelemetryCollector,
	trigger func(context.Context) (int, error),
) (int64, int, error) {
	if trigger == nil || tc == nil {
		return 0, 0, nil
	}
	// Prime any one-time table scans before measuring pure idle sweep writes.
	if _, err := trigger(ctx); err != nil {
		return 0, 0, fmt.Errorf("s5 prime idle scanner sweep: %w", err)
	}
	before, err := tc.Capture(ctx)
	if err != nil {
		return 0, 0, err
	}
	jobsRun, err := trigger(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("s5 isolated idle scanner sweep: %w", err)
	}
	after, err := tc.Capture(ctx)
	if err != nil {
		return 0, 0, err
	}
	delta, err := tc.Diff(ctx, before, after)
	if err != nil {
		return 0, 0, err
	}
	return delta.TotalPGWrites, jobsRun, nil
}

func runS5BaselinePhase(ctx context.Context, opts CLIOptions, w *S1Workload) (OpenLoopStats, error) {
	baseDur := max(opts.Duration/2, time.Second)
	runner, err := NewOpenLoopRunner(OpenLoopConfig{
		Rate:     opts.Rate,
		Workers:  opts.Workers,
		Warmup:   opts.Warmup,
		Duration: baseDur,
		Cooldown: 0,
		Seed:     DefaultZipfSeed ^ 0x5501,
	})
	if err != nil {
		return OpenLoopStats{}, err
	}
	return runner.Run(ctx, w.Execute)
}

func runS5InterferencePhase(
	ctx context.Context,
	cfg S5Config,
	w *S1Workload,
	coldCount, activeCount, idleJobs int,
	idleWrites int64,
	baseStats OpenLoopStats,
) (ScenarioResult, int64, error) {
	loopCtx, loopCancel := context.WithCancel(ctx)
	defer loopCancel()

	var (
		scanDone chan struct{}
		stopOnce sync.Once
		sweeps   atomic.Int64
		scanErr  atomic.Pointer[error]
	)
	stopSweep := func() {
		stopOnce.Do(func() {
			loopCancel()
			if scanDone != nil {
				<-scanDone
			}
		})
	}
	defer stopSweep()

	opts := cfg.Options
	opts.Warmup = 0 // already warmed in baseline phase
	extraAssertions := append([]DomainAssertion{
		idleZeroWriteAmplificationAssertion(idleWrites, cfg.TriggerScanners != nil),
	}, cfg.ExtraAssertions...)

	res, err := ExecuteScenario(ctx, ScenarioSpec{
		ID: "S5", Name: "Multi-Tenant Idle Scan Interference",
		Options: opts, Tenants: coldCount + activeCount,
		Telemetry: cfg.Telemetry, Op: w.Execute,
		RiverDrainWait: max(opts.Cooldown, 5*time.Second), ExtraAssertions: extraAssertions,
		OnSteadyStart: func(context.Context) error {
			if cfg.TriggerScanners != nil {
				scanDone = make(chan struct{})
				go runPeriodicSweepLoop(loopCtx, cfg.TriggerScanners, &sweeps, &scanErr, scanDone)
			}
			return nil
		},
		OnSteadyEnd: func(context.Context) error {
			stopSweep()
			if ep := scanErr.Load(); ep != nil {
				return *ep
			}
			return nil
		},
		Details: s5InterferenceDetails(coldCount, activeCount, idleJobs, idleWrites, baseStats),
	})
	if err != nil {
		return res, sweeps.Load(), err
	}
	res.Details["interference_p99_ms"] = res.Stats.OK.P99MS
	res.Details["p99_lift_ms"] = round3(res.Stats.OK.P99MS - baseStats.OK.P99MS)
	return res, sweeps.Load(), nil
}

func s5InterferenceDetails(coldCount, activeCount, idleJobs int, idleWrites int64, baseStats OpenLoopStats) map[string]any {
	return map[string]any{
		"cold_tenants": coldCount, "active_tenants": activeCount,
		"idle_scanner_jobs": idleJobs, "idle_scanner_writes": idleWrites,
		"baseline_p50_ms": baseStats.OK.P50MS, "baseline_p99_ms": baseStats.OK.P99MS,
	}
}

func runPeriodicSweepLoop(
	ctx context.Context,
	trigger func(context.Context) (int, error),
	sweeps *atomic.Int64,
	firstErr *atomic.Pointer[error],
	done chan<- struct{},
) {
	defer close(done)
	for {
		if ctx.Err() != nil {
			return
		}
		if _, err := trigger(ctx); err != nil && ctx.Err() == nil {
			firstErr.CompareAndSwap(nil, &err)
			return
		}
		sweeps.Add(1)
		if err := SleepContext(ctx, s5ScannerSweepCadence); err != nil {
			return
		}
	}
}

func idleZeroWriteAmplificationAssertion(idleWrites int64, triggered bool) DomainAssertion {
	return func(context.Context, *TelemetryCollector, *ScenarioResult) ([]P1Check, error) {
		if !triggered {
			return nil, nil
		}
		return []P1Check{{
			Name:     "idle_tenant_zero_write_amplification",
			Passed:   idleWrites == 0,
			Actual:   strconv.FormatInt(idleWrites, 10),
			Expected: "0",
		}}, nil
	}
}

func enrichS4Details(ctx context.Context, tc *TelemetryCollector, res *ScenarioResult) {
	if res.Details == nil {
		res.Details = map[string]any{}
	}
	var inboxRows int64
	if err := tc.Pool().QueryRow(ctx, `SELECT count(*) FROM public.sys_event_inbox`).Scan(&inboxRows); err == nil {
		res.Details["sys_event_inbox_total"] = inboxRows
	}
	res.Details["river_completed_delta"] = res.Telemetry.RiverCompletedDelta
	for _, tbl := range res.Telemetry.Tables {
		if tbl.Table == "river_job" {
			res.Details["river_job_ins"] = tbl.Ins
			res.Details["river_job_upd"] = tbl.Upd
			res.Details["river_job_dead_tup"] = tbl.DeadTupEnd
			res.Details["river_job_hot_update_ratio"] = tbl.HotUpdateRatio
		}
	}
}

func hashScenarioID(id string) uint64 {
	var h uint64 = 14695981039346656037
	for i := range len(id) {
		h ^= uint64(id[i])
		h *= 1099511628211
	}
	return h
}

func uuidSuffix() string {
	b, err := randomBenchHex(4)
	if err != nil {
		return "00000000"
	}
	return b
}
