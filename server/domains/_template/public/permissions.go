package public

import "github.com/felinics/memoh/v2/server/kernel/authctx"

// Domain route permissions registered with kernel/httpkit.
const (
	// PermRead authorizes read operations in the template domain.
	PermRead authctx.Permission = "template:read"
	// PermWrite authorizes mutating operations in the template domain.
	PermWrite authctx.Permission = "template:write"
)

// DefaultOwnerPermissions lists the template capabilities granted to a tenant OWNER or ADMIN.
func DefaultOwnerPermissions() []authctx.Permission {
	return []authctx.Permission{PermRead, PermWrite}
}
