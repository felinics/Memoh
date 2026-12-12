package benchlib

import (
	"errors"
	"flag"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

const (
	// DefaultRateRPS is the default target open-loop arrival rate in requests per second.
	DefaultRateRPS = 100.0
	// DefaultWorkers is the default worker goroutine concurrency.
	DefaultWorkers = 32
	// DefaultWarmup is the default unmeasured warmup duration.
	DefaultWarmup = 3 * time.Second
	// DefaultDuration is the default measured steady-state duration.
	DefaultDuration = 15 * time.Second
	// DefaultCooldown is the default post-run cooldown settle duration.
	DefaultCooldown = 3 * time.Second
	// DefaultTenantsOnline is the default tenant count for S1, S2, S4, and S6 when -tenants=0.
	DefaultTenantsOnline = 500
	// DefaultTenantsIdleScan is the default tenant count for S5 when -tenants=0.
	DefaultTenantsIdleScan = 1000
)

// CLIOptions captures the shared benchmark CLI flag contract across OSS and host-module runners.
type CLIOptions struct {
	// Scenario is a comma-separated list of scenario IDs or "all".
	Scenario string
	// BaseURL is the public customer-plane HTTP endpoint (used when Embedded is false).
	BaseURL string
	// DSN is the PostgreSQL 18 admin/superuser DSN used for seeding and telemetry queries.
	DSN string
	// RedisURL is the Redis 8 address or URL (e.g. "127.0.0.1:16379" or "redis://127.0.0.1:16379").
	RedisURL string
	// Embedded launches real Docker PG18 (fsync=on, synchronous_commit=on), Redis 8, and in-process API+Worker.
	Embedded bool
	// Tenants overrides the default tenant count (0 uses scenario defaults: 500 for S1/S2/S4/S6, 1000 for S5).
	Tenants int
	// Rate is the target open-loop arrival rate in requests per second.
	Rate float64
	// Workers is the concurrent worker goroutine pool size.
	Workers int
	// Warmup is the unmeasured warmup window before steady-state measurement.
	Warmup time.Duration
	// Duration is the measured steady-state duration.
	Duration time.Duration
	// Cooldown is the post-steady-state settle period before final assertions.
	Cooldown time.Duration
	// ZipfS is the Zipfian skew exponent alpha (default 1.0).
	ZipfS float64
	// JSONOut writes the full structured JSON report to this file path when non-empty.
	JSONOut string
	// BenchstatOut writes Go benchstat-compatible benchmark lines to this file path when non-empty.
	BenchstatOut string
	// SkipSeed skips initial database fixture seeding against external targets.
	SkipSeed bool
	// EnforceP1 causes a non-zero exit status whenever any P1 stability assertion fails.
	EnforceP1 bool
}

// RegisterFlags binds the canonical OSS benchmark CLI flags onto fs and populates opts.
func RegisterFlags(fs *flag.FlagSet, opts *CLIOptions) {
	fs.StringVar(&opts.Scenario, "scenario", "all", "Comma-separated scenario IDs (e.g. S1,S4,S5) or all")
	fs.StringVar(&opts.BaseURL, "base-url", "http://127.0.0.1:18080", "Public API base URL")
	fs.StringVar(&opts.DSN, "dsn", "", "PostgreSQL 18 superuser/admin DSN for seeding and telemetry")
	fs.StringVar(&opts.RedisURL, "redis-url", "127.0.0.1:16379", "Redis 8 address or redis:// URL")
	fs.BoolVar(&opts.Embedded, "embedded", false, "Launch self-contained Docker PG18 (fsync=on) + Redis 8 + in-process API & Worker")
	fs.IntVar(&opts.Tenants, "tenants", 0, "Tenant count override (0 = scenario default: 500 for S1/S2/S6, 1000 for S5)")
	fs.Float64Var(&opts.Rate, "rate", DefaultRateRPS, "Open-loop target arrival rate (req/s)")
	fs.IntVar(&opts.Workers, "workers", DefaultWorkers, "Concurrent worker goroutines")
	fs.DurationVar(&opts.Warmup, "warmup", DefaultWarmup, "Warmup duration excluded from steady-state histograms")
	fs.DurationVar(&opts.Duration, "duration", DefaultDuration, "Measured steady-state duration")
	fs.DurationVar(&opts.Cooldown, "cooldown", DefaultCooldown, "Cooldown settle duration before P1 checks")
	fs.Float64Var(&opts.ZipfS, "zipf-s", DefaultZipfExponent, "Zipfian skew exponent alpha")
	fs.StringVar(&opts.JSONOut, "json-out", "", "Output path for structured JSON benchmark report")
	fs.StringVar(&opts.BenchstatOut, "benchstat-out", "", "Output path for Go benchstat-compatible results")
	fs.BoolVar(&opts.SkipSeed, "skip-seed", false, "Skip synthetic tenant seeding against an external target")
	fs.BoolVar(&opts.EnforceP1, "enforce-p1", true, "Fail with non-zero exit code if any P1 stability assertion fails")
}

// Validate checks CLIOptions invariants before executing any benchmark scenarios.
func (o CLIOptions) Validate() error {
	if math.IsNaN(o.Rate) || math.IsInf(o.Rate, 0) || o.Rate <= 0 {
		return fmt.Errorf("benchlib: -rate must be positive and finite, got %v", o.Rate)
	}
	if o.Workers <= 0 {
		return fmt.Errorf("benchlib: -workers must be positive, got %d", o.Workers)
	}
	if o.Duration <= 0 {
		return fmt.Errorf("benchlib: -duration must be positive, got %s", o.Duration)
	}
	if o.Warmup < 0 || o.Cooldown < 0 {
		return errors.New("benchlib: -warmup and -cooldown must be non-negative")
	}
	if math.IsNaN(o.ZipfS) || math.IsInf(o.ZipfS, 0) || o.ZipfS < 0 {
		return fmt.Errorf("benchlib: -zipf-s must be finite and >= 0, got %v", o.ZipfS)
	}
	if o.Tenants < 0 {
		return fmt.Errorf("benchlib: -tenants must be >= 0, got %d", o.Tenants)
	}
	if !o.Embedded && strings.TrimSpace(o.BaseURL) == "" {
		return errors.New("benchlib: -base-url is required when -embedded=false")
	}
	return nil
}

// EffectiveTenants returns o.Tenants when explicitly set, or the scenario default (1000 for S5, 500 otherwise).
func (o CLIOptions) EffectiveTenants(scenarioID string) int {
	if o.Tenants > 0 {
		return o.Tenants
	}
	if strings.EqualFold(strings.TrimSpace(scenarioID), "S5") {
		return DefaultTenantsIdleScan
	}
	return DefaultTenantsOnline
}

// ResolveScenarios parses o.Scenario against the ordered list of supported scenario IDs.
func (o CLIOptions) ResolveScenarios(supported []string) ([]string, error) {
	raw := strings.TrimSpace(o.Scenario)
	if raw == "" || strings.EqualFold(raw, "all") {
		return slices.Clone(supported), nil
	}
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		id := strings.ToUpper(strings.TrimSpace(part))
		if id == "" {
			continue
		}
		if !slices.Contains(supported, id) {
			return nil, fmt.Errorf("benchlib: unsupported scenario %q (supported: %s)", id, strings.Join(supported, ","))
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("benchlib: at least one scenario must be selected")
	}
	return out, nil
}
