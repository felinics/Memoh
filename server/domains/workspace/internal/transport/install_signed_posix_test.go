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

func TestUnixNpmPackageStagesAndVerifiesOffline(t *testing.T) {
	const version = "2.3.4"
	moduleDir := findOSSModuleDir(t)
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	target := runtime.GOOS + "-" + arch
	outDir := filepath.Join(t.TempDir(), "npm")

	pack := exec.CommandContext(t.Context(), "node", "cli/npm/scripts/pack.mjs", "--version", version, "--targets", target, "--out", outDir) //nolint:gosec // G204: fixed repo script and private temp output dir.
	pack.Dir = moduleDir
	pack.Env = append(pack.Environ(), "GOWORK=off", "GOPROXY=off", "GOENV=off", "CGO_ENABLED=0")
	if out, err := pack.CombinedOutput(); err != nil {
		t.Fatalf("pack.mjs: %v\n%s", err, out)
	}

	verify := exec.CommandContext(t.Context(), "node", "cli/npm/scripts/verify.mjs", "--dir", outDir, "--smoke") //nolint:gosec // G204: fixed repo script and private temp output dir.
	verify.Dir = moduleDir
	verify.Env = append(verify.Environ(), "GOWORK=off")
	if out, err := verify.CombinedOutput(); err != nil {
		t.Fatalf("verify.mjs: %v\n%s", err, out)
	}

	var manifest struct {
		Version       string `json:"version"`
		ClientRelease string `json:"client_release"`
		Packages      []struct {
			Name string `json:"name"`
			File string `json:"file"`
		} `json:"packages"`
	}
	outRoot, err := os.OpenRoot(outDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = outRoot.Close() }()
	data, err := outRoot.ReadFile("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	if unmarshalErr := json.Unmarshal(data, &manifest); unmarshalErr != nil {
		t.Fatal(unmarshalErr)
	}
	if manifest.Version != version || manifest.ClientRelease != "2000003000004" || len(manifest.Packages) != 2 {
		t.Fatalf("unexpected npm manifest: %+v", manifest)
	}

	// Tampering with the packed tarball must cause verification to fail.
	mainFile := manifest.Packages[len(manifest.Packages)-1].File
	raw, err := outRoot.ReadFile(mainFile)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 0xff
	if writeErr := outRoot.WriteFile(mainFile, raw, 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	badVerify := exec.CommandContext(t.Context(), "node", "cli/npm/scripts/verify.mjs", "--dir", outDir) //nolint:gosec // G204: fixed repo script and private temp output dir.
	badVerify.Dir = moduleDir
	if out, err := badVerify.CombinedOutput(); err == nil || !strings.Contains(string(out), "Integrity mismatch") {
		t.Fatalf("expected integrity failure on tampered tarball, got %v: %s", err, out)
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
