package clientdist

import (
	"context"
	"io"
	"net/http"
)

// FetchRelease downloads the flat latest.json manifest without following
// redirects and enforces strict JSON parsing, channel match, version, size,
// SHA-256 format, and flat artifact basename validation.
func FetchRelease(ctx context.Context, client *http.Client, baseURL, channel string) (ResolvedRelease, error) {
	base, err := NormalizeBaseURL(baseURL)
	if err != nil {
		return ResolvedRelease{}, err
	}
	manifestURL, err := ChannelURL(base, channel)
	if err != nil {
		return ResolvedRelease{}, err
	}
	safeClient := noRedirectClient(client, base)
	rawManifest, err := fetchBounded(ctx, safeClient, manifestURL, maxManifestBytes)
	if err != nil {
		return ResolvedRelease{}, err
	}
	manifest, err := ParseManifest(rawManifest)
	if err != nil {
		return ResolvedRelease{}, err
	}
	if manifest.Channel != channel {
		return ResolvedRelease{}, errChannelMismatch
	}
	return ResolvedRelease{
		BaseURL:  base,
		Manifest: manifest,
	}, nil
}

func noRedirectClient(client *http.Client, baseURL string) *http.Client {
	if client == nil {
		return httpClientForBase(baseURL)
	}
	cloned := *client
	cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &cloned
}

func fetchBounded(ctx context.Context, client *http.Client, rawURL string, maxBytes int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, errFetchFailed
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errFetchFailed
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, errFetchFailed
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes {
		return nil, errFetchFailed
	}
	return data, nil
}
