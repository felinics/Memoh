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

// Policy wraps IAM's SPI-driven open-set tenant role registry, account permissions,
// suspended-tenant lifeline permissions, and active credential environment.
type Policy struct {
	TenantRoles           *iamspi.TenantRolePolicy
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
	tenantPolicy := buildTenantRolePolicy(merged)
	var extraAccount, extraLifeline []authctx.Permission
	if merged != nil {
		extraAccount = merged.ExtraAccountPermissions()
		extraLifeline = merged.SuspendedLifelinePermissions()
	}
	return &Policy{
		TenantRoles:           tenantPolicy,
		AccountPermissions:    appendUniquePermissions([]authctx.Permission{authctx.SelfRead, public.PermPATManage}, extraAccount),
		SuspendedLifeline:     appendUniquePermissions([]authctx.Permission{public.PermTenantRead, authctx.SelfRead}, extraLifeline),
		CredentialEnvironment: credEnv,
	}
}

func buildTenantRolePolicy(merged iamspi.PermissionContributor) *iamspi.TenantRolePolicy {
	tenantPolicy, err := iamspi.NewTenantRolePolicy(
		iamspi.TenantRoleSpec{Role: public.RoleOwner, Permissions: public.PermissionsForRole(public.RoleOwner), IsOwner: true},
		iamspi.TenantRoleSpec{Role: public.RoleAdmin, Permissions: public.PermissionsForRole(public.RoleAdmin)},
		iamspi.TenantRoleSpec{Role: public.RoleMember, Permissions: public.PermissionsForRole(public.RoleMember)},
	)
	if err != nil {
		panic(fmt.Sprintf("iam: init built-in tenant role policy: %v", err))
	}
	if merged == nil {
		return tenantPolicy
	}
	for _, role := range []public.Role{public.RoleOwner, public.RoleAdmin, public.RoleMember} {
		if extra := merged.ExtraTenantPermissions(role); len(extra) > 0 {
			if grantErr := tenantPolicy.GrantPermissions(role, extra...); grantErr != nil {
				panic(fmt.Sprintf("iam: grant extra tenant permissions for role %q: %v", role, grantErr))
			}
		}
	}
	return tenantPolicy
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
// delegating to provider when wired or returning fallback directly.
func ResolveAdmissionPolicy(
	ctx context.Context,
	r db.GlobalReader,
	provider iamspi.SignupAdmissionProvider,
	fallback public.AdmissionPolicy,
) (public.AdmissionPolicy, error) {
	if provider == nil {
		return fallback, nil
	}
	return provider.EffectivePolicyTx(ctx, r, fallback)
}

// RolePermissions returns all permissions granted to tenant role (OSS + SPI extensions).
func (p *Policy) RolePermissions(role public.Role) []authctx.Permission {
	if p != nil && p.TenantRoles != nil {
		return p.TenantRoles.Permissions(role)
	}
	return public.PermissionsForRole(role)
}

// ValidTenantRole reports whether role is registered in the tenant role policy.
func (p *Policy) ValidTenantRole(role public.Role) bool {
	if p != nil && p.TenantRoles != nil {
		return p.TenantRoles.Valid(role)
	}
	return role.Valid()
}

// IsOwnerRole reports whether role holds ownership semantics.
func (p *Policy) IsOwnerRole(role public.Role) bool {
	if p != nil && p.TenantRoles != nil {
		return p.TenantRoles.IsOwnerRole(role)
	}
	return role == public.RoleOwner
}

// OwnerRoles returns all registered tenant roles that hold ownership semantics (always including OWNER).
func (p *Policy) OwnerRoles() []string {
	if p == nil || p.TenantRoles == nil {
		return []string{string(public.RoleOwner)}
	}
	var out []string
	for _, spec := range p.TenantRoles.List() {
		if spec.IsOwner {
			out = append(out, string(spec.Role))
		}
	}
	if len(out) == 0 {
		return []string{string(public.RoleOwner)}
	}
	return out
}

// ValidOrdinaryTenantRole reports whether role is assignable via normal membership/invitation flows.
func (p *Policy) ValidOrdinaryTenantRole(role public.Role) bool {
	return p.ValidTenantRole(role) && !p.IsOwnerRole(role)
}

// AccountPerms returns a cloned slice of baseline account-scoped permissions (SelfRead + extensions).
func (p *Policy) AccountPerms() []authctx.Permission {
	if p == nil || len(p.AccountPermissions) == 0 {
		return []authctx.Permission{authctx.SelfRead}
	}
	return slices.Clone(p.AccountPermissions)
}

// FilterSuspendedLifeline keeps only permissions permitted while a tenant is SUSPENDED.
func (p *Policy) FilterSuspendedLifeline(perms []authctx.Permission) []authctx.Permission {
	var out []authctx.Permission
	for _, perm := range perms {
		if p.isLifeline(perm) {
			out = append(out, perm)
		}
	}
	return out
}

// CheckMachinePermUpperBound enforces that machine credentials (PAT / TenantAPIKey) never exceed
// the scoped permissions embedded in their AuthContext (defense-in-depth).
func (p *Policy) CheckMachinePermUpperBound(ctx context.Context, perm authctx.Permission) error {
	ac, ok := authctx.FromContext(ctx)
	if !ok {
		return nil
	}
	if ac.CredentialKind == authctx.CredentialPAT || ac.CredentialKind == authctx.CredentialTenantAPIKey {
		if !slices.Contains(ac.Permissions, perm) {
			return domain.TenantForbidden()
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
	if perm == public.PermTenantRead || perm == authctx.SelfRead {
		return true
	}
	if p == nil {
		return false
	}
	return slices.Contains(p.SuspendedLifeline, perm)
}
