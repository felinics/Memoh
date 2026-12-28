package policy_test

import (
	"bytes"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/policy"
)

const binaryHygieneRequireIntegrationEnv = "MEMOH_REQUIRE_INTEGRATION"

var (
	ossBannedDevSymbolPatterns = []string{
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

	ossProductionBinaryRoots = []string{
		"cli",
		"daemon",
		"server/cmd",
	}

	ossExcludedDevBinaryDirs = map[string]bool{
		"server/cmd/seed": true,
	}
)

type ossBinaryTarget struct {
	name string
	pkg  string
}

func TestOSSProductionBinariesContainNoDevSymbols(t *testing.T) {
	t.Parallel()
	if testing.Short() && os.Getenv(binaryHygieneRequireIntegrationEnv) != "1" {
		t.Skip("skipping production binary symbol hygiene check in -short mode")
	}

	targets, err := discoverOSSProductionBinaries("../..")
	if err != nil {
		t.Fatalf("discover OSS production binaries: %v", err)
	}
	if len(targets) == 0 {
		t.Fatal("expected at least one OSS production binary target")
	}

	for _, target := range targets {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()
			assertOSSBinaryHasNoDevSymbols(t, path.Base(target.name), target.pkg)
		})
	}
}

func TestDiscoverOSSProductionBinaries(t *testing.T) {
	t.Parallel()

	t.Run("live_repository_targets", func(t *testing.T) {
		t.Parallel()

		targets, err := discoverOSSProductionBinaries("../..")
		if err != nil {
			t.Fatalf("discover live OSS production binaries: %v", err)
		}
		gotPkgs := make([]string, 0, len(targets))
		for _, target := range targets {
			gotPkgs = append(gotPkgs, target.pkg)
		}
		for _, want := range []string{"./cli/memoh", "./cli/memohctl", "./daemon/launcher", "./daemon/memohd", "./server/cmd/memoh-oss"} {
			if !slices.Contains(gotPkgs, want) {
				t.Errorf("expected discovered live OSS binaries %v to include %q", gotPkgs, want)
			}
		}
		if slices.Contains(gotPkgs, "./server/cmd/seed") {
			t.Errorf("discovered live OSS binaries %v must exclude dev-only ./server/cmd/seed", gotPkgs)
		}
	})

	t.Run("auto_discovers_new_cli_daemon_and_cmd_mains_while_excluding_libraries_tests_ignored_and_seed", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeFixtureFile(t, dir, "cli/memoh/main.go", "package main\nfunc main() {}\n")
		writeFixtureFile(t, dir, "cli/memohctl/main.go", "package main\nfunc main() {}\n")
		writeFixtureFile(t, dir, "cli/clikit/kit.go", "package clikit\n")
		writeFixtureFile(t, dir, "cli/memohcli/app.go", "package memohcli\n")
		writeFixtureFile(t, dir, "cli/helper/helper_test.go", "package main\n")
		writeFixtureFile(t, dir, "cli/ignored/main.go", "//go:build ignore\n\npackage main\nfunc main() {}\n")
		writeFixtureFile(t, dir, "cli/testdata/sample/main.go", "package main\nfunc main() {}\n")
		writeFixtureFile(t, dir, "cli/_scratch/main.go", "package main\nfunc main() {}\n")
		writeFixtureFile(t, dir, "cli/nestedmod/go.mod", "module example.com/nested\n")
		writeFixtureFile(t, dir, "cli/nestedmod/main.go", "package main\nfunc main() {}\n")
		writeFixtureFile(t, dir, "daemon/memohd/main.go", "package main\nfunc main() {}\n")
		writeFixtureFile(t, dir, "daemon/memohd/internal/sub/main.go", "package main\nfunc main() {}\n")
		writeFixtureFile(t, dir, "daemon/helper/helper_test.go", "package main\n")
		writeFixtureFile(t, dir, "daemon/ignored/main.go", "//go:build ignore\n\npackage main\nfunc main() {}\n")
		writeFixtureFile(t, dir, "daemon/testdata/sample/main.go", "package main\nfunc main() {}\n")
		writeFixtureFile(t, dir, "server/cmd/memoh-oss/main.go", "package main\nfunc main() {}\n")
		writeFixtureFile(t, dir, "server/cmd/worker/main.go", "package main\nfunc main() {}\n")
		writeFixtureFile(t, dir, "server/cmd/seed/main.go", "package main\nfunc main() {}\n")
		writeFixtureFile(t, dir, "server/tools/devsim/main.go", "package main\nfunc main() {}\n")

		targets, err := discoverOSSProductionBinaries(dir)
		if err != nil {
			t.Fatalf("discover synthetic OSS production binaries: %v", err)
		}
		gotPkgs := make([]string, 0, len(targets))
		for _, target := range targets {
			gotPkgs = append(gotPkgs, target.pkg)
		}
		wantPkgs := []string{
			"./cli/memoh",
			"./cli/memohctl",
			"./daemon/memohd",
			"./server/cmd/memoh-oss",
			"./server/cmd/worker",
		}
		if !slices.Equal(gotPkgs, wantPkgs) {
			t.Fatalf("discovered synthetic binaries = %v, want %v", gotPkgs, wantPkgs)
		}
	})
}

func discoverOSSProductionBinaries(moduleDir string) ([]ossBinaryTarget, error) {
	root, err := os.OpenRoot(moduleDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	mainDirs := make(map[string]bool)
	for _, scanRoot := range ossProductionBinaryRoots {
		if _, statErr := root.Stat(scanRoot); os.IsNotExist(statErr) {
			continue
		} else if statErr != nil {
			return nil, statErr
		}
		walkErr := fs.WalkDir(root.FS(), scanRoot, func(rel string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				base := entry.Name()
				if strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") ||
					base == "vendor" || base == "node_modules" || base == "internal" || base == "testdata" ||
					ossExcludedDevBinaryDirs[rel] {
					return fs.SkipDir
				}
				if _, modErr := root.Stat(path.Join(rel, "go.mod")); modErr == nil {
					return fs.SkipDir
				} else if !os.IsNotExist(modErr) {
					return modErr
				}
				return nil
			}
			if !entry.Type().IsRegular() || !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
				return nil
			}
			dir := path.Dir(rel)
			if mainDirs[dir] || ossExcludedDevBinaryDirs[dir] {
				return nil
			}
			src, readErr := root.ReadFile(rel)
			if readErr != nil {
				return readErr
			}
			if !goFileMatchesCurrentBuild(src) {
				return nil
			}
			parsed, parseErr := parser.ParseFile(token.NewFileSet(), rel, src, parser.PackageClauseOnly)
			if parseErr != nil {
				return parseErr
			}
			if parsed.Name != nil && parsed.Name.Name == "main" {
				mainDirs[dir] = true
			}
			return nil
		})
		if walkErr != nil {
			return nil, walkErr
		}
	}

	dirs := make([]string, 0, len(mainDirs))
	for dir := range mainDirs {
		dirs = append(dirs, dir)
	}
	slices.Sort(dirs)

	targets := make([]ossBinaryTarget, 0, len(dirs))
	for _, dir := range dirs {
		targets = append(targets, ossBinaryTarget{
			name: dir,
			pkg:  "./" + dir,
		})
	}
	return targets, nil
}

func goFileMatchesCurrentBuild(src []byte) bool {
	for rawLine := range strings.SplitSeq(string(src), "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "package ") {
			return true
		}
		if !constraint.IsGoBuild(trimmed) {
			continue
		}
		expr, err := constraint.Parse(trimmed)
		if err != nil {
			return false
		}
		return expr.Eval(func(tag string) bool {
			if tag == runtime.GOOS || tag == runtime.GOARCH {
				return true
			}
			if tag == "unix" {
				return runtime.GOOS != "windows" && runtime.GOOS != "plan9" && runtime.GOOS != "js" && runtime.GOOS != "wasip1"
			}
			return false
		})
	}
	return true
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

func TestCLIBinaryBoundaries(t *testing.T) {
	t.Parallel()
	const (
		managed = "0000000100001000 T " + ossModulePath + "/cli/toolclient.RunRoot\n"
		user    = "0000000100002000 T " + ossModulePath + "/cli/memohcli.NewApp\n"
		store   = "0000000100003000 T " + ossModulePath + "/cli/clikit.(*Store).Load\n"
		config  = "0000000100004000 T " + ossModulePath + "/cli/clikit.NewStore\n"
	)
	for _, tc := range []struct {
		pkg, symbols string
		reject       bool
	}{
		{"./cli/memoh", managed, false},
		{"./cli/memoh", "0000000100001000 T main.main\n", true},
		{"./cli/memoh", managed + user, true},
		{"./cli/memoh", managed + store, true},
		{"./cli/memoh", managed + config, true},
		{"./cli/memohctl", user + store, false},
		{"./cli/memohctl", user + managed, true},
		{"./daemon/memohd", managed + store, false},
		{"./daemon/memohd", managed + user, true},
		{"./daemon/launcher", managed, true},
	} {
		if err := policy.CheckCLISymbols(tc.pkg, tc.symbols); (err != nil) != tc.reject {
			t.Errorf("%s symbols %q: reject=%t, got %v", tc.pkg, tc.symbols, tc.reject, err)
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

	if err := policy.CheckCLISymbols(pkg, output); err != nil {
		t.Fatal(err)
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
