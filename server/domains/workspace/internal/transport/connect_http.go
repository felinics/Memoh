package transport

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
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

	upstreamCacheDirName       = ".cache"
	defaultBundledCLIAssetsDir = "/usr/share/memoh/cli-assets"

	maxUpstreamAssetBytes    = 256 << 20 // 256 MiB
	maxUpstreamChecksumBytes = 1 << 20   // 1 MiB
	maxVerifiedCacheEntries  = 64
	upstreamFetchTimeout     = 60 * time.Second

	headerContentType        = "Content-Type"
	headerContentTypeOptions = "X-Content-Type-Options"
	headerNoSniff            = "nosniff"
	msgChecksumsUnavailable  = "CLI release checksums not available"
	msgAssetUnavailable      = "CLI release asset not available"
)

var platformRE = regexp.MustCompile(`^(?:darwin|linux|windows)-(?:amd64|arm64)$`)

// ConnectAssetsConfig configures public one-line connect scripts and CLI download serving.
type ConnectAssetsConfig struct {
	AssetsDir      string
	ReleaseBaseURL string
	PublicBaseURL  string
	HTTPClient     *http.Client
}

type verifiedBundleKey struct {
	path           string
	size           int64
	modTimeUnixNS  int64
	expectedSHA256 string
}

// ConnectAssetsHandler serves the installation scripts, bundles, and signed client updates.
type ConnectAssetsHandler struct {
	assetsDir      string
	releaseBaseURL string
	publicBaseURL  string
	httpClient     *http.Client
	cacheMu        sync.Mutex
	verifiedMu     sync.Mutex
	verifiedCache  map[verifiedBundleKey]struct{}
}

// NewConnectAssetsHandler constructs the public connect script and CLI asset handler.
func NewConnectAssetsHandler(cfg ConnectAssetsConfig) *ConnectAssetsHandler {
	assetsDir := resolveDefaultAssetsDir(strings.TrimSpace(cfg.AssetsDir), defaultBundledCLIAssetsDir)
	return &ConnectAssetsHandler{
		assetsDir:      assetsDir,
		releaseBaseURL: strings.TrimRight(strings.TrimSpace(cfg.ReleaseBaseURL), "/"),
		publicBaseURL:  strings.TrimRight(strings.TrimSpace(cfg.PublicBaseURL), "/"),
		httpClient:     cloneNoRedirectClient(cfg.HTTPClient),
		verifiedCache:  make(map[verifiedBundleKey]struct{}),
	}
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
	if h.assetsDir == "" || !platformRE.MatchString(platform) || !serveLocalAsset(w, r, h.assetsDir, platform, "manifest.json") {
		http.NotFound(w, r)
	}
}

func (h *ConnectAssetsHandler) serveCore(w http.ResponseWriter, r *http.Request) {
	platform, release := r.PathValue("platform"), r.PathValue("release")
	name := "memoh-core"
	if strings.HasPrefix(platform, "windows-") {
		name += ".exe"
	}
	if _, ok := parsePositiveRelease(release); !ok || h.assetsDir == "" || !platformRE.MatchString(platform) || r.PathValue("core") != name {
		http.NotFound(w, r)
		return
	}
	if !serveLocalAsset(w, r, h.assetsDir, platform, "versions", release, name) {
		http.NotFound(w, r)
	}
}

func (h *ConnectAssetsHandler) serveUnixScript(w http.ResponseWriter, r *http.Request) {
	script := renderUnixConnectScript(h.resolveScriptOrigin(r))
	writePlainResponse(w, []byte(script))
}

func (h *ConnectAssetsHandler) serveWindowsScript(w http.ResponseWriter, r *http.Request) {
	script := renderWindowsConnectScript(h.resolveScriptOrigin(r))
	writePlainResponse(w, []byte(script))
}

func (h *ConnectAssetsHandler) serveDownload(w http.ResponseWriter, r *http.Request) {
	asset := r.PathValue("asset")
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
	idx, fromLocal, status, err := h.loadActiveChecksums(r.Context())
	if err != nil {
		if status == http.StatusBadGateway {
			writeAssetJSONError(w, http.StatusBadGateway, "upstream_error", "failed to fetch CLI checksums from release upstream")
			return
		}
		writeAssetJSONError(w, http.StatusNotFound, "not_found", msgChecksumsUnavailable)
		return
	}
	if fromLocal {
		idx = h.filterLocalChecksums(idx)
	}
	if idx.empty() {
		writeAssetJSONError(w, http.StatusNotFound, "not_found", msgChecksumsUnavailable)
		return
	}
	writePlainResponse(w, idx.format())
}

func (h *ConnectAssetsHandler) serveBinaryAsset(w http.ResponseWriter, r *http.Request, asset string) {
	bundle, ok := parseReleaseBundleAsset(asset)
	if !ok {
		writeAssetJSONError(w, http.StatusNotFound, "not_found", msgAssetUnavailable)
		return
	}
	idx, fromLocal, status, err := h.loadActiveChecksums(r.Context())
	if err != nil {
		if status == http.StatusBadGateway {
			writeAssetJSONError(w, http.StatusBadGateway, "upstream_error", "failed to fetch CLI checksums from release upstream")
			return
		}
		writeAssetJSONError(w, http.StatusNotFound, "not_found", msgAssetUnavailable)
		return
	}
	expectedDigest, ok := idx.digests[bundle.Name]
	if !ok {
		writeAssetJSONError(w, http.StatusNotFound, "not_found", msgAssetUnavailable)
		return
	}
	if fromLocal {
		h.serveLocalIndexedBundle(w, r, bundle, expectedDigest)
		return
	}
	if h.assetsDir != "" && h.serveCachedBundle(w, r, bundle, expectedDigest) {
		return
	}
	h.serveUpstreamBundle(w, r, bundle, expectedDigest, true)
}

func (h *ConnectAssetsHandler) serveLocalIndexedBundle(w http.ResponseWriter, r *http.Request, bundle releaseBundleAsset, expectedDigest string) {
	f, info, _, openErr := openLocalBundleFile(h.assetsDir, bundle)
	if openErr == nil {
		defer func() { _ = f.Close() }()
		if valErr := validateSignedBundleFile(f, bundle, expectedDigest); valErr != nil {
			writeAssetJSONError(w, http.StatusNotFound, "not_found", msgAssetUnavailable)
			return
		}
		serveOpenedAsset(w, r, bundle.Name, info.ModTime(), f)
		return
	}
	if !errors.Is(openErr, os.ErrNotExist) || h.releaseBaseURL == "" {
		writeAssetJSONError(w, http.StatusNotFound, "not_found", msgAssetUnavailable)
		return
	}
	h.serveUpstreamBundle(w, r, bundle, expectedDigest, false)
}

func (h *ConnectAssetsHandler) loadActiveChecksums(ctx context.Context) (checksumIndex, bool, int, error) {
	if h.assetsDir != "" {
		data, readErr := readLocalNoSymlinks(h.assetsDir, maxUpstreamChecksumBytes, checksumsAssetName)
		if readErr == nil {
			idx, parseErr := parseChecksumsManifest(data)
			if parseErr != nil {
				return checksumIndex{}, true, http.StatusNotFound, parseErr
			}
			return idx, true, http.StatusOK, nil
		}
		if !errors.Is(readErr, os.ErrNotExist) {
			return checksumIndex{}, true, http.StatusNotFound, readErr
		}
	}
	if h.releaseBaseURL == "" {
		return checksumIndex{}, false, http.StatusNotFound, os.ErrNotExist
	}
	data, status, fetchErr := h.fetchUpstream(ctx, maxUpstreamChecksumBytes, checksumsAssetName)
	if fetchErr != nil {
		if status == http.StatusNotFound {
			return checksumIndex{}, false, http.StatusNotFound, os.ErrNotExist
		}
		return checksumIndex{}, false, http.StatusBadGateway, fetchErr
	}
	idx, parseErr := parseChecksumsManifest(data)
	if parseErr != nil {
		return checksumIndex{}, false, http.StatusBadGateway, parseErr
	}
	return idx, false, http.StatusOK, nil
}

func (h *ConnectAssetsHandler) filterLocalChecksums(idx checksumIndex) checksumIndex {
	digests := make(map[string]string, len(idx.names))
	names := make([]string, 0, len(idx.names))
	for _, name := range idx.names {
		bundle, ok := parseReleaseBundleAsset(name)
		if !ok {
			continue
		}
		digest := idx.digests[name]
		if !h.localChecksumEntryAllowed(bundle, digest) {
			continue
		}
		digests[name] = digest
		names = append(names, name)
	}
	slices.Sort(names)
	return checksumIndex{digests: digests, names: names}
}

func (h *ConnectAssetsHandler) localChecksumEntryAllowed(bundle releaseBundleAsset, digest string) bool {
	f, info, relPath, openErr := openLocalBundleFile(h.assetsDir, bundle)
	if openErr != nil {
		return errors.Is(openErr, os.ErrNotExist) && h.releaseBaseURL != ""
	}
	defer func() { _ = f.Close() }()
	return h.verifyLocalBundleCached(f, info, relPath, bundle, digest)
}

func (h *ConnectAssetsHandler) verifyLocalBundleCached(f *os.File, info os.FileInfo, relPath string, bundle releaseBundleAsset, expectedDigest string) bool {
	key := verifiedBundleKey{
		path:           relPath,
		size:           info.Size(),
		modTimeUnixNS:  info.ModTime().UnixNano(),
		expectedSHA256: expectedDigest,
	}
	h.verifiedMu.Lock()
	_, cached := h.verifiedCache[key]
	h.verifiedMu.Unlock()
	if cached {
		return true
	}
	if err := validateSignedBundleFile(f, bundle, expectedDigest); err != nil {
		return false
	}
	h.verifiedMu.Lock()
	if len(h.verifiedCache) >= maxVerifiedCacheEntries {
		clear(h.verifiedCache)
	}
	h.verifiedCache[key] = struct{}{}
	h.verifiedMu.Unlock()
	return true
}

func (h *ConnectAssetsHandler) serveCachedBundle(w http.ResponseWriter, r *http.Request, bundle releaseBundleAsset, expectedDigest string) bool {
	cacheName := expectedDigest + "-" + bundle.Name
	f, info, err := openLocalRegularNoSymlinks(h.assetsDir, upstreamCacheDirName, cacheName)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	if valErr := validateSignedBundleFile(f, bundle, expectedDigest); valErr != nil {
		return false
	}
	serveOpenedAsset(w, r, bundle.Name, info.ModTime(), f)
	return true
}

func (h *ConnectAssetsHandler) serveUpstreamBundle(w http.ResponseWriter, r *http.Request, bundle releaseBundleAsset, expectedDigest string, useCache bool) {
	if h.releaseBaseURL == "" {
		writeAssetJSONError(w, http.StatusNotFound, "not_found", msgAssetUnavailable)
		return
	}
	data, status, err := h.fetchUpstreamBundle(r.Context(), bundle)
	if err != nil {
		if status == http.StatusNotFound {
			writeAssetJSONError(w, http.StatusNotFound, "not_found", msgAssetUnavailable)
			return
		}
		writeAssetJSONError(w, http.StatusBadGateway, "upstream_error", "failed to fetch CLI release asset from upstream")
		return
	}
	if valErr := validateSignedBundleArchive(bytes.NewReader(data), bundle, expectedDigest); valErr != nil {
		writeAssetJSONError(w, http.StatusBadGateway, "upstream_error", "CLI release asset failed verification")
		return
	}
	if useCache && h.assetsDir != "" {
		h.cacheUpstreamBundle(expectedDigest, bundle.Name, data)
	}
	serveOpenedAsset(w, r, bundle.Name, time.Time{}, bytes.NewReader(data))
}

func (h *ConnectAssetsHandler) fetchUpstreamBundle(ctx context.Context, bundle releaseBundleAsset) ([]byte, int, error) {
	data, status, err := h.fetchUpstream(ctx, maxUpstreamAssetBytes, bundle.Platform, bundle.Name)
	if err == nil || status != http.StatusNotFound {
		return data, status, err
	}
	return h.fetchUpstream(ctx, maxUpstreamAssetBytes, bundle.Name)
}

func (h *ConnectAssetsHandler) fetchUpstream(ctx context.Context, maxBytes int64, segments ...string) ([]byte, int, error) {
	target, err := buildUpstreamURL(h.releaseBaseURL, segments...)
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	resp, err := h.httpClient.Do(req)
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

func (h *ConnectAssetsHandler) cacheUpstreamBundle(digest, assetName string, data []byte) {
	if h.assetsDir == "" || digest == "" || !isSafeLocalSegment(digest+"-"+assetName) {
		return
	}
	h.cacheMu.Lock()
	defer h.cacheMu.Unlock()
	if err := os.MkdirAll(h.assetsDir, 0o750); err != nil {
		return
	}
	baseRoot, err := os.OpenRoot(h.assetsDir)
	if err != nil {
		return
	}
	defer func() { _ = baseRoot.Close() }()
	if mkErr := baseRoot.Mkdir(upstreamCacheDirName, 0o750); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
		return
	}
	cacheRoot, err := openSubdirNoSymlink(baseRoot, upstreamCacheDirName)
	if err != nil {
		return
	}
	defer func() { _ = cacheRoot.Close() }()
	writeCachedFileAtomic(cacheRoot, digest+"-"+assetName, data)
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

func cloneNoRedirectClient(src *http.Client) *http.Client {
	var client http.Client
	if src != nil {
		client = *src
	} else {
		client.Timeout = upstreamFetchTimeout
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &client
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

func writeCachedFileAtomic(cacheRoot *os.Root, targetName string, data []byte) {
	tmp, err := os.CreateTemp(cacheRoot.Name(), ".memoh-bundle-*")
	if err != nil {
		return
	}
	tmpBase := filepath.Base(tmp.Name())
	if _, writeErr := tmp.Write(data); writeErr != nil {
		_ = tmp.Close()
		_ = cacheRoot.Remove(tmpBase)
		return
	}
	if closeErr := tmp.Close(); closeErr != nil {
		_ = cacheRoot.Remove(tmpBase)
		return
	}
	if renameErr := cacheRoot.Rename(tmpBase, targetName); renameErr != nil {
		_ = cacheRoot.Remove(tmpBase)
	}
}

func sanitizeHostHeader(raw string) string {
	host := strings.TrimSpace(raw)
	if host == "" || strings.ContainsAny(host, " \t\r\n/\\@'\"`$;|&<>") {
		return ""
	}
	return host
}

func isAllowedAssetName(name string) bool {
	if name == checksumsAssetName {
		return true
	}
	_, ok := parseReleaseBundleAsset(name)
	return ok
}

func serveLocalAsset(w http.ResponseWriter, r *http.Request, dir string, parts ...string) bool {
	f, info, err := openLocalRegularNoSymlinks(dir, parts...)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	serveOpenedAsset(w, r, parts[len(parts)-1], info.ModTime(), f)
	return true
}

func serveOpenedAsset(w http.ResponseWriter, r *http.Request, name string, modTime time.Time, content io.ReadSeeker) {
	w.Header().Set(headerContentType, assetContentType(name))
	w.Header().Set(headerContentTypeOptions, headerNoSniff)
	http.ServeContent(w, r, name, modTime, content)
}

func writePlainResponse(w http.ResponseWriter, data []byte) {
	w.Header().Set(headerContentType, "text/plain; charset=utf-8")
	w.Header().Set(httpkit.HeaderCacheControl, httpkit.CacheControlNoStore)
	w.Header().Set(headerContentTypeOptions, headerNoSniff)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func writeAssetJSONError(w http.ResponseWriter, status int, code, message string) {
	payload, _ := json.Marshal(struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}{Error: code, Message: message})
	w.Header().Set(headerContentType, "application/json; charset=utf-8")
	w.Header().Set(httpkit.HeaderCacheControl, httpkit.CacheControlNoStore)
	w.Header().Set(headerContentTypeOptions, headerNoSniff)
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
