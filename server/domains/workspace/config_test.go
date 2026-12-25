package workspace_test

import (
	"testing"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace"
	"github.com/felinics/memoh/v2/server/kernel/flags"
)

func TestStandaloneWorkspaceReleaseIsTenantScoped(t *testing.T) {
	first, second, other := iampub.NewTenantID(), iampub.NewTenantID(), iampub.NewTenantID()
	cfg := workspace.Config{EnabledTenantIDs: []string{first.String(), second.String()}}
	releases, err := cfg.StandaloneReleases()
	if err != nil {
		t.Fatal(err)
	}
	store := flags.NewStore(nil, releases)
	for _, tenant := range []iampub.TenantID{first, second, other} {
		if got := store.IsReleaseEnabled(t.Context(), "workspace.enabled", tenant.UUID(), false); got != (tenant != other) {
			t.Fatalf("unexpected workspace rollout for %s: %v", tenant, got)
		}
	}
	cfg.EnabledTenantIDs = append(cfg.EnabledTenantIDs, other.UUID().String())
	if partial, err := cfg.StandaloneReleases(); err == nil || len(partial) != 0 {
		t.Fatal("a non-tenant identifier must invalidate the entire list")
	}
}

func TestConfigDefaultAndValidate(t *testing.T) {
	if err := workspace.DefaultConfig().Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate(): %v", err)
	}
}
