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
	// ErrInvalidTeamRole indicates a team role specification is missing a canonical name or references an unknown role.
	ErrInvalidTeamRole = errors.New("iam spi: invalid team role")
	// ErrDuplicateTeamRole indicates a team role name has already been registered.
	ErrDuplicateTeamRole = errors.New("iam spi: team role already registered")
	// ErrOwnerRoleInvariant indicates an attempt to register iampub.RoleOwner without ownership privileges.
	ErrOwnerRoleInvariant = errors.New("iam spi: OWNER role must preserve ownership invariant")
)

// TeamRoleSpec describes one team membership role registered in a TeamRolePolicy.
type TeamRoleSpec struct {
	// Role is the canonical uppercase team role identifier (for example OWNER, ADMIN, MEMBER, or a custom role).
	Role iampub.Role
	// Permissions lists the baseline tenant-scoped permissions granted to members holding this role.
	Permissions []authctx.Permission
	// IsOwner reports whether this role satisfies the team ownership invariant (always true for iampub.RoleOwner).
	IsOwner bool
}

// TeamRolePolicy is an open-set, concurrency-safe registry of team membership roles
// that strictly preserves the iampub.RoleOwner ownership invariant.
type TeamRolePolicy struct {
	mu    sync.RWMutex
	roles map[iampub.Role]TeamRoleSpec
}

// PermissionContributor contributes additional RBAC permissions into the customer IAM policy matrix.
type PermissionContributor interface {
	// ExtraTeamPermissions returns additional tenant-scoped permissions granted to role.
	ExtraTeamPermissions(role iampub.Role) []authctx.Permission
	// ExtraAccountPermissions returns additional account-scoped permissions granted to customer sessions.
	ExtraAccountPermissions() []authctx.Permission
	// SuspendedLifelinePermissions returns additional tenant permissions allowed while a team is suspended.
	SuspendedLifelinePermissions() []authctx.Permission
}

type staticPermissionContributor struct {
	teamRoles         map[iampub.Role][]authctx.Permission
	accountPerms      []authctx.Permission
	suspendedLifeline []authctx.Permission
}

type mergedPermissionContributor struct {
	contributors []PermissionContributor
}

// NewTeamRolePolicy constructs a TeamRolePolicy and registers any initial specs.
func NewTeamRolePolicy(specs ...TeamRoleSpec) (*TeamRolePolicy, error) {
	p := &TeamRolePolicy{roles: make(map[iampub.Role]TeamRoleSpec, len(specs))}
	for _, spec := range specs {
		if err := p.Register(spec); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// Register adds a team role specification to the policy while preserving the OWNER invariant.
func (p *TeamRolePolicy) Register(spec TeamRoleSpec) error {
	role := iampub.Role(normalizeRoleName(string(spec.Role)))
	if role == "" {
		return fmt.Errorf("%w: empty role name", ErrInvalidTeamRole)
	}
	if role == iampub.RoleOwner && !spec.IsOwner {
		return ErrOwnerRoleInvariant
	}
	spec.Role = role
	spec.Permissions = dedupePermissions(spec.Permissions)

	p.mu.Lock()
	defer p.mu.Unlock()
	if _, exists := p.roles[role]; exists {
		return fmt.Errorf("%w: %q", ErrDuplicateTeamRole, role)
	}
	p.roles[role] = spec
	return nil
}

// MustRegister registers spec and panics if registration fails.
func (p *TeamRolePolicy) MustRegister(spec TeamRoleSpec) {
	if err := p.Register(spec); err != nil {
		panic(err)
	}
}

// GrantPermissions appends deduplicated permissions to an already-registered team role.
func (p *TeamRolePolicy) GrantPermissions(role iampub.Role, perms ...authctx.Permission) error {
	name := iampub.Role(normalizeRoleName(string(role)))
	p.mu.Lock()
	defer p.mu.Unlock()
	spec, ok := p.roles[name]
	if !ok {
		return fmt.Errorf("%w: %q", ErrInvalidTeamRole, role)
	}
	spec.Permissions = appendUniquePerms(spec.Permissions, perms)
	p.roles[name] = spec
	return nil
}

// Valid reports whether role is registered in p.
func (p *TeamRolePolicy) Valid(role iampub.Role) bool {
	if p == nil {
		return false
	}
	name := iampub.Role(normalizeRoleName(string(role)))
	p.mu.RLock()
	_, ok := p.roles[name]
	p.mu.RUnlock()
	return ok
}

// IsOwnerRole reports whether role satisfies the team ownership invariant.
func (p *TeamRolePolicy) IsOwnerRole(role iampub.Role) bool {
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
func (p *TeamRolePolicy) Permissions(role iampub.Role) []authctx.Permission {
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

// List returns defensive copies of all registered team role specifications sorted by role name.
func (p *TeamRolePolicy) List() []TeamRoleSpec {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	out := make([]TeamRoleSpec, 0, len(p.roles))
	for _, spec := range p.roles {
		spec.Permissions = slices.Clone(spec.Permissions)
		out = append(out, spec)
	}
	p.mu.RUnlock()

	slices.SortFunc(out, func(a, b TeamRoleSpec) int {
		return cmp.Compare(a.Role, b.Role)
	})
	return out
}

// FromRolePermissionSet adapts a kernel app.RolePermissionSet into a PermissionContributor.
func FromRolePermissionSet(set app.RolePermissionSet) PermissionContributor {
	c := &staticPermissionContributor{
		teamRoles:         make(map[iampub.Role][]authctx.Permission, len(set.TenantRoles)),
		accountPerms:      dedupePermissions(set.AccountPerms),
		suspendedLifeline: dedupePermissions(set.SuspendedLifeline),
	}
	for role, perms := range set.TenantRoles {
		if norm := iampub.Role(normalizeRoleName(role)); norm != "" {
			c.teamRoles[norm] = appendUniquePerms(c.teamRoles[norm], perms)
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

func (c *staticPermissionContributor) ExtraTeamPermissions(role iampub.Role) []authctx.Permission {
	return slices.Clone(c.teamRoles[iampub.Role(normalizeRoleName(string(role)))])
}

func (c *staticPermissionContributor) ExtraAccountPermissions() []authctx.Permission {
	return slices.Clone(c.accountPerms)
}

func (c *staticPermissionContributor) SuspendedLifelinePermissions() []authctx.Permission {
	return slices.Clone(c.suspendedLifeline)
}

func (m *mergedPermissionContributor) ExtraTeamPermissions(role iampub.Role) []authctx.Permission {
	var out []authctx.Permission
	for _, c := range m.contributors {
		out = appendUniquePerms(out, c.ExtraTeamPermissions(role))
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
