package workspace

import (
	"fmt"
	"strings"

	"github.com/felinics/memoh/v2/cli/clientdist"
)

// Config defines workspace domain configuration.
type Config struct {
	MinimumClientRelease  uint64 `json:"minimum_client_release,omitzero" doc:"Minimum release for user machine clients; zero disables upgrade requests"`
	ClientDownloadBaseURL string `json:"client_download_base_url" yaml:"client_download_base_url" doc:"HTTPS base URL for native client installers and releases (loopback HTTP allowed for local dev)"`
}

// DefaultConfig returns workspace defaults.
func DefaultConfig() Config { return Config{} }

// Validate checks workspace configuration before startup.
func (c Config) Validate() error {
	raw := strings.TrimSpace(c.ClientDownloadBaseURL)
	if raw == "" {
		return nil
	}
	if _, err := clientdist.NormalizeBaseURL(raw); err != nil {
		return fmt.Errorf("workspace.client_download_base_url: %w", err)
	}
	return nil
}
