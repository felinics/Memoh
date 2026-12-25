package public

import "github.com/felinics/memoh/v2/server/kernel/authctx"

const (
	// PermTeam provides the default scope for team workspaces.
	PermTeam authctx.Permission = "workspace:team"
	// PermRead opens a workspace and reads files within the target's policy.
	PermRead authctx.Permission = "workspace:read"
	// PermWrite permits changes through the file service.
	PermWrite authctx.Permission = "workspace:write"
	// PermExecute covers process control, results, output and PTY access.
	// Commands can modify files independently of file service permissions.
	PermExecute authctx.Permission = "workspace:execute"
	// PermManage permits registration, grant and credential management within scope.
	PermManage authctx.Permission = "workspace:manage"
	// PermConnect is held exclusively by a daemon's workspace credential.
	PermConnect authctx.Permission = "workspace:connect"
)

// DefaultOwnerPermissions grants workspace access to tenant owners and admins.
func DefaultOwnerPermissions() []authctx.Permission {
	return []authctx.Permission{PermRead, PermWrite, PermExecute, PermManage, PermTeam}
}
