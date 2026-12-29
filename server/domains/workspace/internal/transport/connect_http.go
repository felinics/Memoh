package transport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

const (
	connectUnixPath    = "/connect.sh"
	connectWindowsPath = "/connect.ps1"
	downloadsPath      = "/downloads/{asset}"
	checksumsAssetName = "SHA256SUMS.txt"

	defaultBundledCLIAssetsDir = "/usr/share/memoh/cli-assets"

	maxUpstreamAssetBytes    = 256 << 20 // 256 MiB
	maxUpstreamChecksumBytes = 1 << 20   // 1 MiB
	upstreamFetchTimeout     = 60 * time.Second
)

var (
	platformRE         = regexp.MustCompile(`^(?:darwin|linux|windows)-(?:amd64|arm64)$`)
	releaseNumberRE    = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	validAssetNameRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	allowedMemohFileRE = regexp.MustCompile(`^memoh(?:-[0-9]+)?-(?:darwin|linux|windows)-(?:amd64|arm64)(?:\.tar\.gz|\.exe)?$`)
)

// ConnectAssetsConfig configures public one-line connect scripts and CLI download serving.
type ConnectAssetsConfig struct {
	AssetsDir      string
	ReleaseBaseURL string
	PublicBaseURL  string
	HTTPClient     *http.Client
}

// ConnectAssetsHandler serves the installation scripts, bundles, and signed client updates.
type ConnectAssetsHandler struct {
	assetsDir      string
	releaseBaseURL string
	publicBaseURL  string
	httpClient     *http.Client
	cacheMu        sync.Mutex
}

// NewConnectAssetsHandler constructs the public connect script and CLI asset handler.
func NewConnectAssetsHandler(cfg ConnectAssetsConfig) *ConnectAssetsHandler {
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: upstreamFetchTimeout}
	}
	assetsDir := resolveDefaultAssetsDir(strings.TrimSpace(cfg.AssetsDir), defaultBundledCLIAssetsDir)
	return &ConnectAssetsHandler{
		assetsDir:      assetsDir,
		releaseBaseURL: strings.TrimRight(strings.TrimSpace(cfg.ReleaseBaseURL), "/"),
		publicBaseURL:  strings.TrimRight(strings.TrimSpace(cfg.PublicBaseURL), "/"),
		httpClient:     client,
	}
}

func resolveDefaultAssetsDir(configured, fallback string) string {
	if configured != "" {
		return configured
	}
	if fallback == "" {
		return ""
	}
	if info, err := os.Stat(fallback); err == nil && info.IsDir() {
		return fallback
	}
	return ""
}

// RegisterBusiness mounts the public unauthenticated connect scripts and CLI downloads.
func (h *ConnectAssetsHandler) RegisterBusiness(router *httpkit.Router) {
	if router == nil {
		return
	}
	router.RegisterRawHTTP(httpkit.RawRouteSpec{
		OperationID:    "workspaceConnectUnixScript",
		Method:         http.MethodGet,
		Path:           connectUnixPath,
		SkipCookieAuth: true,
	}, authctx.Public, h.serveUnixScript)

	router.RegisterRawHTTP(httpkit.RawRouteSpec{
		OperationID:    "workspaceConnectWindowsScript",
		Method:         http.MethodGet,
		Path:           connectWindowsPath,
		SkipCookieAuth: true,
	}, authctx.Public, h.serveWindowsScript)

	router.RegisterRawHTTP(httpkit.RawRouteSpec{
		OperationID:    "workspaceDownloadCLIAsset",
		Method:         http.MethodGet,
		Path:           downloadsPath,
		SkipCookieAuth: true,
	}, authctx.Public, h.serveDownload)

	router.RegisterRawHTTP(httpkit.RawRouteSpec{
		OperationID:    "workspaceDownloadClientManifest",
		Method:         http.MethodGet,
		Path:           "/downloads/{platform}/manifest.json",
		SkipCookieAuth: true,
	}, authctx.Public, h.serveManifest)

	router.RegisterRawHTTP(httpkit.RawRouteSpec{
		OperationID:    "workspaceDownloadClientCore",
		Method:         http.MethodGet,
		Path:           "/downloads/{platform}/versions/{release}/{core}",
		SkipCookieAuth: true,
	}, authctx.Public, h.serveCore)
}

// The launcher resolves the versioned executable relative to its pinned manifest.
// Only serve these exact local files, never a directory or an upstream proxy.
func (h *ConnectAssetsHandler) serveManifest(w http.ResponseWriter, r *http.Request) {
	platform := r.PathValue("platform")
	w.Header().Set(httpkit.HeaderCacheControl, httpkit.CacheControlNoStore)
	if h.assetsDir == "" || !platformRE.MatchString(platform) || !serveLocalAsset(w, r, h.assetsDir, filepath.Join(platform, "manifest.json")) {
		http.NotFound(w, r)
	}
}

func (h *ConnectAssetsHandler) serveCore(w http.ResponseWriter, r *http.Request) {
	platform, release := r.PathValue("platform"), r.PathValue("release")
	name := "memoh-core"
	if strings.HasPrefix(platform, "windows-") {
		name += ".exe"
	}
	if h.assetsDir == "" || !platformRE.MatchString(platform) || !releaseNumberRE.MatchString(release) ||
		r.PathValue("core") != name || !serveLocalAsset(w, r, h.assetsDir, filepath.Join(platform, "versions", release, name)) {
		http.NotFound(w, r)
	}
}

func (h *ConnectAssetsHandler) serveUnixScript(w http.ResponseWriter, r *http.Request) {
	origin := h.resolveScriptOrigin(r)
	script := renderUnixConnectScript(origin)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set(httpkit.HeaderCacheControl, httpkit.CacheControlNoStore)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, script)
}

func (h *ConnectAssetsHandler) serveWindowsScript(w http.ResponseWriter, r *http.Request) {
	origin := h.resolveScriptOrigin(r)
	script := renderWindowsConnectScript(origin)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set(httpkit.HeaderCacheControl, httpkit.CacheControlNoStore)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, script)
}

func (h *ConnectAssetsHandler) serveDownload(w http.ResponseWriter, r *http.Request) {
	asset := strings.TrimSpace(r.PathValue("asset"))
	if !isAllowedAssetName(asset) {
		writeAssetJSONError(w, http.StatusNotFound, "not_found", "CLI release asset not found")
		return
	}
	if asset == checksumsAssetName {
		h.serveChecksums(w, r)
		return
	}
	h.serveBinaryAsset(w, r, asset)
}

func (h *ConnectAssetsHandler) serveChecksums(w http.ResponseWriter, r *http.Request) {
	// 1. Serve pre-generated SHA256SUMS.txt from local assetsDir if present.
	if h.assetsDir != "" {
		if data, ok := readLocalRegularFile(h.assetsDir, checksumsAssetName, maxUpstreamChecksumBytes); ok {
			writeChecksumsResponse(w, data)
			return
		}
		// 2. Dynamically compute SHA256SUMS.txt from matching memoh-* files in assetsDir.
		if data, ok := computeLocalChecksums(h.assetsDir); ok {
			writeChecksumsResponse(w, data)
			return
		}
	}
	// 3. Fallback to upstream releaseBaseURL if configured.
	if h.releaseBaseURL != "" {
		data, status, err := h.fetchUpstream(r.Context(), checksumsAssetName, maxUpstreamChecksumBytes)
		if err == nil {
			writeChecksumsResponse(w, data)
			return
		}
		if status != http.StatusNotFound && status != 0 {
			writeAssetJSONError(w, http.StatusBadGateway, "upstream_error", "failed to fetch CLI checksums from release upstream")
			return
		}
	}
	writeAssetJSONError(w, http.StatusNotFound, "not_found", "CLI release checksums not available")
}

func (h *ConnectAssetsHandler) serveBinaryAsset(w http.ResponseWriter, r *http.Request, asset string) {
	if h.assetsDir != "" {
		if served := serveLocalAsset(w, r, h.assetsDir, asset); served {
			return
		}
	}
	if h.releaseBaseURL != "" {
		data, status, err := h.fetchUpstream(r.Context(), asset, maxUpstreamAssetBytes)
		if err == nil {
			h.cacheLocalAsset(asset, data)
			w.Header().Set("Content-Type", assetContentType(asset))
			w.Header().Set("X-Content-Type-Options", "nosniff")
			http.ServeContent(w, r, asset, time.Time{}, bytes.NewReader(data))
			return
		}
		if status != http.StatusNotFound && status != 0 {
			writeAssetJSONError(w, http.StatusBadGateway, "upstream_error", "failed to fetch CLI release asset from upstream")
			return
		}
	}
	writeAssetJSONError(w, http.StatusNotFound, "not_found", "CLI release asset not available")
}

func (h *ConnectAssetsHandler) fetchUpstream(ctx context.Context, asset string, maxBytes int64) ([]byte, int, error) {
	target := h.releaseBaseURL + "/" + url.PathEscape(asset)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil) //nolint:gosec // G704: operator-configured CLIReleaseBaseURL validated in Config.Validate.
	if err != nil {
		return nil, 0, err
	}
	resp, err := h.httpClient.Do(req) //nolint:gosec // G107,G704: operator-configured CLIReleaseBaseURL validated in Config.Validate.
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("upstream status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	if int64(len(data)) > maxBytes {
		return nil, http.StatusBadGateway, errors.New("asset exceeds maximum size")
	}
	return data, http.StatusOK, nil
}

func (h *ConnectAssetsHandler) cacheLocalAsset(asset string, data []byte) {
	if h.assetsDir == "" || !isAllowedAssetName(asset) {
		return
	}
	h.cacheMu.Lock()
	defer h.cacheMu.Unlock()
	if err := os.MkdirAll(h.assetsDir, 0o750); err != nil {
		return
	}
	root, err := os.OpenRoot(h.assetsDir)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	tmp, err := os.CreateTemp(h.assetsDir, ".memoh-asset-*")
	if err != nil {
		return
	}
	tmpBase := filepath.Base(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = root.Remove(tmpBase)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = root.Remove(tmpBase)
		return
	}
	_ = root.Rename(tmpBase, asset)
}

func (h *ConnectAssetsHandler) resolveScriptOrigin(r *http.Request) string {
	if host := sanitizeHostHeader(r.Host); host != "" {
		scheme := "http"
		if r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https") {
			scheme = "https"
		}
		return scheme + "://" + host
	}
	if h.publicBaseURL != "" {
		return h.publicBaseURL
	}
	return "http://localhost:18080"
}

func sanitizeHostHeader(raw string) string {
	host := strings.TrimSpace(raw)
	if host == "" || strings.ContainsAny(host, " \t\r\n/\\@'\"`$;|&<>") {
		return ""
	}
	return host
}

func isAllowedAssetName(name string) bool {
	if name == "" || !validAssetNameRE.MatchString(name) || strings.Contains(name, "..") {
		return false
	}
	if name == checksumsAssetName {
		return true
	}
	return allowedMemohFileRE.MatchString(name)
}

func readLocalRegularFile(dir, name string, maxBytes int64) ([]byte, bool) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, false
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxBytes {
		return nil, false
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes {
		return nil, false
	}
	return data, true
}

func serveLocalAsset(w http.ResponseWriter, r *http.Request, dir, name string) bool {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	f, err := root.Open(name)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	w.Header().Set("Content-Type", assetContentType(name))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, name, info.ModTime(), f)
	return true
}

func computeLocalChecksums(dir string) ([]byte, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, false
	}
	defer func() { _ = root.Close() }()
	names := collectLocalAssetNames(root, entries)
	if len(names) == 0 {
		return nil, false
	}
	var buf bytes.Buffer
	for _, name := range names {
		if digest, ok := hashRootFile(root, name); ok {
			fmt.Fprintf(&buf, "%s  %s\n", digest, name)
		}
	}
	if buf.Len() == 0 {
		return nil, false
	}
	return buf.Bytes(), true
}

func collectLocalAssetNames(root *os.Root, entries []os.DirEntry) []string {
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if !allowedMemohFileRE.MatchString(name) {
			continue
		}
		if info, err := root.Lstat(name); err != nil || !info.Mode().IsRegular() {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func hashRootFile(root *os.Root, name string) (string, bool) {
	f, err := root.Open(name)
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", false
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

func writeChecksumsResponse(w http.ResponseWriter, data []byte) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set(httpkit.HeaderCacheControl, httpkit.CacheControlNoStore)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func writeAssetJSONError(w http.ResponseWriter, status int, code, message string) {
	payload, _ := json.Marshal(struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}{Error: code, Message: message})
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set(httpkit.HeaderCacheControl, httpkit.CacheControlNoStore)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(payload)
	_, _ = w.Write([]byte("\n"))
}

func assetContentType(name string) string {
	switch {
	case strings.HasSuffix(name, ".json"):
		return "application/json"
	case strings.HasSuffix(name, ".tar.gz"):
		return "application/gzip"
	case strings.HasSuffix(name, ".txt"):
		return "text/plain; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func psSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
