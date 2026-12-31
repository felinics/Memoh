//go:build linux || darwin

package e2e_test

import (
	"testing"

	"github.com/felinics/memoh/v2/server/e2e/harness"
)

func TestAgentCliE2EManaged(t *testing.T) {
	api, connector, start := workspaceOperationHosts(t)
	admin := api.NewBrowser(t)
	owner := registerPasswordUser(t, admin, "cli-owner@example.com", selfHostInitialPassword, "Owner", "")
	tenant := owner.GetActiveTenantId()
	member, user := inviteWorkspaceMember(t, api, admin, tenant, "cli-member")
	link := harness.NewAgentCLILink(t, connector.Servers.Public.Handler)
	machine := *connector
	machine.Public = link.Server
	bin := buildWorkspaceBinary(t, "./cli/memoh")
	target, project := workspaceOperationMachine(t, api, &machine, admin, tenant, bin, "cli-target", false)
	start(false, false)
	link.CheckManagedAgentCLI(t, admin, member, user.String(), connector.Public, tenant, target, project, harness.BuildAgentCLIs(t, "../.."))
}
