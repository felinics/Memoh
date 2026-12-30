//go:build linux || darwin

package transport

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestUnixConnectInstallsSignedClientOffline(t *testing.T) {
	const releaseNum = "1700000000123"
	platform := runtime.GOOS + "-" + runtime.GOARCH
	name := "memoh-" + releaseNum + "-" + platform + ".tar.gz"
	corePath := "versions/" + releaseNum + "/memoh-core"
	manifestPath := "versions/" + releaseNum + "/manifest.json"
	releaseTree := t.TempDir()
	var sumsHits, bundleHits, updateHits atomic.Int32
	srv := httptest.NewUnstartedServer(nil)
	router := testConnectRouter(ConnectAssetsConfig{
		AssetsDir: releaseTree, PublicBaseURL: "http://" + srv.Listener.Addr().String(),
	})
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/downloads/SHA256SUMS.txt":
			sumsHits.Add(1)
		case "/downloads/" + name:
			bundleHits.Add(1)
		case "/downloads/" + platform + "/manifest.json", "/downloads/" + platform + "/" + corePath:
			updateHits.Add(1)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
		}
		router.ServeHTTP(w, r)
	})
	srv.Start()
	defer srv.Close()
	source := srv.URL + "/downloads/" + platform + "/manifest.json"
	buildDir := buildSignedClient(t, releaseNum, source)
	for _, path := range []string{name, "manifest.json", corePath} {
		writeReleaseFile(t, releaseTree, platform+"/"+path, readReleaseFile(t, buildDir, path))
	}
	archive := readReleaseFile(t, releaseTree, platform+"/"+name)
	writeReleaseFile(t, releaseTree, checksumsAssetName, []byte(bundleDigest(archive)+"  "+name+"\n"))
	installAndCheckOffline(t, srv.URL, platform, releaseNum)
	if sumsHits.Load() != 1 || bundleHits.Load() != 1 || updateHits.Load() != 0 {
		t.Fatalf("requests: checksums=%d bundles=%d updates=%d", sumsHits.Load(), bundleHits.Load(), updateHits.Load())
	}

	entries := readSealedEntries(t, archive)
	if len(entries) != 6 || entries[4].name != corePath || entries[5].name != manifestPath {
		t.Fatal("unexpected sealed bundle members")
	}
	rejectAtBothLayers := func(t *testing.T, bad []byte) {
		t.Helper()
		writeReleaseFile(t, releaseTree, platform+"/"+name, bad)
		writeReleaseFile(t, releaseTree, checksumsAssetName, []byte(bundleDigest(bad)+"  "+name+"\n"))
		requireMissingRelease(t, router, name)
		requireRejectedInstaller(t, name, bad)
	}
	t.Run("bare core", func(t *testing.T) {
		rejectAtBothLayers(t, packTestBundle(t, bareTestBundle(entries[4].data)))
	})
	t.Run("modified core", func(t *testing.T) {
		modified := slices.Clone(entries)
		core := bytes.Clone(modified[4].data)
		core[len(core)-1] ^= 1
		modified[4].data = core
		rejectAtBothLayers(t, packTestBundle(t, modified))
	})
	t.Run("different signing key", func(t *testing.T) {
		_, key, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		payload := readReleaseFile(t, buildDir, "payload.json")
		modified := slices.Clone(entries)
		modified[5].data = marshalBundleJSON(t, signedEnvelope{Payload: payload, Signature: ed25519.Sign(key, payload)})
		bad := packTestBundle(t, modified)
		// The metadata is consistent. Only the launcher has the pinned key.
		if err := validateSignedBundleArchive(bytes.NewReader(bad), testReleaseAsset(t, name), bundleDigest(bad)); err != nil {
			t.Fatal(err)
		}
		requireRejectedInstaller(t, name, bad)
	})
	if updateHits.Load() != 0 {
		t.Fatal("offline verification contacted the update service")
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

func buildSignedClient(t *testing.T, releaseNum, source string) string {
	t.Helper()
	moduleDir := findOSSModuleDir(t)
	parent := t.TempDir()
	tool := filepath.Join(parent, "workspacedist")
	buildDir := filepath.Join(parent, "release")
	run := func(cmd *exec.Cmd) {
		t.Helper()
		cmd.Dir = moduleDir
		cmd.Env = append(cmd.Environ(), "GOWORK=off", "GOPROXY=off", "GOENV=off", "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", cmd.Args[1], err, out)
		}
	}
	run(exec.CommandContext(t.Context(), "go", "build", "-mod=readonly", "-buildvcs=false", "-o", tool, "./server/tools/workspacedist")) //nolint:gosec // G204: fixed target and private test output.
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	pubB64 := base64.StdEncoding.EncodeToString(pub)
	run(exec.CommandContext(t.Context(), tool, "prepare", releaseNum, runtime.GOOS, runtime.GOARCH, source, pubB64, buildDir)) //nolint:gosec // G204: test-built tool and loopback manifest URL.
	payload := readReleaseFile(t, buildDir, "payload.json")
	writeReleaseFile(t, buildDir, "signature", ed25519.Sign(key, payload))
	run(exec.CommandContext(t.Context(), tool, "seal", buildDir, filepath.Join(buildDir, "signature"))) //nolint:gosec // G204: test-built tool and private signing inputs.
	return buildDir
}

func readReleaseFile(t *testing.T, dir, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func installAndCheckOffline(t *testing.T, server, platform, releaseNum string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env := []string{"HOME=" + home, installerPath}
	script := "#!/bin/sh\nset -eu\numask 077\nSERVER=" + shellSingleQuote(server) + "\nTARGET=" + shellSingleQuote(platform) + "\n" +
		strings.ReplaceAll(unixConnectInstallClient, "%%", "%")
	install := exec.CommandContext(t.Context(), "/bin/sh")
	install.Dir = home
	install.Env = env
	install.Stdin = strings.NewReader(script)
	if out, err := install.CombinedOutput(); err != nil {
		t.Fatalf("install: %v: %s", err, out)
	}
	root := filepath.Join(home, ".local", "share", "memoh")
	invoke := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), filepath.Join(root, "bin", "memoh"), args...) //nolint:gosec // G204: test-built launcher installed under a private home.
		cmd.Dir = root
		cmd.Env = env
		out, runErr := cmd.CombinedOutput()
		if runErr != nil {
			t.Fatalf("%v: %v: %s", args, runErr, out)
		}
		return string(out)
	}
	status := invoke("launcher", "status")
	for _, want := range []string{"launcher: " + releaseNum, "key configured: true", "memoh-core: " + releaseNum} {
		if !strings.Contains(status, want) {
			t.Errorf("status missing %q: %s", want, status)
		}
	}
	if version := invoke("--version"); !strings.Contains(version, "memoh-core "+releaseNum) {
		t.Fatalf("unexpected version: %s", version)
	}
}

func readSealedEntries(t *testing.T, archive []byte) []testBundleEntry {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	var entries []testBundleEntry
	for {
		header, nextErr := tr.Next()
		if errors.Is(nextErr, io.EOF) {
			return entries
		}
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		data, readErr := io.ReadAll(io.LimitReader(tr, maxBundleBinaryBytes+1))
		if readErr != nil || int64(len(data)) != header.Size || len(data) > maxBundleBinaryBytes {
			t.Fatalf("read %s: got %d bytes: %v", header.Name, len(data), readErr)
		}
		entries = append(entries, testBundleEntry{
			name: header.Name, mode: header.Mode, kind: header.Typeflag, link: header.Linkname, data: data,
		})
	}
}
