// Package selfupdate manages native single-binary installation metadata,
// HTTPS release checks, backoff state, same-volume staging, atomic
// replacement, rollback, and detached one-shot updater transactions.
package selfupdate

import (
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/internal/trustedpath"
)

const (
	// SourceOSSHTTPS identifies native single-binary installs updated over trusted HTTPS.
	SourceOSSHTTPS = "oss-https"
	// InstallationFile stores verified native installation metadata in the private service dir.
	InstallationFile = "installation.json"
	// LegacyInstallationFile names the retired package-manager metadata file cleaned up on rewrite.
	LegacyInstallationFile = "npm-installation.json"
	// StateFile stores persisted update state and backoff history.
	StateFile = "update-state.json"
	// LockFile serializes cross-process update operations inside the service dir.
	LockFile = "update.lock"
	// UpdateDir holds per-transaction records, backup service definitions, and updater copies.
	UpdateDir = "update"
	// NoAutoUpdateEnv disables automatic checks and installs when set to "1".
	NoAutoUpdateEnv = "MEMOH_NO_AUTO_UPDATE"

	installationSchema = 1
	maxMetadataBytes   = 16 << 10
	osWindows          = "windows"
	posixInstallSubdir = ".local"
	windowsVendorDir   = "Memoh"
	installBinDir      = "bin"
	windowsBinaryName  = "memoh.exe"
)

var (
	// ErrInstallationInvalid indicates the native installation metadata or binary layout
	// is missing, tampered, ephemeral, or not owned by the current user.
	ErrInstallationInvalid = errors.New("native installation is invalid or unsupported for managed service")
	// ErrUpdateLocked indicates another process currently holds update.lock.
	ErrUpdateLocked = errors.New("another update operation is in progress")
	// ErrBinaryBusy indicates another process holds the target native executable open on Windows.
	ErrBinaryBusy = errors.New("native executable is busy")
)

// Installation records verified paths and update source metadata for a native memoh binary.
// It never stores credentials, tokens, or PATH contents.
type Installation struct {
	Schema     int    `json:"schema"`
	Source     string `json:"source"`
	BaseURL    string `json:"base_url"`
	Channel    string `json:"channel"`
	Platform   string `json:"platform"`
	Native     string `json:"native"`
	AutoUpdate bool   `json:"auto_update"`
}

// PlatformID maps Go runtime OS and architecture names to the canonical platform ID
// and expected native executable name.
func PlatformID(goos, goarch string) (string, string, bool) {
	platform := goos + "-" + goarch
	binName, ok := clientdist.ExpectedBinaryName(platform)
	if !ok {
		return "", "", false
	}
	return platform, binName, true
}

// DefaultInstallPath returns the default per-user location for the native single binary.
func DefaultInstallPath() (string, error) {
	if runtime.GOOS == osWindows {
		localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA"))
		if localAppData == "" || !filepath.IsAbs(localAppData) {
			return "", fmt.Errorf("%w: LOCALAPPDATA is unavailable", ErrInstallationInvalid)
		}
		return filepath.Join(filepath.Clean(localAppData), windowsVendorDir, installBinDir, windowsBinaryName), nil
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return "", fmt.Errorf("%w: home directory is unavailable", ErrInstallationInvalid)
	}
	return filepath.Join(filepath.Clean(home), posixInstallSubdir, installBinDir, clientdist.ProductName), nil
}

// AutoUpdateEnabled reports whether automatic background updates are enabled for inst.
func AutoUpdateEnabled(inst Installation, lookupEnv func(string) (string, bool)) bool {
	if !inst.AutoUpdate || inst.Channel != clientdist.ChannelStable || inst.BaseURL == "" {
		return false
	}
	if lookupEnv != nil {
		if val, ok := lookupEnv(NoAutoUpdateEnv); ok && val == "1" {
			return false
		}
	}
	return true
}

// Discover verifies selfExe and builds the persisted Installation record.
// When baseURL is empty, clientdist.DefaultPublicBaseURL is used; if no base URL
// is configured or the build is a dev/prerelease build, auto-update is disabled.
func Discover(baseURL, selfExe string, autoUpdate bool) (Installation, error) {
	platform, binName, ok := PlatformID(runtime.GOOS, runtime.GOARCH)
	if !ok {
		return Installation{}, fmt.Errorf("%w: unsupported platform", ErrInstallationInvalid)
	}
	realSelf, err := resolveAndVerifyNative(selfExe, binName)
	if err != nil {
		return Installation{}, err
	}
	resolvedBase, err := resolveBaseURL(baseURL)
	if err != nil {
		return Installation{}, err
	}
	channel, enabled := resolveChannelAndPolicy(resolvedBase, autoUpdate)
	inst := Installation{
		Schema:     installationSchema,
		Source:     SourceOSSHTTPS,
		BaseURL:    resolvedBase,
		Channel:    channel,
		Platform:   platform,
		Native:     realSelf,
		AutoUpdate: enabled,
	}
	if err := inst.Validate(realSelf); err != nil {
		return Installation{}, err
	}
	return inst, nil
}

// Validate re-verifies persisted native installation metadata and filesystem ownership.
func (inst Installation) Validate(selfExe string) error {
	platform, binName, ok := PlatformID(runtime.GOOS, runtime.GOARCH)
	if !ok || inst.Schema != installationSchema || inst.Source != SourceOSSHTTPS || inst.Platform != platform {
		return ErrInstallationInvalid
	}
	if inst.Channel != clientdist.ChannelStable && inst.Channel != clientdist.ChannelSnapshot {
		return ErrInstallationInvalid
	}
	if inst.BaseURL != "" {
		norm, err := clientdist.NormalizeBaseURL(inst.BaseURL)
		if err != nil || norm != inst.BaseURL {
			return fmt.Errorf("%w: distribution base URL is invalid", ErrInstallationInvalid)
		}
	}
	return inst.validateBinaryPath(binName, selfExe)
}

// Load reads installation.json from the private service directory.
// Legacy npm-installation.json files are never loaded or trusted.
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

// Save atomically persists installation.json inside the private service directory
// and removes any retired npm-installation.json file.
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
	_ = RemoveLegacyInstallation(root)
	return nil
}

// RemoveLegacyInstallation deletes a leftover npm-installation.json if present.
func RemoveLegacyInstallation(root *os.Root) error {
	err := root.Remove(LegacyInstallationFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (inst Installation) validateBinaryPath(binName, selfExe string) error {
	if !filepath.IsAbs(inst.Native) || filepath.Clean(inst.Native) != inst.Native {
		return fmt.Errorf("%w: native binary path must be absolute", ErrInstallationInvalid)
	}
	if filepath.Base(inst.Native) != binName || isEphemeralPath(inst.Native) {
		return fmt.Errorf("%w: ephemeral or mismatched native binary", ErrInstallationInvalid)
	}
	if !trustedpath.TrustedOwnedDirectory(filepath.Dir(inst.Native)) || !trustedpath.TrustedFile(inst.Native, true) {
		return fmt.Errorf("%w: native binary or its directory is not trusted", ErrInstallationInvalid)
	}
	if selfExe != "" && inst.Native != selfExe {
		return fmt.Errorf("%w: running binary does not match registered installation", ErrInstallationInvalid)
	}
	return nil
}

func resolveAndVerifyNative(selfExe, binName string) (string, error) {
	if !filepath.IsAbs(selfExe) {
		return "", ErrInstallationInvalid
	}
	realSelf, err := resolveRealPath(selfExe)
	if err != nil || filepath.Base(realSelf) != binName ||
		!trustedpath.TrustedOwnedDirectory(filepath.Dir(realSelf)) || !trustedpath.TrustedFile(realSelf, true) {
		return "", fmt.Errorf("%w: native executable is not trusted", ErrInstallationInvalid)
	}
	if isEphemeralPath(realSelf) {
		return "", fmt.Errorf("%w: temporary or legacy package installs cannot register a daemon", ErrInstallationInvalid)
	}
	return realSelf, nil
}

func resolveBaseURL(baseURL string) (string, error) {
	raw := strings.TrimSpace(baseURL)
	if raw == "" {
		raw = strings.TrimSpace(clientdist.DefaultPublicBaseURL)
	}
	if raw == "" {
		return "", nil
	}
	norm, err := clientdist.NormalizeBaseURL(raw)
	if err != nil {
		return "", fmt.Errorf("%w: invalid update base URL", ErrInstallationInvalid)
	}
	return norm, nil
}

func resolveChannelAndPolicy(baseURL string, autoUpdate bool) (string, bool) {
	channel := clientdist.ChannelStable
	release := uint64(0)
	if clientversion.ValidateBuildVersion(clientversion.Build) == nil {
		if ch, rel, err := clientdist.ValidateVersion(clientversion.Build); err == nil {
			channel = ch
			release = rel
		}
	}
	enabled := autoUpdate && baseURL != "" && channel == clientdist.ChannelStable && release > 0
	return channel, enabled
}

func isEphemeralPath(path string) bool {
	slashed := "/" + strings.ToLower(filepath.ToSlash(path)) + "/"
	return strings.Contains(slashed, "/_npx/") ||
		strings.Contains(slashed, "/_cacache/") ||
		strings.Contains(slashed, "/node_modules/")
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
