package transport

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

func TestConnectScriptsAndLocalDownloads(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	files, sums := nestedReleaseFiles(t)
	for path, data := range files {
		writeReleaseFile(t, dir, path, data)
	}
	writeReleaseFile(t, dir, "linux-amd64/versions/18446744073709551616/memoh-core", []byte("unexpected core"))
	writeReleaseFile(t, dir, checksumsAssetName, sums)
	router := testConnectRouter(ConnectAssetsConfig{AssetsDir: dir, PublicBaseURL: "https://memoh.example.com"})
	for target, required := range map[string][]string{
		"http://localhost:3000/connect.sh":      {"http://localhost:3000", "setup --server", "select_bundle", "verify_launcher_status"},
		"https://memoh.example.com/connect.ps1": {"https://memoh.example.com", "Get-FileHash", "@('setup','--server'", "Select-MemohBundle"},
	} {
		rec := connectResponse(t, router, target, http.StatusOK)
		if rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" ||
			rec.Header().Get(httpkit.HeaderCacheControl) != httpkit.CacheControlNoStore {
			t.Fatalf("%s: unexpected headers: %v", target, rec.Header())
		}
		body := rec.Body.String()
		for _, text := range required {
			if !strings.Contains(body, text) {
				t.Errorf("%s: missing %q", target, text)
			}
		}
		for _, text := range []string{"--token", "--proto '=https'", "memoh-$TARGET", "memoh-${TARGET}", "memoh-$target", "memoh-${target}", "memoh-windows-$arch"} {
			if strings.Contains(body, text) {
				t.Errorf("%s: unexpected %q", target, text)
			}
		}
	}
	requireDownload(t, router, checksumsAssetName, sums)
	for path, data := range files {
		name := path
		if strings.HasSuffix(path, ".tar.gz") {
			_, name, _ = strings.Cut(path, "/")
		}
		requireDownload(t, router, name, data)
	}
	for _, bad := range []string{
		"%2e%2e", "..%2Fsecrets.txt", "memoh..tar.gz", "secrets.txt", "memoh-plan9-mips",
		"memoh-darwin-arm64.tar.gz", "memoh-linux-amd64", "memoh-18446744073709551616-linux-amd64.tar.gz",
		"linux-amd64/versions/18446744073709551616/memoh-core",
	} {
		connectResponse(t, router, "/downloads/"+bad, http.StatusNotFound)
	}
}

func TestConnectLocalFlatLayoutAndMissingAssets(t *testing.T) {
	t.Parallel()
	const name = "memoh-1700000000123-darwin-arm64.tar.gz"
	data, digest, _ := buildSignedTestBundle(t, 1700000000123, "darwin", "arm64", []byte("launcher"), []byte("core"))
	line := digest + "  " + name + "\n"
	legacy := digest + "  memoh-darwin-arm64.tar.gz\n"
	dir := t.TempDir()
	router := testConnectRouter(ConnectAssetsConfig{AssetsDir: dir})
	requireMissingRelease(t, router, name)
	writeReleaseFile(t, dir, name, data)
	requireMissingRelease(t, router, name)
	writeReleaseFile(t, dir, checksumsAssetName, []byte(legacy))
	requireMissingRelease(t, router, name)
	writeReleaseFile(t, dir, checksumsAssetName, []byte(legacy+line))
	requireDownload(t, router, checksumsAssetName, []byte(line))
	requireDownload(t, router, name, data)

	const unlisted = "memoh-42-linux-amd64.tar.gz"
	other, _, _ := buildSignedTestBundle(t, 42, "linux", "amd64", []byte("launcher"), []byte("core"))
	writeReleaseFile(t, dir, unlisted, other)
	connectResponse(t, router, "/downloads/"+unlisted, http.StatusNotFound)

	bad := packTestBundle(t, bareTestBundle([]byte("core")))
	writeReleaseFile(t, dir, "darwin-arm64/"+name, bad)
	// Neither the digest of the malformed nested file nor that of the valid
	// flat file should allow fallback while the nested file exists.
	for _, sum := range []string{bundleDigest(bad), digest} {
		writeReleaseFile(t, dir, checksumsAssetName, []byte(sum+"  "+name+"\n"))
		requireMissingRelease(t, router, name)
	}
}

func TestConnectDownloadsUpstreamAndIsolatedCache(t *testing.T) {
	t.Parallel()
	const (
		prefix = "/client-releases/"
		first  = "memoh-42-linux-amd64.tar.gz"
		flat   = "memoh-43-linux-arm64.tar.gz"
	)
	files, sums := nestedReleaseFiles(t)
	flatData, flatDigest, _ := buildSignedTestBundle(t, 43, "linux", "arm64", []byte("launcher"), []byte("core"))
	files[flat] = flatData
	var total, firstHits, flatMisses atomic.Int32
	var includeFlat atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		total.Add(1)
		path, ok := strings.CutPrefix(r.URL.EscapedPath(), prefix)
		if !ok || strings.Contains(path, "%") {
			t.Errorf("unexpected upstream URL: %s", r.RequestURI)
			http.NotFound(w, r)
			return
		}
		switch path {
		case checksumsAssetName:
			_, _ = w.Write(sums)
			if includeFlat.Load() {
				_, _ = w.Write([]byte(flatDigest + "  " + flat + "\n"))
			}
			return
		case "linux-amd64/" + first:
			firstHits.Add(1)
		case "linux-arm64/" + flat:
			flatMisses.Add(1)
		}
		data, found := files[path]
		if !found {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(upstream.Close)
	dir := t.TempDir()
	router := testConnectRouter(ConnectAssetsConfig{
		AssetsDir: dir, ReleaseBaseURL: upstream.URL + "/client-releases", HTTPClient: upstream.Client(),
	})
	for _, path := range []string{"memoh-linux-amd64", "linux-amd64/manifest.json", "linux-amd64/versions/42/memoh-core"} {
		connectResponse(t, router, "/downloads/"+path, http.StatusNotFound)
	}
	if total.Load() != 0 {
		t.Fatal("legacy or update routes contacted the upstream")
	}
	data := files["linux-amd64/"+first]
	requireDownload(t, router, first, data)
	cached, err := os.ReadFile(filepath.Join(dir, ".cache", bundleDigest(data)+"-"+first))
	if err != nil || !bytes.Equal(cached, data) {
		t.Fatalf("incorrect cached bundle: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, first)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected flat cache entry: %v", err)
	}
	requireDownload(t, router, checksumsAssetName, sums)
	// The current manifest is fetched on each request, but the archive is not.
	requireDownload(t, router, first, data)
	if firstHits.Load() != 1 {
		t.Fatalf("archive requests = %d, want 1", firstHits.Load())
	}
	for _, platform := range bundleTestPlatforms {
		name := "memoh-42-" + platform + ".tar.gz"
		requireDownload(t, router, name, files[platform+"/"+name])
	}
	includeFlat.Store(true)
	requireDownload(t, router, flat, flatData)
	if flatMisses.Load() != 1 {
		t.Fatal("flat download did not follow a nested miss")
	}
	t.Run("invalid archive and redirect", testRejectedUpstream)
}

func testRejectedUpstream(t *testing.T) {
	t.Helper()
	const (
		bad      = "memoh-42-linux-amd64.tar.gz"
		redirect = "memoh-43-linux-amd64.tar.gz"
	)
	data := packTestBundle(t, bareTestBundle([]byte("core")))
	digest := bundleDigest(data)
	var followed atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/client-releases/SHA256SUMS.txt":
			_, _ = w.Write([]byte(digest + "  " + bad + "\n" + digest + "  " + redirect + "\n"))
		case "/client-releases/linux-amd64/" + bad:
			_, _ = w.Write(data)
		case "/client-releases/linux-amd64/" + redirect:
			http.Redirect(w, r, "/redirected", http.StatusFound)
		case "/redirected":
			followed.Add(1)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	dir := t.TempDir()
	router := testConnectRouter(ConnectAssetsConfig{
		AssetsDir: dir, ReleaseBaseURL: upstream.URL + "/client-releases", HTTPClient: upstream.Client(),
	})
	for _, name := range []string{bad, redirect} {
		connectResponse(t, router, "/downloads/"+name, http.StatusBadGateway)
	}
	if followed.Load() != 0 {
		t.Fatal("followed upstream redirect")
	}
	entries, err := os.ReadDir(filepath.Join(dir, ".cache"))
	if len(entries) != 0 || (err != nil && !errors.Is(err, os.ErrNotExist)) {
		t.Fatalf("unexpected cache contents: %v, %v", entries, err)
	}
}

func TestResolveDefaultAssetsDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if got := resolveDefaultAssetsDir("/custom/dir", dir); got != "/custom/dir" {
		t.Fatalf("configured dir = %q, want /custom/dir", got)
	}
	if got := resolveDefaultAssetsDir("", dir); got != dir {
		t.Fatalf("fallback existing dir = %q, want %q", got, dir)
	}
	missing := filepath.Join(dir, "does-not-exist")
	if got := resolveDefaultAssetsDir("", missing); got != "" {
		t.Fatalf("fallback missing dir = %q, want empty", got)
	}
}

func nestedReleaseFiles(t *testing.T) (map[string][]byte, []byte) {
	t.Helper()
	files := make(map[string][]byte)
	var sums strings.Builder
	for _, platform := range bundleTestPlatforms {
		osName, arch, _ := strings.Cut(platform, "-")
		name := "memoh-42-" + platform + ".tar.gz"
		corePath := platform + "/versions/42/memoh-core"
		if osName == "windows" {
			corePath += ".exe"
		}
		core := []byte("core " + platform)
		archive, digest, manifest := buildSignedTestBundle(t, 42, osName, arch, []byte("launcher"), core)
		files[platform+"/"+name] = archive
		files[platform+"/manifest.json"] = manifest
		files[corePath] = core
		sums.WriteString(digest + "  " + name + "\n")
	}
	return files, []byte(sums.String())
}

func writeReleaseFile(t *testing.T, dir, name string, data []byte) {
	t.Helper()
	target := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func testConnectRouter(cfg ConnectAssetsConfig) *httpkit.Router {
	router := httpkit.NewRouter()
	NewConnectAssetsHandler(cfg).RegisterBusiness(router)
	return router
}

func connectResponse(t *testing.T, handler http.Handler, target string, status int) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
	if rec.Code != status {
		t.Fatalf("GET %s: status = %d, want %d", target, rec.Code, status)
	}
	return rec
}

func requireDownload(t *testing.T, handler http.Handler, name string, want []byte) {
	t.Helper()
	rec := connectResponse(t, handler, "/downloads/"+name, http.StatusOK)
	if !bytes.Equal(rec.Body.Bytes(), want) {
		t.Fatalf("unexpected bytes for %s", name)
	}
}

func requireMissingRelease(t *testing.T, handler http.Handler, name string) {
	t.Helper()
	connectResponse(t, handler, "/downloads/SHA256SUMS.txt", http.StatusNotFound)
	connectResponse(t, handler, "/downloads/"+name, http.StatusNotFound)
}
