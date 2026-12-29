package workspace

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/kernel/flags"
)

// Config defines workspace domain configuration.
type Config struct {
	EnabledTenantIDs     []string `json:"enabled_tenant_ids,omitzero" doc:"Tenant IDs allowed to use workspaces on a standalone server; empty disables access"`
	MinimumClientRelease uint64   `json:"minimum_client_release,omitzero" doc:"Minimum release for user machine clients; zero disables upgrade requests"`
	CLIAssetsDir         string   `json:"cli_assets_dir,omitzero" doc:"Optional directory containing memoh CLI binaries/archives and SHA256SUMS.txt served at /downloads/"`
	CLIReleaseBaseURL    string   `json:"cli_release_base_url,omitzero" doc:"Optional upstream HTTP(S) base URL to fetch and cache missing memoh CLI release assets"`
}

// DefaultConfig returns workspace defaults.
func DefaultConfig() Config { return Config{} }

// Validate checks workspace configuration before startup.
func (c Config) Validate() error {
	if _, err := c.StandaloneReleases(); err != nil {
		return err
	}
	if raw := strings.TrimSpace(c.CLIReleaseBaseURL); raw != "" {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return errors.New("workspace.cli_release_base_url: expected an http:// or https:// base URL without credentials or query parameters")
		}
	}
	return nil
}

// StandaloneReleases uses the same tenant flag as hosted deployments, with no
// percentage rollout. An empty configuration leaves the disabled default intact.
func (c Config) StandaloneReleases() ([]flags.ReleaseRule, error) {
	if len(c.EnabledTenantIDs) == 0 {
		return nil, nil
	}
	rule := flags.ReleaseRule{Key: shared.FlagEnabled, Scope: flags.ScopeTenant, Enabled: true}
	for i, raw := range c.EnabledTenantIDs {
		id, err := iampub.ParseTenantID(raw)
		if err != nil {
			return nil, fmt.Errorf("workspace.enabled_tenant_ids[%d]: expected a tenant ID", i)
		}
		rule.AllowTenantIDs = append(rule.AllowTenantIDs, id.UUID())
	}
	return []flags.ReleaseRule{rule}, nil
}
