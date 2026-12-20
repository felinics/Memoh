package spi

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

var (
	// ErrInvalidTenantRole indicates a tenant role specification is missing a canonical name or references an unknown role.
	ErrInvalidTenantRole = errors.New("iam spi: invalid tenant role")
	// ErrDuplicateTenantRole indicates a tenant role name has already been registered.
	ErrDuplicateTenantRole = errors.New("iam spi: tenant role already registered")
	// ErrOwnerRoleInvariant indicates an attempt to register iampub.RoleOwner without ownership privileges.
	ErrOwnerRoleInvariant = errors.New("iam spi: OWNER role must preserve ownership invariant")
)

// TenantRoleSpec describes one tenant membership role registered in a TenantRolePolicy.
type TenantRoleSpec struct {
	// Role is the canonical uppercase tenant role identifier (for example OWNER, ADMIN, MEMBER, or a custom role).
	Role iampub.Role
	// Permissions lists the baseline tenant-scoped permissions granted to members holding this role.
	Permissions []authctx.Permission
	// IsOwner reports whether this role satisfies the tenant ownership invariant (always true for iampub.RoleOwner).
	IsOwner bool
}

// TenantRolePolicy is an open-set, concurrency-safe registry of tenant membership roles
// that strictly preserves the iampub.RoleOwner ownership invariant.
type TenantRolePolicy struct {
	mu    sync.RWMutex
	roles map[iampub.Role]TenantRoleSpec
}

// PermissionContributor contributes additional RBAC permissions into the customer IAM policy matrix.
type PermissionContributor interface {
	// ExtraTenantPermissions returns additional tenant-scoped permissions granted to role.
	ExtraTenantPermissions(role iampub.Role) []authctx.Permission
	// ExtraAccountPermissions returns additional account-scoped permissions granted to customer sessions.
	ExtraAccountPermissions() []authctx.Permission
	// SuspendedLifelinePermissions returns additional tenant permissions allowed while a tenant is suspended.
	SuspendedLifelinePermissions() []authctx.Permission
}

type staticPermissionContributor struct {
	tenantRoles       map[iampub.Role][]authctx.Permission
	accountPerms      []authctx.Permission
	suspendedLifeline []authctx.Permission
}

type mergedPermissionContributor struct {
	contributors []PermissionContributor
}

// NewTenantRolePolicy constructs a TenantRolePolicy and registers any initial specs.
func NewTenantRolePolicy(specs ...TenantRoleSpec) (*TenantRolePolicy, error) {
	p := &TenantRolePolicy{roles: make(map[iampub.Role]TenantRoleSpec, len(specs))}
	for _, spec := range specs {
		if err := p.Register(spec); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// Register adds a tenant role specification to the policy while preserving the OWNER invariant.
func (p *TenantRolePolicy) Register(spec TenantRoleSpec) error {
	role := iampub.Role(normalizeRoleName(string(spec.Role)))
	if role == "" {
		return fmt.Errorf("%w: empty role name", ErrInvalidTenantRole)
	}
	if role == iampub.RoleOwner && !spec.IsOwner {
		return ErrOwnerRoleInvariant
	}
	spec.Role = role
	spec.Permissions = dedupePermissions(spec.Permissions)

	p.mu.Lock()
	defer p.mu.Unlock()
	if _, exists := p.roles[role]; exists {
		return fmt.Errorf("%w: %q", ErrDuplicateTenantRole, role)
	}
	p.roles[role] = spec
	return nil
}

// MustRegister registers spec and panics if registration fails.
func (p *TenantRolePolicy) MustRegister(spec TenantRoleSpec) {
	if err := p.Register(spec); err != nil {
		panic(err)
	}
}

// GrantPermissions appends deduplicated permissions to an already-registered tenant role.
func (p *TenantRolePolicy) GrantPermissions(role iampub.Role, perms ...authctx.Permission) error {
	name := iampub.Role(normalizeRoleName(string(role)))
	p.mu.Lock()
	defer p.mu.Unlock()
	spec, ok := p.roles[name]
	if !ok {
		return fmt.Errorf("%w: %q", ErrInvalidTenantRole, role)
	}
	spec.Permissions = appendUniquePerms(spec.Permissions, perms)
	p.roles[name] = spec
	return nil
}

// Valid reports whether role is registered in p.
func (p *TenantRolePolicy) Valid(role iampub.Role) bool {
	if p == nil {
		return false
	}
	name := iampub.Role(normalizeRoleName(string(role)))
	p.mu.RLock()
	_, ok := p.roles[name]
	p.mu.RUnlock()
	return ok
}

// IsOwnerRole reports whether role satisfies the tenant ownership invariant.
func (p *TenantRolePolicy) IsOwnerRole(role iampub.Role) bool {
	name := iampub.Role(normalizeRoleName(string(role)))
	if name == iampub.RoleOwner {
		return true
	}
	if p == nil {
		return false
	}
	p.mu.RLock()
	spec, ok := p.roles[name]
	p.mu.RUnlock()
	return ok && spec.IsOwner
}

// Permissions returns a defensive copy of the permissions granted to role.
func (p *TenantRolePolicy) Permissions(role iampub.Role) []authctx.Permission {
	if p == nil {
		return nil
	}
	name := iampub.Role(normalizeRoleName(string(role)))
	p.mu.RLock()
	spec, ok := p.roles[name]
	p.mu.RUnlock()
	if !ok {
		return nil
	}
	return slices.Clone(spec.Permissions)
}

// List returns defensive copies of all registered tenant role specifications sorted by role name.
func (p *TenantRolePolicy) List() []TenantRoleSpec {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	out := make([]TenantRoleSpec, 0, len(p.roles))
	for _, spec := range p.roles {
		spec.Permissions = slices.Clone(spec.Permissions)
		out = append(out, spec)
	}
	p.mu.RUnlock()

	slices.SortFunc(out, func(a, b TenantRoleSpec) int {
		return cmp.Compare(a.Role, b.Role)
	})
	return out
}

// FromRolePermissionSet adapts a kernel app.RolePermissionSet into a PermissionContributor.
func FromRolePermissionSet(set app.RolePermissionSet) PermissionContributor {
	c := &staticPermissionContributor{
		tenantRoles:       make(map[iampub.Role][]authctx.Permission, len(set.TenantRoles)),
		accountPerms:      dedupePermissions(set.AccountPerms),
		suspendedLifeline: dedupePermissions(set.SuspendedLifeline),
	}
	for role, perms := range set.TenantRoles {
		if norm := iampub.Role(normalizeRoleName(role)); norm != "" {
			c.tenantRoles[norm] = appendUniquePerms(c.tenantRoles[norm], perms)
		}
	}
	return c
}

// FromRolePermissionContributor adapts a kernel app.RolePermissionContributor into a PermissionContributor.
func FromRolePermissionContributor(contributor app.RolePermissionContributor) PermissionContributor {
	if contributor == nil {
		return nil
	}
	return FromRolePermissionSet(contributor.RolePermissions())
}

// MergePermissionContributors combines multiple PermissionContributors into a single
// deduplicated contributor preserving registration order.
func MergePermissionContributors(contributors ...PermissionContributor) PermissionContributor {
	merged := &mergedPermissionContributor{
		contributors: make([]PermissionContributor, 0, len(contributors)),
	}
	for _, c := range contributors {
		if c != nil {
			merged.contributors = append(merged.contributors, c)
		}
	}
	return merged
}

func (c *staticPermissionContributor) ExtraTenantPermissions(role iampub.Role) []authctx.Permission {
	return slices.Clone(c.tenantRoles[iampub.Role(normalizeRoleName(string(role)))])
}

func (c *staticPermissionContributor) ExtraAccountPermissions() []authctx.Permission {
	return slices.Clone(c.accountPerms)
}

func (c *staticPermissionContributor) SuspendedLifelinePermissions() []authctx.Permission {
	return slices.Clone(c.suspendedLifeline)
}

func (m *mergedPermissionContributor) ExtraTenantPermissions(role iampub.Role) []authctx.Permission {
	var out []authctx.Permission
	for _, c := range m.contributors {
		out = appendUniquePerms(out, c.ExtraTenantPermissions(role))
	}
	return out
}

func (m *mergedPermissionContributor) ExtraAccountPermissions() []authctx.Permission {
	var out []authctx.Permission
	for _, c := range m.contributors {
		out = appendUniquePerms(out, c.ExtraAccountPermissions())
	}
	return out
}

func (m *mergedPermissionContributor) SuspendedLifelinePermissions() []authctx.Permission {
	var out []authctx.Permission
	for _, c := range m.contributors {
		out = appendUniquePerms(out, c.SuspendedLifelinePermissions())
	}
	return out
}

func normalizeRoleName(role string) string {
	return strings.ToUpper(strings.TrimSpace(role))
}

func dedupePermissions(perms []authctx.Permission) []authctx.Permission {
	return appendUniquePerms(nil, perms)
}

func appendUniquePerms(dst, src []authctx.Permission) []authctx.Permission {
	for _, perm := range src {
		trimmed := authctx.Permission(strings.TrimSpace(string(perm)))
		if trimmed == "" || slices.Contains(dst, trimmed) {
			continue
		}
		dst = append(dst, trimmed)
	}
	return dst
}
