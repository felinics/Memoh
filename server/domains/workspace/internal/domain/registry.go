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
)

// Lifecycle is administrative state, not machine availability.
type Lifecycle string

type Change string

// Registration holds durable facts about a tenant's workspace.
type Registration struct {
	ID             public.WorkspaceID
	TenantID       uuid.UUID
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

// Caller identifies the member to recheck, not the credential acting for them.
type Caller struct {
	MemberID uuid.UUID
	// Session identifies a login or a verified agent session, never a token or key.
	Session bool
}

func NewRegistration(tenantID uuid.UUID, name string, now time.Time) (Registration, error) {
	if tenantID == uuid.Nil() {
		return Registration{}, apperr.FieldError(public.CodeInvalidInput, "tenant_id is required", "tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	validated, err := validateWorkspaceName(name)
	if err != nil {
		return Registration{}, err
	}
	return Registration{Lifecycle: Registered, ID: public.NewWorkspaceID(), TenantID: tenantID, Name: validated, CreatedAt: now.UTC()}, nil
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
