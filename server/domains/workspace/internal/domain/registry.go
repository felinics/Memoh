// Package domain contains workspace registration and execution invariants.
package domain

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	maxWorkspaceNameLen           = 120
	Registered          Lifecycle = "registered"
	Disabled            Lifecycle = "disabled"
	Deleted             Lifecycle = "deleted"
	Rename              Change    = "rename"
	Disable             Change    = "disable"
	Enable              Change    = "enable"
	Delete              Change    = "delete"
	UserMachine         Provider  = "user_machine"
	Managed             Provider  = "managed"
	Team                          = "tenant"
	Personal                      = "personal"
	NoAccess                      = "none"
	ReadAccess                    = "read"
	WriteAccess                   = "write"
	ExecuteAccess                 = "execute"
	WriteExecuteAccess            = "write_execute"
	InheritAccess                 = "inherit"
)

// Lifecycle is administrative state, not machine availability.
type Lifecycle string

type Change string

// Provider selects the execution backend independently of ownership.
type Provider string

// Registration holds durable facts only. A nil owner identifies a team resource.
type Registration struct {
	ID             public.WorkspaceID
	TenantID       uuid.UUID
	Owner          *uuid.UUID
	Provider       Provider
	Lifecycle      Lifecycle
	AccessRevision int64
	Name           string
	CreatedAt      time.Time
}

// WorkspaceInfo describes a visible registration at query time. It is not an access handle.
type WorkspaceInfo struct {
	Registration
	Environment public.EnvironmentInfo
}

// CreateWorkspaceInput carries Workspace creation parameters.
type CreateWorkspaceInput struct {
	Ownership string
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// Name is the requested display name.
	Name string
}

// GetWorkspaceInput identifies a Workspace within a tenant.
type GetWorkspaceInput struct {
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// WorkspaceID identifies the Workspace.
	WorkspaceID public.WorkspaceID
}

type Visibility struct {
	Team   bool
	Viewer *uuid.UUID
	// TeamSubject is the member whose overrides limit team scope. Owners
	// have no ceiling. Machine credentials cannot access personal workspaces.
	TeamSubject *uuid.UUID
}

// Grant applies only to a team workspace and never confers management. Denial takes priority over action flags.
type Grant struct {
	Denied, Write, Execute bool
	// Only a limit set by the tenant owner overrides default team access.
	RestrictTeam bool
}

type AccessInput struct {
	RestrictTeam bool
	WorkspaceID  public.WorkspaceID
	User         uuid.UUID
	Access       string
}

func NewRegistration(tenantID uuid.UUID, name string, now time.Time) (Registration, error) {
	if tenantID == uuid.Nil() {
		return Registration{}, apperr.FieldError(public.CodeInvalidInput, "tenant_id is required", "tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	validated, err := validateWorkspaceName(name)
	if err != nil {
		return Registration{}, err
	}
	return Registration{Lifecycle: Registered, Provider: UserMachine, ID: public.NewWorkspaceID(), TenantID: tenantID, Name: validated, CreatedAt: now.UTC()}, nil
}

// Ownership is derived from the owner, never from the execution backend.
func (r *Registration) Ownership() string {
	if r.Owner != nil {
		return Personal
	}
	return Team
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
