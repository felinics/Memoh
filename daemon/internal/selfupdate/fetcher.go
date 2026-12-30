package selfupdate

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
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/trustedpath"
)

const (
	// CheckTimeout bounds one release manifest check.
	CheckTimeout = 30 * time.Second
	// DownloadTimeout bounds one native binary download.
	DownloadTimeout = 10 * time.Minute

	maxBinaryBytes = 256 << 20
)

// Fetcher retrieves and validates the active release metadata over HTTPS.
type Fetcher func(ctx context.Context, inst Installation) (clientdist.ResolvedRelease, error)

// Downloader streams the platform binary into dstPath and returns its size and SHA-256 hex digest.
type Downloader func(ctx context.Context, rel clientdist.ResolvedRelease, platform, dstPath string) (int64, string, error)

// Verifier checks a native executable on disk against expected SemVer and client release number.
type Verifier func(ctx context.Context, binaryPath, expectedVersion string, expectedRelease uint64) error

type versionJSONOutput struct {
	Name          string `json:"name"`
	Version       string `json:"version"`
	ClientRelease string `json:"client_release"`
}

// DefaultFetcher returns a Fetcher backed by clientdist.FetchRelease with redirects disabled.
func DefaultFetcher(client *http.Client) Fetcher {
	return func(ctx context.Context, inst Installation) (clientdist.ResolvedRelease, error) {
		qctx, cancel := context.WithTimeout(ctx, CheckTimeout)
		defer cancel()
		return clientdist.FetchRelease(qctx, client, inst.BaseURL)
	}
}

// DefaultDownloader returns a Downloader that streams directly over HTTPS without redirects
// and enforces exact manifest byte size and SHA-256 verification before committing dstPath.
func DefaultDownloader(client *http.Client) Downloader {
	return func(ctx context.Context, rel clientdist.ResolvedRelease, platform, dstPath string) (int64, string, error) {
		return downloadVerifiedBinary(ctx, client, rel, platform, dstPath)
	}
}

// DefaultVerifier checks that binaryPath is a trusted executable whose `version --json`
// output matches the expected product, SemVer, and encoded client release.
func DefaultVerifier(ctx context.Context, binaryPath, expectedVersion string, expectedRelease uint64) error {
	if _, wantRel, err := clientdist.ValidateVersion(expectedVersion); err != nil || wantRel != expectedRelease {
		return errors.New(ErrCodeValidationFailed)
	}
	if !trustedpath.TrustedFile(binaryPath, true) {
		return errors.New(ErrCodeValidationFailed)
	}
	vctx, cancel := context.WithTimeout(ctx, CheckTimeout)
	defer cancel()
	out, err := runNativeVersionJSON(vctx, binaryPath)
	if err != nil {
		return errors.New(ErrCodeValidationFailed)
	}
	var parsed versionJSONOutput
	if err := json.Unmarshal(bytes.TrimSpace(out), &parsed); err != nil {
		return errors.New(ErrCodeValidationFailed)
	}
	if parsed.Name != clientdist.ProductName || parsed.Version != expectedVersion ||
		parsed.ClientRelease != strconv.FormatUint(expectedRelease, 10) {
		return errors.New(ErrCodeValidationFailed)
	}
	return nil
}

// ResolveLatest fetches the active release from inst.BaseURL and validates
// manifest metadata, version/channel/client_release consistency, and origin.
func ResolveLatest(ctx context.Context, inst Installation, fetch Fetcher) (clientdist.ResolvedRelease, uint64, error) {
	if inst.BaseURL == "" || fetch == nil {
		return clientdist.ResolvedRelease{}, 0, errors.New(ErrCodeCheckFailed)
	}
	rel, err := fetch(ctx, inst)
	if err != nil {
		return clientdist.ResolvedRelease{}, 0, fmt.Errorf("%s: %w", ErrCodeCheckFailed, err)
	}
	if rel.Manifest.Schema != clientdist.SchemaVersion || rel.Manifest.Product != clientdist.ProductName {
		return clientdist.ResolvedRelease{}, 0, errors.New(ErrCodeCheckFailed)
	}
	channel, releaseNum, err := clientdist.ValidateVersion(rel.Manifest.Version)
	if err != nil || rel.Manifest.Channel != channel || rel.Manifest.ClientRelease != strconv.FormatUint(releaseNum, 10) {
		return clientdist.ResolvedRelease{}, 0, errors.New(ErrCodeCheckFailed)
	}
	if rel.BaseURL != "" {
		wantBase, bErr := clientdist.NormalizeBaseURL(inst.BaseURL)
		gotBase, gErr := clientdist.NormalizeBaseURL(rel.BaseURL)
		if bErr != nil || gErr != nil || gotBase != wantBase {
			return clientdist.ResolvedRelease{}, 0, errors.New(ErrCodeCheckFailed)
		}
	}
	return rel, releaseNum, nil
}

func downloadVerifiedBinary(ctx context.Context, client *http.Client, rel clientdist.ResolvedRelease, platform, dstPath string) (int64, string, error) {
	art, dlURL, err := resolveArtifactDownload(rel, platform)
	if err != nil {
		return 0, "", err
	}
	dctx, cancel := context.WithTimeout(ctx, DownloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(dctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return 0, "", errors.New(ErrCodeDownloadFailed)
	}
	safeClient := downloadHTTPClient(client, rel.BaseURL)
	resp, err := safeClient.Do(req)
	if err != nil {
		return 0, "", errors.New(ErrCodeDownloadFailed)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 0, "", errors.New(ErrCodeDownloadFailed)
	}
	return streamVerifiedFile(resp.Body, dstPath, art)
}

func resolveArtifactDownload(rel clientdist.ResolvedRelease, platform string) (clientdist.Artifact, string, error) {
	wantBin, ok := clientdist.ExpectedBinaryName(platform)
	if !ok {
		return clientdist.Artifact{}, "", errors.New(ErrCodeDownloadFailed)
	}
	art, exists := rel.Manifest.Artifacts[platform]
	if !exists || art.Size <= 0 || art.Size > maxBinaryBytes || !clientdist.ValidateSHA256Hex(art.SHA256) {
		return clientdist.Artifact{}, "", errors.New(ErrCodeDownloadFailed)
	}
	dlURL, err := clientdist.ReleaseURL(rel.BaseURL, rel.Manifest.Version, platform+"/"+wantBin)
	if err != nil {
		return clientdist.Artifact{}, "", errors.New(ErrCodeDownloadFailed)
	}
	if slash := strings.LastIndex(dlURL, "/"); slash < 0 || art.File != dlURL[slash+1:] {
		return clientdist.Artifact{}, "", errors.New(ErrCodeDownloadFailed)
	}
	return art, dlURL, nil
}

func downloadHTTPClient(client *http.Client, baseURL string) *http.Client {
	if client == nil {
		return &http.Client{
			Transport: clikit.NewTransport(baseURL),
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	cloned := *client
	cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &cloned
}

func streamVerifiedFile(body io.Reader, dstPath string, art clientdist.Artifact) (int64, string, error) {
	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700) //nolint:gosec // G304: private sibling temp path in verified install directory.
	if err != nil {
		return 0, "", errors.New(ErrCodeDownloadFailed)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(dstPath)
		}
	}()
	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(out, hasher), io.LimitReader(body, art.Size+1))
	if copyErr == nil {
		copyErr = setExecMode(out)
	}
	if copyErr == nil {
		copyErr = out.Sync()
	}
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil || written != art.Size {
		return 0, "", errors.New(ErrCodeDownloadFailed)
	}
	digest := hex.EncodeToString(hasher.Sum(nil))
	if digest != art.SHA256 {
		return 0, "", errors.New(ErrCodeDownloadFailed)
	}
	cleanup = false
	syncParentDir(dstPath)
	return written, digest, nil
}
