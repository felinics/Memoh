//go:build linux || darwin

package transport

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	installerToken = "mc_enr_test_fixture"
	installerPath  = "PATH=/usr/bin:/bin:/usr/sbin:/sbin"
	installerProbe = `#!/bin/sh
set -eu
if [ "$1" = launcher ] && [ "$2" = status ]; then
  cat <<'STATUS'
launcher: 42
source: http://127.0.0.1:18080/downloads/linux-amd64/manifest.json
key configured: true
floor: 0
cached: [42]
memoh-core: 42
STATUS
  exit 0
fi
[ "$1" = setup ] || exit 2
echo setup >> "$HOME/setup-calls"
[ "$#" -eq 9 ] && [ "$2" = --server ] && [ "$4" = --workdir ] && [ "$5" = "$(pwd -P)" ] && [ "$6" = --scope ] && [ "$7" = tenant ] && [ "$8" = --name ] && [ "$9" = "Mac's \$(false)" ] || exit 3
[ -p /dev/stdin ] || exit 4
IFS= read -r code
[ "$code" = mc_enr_test_fixture ] && [ -z "${MEMOH_INSTALL_CODE+x}" ] || exit 5
echo setup-received
`
)

// Exercise the generated shell command against a loopback asset server. The
// fixture replaces only the launcher, so it cannot install a real service.
func TestProjectInstallerPreservesDirectoryAndPipesToken(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	archive := testInstallerArchive(t)
	filename := "memoh-42-" + runtime.GOOS + "-" + runtime.GOARCH + ".tar.gz"
	var downloads atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/connect.sh", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, renderUnixConnectScript("http://"+r.Host))
	})
	mux.HandleFunc("/downloads/SHA256SUMS.txt", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, "%x  %s\n", sha256.Sum256(archive), filename)
	})
	mux.HandleFunc("/downloads/"+filename, func(w http.ResponseWriter, _ *http.Request) { downloads.Add(1); _, _ = w.Write(archive) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	input := legacyShellConnectCommand(srv.URL, installerToken, "Mac's $(false)")
	for range 2 {
		cmd := exec.CommandContext(t.Context(), "/bin/sh")
		cmd.Dir = project
		cmd.Env = []string{"HOME=" + home, installerPath}
		cmd.Stdin = strings.NewReader(input + "\n")
		output, err := cmd.CombinedOutput()
		if bytes.Contains(output, []byte(installerToken)) {
			t.Fatal("token in installer output")
		}
		if os.Geteuid() == 0 {
			if err == nil || downloads.Load() != 0 {
				t.Fatal("root installation was not blocked")
			}
			return
		}
		if err != nil || !bytes.Contains(output, []byte("setup-received")) {
			t.Fatalf("installation: %v: %s", err, output)
		}
	}
	if downloads.Load() != 1 {
		t.Fatal("reinstallation replaced the client")
	}
}

func legacyShellConnectCommand(origin, token, name string) string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	return `printf '%s\n' ` + quote(token) + ` | (installer=$(curl -q -fsSL --max-redirs 0 --globoff ` + quote(origin+"/connect.sh") + ` </dev/null) && sh -c "$installer" memoh-setup --server ` + quote(origin) + ` --name ` + quote(name) + ` --scope tenant)`
}

func testInstallerArchive(t *testing.T) []byte {
	t.Helper()
	archive, _, _ := buildSignedTestBundle(t, 42, runtime.GOOS, runtime.GOARCH, []byte(installerProbe), []byte("core"))
	return archive
}

func TestUnixConnectScriptSelectsHighestCanonicalVersion(t *testing.T) {
	target := runtime.GOOS + "-" + runtime.GOARCH
	for _, highest := range []string{"1700000000124", "9007199254740993", "18446744073709551615"} {
		t.Run(highest, func(t *testing.T) {
			rel, err := strconv.ParseUint(highest, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			probe := strings.ReplaceAll(installerProbe, "42", highest)
			archive, digest, _ := buildSignedTestBundle(t, rel, runtime.GOOS, runtime.GOARCH, []byte(probe), []byte("core"))
			name := "memoh-" + highest + "-" + target + ".tar.gz"
			runRawInstaller(t, name, selectionManifest(target, highest, digest), archive, "")
		})
	}
	t.Run("conflicting digest", func(t *testing.T) {
		name := "memoh-42-" + target + ".tar.gz"
		sums := strings.Repeat("a", 64) + "  " + name + "\n" + strings.Repeat("b", 64) + " *" + name + "\n"
		runRawInstaller(t, name, sums, nil, "Invalid checksums manifest.")
	})
	t.Run("digest belongs to a different release", func(t *testing.T) {
		archive := testInstallerArchive(t)
		name := "memoh-42-" + target + ".tar.gz"
		sums := bundleDigest(archive) + "  memoh-41-" + target + ".tar.gz\n" + strings.Repeat("b", 64) + "  " + name + "\n"
		runRawInstaller(t, name, sums, archive, "Bundle verification failed.")
	})
}

func TestUnixConnectScriptRejectsMalformedAndMissingBundlesBeforeSetup(t *testing.T) {
	name := "memoh-42-" + runtime.GOOS + "-" + runtime.GOARCH + ".tar.gz"
	core := []byte("core")
	manifest := testBundleManifest(t, 42, runtime.GOOS, runtime.GOARCH, core)
	cases := malformedTestLayouts(testBundleEntries("42", runtime.GOOS, []byte(installerProbe), core, manifest))
	for old, replacement := range map[string]string{
		"key configured: true": "key configured: false",
		"memoh-core: 42":       "memoh-core: 41",
	} {
		probe := strings.Replace(installerProbe, old, replacement, 1)
		cases[replacement] = testBundleEntries("42", runtime.GOOS, []byte(probe), core, manifest)
	}
	for label, entries := range cases {
		t.Run(label, func(t *testing.T) {
			requireRejectedInstaller(t, name, packTestBundle(t, entries))
		})
	}
	t.Run("missing checksums", func(t *testing.T) {
		runRawInstaller(t, name, "", nil, "404")
	})
}

func requireRejectedInstaller(t *testing.T, name string, archive []byte) {
	t.Helper()
	sums := bundleDigest(archive) + "  " + name + "\n"
	runRawInstaller(t, name, sums, archive, "Invalid signed client layout.")
}

// Serve raw bytes independently of the download handler so a server-side
// rejection cannot mask a missing check in the installer.
func runRawInstaller(t *testing.T, name, sums string, archive []byte, wantFailure string) {
	t.Helper()
	var manifests, downloads, unexpected atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/downloads/SHA256SUMS.txt":
			manifests.Add(1)
			if sums == "" {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(sums))
		case "/downloads/" + name:
			downloads.Add(1)
			_, _ = w.Write(archive)
		default:
			unexpected.Add(1)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	writeReleaseFile(t, project, "connect.sh", []byte(renderUnixConnectScript(srv.URL)))
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "./connect.sh", "--scope", "tenant", "--name", "Mac's $(false)")
	cmd.Dir = project
	cmd.Env = []string{"HOME=" + home, installerPath}
	cmd.Stdin = strings.NewReader(installerToken + "\n")
	out, runErr := cmd.CombinedOutput()
	if bytes.Contains(out, []byte(installerToken)) {
		t.Fatal("installer disclosed the enrollment token")
	}
	var wantManifests, wantDownloads int32
	if os.Geteuid() == 0 {
		wantFailure = "Run setup outside managed sessions as an ordinary user."
	} else {
		wantManifests = 1
		if archive != nil {
			wantDownloads = 1
		}
	}
	if manifests.Load() != wantManifests || downloads.Load() != wantDownloads || unexpected.Load() != 0 {
		t.Fatalf("unexpected requests: manifests=%d downloads=%d other=%d: %s", manifests.Load(), downloads.Load(), unexpected.Load(), out)
	}
	if wantFailure == "" {
		if runErr != nil || !bytes.Contains(out, []byte("setup-received")) {
			t.Fatalf("install %s: %v: %s", name, runErr, out)
		}
		return
	}
	if runErr == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() <= 0 ||
		!bytes.Contains(out, []byte(wantFailure)) || bytes.Contains(out, []byte("setup-received")) {
		t.Fatalf("expected %q before setup, got %v: %s", wantFailure, runErr, out)
	}
	for _, path := range []string{".local/share/memoh", "setup-calls"} {
		if _, err := os.Lstat(filepath.Join(home, path)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected installation or setup: %s: %v", path, err)
		}
	}
}
