package policy_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const binaryHygieneRequireIntegrationEnv = "MEMOH_REQUIRE_INTEGRATION"

var ossBannedDevSymbolPatterns = []string{
	"SeedDev",
	"UpsertSeedTenant",
	"parseDevCustomerToken",
	"parseDevStaffToken",
	"AllowDevSessionBypass",
	"AllowDevLoopback",
	"tools/devsim",
	"cmd/seed",
	"e2e/harness",
}

func TestOSSProductionBinariesContainNoDevSymbols(t *testing.T) {
	t.Parallel()
	if testing.Short() && os.Getenv(binaryHygieneRequireIntegrationEnv) != "1" {
		t.Skip("skipping production binary symbol hygiene check in -short mode")
	}

	targets := []struct {
		name string
		pkg  string
	}{
		{name: "memoh-oss", pkg: "./server/cmd/memoh-oss"},
		{name: "memoh", pkg: "./cli/memoh"},
		{name: "memohd", pkg: "./cli/memohd"},
	}

	for _, target := range targets {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()
			assertOSSBinaryHasNoDevSymbols(t, target.name, target.pkg)
		})
	}
}

func TestOSSBannedDevSymbolMatcher(t *testing.T) {
	t.Parallel()

	benign := "0000000100001000 T github.com/felinics/memoh/v2/server/bootstrap.AssembleAPI\n" +
		"0000000100001080 T main.main\n"
	if hits := matchBannedDevSymbols(benign, ossBannedDevSymbolPatterns); len(hits) != 0 {
		t.Fatalf("expected 0 hits for benign symbols, got %v", hits)
	}

	for _, pattern := range ossBannedDevSymbolPatterns {
		sample := "0000000100002000 T github.com/felinics/memoh/v2/server/" + pattern + ".Run\n"
		if hits := matchBannedDevSymbols(sample, ossBannedDevSymbolPatterns); len(hits) == 0 {
			t.Errorf("expected banned pattern %q to be detected in %q", pattern, sample)
		}
	}
}

func assertOSSBinaryHasNoDevSymbols(t *testing.T, name, pkg string) {
	t.Helper()

	binPath := filepath.Join(t.TempDir(), name)
	buildCmd := exec.CommandContext(t.Context(), "go", "build", "-o", binPath, pkg) //nolint:gosec // G204: fixed go build invocation with controlled temp output and package path.
	buildCmd.Dir = "../.."
	buildCmd.Env = append(os.Environ(), "GOWORK=off")
	var buildStderr bytes.Buffer
	buildCmd.Stderr = &buildStderr
	if err := buildCmd.Run(); err != nil {
		t.Fatalf("go build %s failed: %v\n%s", pkg, err, strings.TrimSpace(buildStderr.String()))
	}

	nmCmd := exec.CommandContext(t.Context(), "go", "tool", "nm", binPath) //nolint:gosec // G204: fixed go tool nm invocation against binary built in t.TempDir().
	nmCmd.Dir = "../.."
	nmCmd.Env = append(os.Environ(), "GOWORK=off")
	var nmStdout, nmStderr bytes.Buffer
	nmCmd.Stdout = &nmStdout
	nmCmd.Stderr = &nmStderr
	if err := nmCmd.Run(); err != nil {
		t.Fatalf("go tool nm %s failed: %v\n%s", pkg, err, strings.TrimSpace(nmStderr.String()))
	}

	output := nmStdout.String()
	symbolCount := strings.Count(output, "\n")
	if symbolCount == 0 {
		t.Fatalf("go tool nm returned 0 symbols for %s", pkg)
	}

	if hits := matchBannedDevSymbols(output, ossBannedDevSymbolPatterns); len(hits) > 0 {
		t.Fatalf("production binary %s contains %d banned dev-only symbol(s):\n  %s", pkg, len(hits), strings.Join(hits, "\n  "))
	}
	t.Logf("%s: verified %d symbols, 0 banned dev-only symbols", pkg, symbolCount)
}

func matchBannedDevSymbols(nmOutput string, patterns []string) []string {
	var hits []string
	for line := range strings.SplitSeq(nmOutput, "\n") {
		if line == "" {
			continue
		}
		for _, pattern := range patterns {
			if strings.Contains(line, pattern) {
				hits = append(hits, pattern+": "+strings.TrimSpace(line))
				break
			}
		}
	}
	return hits
}
