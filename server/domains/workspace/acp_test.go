package workspace

import (
	"context"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

// TestCollectACPEnvironmentsRespectsSupportsACPWhenLinkIsNil verifies that on a
// split RoleBusinessAPI host (m.link == nil), an online workspace whose remote
// snapshot advertises SupportsACP=false is reported as Online=true, SupportsACP=false
// rather than degrading SupportsACP to Online.
func TestCollectACPEnvironmentsRespectsSupportsACPWhenLinkIsNil(t *testing.T) {
	t.Parallel()
	tenantID := uuid.NewV7()
	wsWithACP := public.NewWorkspaceID()
	wsWithoutACP := public.NewWorkspaceID()
	wsOffline := public.NewWorkspaceID()

	mod := &Module{} // m.link == nil mirrors split RoleBusinessAPI
	makeInfo := func(id public.WorkspaceID, name string, avail public.Availability, supportsACP bool) domain.WorkspaceInfo {
		var info domain.WorkspaceInfo
		info.ID = id
		info.TenantID = tenantID
		info.Name = name
		info.Lifecycle = domain.Registered
		info.Environment = public.EnvironmentInfo{Availability: avail}
		info.SupportsACP = supportsACP
		return info
	}
	envs, err := mod.collectACPEnvironments(t.Context(), func(_ context.Context, _ string) (pagination.PageResult[domain.WorkspaceInfo], error) {
		return pagination.PageResult[domain.WorkspaceInfo]{
			Items: []domain.WorkspaceInfo{
				makeInfo(wsWithACP, "acp-yes", public.Online, true),
				makeInfo(wsWithoutACP, "acp-no", public.Online, false),
				makeInfo(wsOffline, "offline", public.Offline, true), // stale flag must never make an offline workspace claim SupportsACP
			},
		}, nil
	})
	if err != nil {
		t.Fatalf("collectACPEnvironments: %v", err)
	}
	if len(envs) != 3 {
		t.Fatalf("got %d envs, want 3", len(envs))
	}
	if !envs[0].Online || !envs[0].SupportsACP {
		t.Fatalf("acp-yes = %+v, want Online=true SupportsACP=true", envs[0])
	}
	if !envs[1].Online || envs[1].SupportsACP {
		t.Fatalf("acp-no = %+v, want Online=true SupportsACP=false", envs[1])
	}
	if envs[2].Online || envs[2].SupportsACP {
		t.Fatalf("offline = %+v, want Online=false SupportsACP=false", envs[2])
	}
}
