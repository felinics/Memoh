package workspace

import (
	"errors"
	"fmt"
	"strings"

	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/pairing"
)

// Config defines workspace domain configuration.
type Config struct {
	PortalApprovalRolloutMode      string `json:"portal_approval_rollout_mode" yaml:"portal_approval_rollout_mode" doc:"Portal issuance mode: pre_cutover_legacy, portal_enabled or portal_paused"`
	PortalApprovalMinClientVersion string `json:"portal_approval_min_client_version" yaml:"portal_approval_min_client_version" doc:"First release supporting portal approval; empty disables portal issuance"`
	MinimumClientRelease           uint64 `json:"minimum_client_release,omitzero" doc:"Minimum release for user machine clients; zero disables upgrade requests"`
	ClientDownloadBaseURL          string `json:"client_download_base_url" yaml:"client_download_base_url" doc:"HTTPS base URL for native client installers and releases (loopback HTTP allowed for local dev)"`
}

// DefaultConfig returns workspace defaults.
func DefaultConfig() Config { return Config{PortalApprovalRolloutMode: pairing.PreCutoverLegacy} }

// Validate checks workspace configuration before startup.
func (c Config) Validate() error {
	switch c.PortalApprovalRolloutMode {
	case "", pairing.PreCutoverLegacy, pairing.PortalEnabled, pairing.PortalPaused:
	default:
		return errors.New("workspace.portal_approval_rollout_mode: invalid mode")
	}
	raw := strings.TrimSpace(c.ClientDownloadBaseURL)
	if raw == "" {
		return nil
	}
	if _, err := clientdist.NormalizeBaseURL(raw); err != nil {
		return fmt.Errorf("workspace.client_download_base_url: %w", err)
	}
	return nil
}
