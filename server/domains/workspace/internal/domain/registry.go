// Package domain contains workspace registration and execution invariants.
package domain

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	DefaultPortalDisplayName            = "Workspace"
	maxWorkspaceNameLen                 = 120
	Registered               Lifecycle  = "registered"
	Disabled                 Lifecycle  = "disabled"
	Deleted                  Lifecycle  = "deleted"
	Rename                   Change     = "rename"
	Disable                  Change     = "disable"
	Enable                   Change     = "enable"
	Delete                   Change     = "delete"
	OwnerScopeUser           OwnerScope = "user"
	OwnerScopeTenant         OwnerScope = "tenant"
)

// Lifecycle is administrative state, not machine availability.
type Lifecycle string

type Change string

// OwnerScope defines whether a workspace is private to one member or shared across the tenant.
type OwnerScope string

// Registration holds durable facts about a tenant's workspace.
type Registration struct {
	RegistrationAttemptID *uuid.UUID
	ID                    public.WorkspaceID
	TenantID              uuid.UUID
	Lifecycle             Lifecycle
	AccessRevision        int64
	Name                  string
	CreatedAt             time.Time
	OwnerScope            OwnerScope
	// OwnerUserID holds the owning member UUID when OwnerScope is OwnerScopeUser, or uuid.Nil() for tenant scope.
	OwnerUserID uuid.UUID
}

// WorkspaceInfo describes a visible registration at query time. It is not an access handle.
type WorkspaceInfo struct {
	Registration
	Environment public.EnvironmentInfo
	SupportsACP bool
}

// Caller identifies the member to recheck, not the credential acting for them.
type Caller struct {
	SessionID iampub.SessionID
	MemberID  uuid.UUID
	// Session identifies a login or a verified agent session, never a token or key.
	Session bool
	// TenantKey identifies a tenant-scoped API key, which may access only tenant-scoped workspaces.
	TenantKey bool
}

// Valid reports whether s is a supported ownership scope.
func (s OwnerScope) Valid() bool {
	return s == OwnerScopeUser || s == OwnerScopeTenant
}

func NewRegistration(tenantID uuid.UUID, name string, scope OwnerScope, ownerUserID uuid.UUID, now time.Time) (Registration, error) {
	return NewRegistrationWithID(public.NewWorkspaceID(), tenantID, name, scope, ownerUserID, now)
}

// NewRegistrationWithID consumes a server-reserved ID without changing registration validation.
func NewRegistrationWithID(id public.WorkspaceID, tenantID uuid.UUID, name string, scope OwnerScope, ownerUserID uuid.UUID, now time.Time) (Registration, error) {
	if id.IsZero() {
		return Registration{}, apperr.FieldError(public.CodeInvalidInput, "workspace_id is required", "workspace_id", apperr.ViolationRequired, "workspace_id is required")
	}
	if tenantID == uuid.Nil() {
		return Registration{}, apperr.FieldError(public.CodeInvalidInput, "tenant_id is required", "tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	if scope == "" {
		scope = OwnerScopeUser
	}
	if !scope.Valid() {
		return Registration{}, apperr.FieldError(public.CodeInvalidInput, "invalid owner_scope", "owner_scope", apperr.ViolationInvalidEnum, "owner_scope must be user or tenant")
	}
	switch scope {
	case OwnerScopeUser:
		if ownerUserID == uuid.Nil() {
			return Registration{}, apperr.FieldError(public.CodeInvalidInput, "owner_user_id is required for user-scoped workspaces", "owner_user_id", apperr.ViolationRequired, "owner_user_id is required")
		}
	case OwnerScopeTenant:
		ownerUserID = uuid.Nil()
	}
	validated, err := validateWorkspaceName(name)
	if err != nil {
		return Registration{}, err
	}
	return Registration{
		Lifecycle:   Registered,
		ID:          id,
		TenantID:    tenantID,
		Name:        validated,
		CreatedAt:   now.UTC(),
		OwnerScope:  scope,
		OwnerUserID: ownerUserID,
	}, nil
}

// VisibleTo reports whether caller is allowed to see and use this workspace.
// User-scoped workspaces are strictly isolated to their owner and are never visible to
// other tenant members (including admins/owners) or tenant API keys.
func (r *Registration) VisibleTo(caller Caller) bool {
	if r.Lifecycle == Deleted || caller.MemberID == uuid.Nil() {
		return false
	}
	switch r.OwnerScope {
	case OwnerScopeTenant:
		return r.OwnerUserID == uuid.Nil()
	case OwnerScopeUser:
		return !caller.TenantKey && r.OwnerUserID != uuid.Nil() && r.OwnerUserID == caller.MemberID
	default:
		return false
	}
}

// TransferScope updates ownership between user-private and tenant-shared scope,
// advancing AccessRevision whenever scope or owner changes.
func (r *Registration) TransferScope(target OwnerScope, ownerUserID uuid.UUID) error {
	if r.Lifecycle == Deleted {
		return public.ErrNotFound()
	}
	if !target.Valid() {
		return apperr.FieldError(public.CodeInvalidInput, "invalid target_scope", "target_scope", apperr.ViolationInvalidEnum, "target_scope must be user or tenant")
	}
	switch target {
	case OwnerScopeUser:
		if ownerUserID == uuid.Nil() {
			return apperr.FieldError(public.CodeInvalidInput, "target_owner_user_id is required for user scope", "target_owner_user_id", apperr.ViolationRequired, "target_owner_user_id is required")
		}
	case OwnerScopeTenant:
		if ownerUserID != uuid.Nil() {
			return apperr.FieldError(public.CodeInvalidInput, "target_owner_user_id must be empty for tenant scope", "target_owner_user_id", apperr.ViolationNotAllowed, "target_owner_user_id is only allowed for user scope")
		}
	}
	if r.OwnerScope == target && r.OwnerUserID == ownerUserID {
		return nil
	}
	r.OwnerScope = target
	r.OwnerUserID = ownerUserID
	r.AccessRevision++
	return nil
}

func validateWorkspaceName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", apperr.FieldError(public.CodeInvalidInput, "name is required", "name", apperr.ViolationRequired, "name is required")
	}
	if utf8.RuneCountInString(name) > maxWorkspaceNameLen {
		return "", apperr.FieldError(public.CodeInvalidInput, "name is too long", "name", apperr.ViolationMaxLength, "name is too long")
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", apperr.FieldError(public.CodeInvalidInput, "name contains control characters", "name", apperr.ViolationInvalidCharacters, "name contains control characters")
		}
	}
	return name, nil
}

// Apply changes only registration state. A rename preserves every handle.
// Repeating a transition must not invalidate a freshly opened handle.
func (r *Registration) Apply(change Change, name string) error {
	if r.Lifecycle == Deleted {
		return public.ErrNotFound()
	}
	switch change {
	case Rename:
		normalized, err := validateWorkspaceName(name)
		if err != nil {
			return err
		}
		r.Name = normalized
	case Disable:
		if r.Lifecycle == Registered {
			r.Lifecycle = Disabled
			r.AccessRevision++
		}
	case Enable:
		r.Lifecycle = Registered
	case Delete:
		r.Lifecycle = Deleted
		r.AccessRevision++
	default:
		return apperr.FieldError(public.CodeInvalidInput, "invalid workspace change", "change", apperr.ViolationInvalidEnum, "unknown workspace operation")
	}
	return nil
}

func (r *Registration) RequireActive() error {
	if r.Lifecycle == Registered {
		return nil
	}
	if r.Lifecycle == Disabled {
		return apperr.New(apperr.KindPrecondition, public.CodeWorkspaceDisabled, "workspace is disabled")
	}
	return public.ErrNotFound()
}
