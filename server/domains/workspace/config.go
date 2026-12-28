package workspace

import (
	"fmt"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/kernel/flags"
)

// Config defines workspace domain configuration.
type Config struct {
	EnabledTenantIDs     []string `json:"enabled_tenant_ids,omitzero" doc:"Tenant IDs allowed to use workspaces on a standalone server; empty disables access"`
	MinimumClientRelease uint64   `json:"minimum_client_release,omitzero" doc:"Minimum release for user machine clients; zero disables upgrade requests"`
}

// DefaultConfig returns workspace defaults.
func DefaultConfig() Config { return Config{} }

// Validate checks workspace configuration before startup.
func (c Config) Validate() error {
	_, err := c.StandaloneReleases()
	return err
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
