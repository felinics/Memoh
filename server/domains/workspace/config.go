package workspace

import (
	"errors"
	"net/url"
	"strings"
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
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return errors.New("workspace.cli_release_base_url: expected an http:// or https:// base URL without credentials or query parameters")
		}
	}
	return nil
}
