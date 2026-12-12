package shared

import (
	"context"
	"fmt"
	"slices"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// Policy wraps IAM's SPI-driven open-set team role registry, account permissions,
// suspended-team lifeline permissions, and active credential environment.
type Policy struct {
	TeamRoles             *iamspi.TeamRolePolicy
	AccountPermissions    []authctx.Permission
	SuspendedLifeline     []authctx.Permission
	CredentialEnvironment string
}

// NewPolicy builds an IAM authorization Policy from built-in OSS defaults merged with optional SPI PermissionContributors.
func NewPolicy(contributors []iamspi.PermissionContributor, credEnv string) *Policy {
	if credEnv == "" {
		credEnv = public.EnvLive
	}
	merged := iamspi.MergePermissionContributors(contributors...)
	teamPolicy := buildTeamRolePolicy(merged)
	var extraAccount, extraLifeline []authctx.Permission
	if merged != nil {
		extraAccount = merged.ExtraAccountPermissions()
		extraLifeline = merged.SuspendedLifelinePermissions()
	}
	return &Policy{
		TeamRoles:             teamPolicy,
		AccountPermissions:    appendUniquePermissions([]authctx.Permission{authctx.SelfRead}, extraAccount),
		SuspendedLifeline:     appendUniquePermissions([]authctx.Permission{public.PermTeamRead, authctx.SelfRead}, extraLifeline),
		CredentialEnvironment: credEnv,
	}
}

func buildTeamRolePolicy(merged iamspi.PermissionContributor) *iamspi.TeamRolePolicy {
	teamPolicy, err := iamspi.NewTeamRolePolicy(
		iamspi.TeamRoleSpec{Role: public.RoleOwner, Permissions: public.PermissionsForRole(public.RoleOwner), IsOwner: true},
		iamspi.TeamRoleSpec{Role: public.RoleAdmin, Permissions: public.PermissionsForRole(public.RoleAdmin)},
		iamspi.TeamRoleSpec{Role: public.RoleMember, Permissions: public.PermissionsForRole(public.RoleMember)},
	)
	if err != nil {
		panic(fmt.Sprintf("iam: init built-in team role policy: %v", err))
	}
	if merged == nil {
		return teamPolicy
	}
	for _, role := range []public.Role{public.RoleOwner, public.RoleAdmin, public.RoleMember} {
		if extra := merged.ExtraTeamPermissions(role); len(extra) > 0 {
			if grantErr := teamPolicy.GrantPermissions(role, extra...); grantErr != nil {
				panic(fmt.Sprintf("iam: grant extra team permissions for role %q: %v", role, grantErr))
			}
		}
	}
	return teamPolicy
}

func appendUniquePermissions(base, extra []authctx.Permission) []authctx.Permission {
	out := slices.Clone(base)
	for _, p := range extra {
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// ResolveAdmissionPolicy evaluates the effective customer signup admission policy inside an open transaction r,
// delegating to hook when wired or returning fallback directly.
func ResolveAdmissionPolicy(
	ctx context.Context,
	r db.GlobalReader,
	hook iamspi.SignupAdmissionHook,
	fallback public.AdmissionPolicy,
) (public.AdmissionPolicy, error) {
	if hook == nil {
		return fallback, nil
	}
	return hook.EffectivePolicyTx(ctx, r, fallback)
}

// RolePermissions returns all permissions granted to team role (OSS + SPI extensions).
func (p *Policy) RolePermissions(role public.Role) []authctx.Permission {
	if p != nil && p.TeamRoles != nil {
		return p.TeamRoles.Permissions(role)
	}
	return public.PermissionsForRole(role)
}

// ValidTeamRole reports whether role is registered in the team role policy.
func (p *Policy) ValidTeamRole(role public.Role) bool {
	if p != nil && p.TeamRoles != nil {
		return p.TeamRoles.Valid(role)
	}
	return role.Valid()
}

// IsOwnerRole reports whether role holds ownership semantics.
func (p *Policy) IsOwnerRole(role public.Role) bool {
	if p != nil && p.TeamRoles != nil {
		return p.TeamRoles.IsOwnerRole(role)
	}
	return role == public.RoleOwner
}

// OwnerRoles returns all registered team roles that hold ownership semantics (always including OWNER).
func (p *Policy) OwnerRoles() []string {
	if p == nil || p.TeamRoles == nil {
		return []string{string(public.RoleOwner)}
	}
	var out []string
	for _, spec := range p.TeamRoles.List() {
		if spec.IsOwner {
			out = append(out, string(spec.Role))
		}
	}
	if len(out) == 0 {
		return []string{string(public.RoleOwner)}
	}
	return out
}

// ValidOrdinaryTeamRole reports whether role is assignable via normal membership/invitation flows.
func (p *Policy) ValidOrdinaryTeamRole(role public.Role) bool {
	return p.ValidTeamRole(role) && !p.IsOwnerRole(role)
}

// AccountPerms returns a cloned slice of baseline account-scoped permissions (SelfRead + extensions).
func (p *Policy) AccountPerms() []authctx.Permission {
	if p == nil || len(p.AccountPermissions) == 0 {
		return []authctx.Permission{authctx.SelfRead}
	}
	return slices.Clone(p.AccountPermissions)
}

// FilterSuspendedLifeline keeps only permissions permitted while a team is SUSPENDED.
func (p *Policy) FilterSuspendedLifeline(perms []authctx.Permission) []authctx.Permission {
	var out []authctx.Permission
	for _, perm := range perms {
		if p.isLifeline(perm) {
			out = append(out, perm)
		}
	}
	return out
}

// CheckMachinePermUpperBound enforces that machine credentials (PAT / TeamAPIKey) never exceed
// the scoped permissions embedded in their AuthContext (defense-in-depth).
func (p *Policy) CheckMachinePermUpperBound(ctx context.Context, perm authctx.Permission) error {
	ac, ok := authctx.FromContext(ctx)
	if !ok {
		return nil
	}
	if ac.CredentialKind == authctx.CredentialPAT || ac.CredentialKind == authctx.CredentialTeamAPIKey {
		if !slices.Contains(ac.Permissions, perm) {
			return domain.TeamForbidden()
		}
	}
	return nil
}

// ActiveCredentialEnvironment returns the deployment's enforced credential environment (default "live").
func (p *Policy) ActiveCredentialEnvironment() string {
	if p == nil || p.CredentialEnvironment == "" {
		return public.EnvLive
	}
	return p.CredentialEnvironment
}

func (p *Policy) isLifeline(perm authctx.Permission) bool {
	if perm == public.PermTeamRead || perm == authctx.SelfRead {
		return true
	}
	if p == nil {
		return false
	}
	return slices.Contains(p.SuspendedLifeline, perm)
}
