package public

import (
	"regexp"

	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// Built-in tenant membership roles.
const (
	// RoleOwner grants full tenant ownership, deletion, and transfer rights.
	RoleOwner Role = "OWNER"
	// RoleAdmin grants administrative tenant and member management rights.
	RoleAdmin Role = "ADMIN"
	// RoleMember grants standard non-administrative tenant participation rights.
	RoleMember Role = "MEMBER"

	// IAM capability permissions enforced at RPC boundaries via kernel/rpckit.

	// PermSelfRead authorizes account-scoped self profile and tenant-membership reads.
	PermSelfRead authctx.Permission = authctx.SelfRead
	// PermTenantRead authorizes reading tenant settings and metadata.
	PermTenantRead authctx.Permission = "iam:tenant:read"
	// PermTenantWrite authorizes updating tenant profile and settings.
	PermTenantWrite authctx.Permission = "iam:tenant:write"
	// PermMemberRead authorizes viewing tenant members and invitations.
	PermMemberRead authctx.Permission = "iam:member:read"
	// PermMemberWrite authorizes inviting, removing, and editing non-owner members.
	PermMemberWrite authctx.Permission = "iam:member:write"
	// PermMemberManage authorizes elevated member role changes.
	PermMemberManage authctx.Permission = "iam:member:manage"
	// PermInvitationManage authorizes creating and revoking tenant invitations.
	PermInvitationManage authctx.Permission = "iam:invitation:manage"
	// PermTenantDelete authorizes scheduling or executing tenant deletion.
	PermTenantDelete authctx.Permission = "iam:tenant:delete"
	// PermTenantTransfer authorizes transferring tenant ownership to another member.
	PermTenantTransfer authctx.Permission = "iam:tenant:transfer"
	// PermTenantKeyManage authorizes issuing and revoking tenant API keys.
	PermTenantKeyManage authctx.Permission = "iam:tenant_key:manage"
)

var rolePattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{1,63}$`)

// MemberAccess describes a member's live role, not a session or a key's scopes.
// A suspended user retains a role for administration but cannot act.
type MemberAccess struct {
	// Active reports a live member of a visible tenant.
	Active bool
	// Owner reports whether the current policy recognizes the tenant owner.
	Owner bool
	// Permissions is the role ceiling, not authority to use a specific resource.
	Permissions []authctx.Permission
}

// Role represents a user's membership tier within a Tenant.
type Role string

// Valid reports whether r matches the open-set canonical uppercase tenant role format.
func (r Role) Valid() bool {
	return rolePattern.MatchString(string(r))
}

// PermissionsForRole resolves abstract capabilities granted to a built-in tenant Role.
func PermissionsForRole(role Role) []authctx.Permission {
	switch role {
	case RoleOwner:
		return append(PermissionsForRole(RoleAdmin), PermTenantDelete, PermTenantTransfer)
	case RoleAdmin:
		return []authctx.Permission{
			PermTenantRead,
			PermTenantWrite,
			PermMemberRead,
			PermMemberWrite,
			PermMemberManage,
			PermInvitationManage,
			PermTenantKeyManage,
		}
	case RoleMember:
		return []authctx.Permission{
			PermTenantRead,
			PermMemberRead,
		}
	default:
		return nil
	}
}
