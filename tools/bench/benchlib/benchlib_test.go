package benchlib

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"flag"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHdrHistogramAccuracyAndMerge(t *testing.T) {
	t.Parallel()

	h1 := NewHdrHistogram()
	h2 := NewHdrHistogram()

	// Populate 10,000 samples linearly from 10us to 100ms split across two worker histograms.
	const total = 10_000
	for i := 1; i <= total; i++ {
		valNS := int64(i) * int64(10*time.Microsecond)
		if i%2 == 0 {
			h1.RecordValue(valNS)
		} else {
			h2.RecordValue(valNS)
		}
	}

	h1.Merge(h2)
	s := h1.Summary()
	if s.Count != total {
		t.Fatalf("Count = %d, want %d", s.Count, total)
	}
	wantMin := int64(10 * time.Microsecond)
	wantMax := int64(total) * int64(10*time.Microsecond)
	if s.MinNS != wantMin || s.MaxNS != wantMax {
		t.Fatalf("Min/Max = (%d, %d), want (%d, %d)", s.MinNS, s.MaxNS, wantMin, wantMax)
	}

	assertWithinRelErr(t, "P50", float64(s.P50NS), float64(5000*10*time.Microsecond))
	assertWithinRelErr(t, "P95", float64(s.P95NS), float64(9500*10*time.Microsecond))
	assertWithinRelErr(t, "P99", float64(s.P99NS), float64(9900*10*time.Microsecond))
	assertWithinRelErr(t, "P999", float64(s.P999NS), float64(9990*10*time.Microsecond))

	// Verify 60s upper clamp preserves exact Max while keeping percentiles valid.
	extreme := NewHdrHistogram()
	extreme.RecordValue(-500)
	extreme.RecordValue(int64(time.Microsecond))
	extreme.RecordValue(int64(90 * time.Second))
	es := extreme.Summary()
	if es.MinNS != 0 || es.MaxNS != int64(90*time.Second) || es.Count != 3 {
		t.Fatalf("extreme summary = %+v", es)
	}
}

func TestZipfianSkewedDistribution(t *testing.T) {
	t.Parallel()

	const (
		n       = 500
		samples = 100_000
		top1Pct = 5 // 1% of 500 tenants
	)

	// Verify deterministic s = 1.0 harmonic distribution.
	z1a, err := NewZipfian(n, 1.0, 42)
	if err != nil {
		t.Fatalf("NewZipfian(1.0): %v", err)
	}
	z1b, err := NewZipfian(n, 1.0, 42)
	if err != nil {
		t.Fatalf("NewZipfian(1.0) duplicate: %v", err)
	}
	for i := range 200 {
		if a, b := z1a.Next(), z1b.Next(); a != b {
			t.Fatalf("non-deterministic Zipfian sample at %d: %d != %d", i, a, b)
		}
	}

	// Verify top 1% share at s = 1.15 falls solidly inside 40%-65% of traffic.
	z115, err := NewZipfian(n, 1.15, 1337)
	if err != nil {
		t.Fatalf("NewZipfian(1.15): %v", err)
	}
	var topHits int
	for range samples {
		idx := z115.Next()
		if idx < 0 || idx >= n {
			t.Fatalf("zipf index out of bounds: %d", idx)
		}
		if idx < top1Pct {
			topHits++
		}
	}
	share := float64(topHits) / float64(samples)
	if share < 0.40 || share > 0.65 {
		t.Fatalf("Zipfian(N=500, s=1.15) top 1%% share = %.4f, want in [0.40, 0.65] (theoretical %.4f)", share, z115.TopKShare(top1Pct))
	}
	if math.Abs(share-z115.TopKShare(top1Pct)) > 0.015 {
		t.Fatalf("empirical top 1%% share %.4f diverged from theoretical %.4f", share, z115.TopKShare(top1Pct))
	}
}

func TestOpenLoopRunnerSeparationAndCoordinatedOmission(t *testing.T) {
	t.Parallel()

	var warmupSeen atomic.Int64
	runner, err := NewOpenLoopRunner(OpenLoopConfig{
		Rate:     100,
		Workers:  1, // Single worker so a 60ms stall visibly queues subsequent scheduled arrivals.
		Warmup:   40 * time.Millisecond,
		Duration: 200 * time.Millisecond,
		Cooldown: 20 * time.Millisecond,
		Seed:     99,
	})
	if err != nil {
		t.Fatalf("NewOpenLoopRunner: %v", err)
	}

	stats, err := runner.Run(t.Context(), func(ctx context.Context, item WorkItem) OpResult {
		if !item.Steady {
			warmupSeen.Add(1)
			return OpResult{Class: OutcomeOK}
		}
		switch {
		case item.Seq == 3:
			// Inject a 60ms stall on one OK request to verify open-loop queue delay capture.
			_ = SleepContext(ctx, 60*time.Millisecond)
			return OpResult{Class: OutcomeOK}
		case item.Seq%5 == 0:
			return OpResult{Class: OutcomeExpected4xx, RateLimited: true}
		case item.Seq%7 == 0:
			return OpResult{Class: OutcomeUnexpectedErr, SQLState: SQLStateSerializationFailure, ErrorSample: "synthetic 500"}
		default:
			return OpResult{Class: OutcomeOK}
		}
	})
	if err != nil {
		t.Fatalf("OpenLoopRunner.Run: %v", err)
	}

	if warmupSeen.Load() == 0 || stats.WarmupCompleted == 0 {
		t.Fatalf("expected non-zero warmup samples excluded from steady state, got seen=%d reported=%d", warmupSeen.Load(), stats.WarmupCompleted)
	}
	if stats.OK.Count+stats.Expected4xx.Count+stats.UnexpectedErr.Count != stats.CompletedTotal {
		t.Fatalf("RED bucket sum mismatch: ok=%d 4xx=%d err=%d total=%d",
			stats.OK.Count, stats.Expected4xx.Count, stats.UnexpectedErr.Count, stats.CompletedTotal)
	}
	if stats.Expected4xx.Count == 0 || stats.UnexpectedErr.Count == 0 || stats.RateLimited429 == 0 {
		t.Fatalf("expected non-zero 4xx/5xx/429 separation, got %+v", stats)
	}
	if stats.SQLStates.Serialization40001 == 0 {
		t.Fatalf("expected SQLState 40001 to be counted, got %+v", stats.SQLStates)
	}
	// Open-loop latency MUST reflect queueing behind the 60ms stall (P95 > 20ms even though worker service time is ~0ms for most calls).
	if stats.OK.P95MS < 20.0 {
		t.Fatalf("expected open-loop P95 latency to capture queueing delay (>20ms), got %.3fms (max=%dns)", stats.OK.P95MS, stats.OK.MaxNS)
	}
	if stats.AchievedRPS <= 0 || stats.LittlesLawProduct <= 0 {
		t.Fatalf("expected Little's Law metrics populated, got achieved=%.2f L=%.3f", stats.AchievedRPS, stats.LittlesLawProduct)
	}
}

func TestP1AssertionsGate(t *testing.T) {
	t.Parallel()

	clean := ScenarioResult{
		ID: "S1",
		Stats: OpenLoopStats{
			OK: LatencySummary{Count: 100},
		},
		Telemetry: TelemetryDelta{
			IdleInTransaction: 0,
			RiverJobs:         RiverJobSnapshot{Completed: 10},
			GoRuntime:         GoRuntimeDelta{Enabled: true, GoroutinesBefore: 20, GoroutinesAfter: 24, GoroutineDelta: 4},
		},
	}
	if err := DefaultP1Assertions().Evaluate(t.Context(), nil, &clean); err != nil {
		t.Fatalf("expected clean scenario to pass P1, got %v", err)
	}
	if !clean.P1Passed || len(clean.P1Checks) != 4 {
		t.Fatalf("unexpected clean P1 result: passed=%t checks=%+v", clean.P1Passed, clean.P1Checks)
	}

	broken := clean
	broken.Stats.UnexpectedErr.Count = 2
	broken.Telemetry.IdleInTransaction = 1
	broken.Telemetry.RiverJobs.Pending = 3
	broken.Telemetry.RiverJobs.Discarded = 1
	broken.Telemetry.GoRuntime.GoroutineDelta = 99
	extra := func(context.Context, *TelemetryCollector, *ScenarioResult) ([]P1Check, error) {
		return []P1Check{{Name: "custom_invariant", Passed: false, Actual: "1", Expected: "0"}}, nil
	}
	err := DefaultP1Assertions(extra).Evaluate(t.Context(), nil, &broken)
	if err == nil {
		t.Fatal("expected broken scenario to fail P1 gate")
	}
	if broken.P1Passed {
		t.Fatal("expected broken.P1Passed == false")
	}
	for _, want := range []string{
		"unexpected_5xx_zero",
		"idle_in_transaction_zero",
		"river_drained_zero_dead_letter",
		"goroutine_delta_bounded",
		"custom_invariant",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("expected P1 error to mention %q, got %q", want, err.Error())
		}
	}
}

func TestReportJSONBenchstatAndFlags(t *testing.T) {
	t.Parallel()

	var opts CLIOptions
	fs := flag.NewFlagSet("bench", flag.ContinueOnError)
	RegisterFlags(fs, &opts)
	if err := fs.Parse([]string{"-scenario=s1,s5", "-rate=50", "-workers=8", "-duration=2s", "-embedded=true"}); err != nil {
		t.Fatalf("parse flags: %v", err)
	}
	if err := opts.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	selected, err := opts.ResolveScenarios([]string{"S1", "S2", "S3", "S4", "S5", "S6"})
	if err != nil || len(selected) != 2 || selected[0] != "S1" || selected[1] != "S5" {
		t.Fatalf("ResolveScenarios = (%v, %v), want [S1 S5]", selected, err)
	}
	if opts.EffectiveTenants("S1") != DefaultTenantsOnline || opts.EffectiveTenants("S5") != DefaultTenantsIdleScan {
		t.Fatalf("EffectiveTenants defaults mismatch: S1=%d S5=%d", opts.EffectiveTenants("S1"), opts.EffectiveTenants("S5"))
	}

	report := BenchmarkReport{
		Suite:       "oss",
		GeneratedAt: time.Now().UTC(),
		Fingerprint: ConfigFingerprint{
			GoVersion:           "go1.27.4",
			GOOS:                "darwin",
			GOARCH:              "arm64",
			NumCPU:              8,
			PGServerVersion:     "18.1",
			PGFsync:             "on",
			PGSynchronousCommit: "on",
			PGSharedBuffers:     "256MB",
		},
		Scenarios: []ScenarioResult{{
			ID:   "S1",
			Name: "Auth & RLS Read Hot Path",
			Stats: OpenLoopStats{
				TargetRPS:      100,
				AchievedRPS:    99.5,
				CompletedTotal: 200,
				OK:             LatencySummary{Count: 190, MeanNS: 1_500_000, P50NS: 1_200_000, P95NS: 2_500_000, P99NS: 4_000_000, P999NS: 5_000_000, P50MS: 1.2, P95MS: 2.5, P99MS: 4.0},
			},
			Telemetry: TelemetryDelta{TotalPGBlks: 1000, TotalPGWrites: 2},
			P1Passed:  true,
		}},
		AllP1Passed: true,
	}

	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "report.json")
	bsPath := filepath.Join(dir, "report.txt")
	if wErr := WriteJSONReport(jsonPath, report); wErr != nil {
		t.Fatalf("WriteJSONReport: %v", wErr)
	}
	if wErr := WriteBenchstatReport(bsPath, report); wErr != nil {
		t.Fatalf("WriteBenchstatReport: %v", wErr)
	}

	rawJSON, err := os.ReadFile(jsonPath)
	if err != nil {
		t.Fatalf("read json report: %v", err)
	}
	var decoded BenchmarkReport
	if uErr := json.Unmarshal(rawJSON, &decoded); uErr != nil {
		t.Fatalf("unmarshal json report: %v", uErr)
	}
	if decoded.Suite != "oss" || len(decoded.Scenarios) != 1 || decoded.Scenarios[0].ID != "S1" {
		t.Fatalf("decoded report mismatch: %+v", decoded)
	}

	rawBS, err := os.ReadFile(bsPath)
	if err != nil {
		t.Fatalf("read benchstat report: %v", err)
	}
	bsLineRe := regexp.MustCompile(`(?m)^BenchmarkScenario_S1/ok-8\t190\t[0-9.]+ ns/op\t[0-9]+ p50-ns/op\t[0-9]+ p95-ns/op\t[0-9]+ p99-ns/op\t[0-9]+ p999-ns/op\t[0-9.]+ req/s\t[0-9.]+ pg-blks/op\t[0-9.]+ pg-writes/op$`)
	if !bsLineRe.Match(rawBS) {
		t.Fatalf("benchstat output did not match strict benchfmt grammar:\n%s", string(rawBS))
	}

	var summaryBuf bytes.Buffer
	WriteSummaryTable(&summaryBuf, report)
	if !strings.Contains(summaryBuf.String(), "Benchmark Summary") || !strings.Contains(summaryBuf.String(), "PASS") {
		t.Fatalf("unexpected summary table:\n%s", summaryBuf.String())
	}
}

func TestValidationRejectsNonFiniteRateAndZipfS(t *testing.T) {
	t.Parallel()

	nonFinite := []float64{math.NaN(), math.Inf(1), math.Inf(-1)}
	for _, bad := range nonFinite {
		if _, err := NewOpenLoopRunner(OpenLoopConfig{
			Rate:     bad,
			Workers:  1,
			Duration: time.Second,
		}); err == nil {
			t.Errorf("NewOpenLoopRunner(Rate=%v) succeeded, want error", bad)
		}

		badRateOpts := CLIOptions{
			BaseURL:  "http://127.0.0.1:18080",
			Rate:     bad,
			Workers:  1,
			Duration: time.Second,
			ZipfS:    DefaultZipfExponent,
		}
		if err := badRateOpts.Validate(); err == nil {
			t.Errorf("CLIOptions.Validate(Rate=%v) succeeded, want error", bad)
		}

		badZipfOpts := CLIOptions{
			BaseURL:  "http://127.0.0.1:18080",
			Rate:     DefaultRateRPS,
			Workers:  1,
			Duration: time.Second,
			ZipfS:    bad,
		}
		if err := badZipfOpts.Validate(); err == nil {
			t.Errorf("CLIOptions.Validate(ZipfS=%v) succeeded, want error", bad)
		}
	}
}

func assertWithinRelErr(t *testing.T, label string, got, want float64) {
	t.Helper()
	const maxRel = 0.002
	rel := math.Abs(got-want) / want
	if rel > maxRel {
		t.Errorf("%s = %.0f, want %.0f (rel err %.5f > %.5f)", label, got, want, rel, maxRel)
	}
}
