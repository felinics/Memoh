package npmupdate

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/trustedpath"
)

const (
	// CheckTimeout bounds one npm registry metadata query.
	CheckTimeout = 30 * time.Second
	// InstallTimeout bounds one npm install command (staging or global).
	InstallTimeout = 10 * time.Minute

	maxNpmOutputBytes = 2 << 20
	npmrcFileName     = "npmrc"
)

// Runner executes npm-cli.js with an isolated working directory and environment.
type Runner func(ctx context.Context, inst Installation, workDir string, args ...string) ([]byte, error)

// Verifier validates an installed npm prefix against an expected SemVer and minimum release.
type Verifier func(ctx context.Context, prefix, globalRoot, expectedPlatform, expectedVersion string, requiredRelease uint64) (nativePath string, release uint64, err error)

type versionJSONOutput struct {
	Name          string `json:"name"`
	Version       string `json:"version"`
	ClientRelease string `json:"client_release"`
}

type limitedWriter struct {
	w         io.Writer
	remaining int
}

// InstallArgs builds the isolated argv passed to npm-cli.js for an exact target version.
// It never uses --force, --unsafe-perm, sudo, RunAs, or shell interpolation.
func InstallArgs(prefix, version string) ([]string, error) {
	if _, err := clientversion.Encode(version); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(prefix) || filepath.Clean(prefix) != prefix {
		return nil, ErrInstallationInvalid
	}
	return []string{
		"install",
		"--global",
		"--prefix", prefix,
		"--registry=" + DefaultRegistry,
		"--@felinics:registry=" + DefaultRegistry,
		"--include=optional",
		"--ignore-scripts",
		"--no-audit",
		"--no-fund",
		"--no-update-notifier",
		PackageName + "@" + version,
	}, nil
}

// ViewLatestArgs builds the isolated argv passed to npm-cli.js to resolve @latest.
func ViewLatestArgs() []string {
	return []string{
		"view",
		"--json",
		"--registry=" + DefaultRegistry,
		"--@felinics:registry=" + DefaultRegistry,
		"--prefer-online",
		PackageName + "@latest",
		"version",
	}
}

// DefaultRunner invokes the verified absolute Node and npm-cli.js paths without a shell.
func DefaultRunner(lookupEnv func(string) (string, bool)) Runner {
	return func(ctx context.Context, inst Installation, workDir string, args ...string) ([]byte, error) {
		return runNpmIsolated(ctx, inst, workDir, lookupEnv, args...)
	}
}

// LatestVersion resolves @felinics/memoh@latest from the fixed public npm registry.
func LatestVersion(ctx context.Context, inst Installation, workDir string, run Runner) (string, uint64, error) {
	qctx, cancel := context.WithTimeout(ctx, CheckTimeout)
	defer cancel()
	out, err := run(qctx, inst, workDir, ViewLatestArgs()...)
	if err != nil {
		return "", 0, fmt.Errorf("%s: %w", ErrCodeNpmCheckFailed, err)
	}
	var version string
	if err = json.Unmarshal(bytes.TrimSpace(out), &version); err != nil {
		return "", 0, errors.New(ErrCodeNpmCheckFailed)
	}
	release, err := clientversion.Encode(version)
	if err != nil {
		return "", 0, errors.New(ErrCodeNpmCheckFailed)
	}
	return version, release, nil
}

// DefaultVerifier checks the main package, platform optional dependency, and
// native binary output from `memoh version --json`.
func DefaultVerifier(ctx context.Context, prefix, globalRoot, expectedPlatform, expectedVersion string, requiredRelease uint64) (string, uint64, error) {
	if !isPathWithin(prefix, globalRoot) {
		return "", 0, errors.New(ErrCodeValidationFailed)
	}
	wantRelease, err := clientversion.Encode(expectedVersion)
	if err != nil || wantRelease < requiredRelease {
		return "", 0, errors.New(ErrCodeValidationFailed)
	}
	platName, platPkg, binName, ok := PlatformID(runtime.GOOS, runtime.GOARCH)
	if !ok || platName != expectedPlatform {
		return "", 0, errors.New(ErrCodeValidationFailed)
	}
	pkgRoot := filepath.Join(globalRoot, filepath.FromSlash(PackageName))
	mainMeta, err := readPackageManifest(pkgRoot)
	if err != nil || mainMeta.Name != PackageName || mainMeta.Version != expectedVersion {
		return "", 0, errors.New(ErrCodeValidationFailed)
	}
	platRoot, _, err := findVerifiedPlatformInPrefix(globalRoot, pkgRoot, platPkg, expectedVersion)
	if err != nil {
		return "", 0, errors.New(ErrCodeValidationFailed)
	}
	nativePath := filepath.Join(platRoot, "bin", binName)
	if !trustedpath.TrustedFile(nativePath, true) {
		return "", 0, errors.New(ErrCodeValidationFailed)
	}
	if err := checkNativeVersionJSON(ctx, nativePath, expectedVersion, wantRelease); err != nil {
		return "", 0, err
	}
	return nativePath, wantRelease, nil
}

// PrefixGlobalRoot returns the expected global node_modules directory for a prefix.
func PrefixGlobalRoot(prefix string) string {
	if runtime.GOOS == osWindows {
		return filepath.Join(prefix, "node_modules")
	}
	return filepath.Join(prefix, "lib", "node_modules")
}

func findVerifiedPlatformInPrefix(globalRoot, pkgRoot, platPkg, version string) (string, packageManifest, error) {
	for _, cand := range []string{
		filepath.Join(pkgRoot, "node_modules", filepath.FromSlash(platPkg)),
		filepath.Join(globalRoot, filepath.FromSlash(platPkg)),
	} {
		realCand, err := resolveRealPath(cand)
		if err != nil || !isPathWithin(globalRoot, realCand) {
			continue
		}
		meta, mErr := readPackageManifest(realCand)
		if mErr == nil && meta.Name == platPkg && meta.Version == version {
			return realCand, meta, nil
		}
	}
	return "", packageManifest{}, ErrInstallationInvalid
}

func checkNativeVersionJSON(ctx context.Context, nativePath, wantVersion string, wantRelease uint64) error {
	vctx, cancel := context.WithTimeout(ctx, CheckTimeout)
	defer cancel()
	out, err := runNativeVersionJSON(vctx, nativePath)
	if err != nil {
		return errors.New(ErrCodeValidationFailed)
	}
	var parsed versionJSONOutput
	if err := json.Unmarshal(bytes.TrimSpace(out), &parsed); err != nil {
		return errors.New(ErrCodeValidationFailed)
	}
	if parsed.Version != wantVersion || parsed.ClientRelease != strconv.FormatUint(wantRelease, 10) {
		return errors.New(ErrCodeValidationFailed)
	}
	return nil
}

func writeIsolatedNpmrc(workDir string) (string, error) {
	npmrcPath := filepath.Join(workDir, npmrcFileName)
	content := "registry=" + DefaultRegistry + "\n" +
		"@felinics:registry=" + DefaultRegistry + "\n" +
		"strict-ssl=true\n" +
		"ignore-scripts=true\n" +
		"audit=false\n" +
		"fund=false\n" +
		"update-notifier=false\n"
	if err := os.WriteFile(npmrcPath, []byte(content), 0o600); err != nil {
		return "", err
	}
	return npmrcPath, nil
}

func runNpmIsolated(ctx context.Context, inst Installation, workDir string, lookupEnv func(string) (string, bool), args ...string) ([]byte, error) {
	npmrcPath, err := writeIsolatedNpmrc(workDir)
	if err != nil {
		return nil, err
	}
	argv := make([]string, 0, len(args)+1)
	argv = append(argv, inst.NpmCLI)
	argv = append(argv, args...)
	cmd := exec.CommandContext(ctx, inst.Node, argv...) //nolint:gosec // G204: verified absolute node and npm-cli.js paths with isolated env and no shell.
	cmd.Dir = workDir
	cmd.Env = isolatedBaseEnv(inst.Node, npmrcPath, lookupEnv)
	var stdout bytes.Buffer
	cmd.Stdout = &limitedWriter{w: &stdout, remaining: maxNpmOutputBytes}
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return stdout.Bytes(), nil
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.remaining <= 0 {
		return 0, errors.New("npm output exceeded limit")
	}
	if len(p) > l.remaining {
		return 0, errors.New("npm output exceeded limit")
	}
	n, err := l.w.Write(p)
	l.remaining -= n
	return n, err
}
