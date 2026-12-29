package public

import "github.com/felinics/memoh/v2/server/kernel/authctx"

const (
	// PermUse is the common tenant scope for workspace operations.
	PermUse authctx.Permission = "workspace:use"
	// PermManage authorizes creating, managing, and transferring tenant-scoped workspaces.
	PermManage authctx.Permission = "workspace:manage"
	// PermConnect is held exclusively by a daemon's workspace credential.
	PermConnect authctx.Permission = "workspace:connect"
	// PermTool is held exclusively by a terminal's restricted tool credential.
	PermTool authctx.Permission = "workspace:tool"
)
