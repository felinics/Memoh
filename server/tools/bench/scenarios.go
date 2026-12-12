package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/tools/bench/benchlib"
)

var ossSupportedScenarios = []string{"S1", "S4", "S5"}

type ossRunnerEnv struct {
	opts      benchlib.CLIOptions
	baseURL   string
	superDSN  string
	telemetry *benchlib.TelemetryCollector
	httpCli   *http.Client
	embedded  *embeddedOSSStack
	onlineSet *benchlib.OSSTenantSeed
}

func runOSSBenchmarks(ctx context.Context, opts benchlib.CLIOptions) (benchlib.BenchmarkReport, error) {
	selected, err := opts.ResolveScenarios(ossSupportedScenarios)
	if err != nil {
		return benchlib.BenchmarkReport{}, err
	}
	env, err := openOSSRunnerEnv(ctx, opts)
	if err != nil {
		return benchlib.BenchmarkReport{}, err
	}
	defer env.Close(ctx)

	suiteFP, err := env.telemetry.Fingerprint(ctx, opts, opts.EffectiveTenants(selected[0]))
	if err != nil {
		return benchlib.BenchmarkReport{}, err
	}

	report := benchlib.BenchmarkReport{
		Suite:       "oss",
		GeneratedAt: time.Now().UTC(),
		Fingerprint: suiteFP,
		Scenarios:   make([]benchlib.ScenarioResult, 0, len(selected)),
		AllP1Passed: true,
	}

	for _, id := range selected {
		res, runErr := env.runScenario(ctx, id)
		if runErr != nil {
			return report, fmt.Errorf("scenario %s: %w", id, runErr)
		}
		if !res.P1Passed {
			report.AllP1Passed = false
		}
		report.Scenarios = append(report.Scenarios, res)
	}
	return report, nil
}

func openOSSRunnerEnv(ctx context.Context, opts benchlib.CLIOptions) (*ossRunnerEnv, error) {
	env := &ossRunnerEnv{
		opts:     opts,
		baseURL:  strings.TrimRight(opts.BaseURL, "/"),
		superDSN: strings.TrimSpace(opts.DSN),
		httpCli:  benchlib.NewBenchmarkHTTPClient(opts.Workers),
	}
	if opts.Embedded {
		stack, err := startEmbeddedOSSStack(ctx)
		if err != nil {
			env.Close(ctx)
			return nil, err
		}
		env.embedded = stack
		env.baseURL = stack.baseURL
		env.superDSN = stack.infra.SuperuserDSN
	}
	if env.superDSN == "" {
		env.Close(ctx)
		return nil, errors.New("bench: -dsn is required when -embedded=false")
	}

	if env.embedded != nil {
		tc, err := benchlib.NewTelemetryCollector(ctx, env.superDSN, true, env.embedded.Pools()...)
		if err != nil {
			env.Close(ctx)
			return nil, err
		}
		env.telemetry = tc
		return env, nil
	}
	tc, err := benchlib.NewTelemetryCollector(ctx, env.superDSN, false)
	if err != nil {
		env.Close(ctx)
		return nil, err
	}
	env.telemetry = tc
	return env, nil
}

func (e *ossRunnerEnv) Close(ctx context.Context) {
	if e == nil {
		return
	}
	if e.httpCli != nil {
		e.httpCli.CloseIdleConnections()
	}
	if e.telemetry != nil {
		e.telemetry.Close()
	}
	if e.embedded != nil {
		_ = e.embedded.Close(ctx)
	}
}

func (e *ossRunnerEnv) ensureOnlineSeed(ctx context.Context, scenarioID string) (benchlib.OSSTenantSeed, error) {
	if e.onlineSet != nil {
		return *e.onlineSet, nil
	}
	if e.opts.SkipSeed && !e.opts.Embedded {
		return benchlib.OSSTenantSeed{}, errors.New("bench: -skip-seed=true requires pre-seeded credentials not available without seeding")
	}
	tenants := e.opts.EffectiveTenants(scenarioID)
	seed, err := benchlib.SeedOSSTenants(ctx, e.superDSN, benchlib.OSSSeedConfig{
		Prefix:               "oss-" + strings.ToLower(scenarioID),
		TenantCount:          tenants,
		MinActiveCredentials: benchlib.MinActiveCredentialsForTenants(tenants),
		SeedInboxItems:       true,
	})
	if err != nil {
		return benchlib.OSSTenantSeed{}, err
	}
	e.onlineSet = &seed
	return seed, nil
}

func (e *ossRunnerEnv) runScenario(ctx context.Context, id string) (benchlib.ScenarioResult, error) {
	switch id {
	case "S1":
		seed, err := e.ensureOnlineSeed(ctx, "S1")
		if err != nil {
			return benchlib.ScenarioResult{}, err
		}
		return benchlib.RunS1(ctx, e.opts, e.baseURL, e.httpCli, e.telemetry, seed)
	case "S4":
		seed, err := e.ensureOnlineSeed(ctx, "S4")
		if err != nil {
			return benchlib.ScenarioResult{}, err
		}
		return benchlib.RunS4(ctx, e.opts, e.baseURL, e.httpCli, e.telemetry, seed)
	case "S5":
		var trigger func(context.Context) (int, error)
		if e.embedded != nil {
			trigger = e.embedded.TriggerPeriodicMaintenance
		}
		return benchlib.RunS5(ctx, benchlib.S5Config{
			Options:         e.opts,
			BaseURL:         e.baseURL,
			SuperDSN:        e.superDSN,
			Telemetry:       e.telemetry,
			TriggerScanners: trigger,
		})
	default:
		return benchlib.ScenarioResult{}, fmt.Errorf("unsupported OSS scenario %q (supported: %s)", id, strings.Join(slices.Clone(ossSupportedScenarios), ","))
	}
}
