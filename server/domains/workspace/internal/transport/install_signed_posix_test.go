//go:build linux || darwin

package transport

import (
	json "encoding/json/v2"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestUnixClientReleaseStagesAndVerifiesOffline(t *testing.T) {
	const (
		version = "2.3.4"
		commit  = "1111111111111111111111111111111111111111"
		baseURL = "https://downloads.example.invalid/cli"
	)

	moduleDir := findOSSModuleDir(t)
	target := runtime.GOOS + "-" + runtime.GOARCH
	outDir := filepath.Join(t.TempDir(), "release")

	pack := exec.CommandContext( //nolint:gosec // G204: fixed repo script and private temp output dir.
		t.Context(),
		"node",
		"cli/release/scripts/pack.mjs",
		"--version", version,
		"--targets", target,
		"--commit", commit,
		"--base-url", baseURL,
		"--out", outDir,
	)
	pack.Dir = moduleDir
	pack.Env = append(pack.Environ(), "GOWORK=off", "GOPROXY=off", "GOENV=off", "CGO_ENABLED=0")
	if out, runErr := pack.CombinedOutput(); runErr != nil {
		t.Fatalf("pack.mjs: %v\n%s", runErr, out)
	}

	verify := exec.CommandContext( //nolint:gosec // G204: fixed repo script and private temp output dir.
		t.Context(),
		"node",
		"cli/release/scripts/verify.mjs",
		"--dir", outDir,
		"--version", version,
		"--channel", "stable",
		"--smoke",
	)
	verify.Dir = moduleDir
	verify.Env = append(verify.Environ(), "GOWORK=off")
	if out, runErr := verify.CombinedOutput(); runErr != nil {
		t.Fatalf("verify.mjs: %v\n%s", runErr, out)
	}

	outRoot, err := os.OpenRoot(outDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = outRoot.Close() }()

	manifestRel := "latest.json"
	data, err := outRoot.ReadFile(manifestRel)
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Schema        int    `json:"schema"`
		Product       string `json:"product"`
		Channel       string `json:"channel"`
		Version       string `json:"version"`
		ClientRelease string `json:"client_release"`
		Commit        string `json:"commit"`
		Artifacts     map[string]struct {
			File   string `json:"file"`
			Size   int64  `json:"size"`
			SHA256 string `json:"sha256"`
		} `json:"artifacts"`
		Installers struct {
			POSIX struct {
				File   string `json:"file"`
				Size   int64  `json:"size"`
				SHA256 string `json:"sha256"`
			} `json:"posix"`
			PowerShell struct {
				File   string `json:"file"`
				Size   int64  `json:"size"`
				SHA256 string `json:"sha256"`
			} `json:"powershell"`
		} `json:"installers"`
	}
	if unmarshalErr := json.Unmarshal(data, &manifest); unmarshalErr != nil {
		t.Fatal(unmarshalErr)
	}
	expectedBinFile := "memoh-" + version + "-" + target
	expectedPOSIX := "install-" + version + ".sh"
	expectedPS := "install-" + version + ".ps1"
	art, ok := manifest.Artifacts[target]
	if !ok || manifest.Schema != 1 || manifest.Product != "memoh" || manifest.Channel != "stable" ||
		manifest.Version != version || manifest.ClientRelease != "2000003000004" ||
		manifest.Commit != commit || len(manifest.Artifacts) != 1 ||
		art.File != expectedBinFile ||
		manifest.Installers.POSIX.File != expectedPOSIX ||
		manifest.Installers.PowerShell.File != expectedPS {
		t.Fatalf("unexpected release manifest: %+v", manifest)
	}

	// Tampering with the native binary must fail SHA-256 verification.
	binRel := art.File
	origBin, err := outRoot.ReadFile(binRel)
	if err != nil {
		t.Fatal(err)
	}
	tamperedBin := append([]byte(nil), origBin...)
	tamperedBin[len(tamperedBin)-1] ^= 0xff
	if writeErr := outRoot.WriteFile(binRel, tamperedBin, 0o700); writeErr != nil {
		t.Fatal(writeErr)
	}
	badBinVerify := exec.CommandContext( //nolint:gosec // G204: fixed repo script and private temp output dir.
		t.Context(),
		"node",
		"cli/release/scripts/verify.mjs",
		"--dir", outDir,
	)
	badBinVerify.Dir = moduleDir
	if out, runErr := badBinVerify.CombinedOutput(); runErr == nil || !strings.Contains(string(out), "SHA-256 mismatch") {
		t.Fatalf("expected SHA-256 failure on tampered binary, got %v: %s", runErr, out)
	}
	if writeErr := outRoot.WriteFile(binRel, origBin, 0o700); writeErr != nil {
		t.Fatal(writeErr)
	}

	// Tampering with install.sh must fail SHA-256 verification.
	installRel := expectedPOSIX
	origInstall, err := outRoot.ReadFile(installRel)
	if err != nil {
		t.Fatal(err)
	}
	if writeErr := outRoot.WriteFile(installRel, append(append([]byte(nil), origInstall...), []byte("# tampered\n")...), 0o755); writeErr != nil {
		t.Fatal(writeErr)
	}
	badInstallVerify := exec.CommandContext( //nolint:gosec // G204: fixed repo script and private temp output dir.
		t.Context(),
		"node",
		"cli/release/scripts/verify.mjs",
		"--dir", outDir,
	)
	badInstallVerify.Dir = moduleDir
	if out, runErr := badInstallVerify.CombinedOutput(); runErr == nil || !strings.Contains(string(out), "SHA-256 mismatch") {
		t.Fatalf("expected SHA-256 failure on tampered install.sh, got %v: %s", runErr, out)
	}
	if writeErr := outRoot.WriteFile(installRel, origInstall, 0o755); writeErr != nil {
		t.Fatal(writeErr)
	}

	// Modifying manifest.json without updating the channel pointer must fail manifest_sha256 verification.
	alteredManifest := strings.Replace(string(data), `"channel": "stable"`, `"channel": "snapshot"`, 1)
	if writeErr := outRoot.WriteFile(manifestRel, []byte(alteredManifest), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	badManifestVerify := exec.CommandContext( //nolint:gosec // G204: fixed repo script and private temp output dir.
		t.Context(),
		"node",
		"cli/release/scripts/verify.mjs",
		"--dir", outDir,
	)
	badManifestVerify.Dir = moduleDir
	if out, runErr := badManifestVerify.CombinedOutput(); runErr == nil || !strings.Contains(string(out), "does not match version") {
		t.Fatalf("expected channel mismatch on tampered latest.json, got %v: %s", runErr, out)
	}
	if writeErr := outRoot.WriteFile(manifestRel, data, 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}

	// Legacy nested directories must be rejected in the flat layout.
	if mkErr := outRoot.Mkdir("v1", 0o700); mkErr != nil {
		t.Fatal(mkErr)
	}
	badDirVerify := exec.CommandContext( //nolint:gosec // G204: fixed repo script and private temp output dir.
		t.Context(),
		"node",
		"cli/release/scripts/verify.mjs",
		"--dir", outDir,
	)
	badDirVerify.Dir = moduleDir
	if out, runErr := badDirVerify.CombinedOutput(); runErr == nil || !strings.Contains(string(out), "Unexpected non-file entry") {
		t.Fatalf("expected flat-layout rejection for v1 directory, got %v: %s", runErr, out)
	}
}

func findOSSModuleDir(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		data, readErr := os.ReadFile(filepath.Join(dir, "go.mod"))
		if readErr == nil {
			for line := range strings.SplitSeq(string(data), "\n") {
				if strings.TrimSpace(line) == "module github.com/felinics/memoh/v2" {
					return dir
				}
			}
		} else if !errors.Is(readErr, os.ErrNotExist) {
			t.Fatal(readErr)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("cannot locate the Memoh module")
		}
		dir = parent
	}
}
