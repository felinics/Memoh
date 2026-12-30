// Package npmupdate manages trusted npm installation verification, isolated
// registry checks, backoff state, staging, backup/restore, and one-shot
// updater transactions for the unified native memoh client.
package npmupdate

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/internal/trustedpath"
)

const (
	// PackageName is the sole npm distribution package.
	PackageName = "@felinics/memoh"
	// DefaultRegistry is the fixed public npm registry used for checks and installs.
	DefaultRegistry = "https://registry.npmjs.org/"
	// InstallationFile stores verified npm installation metadata in the private service dir.
	InstallationFile = "npm-installation.json"
	// StateFile stores persisted update state and backoff history.
	StateFile = "update-state.json"
	// LockFile serializes cross-process update operations inside the service dir.
	LockFile = "update.lock"
	// UpdateDir holds per-transaction staging, backup, and temporary updater copies.
	UpdateDir = "update"
	// NoAutoUpdateEnv disables all automatic npm checks and installs when set to "1".
	NoAutoUpdateEnv = "MEMOH_NO_AUTO_UPDATE"
	// CandidateNodeEnv is the untrusted Node executable hint supplied by the shim.
	CandidateNodeEnv = "MEMOH_NPM_NODE"
	// CandidatePackageRootEnv is the untrusted main package directory hint supplied by the shim.
	CandidatePackageRootEnv = "MEMOH_NPM_PACKAGE_ROOT"
	// CandidatePlatformRootEnv is the untrusted platform package directory hint supplied by the shim.
	CandidatePlatformRootEnv = "MEMOH_NPM_PLATFORM_ROOT"

	installationSchema = 1
	maxMetadataBytes   = 16 << 10
	discoverTimeout    = 15 * time.Second
	nativeBinaryName   = "memoh"
	osWindows          = "windows"
)

var (
	// ErrInstallationInvalid indicates the npm installation metadata or layout is missing,
	// tampered, ephemeral, project-local, or requires elevated permissions.
	ErrInstallationInvalid = errors.New("npm installation is invalid or unsupported for managed service")
	// ErrUpdateLocked indicates another process currently holds update.lock.
	ErrUpdateLocked = errors.New("another update operation is in progress")
	// ErrBinaryBusy indicates another process holds the target native executable open on Windows.
	ErrBinaryBusy = errors.New("native executable is busy")
)

type packageManifest struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// Installation records verified paths for a user-maintainable global npm install.
// It never stores npm credentials, .npmrc contents, machine credentials, or PATH.
type Installation struct {
	Schema      int    `json:"schema"`
	Package     string `json:"package"`
	Platform    string `json:"platform"`
	Node        string `json:"node"`
	NpmCLI      string `json:"npm_cli"`
	Prefix      string `json:"prefix"`
	GlobalRoot  string `json:"global_root"`
	PackageRoot string `json:"package_root"`
	Native      string `json:"native"`
	AutoUpdate  bool   `json:"auto_update"`
}

// PlatformID maps Go runtime OS and architecture names to the fixed npm platform allowlist.
func PlatformID(goos, goarch string) (string, string, string, bool) {
	switch goos + "/" + goarch {
	case "darwin/arm64":
		return "darwin-arm64", "@felinics/memoh-darwin-arm64", nativeBinaryName, true
	case "darwin/amd64":
		return "darwin-x64", "@felinics/memoh-darwin-x64", nativeBinaryName, true
	case "linux/arm64":
		return "linux-arm64", "@felinics/memoh-linux-arm64", nativeBinaryName, true
	case "linux/amd64":
		return "linux-x64", "@felinics/memoh-linux-x64", nativeBinaryName, true
	case "windows/arm64":
		return "win32-arm64", "@felinics/memoh-win32-arm64", "memoh.exe", true
	case "windows/amd64":
		return "win32-x64", "@felinics/memoh-win32-x64", "memoh.exe", true
	default:
		return "", "", "", false
	}
}

// AutoUpdateEnabled reports whether automatic npm checks and installs are enabled.
func AutoUpdateEnabled(inst Installation, lookupEnv func(string) (string, bool)) bool {
	if !inst.AutoUpdate {
		return false
	}
	if lookupEnv != nil {
		if val, ok := lookupEnv(NoAutoUpdateEnv); ok && val == "1" {
			return false
		}
	}
	return true
}

// Discover verifies the running executable against untrusted shim hints and
// queries the verified Node/npm pair for global prefix and root paths.
func Discover(ctx context.Context, lookupEnv func(string) (string, bool), selfExe string, autoUpdate bool) (Installation, error) {
	platform, platPkg, binName, ok := PlatformID(runtime.GOOS, runtime.GOARCH)
	if !ok {
		return Installation{}, fmt.Errorf("%w: unsupported platform", ErrInstallationInvalid)
	}
	realSelf, err := resolveAndVerifyNative(selfExe, binName)
	if err != nil {
		return Installation{}, err
	}
	nodePath, err := discoverNode(lookupEnv)
	if err != nil {
		return Installation{}, err
	}
	npmCLI, err := discoverNpmCLI(nodePath, lookupEnv)
	if err != nil {
		return Installation{}, err
	}
	prefix, globalRoot, err := queryGlobalLayout(ctx, nodePath, npmCLI, lookupEnv)
	if err != nil {
		return Installation{}, err
	}
	pkgRoot, err := verifyInstalledLayout(globalRoot, prefix, platPkg, binName, realSelf, lookupEnv)
	if err != nil {
		return Installation{}, err
	}
	inst := Installation{
		Schema:      installationSchema,
		Package:     PackageName,
		Platform:    platform,
		Node:        nodePath,
		NpmCLI:      npmCLI,
		Prefix:      prefix,
		GlobalRoot:  globalRoot,
		PackageRoot: pkgRoot,
		Native:      realSelf,
		AutoUpdate:  autoUpdate,
	}
	if err := inst.Validate(realSelf); err != nil {
		return Installation{}, err
	}
	return inst, nil
}

// Validate re-verifies persisted installation paths without searching PATH.
func (inst Installation) Validate(selfExe string) error {
	platform, platPkg, binName, ok := PlatformID(runtime.GOOS, runtime.GOARCH)
	if !ok || inst.Schema != installationSchema || inst.Package != PackageName || inst.Platform != platform {
		return ErrInstallationInvalid
	}
	if err := inst.validatePaths(binName, selfExe); err != nil {
		return err
	}
	_, err := resolveVerifiedPlatformPkg(inst.GlobalRoot, inst.PackageRoot, platPkg, binName, inst.Native)
	return err
}

func (inst Installation) validatePaths(binName, selfExe string) error {
	if !trustedpath.TrustedSystemOrUserFile(inst.Node, true) || !trustedpath.TrustedSystemOrUserFile(inst.NpmCLI, false) {
		return fmt.Errorf("%w: node or npm CLI path is no longer valid", ErrInstallationInvalid)
	}
	if !isSafeGlobalDir(inst.Prefix) || !isSafeGlobalDir(inst.GlobalRoot) {
		return fmt.Errorf("%w: global npm prefix must be user-maintainable without elevation", ErrInstallationInvalid)
	}
	if !isPathWithin(inst.GlobalRoot, inst.PackageRoot) || !isPathWithin(inst.Prefix, inst.GlobalRoot) {
		return fmt.Errorf("%w: package root escapes global prefix", ErrInstallationInvalid)
	}
	if !trustedpath.TrustedOwnedDirectory(inst.PackageRoot) || !trustedpath.TrustedFile(inst.Native, true) {
		return fmt.Errorf("%w: installed package or native binary is not trusted", ErrInstallationInvalid)
	}
	if filepath.Base(inst.Native) != binName || isEphemeralPath(inst.PackageRoot) || isEphemeralPath(inst.GlobalRoot) {
		return fmt.Errorf("%w: ephemeral or mismatched native binary", ErrInstallationInvalid)
	}
	if selfExe != "" && inst.Native != selfExe {
		return fmt.Errorf("%w: running binary does not match registered installation", ErrInstallationInvalid)
	}
	return nil
}

// Load reads and validates npm-installation.json from the private service dir.
func Load(root *os.Root) (Installation, bool, error) {
	var inst Installation
	info, err := root.Lstat(InstallationFile)
	if errors.Is(err, os.ErrNotExist) {
		return inst, false, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxMetadataBytes ||
		!statelock.PrivateToUser(filepath.Join(root.Name(), InstallationFile), info) {
		return inst, false, ErrInstallationInvalid
	}
	raw, err := root.ReadFile(InstallationFile)
	if err != nil || json.Unmarshal(raw, &inst, json.RejectUnknownMembers(true)) != nil {
		return Installation{}, false, ErrInstallationInvalid
	}
	return inst, true, nil
}

// Save atomically persists npm-installation.json inside the private service dir.
func Save(root *os.Root, inst Installation) error {
	data, err := json.Marshal(inst)
	if err != nil {
		return ErrInstallationInvalid
	}
	if err = store.WriteAtomicPrivate(root, InstallationFile, data); err != nil {
		return err
	}
	got, ok, err := Load(root)
	if err != nil || !ok || got != inst {
		return ErrInstallationInvalid
	}
	return nil
}

func resolveAndVerifyNative(selfExe, binName string) (string, error) {
	if !filepath.IsAbs(selfExe) {
		return "", ErrInstallationInvalid
	}
	realSelf, err := resolveRealPath(selfExe)
	if err != nil || filepath.Base(realSelf) != binName || !trustedpath.TrustedFile(realSelf, true) {
		return "", fmt.Errorf("%w: native executable is not trusted", ErrInstallationInvalid)
	}
	if isEphemeralPath(realSelf) {
		return "", fmt.Errorf("%w: temporary npm cache installs cannot register a daemon", ErrInstallationInvalid)
	}
	return realSelf, nil
}

func discoverNode(lookupEnv func(string) (string, bool)) (string, error) {
	raw, _ := lookupEnv(CandidateNodeEnv)
	if raw == "" || !filepath.IsAbs(raw) {
		return "", fmt.Errorf("%w: run setup through the globally installed npm memoh command", ErrInstallationInvalid)
	}
	realNode, err := resolveRealPath(raw)
	if err != nil || !trustedpath.TrustedSystemOrUserFile(realNode, true) || isEphemeralPath(realNode) {
		return "", fmt.Errorf("%w: node runtime path is not trusted", ErrInstallationInvalid)
	}
	return realNode, nil
}

func discoverNpmCLI(nodePath string, lookupEnv func(string) (string, bool)) (string, error) {
	raw, err := locateNpmCLI(nodePath, lookupEnv)
	if err != nil || !filepath.IsAbs(raw) {
		return "", fmt.Errorf("%w: could not locate real npm-cli.js", ErrInstallationInvalid)
	}
	realCLI, err := resolveRealPath(raw)
	if err != nil || filepath.Base(realCLI) != "npm-cli.js" || !trustedpath.TrustedSystemOrUserFile(realCLI, false) {
		return "", fmt.Errorf("%w: npm-cli.js path is not trusted", ErrInstallationInvalid)
	}
	return realCLI, nil
}

func queryGlobalLayout(ctx context.Context, nodePath, npmCLI string, lookupEnv func(string) (string, bool)) (string, string, error) {
	workDir, mkErr := os.MkdirTemp("", "memoh-npm-probe-*")
	if mkErr != nil {
		return "", "", ErrInstallationInvalid
	}
	defer func() { _ = os.RemoveAll(workDir) }()
	probeInst := Installation{Node: nodePath, NpmCLI: npmCLI}
	qctx, cancel := context.WithTimeout(ctx, discoverTimeout)
	defer cancel()

	verOut, err := runNpmIsolated(qctx, probeInst, workDir, lookupEnv, "--version")
	if err != nil || strings.TrimSpace(string(verOut)) == "" {
		return "", "", fmt.Errorf("%w: npm version check failed", ErrInstallationInvalid)
	}
	prefOut, err := runNpmIsolated(qctx, probeInst, workDir, lookupEnv, "prefix", "-g")
	if err != nil {
		return "", "", fmt.Errorf("%w: npm prefix lookup failed", ErrInstallationInvalid)
	}
	rootOut, err := runNpmIsolated(qctx, probeInst, workDir, lookupEnv, "root", "-g")
	if err != nil {
		return "", "", fmt.Errorf("%w: npm root lookup failed", ErrInstallationInvalid)
	}
	prefix, err := resolveRealPath(strings.TrimSpace(string(prefOut)))
	if err != nil || !isSafeGlobalDir(prefix) || isEphemeralPath(prefix) {
		return "", "", fmt.Errorf("%w: configure a user-writable npm global prefix before registering", ErrInstallationInvalid)
	}
	globalRoot, err := resolveRealPath(strings.TrimSpace(string(rootOut)))
	if err != nil || !isSafeGlobalDir(globalRoot) || !isPathWithin(prefix, globalRoot) || isEphemeralPath(globalRoot) {
		return "", "", fmt.Errorf("%w: global npm root is not user-maintainable", ErrInstallationInvalid)
	}
	return prefix, globalRoot, nil
}

func verifyInstalledLayout(globalRoot, prefix, platPkg, binName, realSelf string, lookupEnv func(string) (string, bool)) (string, error) {
	expectedPkgRoot := filepath.Join(globalRoot, filepath.FromSlash(PackageName))
	realPkgRoot, err := resolveRealPath(expectedPkgRoot)
	if err != nil || realPkgRoot != expectedPkgRoot || !isPathWithin(prefix, realPkgRoot) || !trustedpath.TrustedOwnedDirectory(realPkgRoot) {
		return "", fmt.Errorf("%w: package is not installed in the global npm prefix", ErrInstallationInvalid)
	}
	if hint, ok := lookupEnv(CandidatePackageRootEnv); ok && hint != "" {
		realHint, hErr := resolveRealPath(hint)
		if hErr != nil || realHint != realPkgRoot {
			return "", fmt.Errorf("%w: package root hint does not match global prefix", ErrInstallationInvalid)
		}
	}
	realPlatRoot, err := resolveVerifiedPlatformPkg(globalRoot, realPkgRoot, platPkg, binName, realSelf)
	if err != nil {
		return "", err
	}
	if hint, ok := lookupEnv(CandidatePlatformRootEnv); ok && hint != "" {
		realHint, hErr := resolveRealPath(hint)
		if hErr != nil || realHint != realPlatRoot {
			return "", fmt.Errorf("%w: platform package hint does not match installed binary", ErrInstallationInvalid)
		}
	}
	return realPkgRoot, nil
}

func resolveVerifiedPlatformPkg(globalRoot, pkgRoot, platPkg, binName, native string) (string, error) {
	mainMeta, err := readPackageManifest(pkgRoot)
	if err != nil || mainMeta.Name != PackageName || mainMeta.Version == "" {
		return "", fmt.Errorf("%w: invalid main package manifest", ErrInstallationInvalid)
	}
	if clientversion.Number() != 0 && mainMeta.Version != clientversion.SemVer() {
		return "", fmt.Errorf("%w: binary version does not match package version", ErrInstallationInvalid)
	}
	candidates := []string{
		filepath.Join(pkgRoot, "node_modules", filepath.FromSlash(platPkg)),
		filepath.Join(globalRoot, filepath.FromSlash(platPkg)),
	}
	for _, cand := range candidates {
		realCand, cErr := resolveRealPath(cand)
		if cErr != nil || !isPathWithin(globalRoot, realCand) || !trustedpath.TrustedOwnedDirectory(realCand) {
			continue
		}
		platMeta, mErr := readPackageManifest(realCand)
		if mErr != nil || platMeta.Name != platPkg || platMeta.Version != mainMeta.Version {
			continue
		}
		wantBin := filepath.Join(realCand, "bin", binName)
		if native == "" || wantBin == native {
			return realCand, nil
		}
	}
	return "", fmt.Errorf("%w: installed platform package does not match native binary", ErrInstallationInvalid)
}

func readPackageManifest(pkgDir string) (packageManifest, error) {
	path := filepath.Join(pkgDir, "package.json")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxMetadataBytes {
		return packageManifest{}, ErrInstallationInvalid
	}
	f, err := os.Open(path) //nolint:gosec // G304: verified package directory inside trusted global root.
	if err != nil {
		return packageManifest{}, ErrInstallationInvalid
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxMetadataBytes+1))
	if err != nil || len(data) > maxMetadataBytes {
		return packageManifest{}, ErrInstallationInvalid
	}
	var m packageManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return packageManifest{}, ErrInstallationInvalid
	}
	return m, nil
}

func isEphemeralPath(path string) bool {
	slashed := "/" + strings.ToLower(filepath.ToSlash(path)) + "/"
	return strings.Contains(slashed, "/_npx/") || strings.Contains(slashed, "/_cacache/")
}

func isPathWithin(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func resolveRealPath(raw string) (string, error) {
	if raw == "" || !filepath.IsAbs(raw) {
		return "", ErrInstallationInvalid
	}
	resolved, err := filepath.EvalSymlinks(raw)
	if err != nil {
		return "", err
	}
	clean, err := filepath.Abs(resolved)
	if err != nil {
		return "", err
	}
	return filepath.Clean(clean), nil
}

func isSafeGlobalDir(dir string) bool {
	return filepath.IsAbs(dir) && filepath.Clean(dir) == dir && trustedpath.TrustedOwnedDirectory(dir)
}
