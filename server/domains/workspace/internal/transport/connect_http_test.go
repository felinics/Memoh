package transport

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

func TestConnectScriptsAndLocalDownloads(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	payload := []byte("fake-memoh-archive-bytes")
	sum := sha256.Sum256(payload)
	wantHex := hex.EncodeToString(sum[:])
	if err := os.WriteFile(filepath.Join(dir, "memoh-darwin-arm64.tar.gz"), payload, 0o600); err != nil {
		t.Fatal(err)
	}

	router := httpkit.NewRouter()
	NewConnectAssetsHandler(ConnectAssetsConfig{
		AssetsDir:     dir,
		PublicBaseURL: "https://memoh.example.com",
	}).RegisterBusiness(router)

	// 1. /connect.sh returns POSIX script with no-store and supports http/https.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:3000/connect.sh", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/connect.sh status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Fatalf("content-type = %q", ct)
	}
	if cc := rec.Header().Get(httpkit.HeaderCacheControl); cc != httpkit.CacheControlNoStore {
		t.Fatalf("cache-control = %q", cc)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "http://localhost:3000") || !strings.Contains(body, "setup --server") || strings.Contains(body, "--token") || strings.Contains(body, "--proto '=https'") {
		t.Fatalf("unexpected /connect.sh body:\n%s", body)
	}

	// 2. /connect.ps1 returns PowerShell script.
	reqPS := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://memoh.example.com/connect.ps1", nil)
	recPS := httptest.NewRecorder()
	router.ServeHTTP(recPS, reqPS)
	if recPS.Code != http.StatusOK || !strings.Contains(recPS.Body.String(), "Get-FileHash") || !strings.Contains(recPS.Body.String(), "@('setup','--server'") || strings.Contains(recPS.Body.String(), "--token") {
		t.Fatalf("/connect.ps1 status = %d", recPS.Code)
	}

	// 3. /downloads/SHA256SUMS.txt dynamically computes checksums from local dir.
	reqSum := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:3000/downloads/SHA256SUMS.txt", nil)
	recSum := httptest.NewRecorder()
	router.ServeHTTP(recSum, reqSum)
	if recSum.Code != http.StatusOK || strings.TrimSpace(recSum.Body.String()) != wantHex+"  memoh-darwin-arm64.tar.gz" {
		t.Fatalf("SHA256SUMS.txt = %d %q", recSum.Code, recSum.Body.String())
	}

	// 4. /downloads/memoh-darwin-arm64.tar.gz serves the asset bytes.
	reqBin := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:3000/downloads/memoh-darwin-arm64.tar.gz", nil)
	recBin := httptest.NewRecorder()
	router.ServeHTTP(recBin, reqBin)
	if recBin.Code != http.StatusOK || recBin.Body.String() != string(payload) {
		t.Fatalf("asset download = %d %q", recBin.Code, recBin.Body.String())
	}

	// 5. Traversal and non-allowlisted filenames return 404 JSON.
	for _, bad := range []string{"%2e%2e", "memoh..tar.gz", "secrets.txt", "memoh-plan9-mips"} {
		reqBad := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:3000/downloads/"+bad, nil)
		recBad := httptest.NewRecorder()
		router.ServeHTTP(recBad, reqBad)
		if recBad.Code != http.StatusNotFound {
			t.Fatalf("bad asset %q returned %d, want 404", bad, recBad.Code)
		}
	}
}

func TestConnectDownloadsFallbackUpstream(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/SHA256SUMS.txt":
			_, _ = w.Write([]byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef  memoh-linux-amd64\n"))
		case "/memoh-linux-amd64":
			_, _ = w.Write([]byte("upstream-binary"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)

	cacheDir := t.TempDir()
	router := httpkit.NewRouter()
	NewConnectAssetsHandler(ConnectAssetsConfig{
		AssetsDir:      cacheDir,
		ReleaseBaseURL: upstream.URL,
		HTTPClient:     upstream.Client(),
	}).RegisterBusiness(router)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:3000/downloads/memoh-linux-amd64", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "upstream-binary" {
		t.Fatalf("upstream fetch failed: %d %q", rec.Code, rec.Body.String())
	}
	cached, err := os.ReadFile(filepath.Join(cacheDir, "memoh-linux-amd64"))
	if err != nil || string(cached) != "upstream-binary" {
		t.Fatalf("expected cached asset on disk: err=%v data=%q", err, cached)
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
