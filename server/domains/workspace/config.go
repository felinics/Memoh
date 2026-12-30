package workspace

import (
	"errors"
	"net/netip"
	"net/url"
	"strings"
	"unicode"
)

// Config defines workspace domain configuration.
type Config struct {
	MinimumClientRelease uint64 `json:"minimum_client_release,omitzero" doc:"Minimum release for user machine clients; zero disables upgrade requests"`
	CLIAssetsDir         string `json:"cli_assets_dir,omitzero" doc:"Optional directory containing memoh CLI binaries/archives and SHA256SUMS.txt served at /downloads/"`
	CLIReleaseBaseURL    string `json:"cli_release_base_url,omitzero" doc:"Optional upstream HTTP(S) base URL to fetch and cache missing memoh CLI release assets"`
}

// DefaultConfig returns workspace defaults.
func DefaultConfig() Config { return Config{} }

// Validate checks workspace configuration before startup.
func (c Config) Validate() error {
	if raw := strings.TrimSpace(c.CLIReleaseBaseURL); raw != "" {
		if !isAllowedReleaseBaseURL(raw) {
			return errors.New("workspace.cli_release_base_url: expected an https:// or loopback http:// base URL without credentials, query parameters, fragments, or control characters")
		}
	}
	return nil
}

func isAllowedReleaseBaseURL(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, "?#'\"\\") || strings.IndexFunc(raw, isDisallowedURLRune) != -1 {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || !hasCleanBaseURLParts(u) {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	return u.Scheme == "http" && isLoopbackHost(u.Hostname())
}

func hasCleanBaseURLParts(u *url.URL) bool {
	return u != nil && u.Opaque == "" && u.Host != "" && u.Hostname() != "" &&
		u.User == nil && !u.ForceQuery && u.RawQuery == "" && u.Fragment == ""
}

func isDisallowedURLRune(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsControl(r)
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Zone() == "" && addr.Unmap().IsLoopback()
}
