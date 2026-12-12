package benchlib

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ScenarioResult holds the complete open-loop statistics, PG18/River telemetry,
// scenario-specific measurements, and P1 gate evaluations for one benchmark scenario.
type ScenarioResult struct {
	// ID is the canonical scenario identifier ("S1" through "S6").
	ID string `json:"id"`
	// Name is the human-readable scenario title.
	Name string `json:"name"`
	// Fingerprint records the effective environment and load parameters for this scenario.
	Fingerprint ConfigFingerprint `json:"fingerprint"`
	// Stats holds the open-loop RED, USE, and Little's Law metrics.
	Stats OpenLoopStats `json:"stats"`
	// Telemetry holds PG18, River, and Go runtime deltas across the scenario.
	Telemetry TelemetryDelta `json:"telemetry"`
	// QueueLag optionally holds end-to-end River queue delivery lag percentiles (e.g., S4).
	QueueLag *LatencySummary `json:"queue_lag,omitzero"`
	// Details holds structured scenario-specific counters and measurements.
	Details map[string]any `json:"details,omitzero"`
	// P1Checks lists every evaluated P1 stability gate invariant.
	P1Checks []P1Check `json:"p1_checks"`
	// P1Passed reports whether every check in P1Checks passed.
	P1Passed bool `json:"p1_passed"`
}

// BenchmarkReport is the top-level structured JSON report produced by a benchmark suite run.
type BenchmarkReport struct {
	// Suite identifies the benchmark suite (e.g., "oss" or "cloud").
	Suite string `json:"suite"`
	// GeneratedAt is the UTC timestamp when the report was finalized.
	GeneratedAt time.Time `json:"generated_at"`
	// Fingerprint records the suite-level host, Go runtime, and PG18 durability configuration.
	Fingerprint ConfigFingerprint `json:"fingerprint"`
	// Scenarios holds the ordered per-scenario benchmark results.
	Scenarios []ScenarioResult `json:"scenarios"`
	// AllP1Passed reports whether every scenario passed all P1 stability checks.
	AllP1Passed bool `json:"all_p1_passed"`
}

// WriteJSONReport writes report as indented JSON using Go 1.27 encoding/json/v2 to outPath.
func WriteJSONReport(outPath string, report BenchmarkReport) error {
	if strings.TrimSpace(outPath) == "" {
		return nil
	}
	clean := filepath.Clean(outPath)
	if err := os.MkdirAll(filepath.Dir(clean), 0o750); err != nil {
		return fmt.Errorf("benchlib: create json output dir: %w", err)
	}
	raw, err := json.Marshal(report, jsontext.WithIndent("  "))
	if err != nil {
		return fmt.Errorf("benchlib: marshal json report: %w", err)
	}
	raw = append(raw, '\n')
	if err := os.WriteFile(clean, raw, 0o600); err != nil {
		return fmt.Errorf("benchlib: write json report %s: %w", clean, err)
	}
	return nil
}

// FormatBenchstat renders report in Go testing/benchstat format accepted directly by golang.org/x/perf/cmd/benchstat.
func FormatBenchstat(report BenchmarkReport) string {
	var sb strings.Builder
	goos := report.Fingerprint.GOOS
	goarch := report.Fingerprint.GOARCH
	numCPU := max(report.Fingerprint.NumCPU, 1)
	fmt.Fprintf(&sb, "goos: %s\n", goos)
	fmt.Fprintf(&sb, "goarch: %s\n", goarch)
	fmt.Fprintf(&sb, "pkg: github.com/felinics/memoh/v2/server/tools/bench/%s\n", report.Suite)

	for _, sc := range report.Scenarios {
		writeScenarioBenchstatLine(&sb, sc, numCPU)
	}
	return sb.String()
}

// WriteBenchstatReport writes Go benchstat-compatible lines for report to outPath.
func WriteBenchstatReport(outPath string, report BenchmarkReport) error {
	if strings.TrimSpace(outPath) == "" {
		return nil
	}
	clean := filepath.Clean(outPath)
	if err := os.MkdirAll(filepath.Dir(clean), 0o750); err != nil {
		return fmt.Errorf("benchlib: create benchstat output dir: %w", err)
	}
	if err := os.WriteFile(clean, []byte(FormatBenchstat(report)), 0o600); err != nil {
		return fmt.Errorf("benchlib: write benchstat report %s: %w", clean, err)
	}
	return nil
}

// WriteSummaryTable writes a concise human-readable summary table of report to w.
func WriteSummaryTable(w io.Writer, report BenchmarkReport) {
	fp := report.Fingerprint
	_, _ = fmt.Fprintf(
		w,
		"\n=== Benchmark Summary (%s | PG %s fsync=%s sync_commit=%s | Go %s %s/%s cpu=%d race=%t) ===\n",
		report.Suite, fp.PGServerVersion, fp.PGFsync, fp.PGSynchronousCommit,
		fp.GoVersion, fp.GOOS, fp.GOARCH, fp.NumCPU, fp.RaceEnabled,
	)
	_, _ = fmt.Fprintf(
		w,
		"%-4s %-30s %8s %8s %6s %5s %5s %8s %8s %8s %9s %8s %-6s\n",
		"ID", "Scenario", "TgtRPS", "AchRPS", "OK", "4xx", "5xx", "P50ms", "P95ms", "P99ms", "PGWrites", "RivP/DLQ", "P1",
	)
	for _, sc := range report.Scenarios {
		status := "PASS"
		if !sc.P1Passed {
			status = "FAIL"
		}
		_, _ = fmt.Fprintf(
			w,
			"%-4s %-30s %8.1f %8.1f %6d %5d %5d %8.2f %8.2f %8.2f %9d %4d/%-3d %-6s\n",
			sc.ID,
			truncateLabel(sc.Name, 30),
			sc.Stats.TargetRPS,
			sc.Stats.AchievedRPS,
			sc.Stats.OK.Count,
			sc.Stats.Expected4xx.Count,
			sc.Stats.UnexpectedErr.Count,
			sc.Stats.OK.P50MS,
			sc.Stats.OK.P95MS,
			sc.Stats.OK.P99MS,
			sc.Telemetry.TotalPGWrites,
			sc.Telemetry.RiverJobs.Pending,
			sc.Telemetry.RiverJobs.Discarded,
			status,
		)
	}
	_, _ = fmt.Fprintln(w)
}

func writeScenarioBenchstatLine(sb *strings.Builder, sc ScenarioResult, numCPU int) {
	ops := max(sc.Stats.OK.Count, 1)
	completed := max(sc.Stats.CompletedTotal, 1)
	blksPerOp := float64(sc.Telemetry.TotalPGBlks) / float64(completed)
	writesPerOp := float64(sc.Telemetry.TotalPGWrites) / float64(completed)

	fmt.Fprintf(
		sb,
		"BenchmarkScenario_%s/ok-%d\t%d\t%.2f ns/op\t%d p50-ns/op\t%d p95-ns/op\t%d p99-ns/op\t%d p999-ns/op\t%.2f req/s\t%.2f pg-blks/op\t%.4f pg-writes/op\n",
		sc.ID,
		numCPU,
		ops,
		sc.Stats.OK.MeanNS,
		sc.Stats.OK.P50NS,
		sc.Stats.OK.P95NS,
		sc.Stats.OK.P99NS,
		sc.Stats.OK.P999NS,
		sc.Stats.AchievedRPS,
		blksPerOp,
		writesPerOp,
	)
	if sc.QueueLag != nil && sc.QueueLag.Count > 0 {
		fmt.Fprintf(
			sb,
			"BenchmarkScenario_%s/queue_lag-%d\t%d\t%.2f ns/op\t%d p50-ns/op\t%d p95-ns/op\t%d p99-ns/op\n",
			sc.ID,
			numCPU,
			sc.QueueLag.Count,
			sc.QueueLag.MeanNS,
			sc.QueueLag.P50NS,
			sc.QueueLag.P95NS,
			sc.QueueLag.P99NS,
		)
	}
}

func truncateLabel(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-1] + "."
}
