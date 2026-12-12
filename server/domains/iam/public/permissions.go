package public

import (
	"regexp"

	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// Built-in team membership roles.
const (
	// RoleOwner grants full team ownership, deletion, and transfer rights.
	RoleOwner Role = "OWNER"
	// RoleAdmin grants administrative team and member management rights.
	RoleAdmin Role = "ADMIN"
	// RoleMember grants standard non-administrative team participation rights.
	RoleMember Role = "MEMBER"

	// IAM capability permissions enforced at RPC boundaries via kernel/rpckit.

	// PermSelfRead authorizes account-scoped self profile and team-membership reads.
	PermSelfRead authctx.Permission = authctx.SelfRead
	// PermTeamRead authorizes reading team settings and metadata.
	PermTeamRead authctx.Permission = "iam:team:read"
	// PermTeamWrite authorizes updating team profile and settings.
	PermTeamWrite authctx.Permission = "iam:team:write"
	// PermMemberRead authorizes viewing team members and invitations.
	PermMemberRead authctx.Permission = "iam:member:read"
	// PermMemberWrite authorizes inviting, removing, and editing non-owner members.
	PermMemberWrite authctx.Permission = "iam:member:write"
	// PermMemberManage authorizes elevated member role changes.
	PermMemberManage authctx.Permission = "iam:member:manage"
	// PermInvitationManage authorizes creating and revoking team invitations.
	PermInvitationManage authctx.Permission = "iam:invitation:manage"
	// PermTeamDelete authorizes scheduling or executing team deletion.
	PermTeamDelete authctx.Permission = "iam:team:delete"
	// PermTeamTransfer authorizes transferring team ownership to another member.
	PermTeamTransfer authctx.Permission = "iam:team:transfer"
	// PermTeamKeyManage authorizes issuing and revoking team API keys.
	PermTeamKeyManage authctx.Permission = "iam:team_key:manage"
)

var rolePattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{1,63}$`)

// Role represents a user's membership tier within a Team.
type Role string

// Valid reports whether r matches the open-set canonical uppercase team role format.
func (r Role) Valid() bool {
	return rolePattern.MatchString(string(r))
}

// PermissionsForRole resolves abstract capabilities granted to a built-in team Role.
func PermissionsForRole(role Role) []authctx.Permission {
	switch role {
	case RoleOwner:
		return append(PermissionsForRole(RoleAdmin), PermTeamDelete, PermTeamTransfer)
	case RoleAdmin:
		return []authctx.Permission{
			PermTeamRead,
			PermTeamWrite,
			PermMemberRead,
			PermMemberWrite,
			PermMemberManage,
			PermInvitationManage,
			PermTeamKeyManage,
		}
	case RoleMember:
		return []authctx.Permission{
			PermTeamRead,
			PermMemberRead,
		}
	default:
		return nil
	}
}
