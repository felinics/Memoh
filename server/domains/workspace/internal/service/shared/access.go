package shared

import (
	"context"
	"errors"
	"slices"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// MemberReader checks membership within the transaction accessing a workspace.
type MemberReader interface {
	LockMembersTx(context.Context, db.Tx, iampub.TenantID, ...iampub.UserID) (bool, error)
	MemberAccessTx(context.Context, db.Reader, iampub.TenantActor) (iampub.MemberAccess, error)
}

// LockActor serializes member writes with removal and role changes. Tenant
// keys act independently of user membership and cannot administer grants.
func (b *Base) LockActor(ctx context.Context, tx db.Tx, tenant uuid.UUID) error {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return err
	}
	if ac.TenantID != tenant {
		return Forbidden()
	}
	if ac.CredentialKind == authctx.CredentialTenantAPIKey && ac.Plane == authctx.PlaneMachine {
		return nil
	}
	if !ac.IsCustomerActor() || b.Members == nil {
		return Forbidden()
	}
	ok, err := b.Members.LockMembersTx(ctx, tx, iampub.TenantIDFromUUID(tenant), iampub.UserIDFromUUID(ac.ActorID))
	if err != nil {
		return err
	}
	if !ok {
		return Forbidden()
	}
	return nil
}

// AuthorizeExecution rechecks the original resource before using a machine
// handle or releasing output. Never fall back to a local route for another provider.
func (b *Base) AuthorizeExecution(ctx context.Context, tenant uuid.UUID, id public.WorkspaceID, permission authctx.Permission, run *domain.Run) error {
	if err := b.Enabled(ctx, tenant); err != nil {
		return err
	}
	return b.AccessTx(ctx, tenant, func(c context.Context, r db.Tx) error {
		record, err := b.Accessible(c, r, tenant, id, permission)
		if err != nil {
			return err
		}
		return checkMachine(record, run)
	})
}

// CheckRegistration fences a previously authorized operation after locking
// the exact credential. An offline handle could otherwise follow a new route
// if the workspace was disabled and re-enabled during target selection.
func (b *Base) CheckRegistration(ctx context.Context, r db.Reader, tenant uuid.UUID, id public.WorkspaceID, run *domain.Run) error {
	record, err := b.Store.GetWorkspace(ctx, r, tenant, id)
	if err != nil {
		return err
	}
	return checkMachine(record, run)
}

func checkMachine(record domain.Registration, run *domain.Run) error {
	if err := record.RequireActive(); err != nil {
		return err
	}
	if record.Provider != domain.UserMachine {
		return public.ErrUnsupported
	}
	if run != nil {
		return run.BindRegistration(record.AccessRevision)
	}
	return nil
}

// CurrentVisibility narrows a request to the current role without expanding
// its original permissions. A demoted session can still hold individual grants.
func (b *Base) CurrentVisibility(ctx context.Context, r db.Reader, tenant uuid.UUID, v domain.Visibility, action authctx.Permission) (domain.Visibility, error) {
	subject := v.Viewer
	if subject == nil {
		subject = v.TeamSubject
	}
	if subject == nil {
		return v, Forbidden()
	}
	v.TeamSubject = nil
	member, err := b.MemberAccess(ctx, r, tenant, *subject)
	if err != nil {
		return v, err
	}
	if !member.Active || !slices.Contains(member.Permissions, action) {
		return v, Forbidden()
	}
	if v.Team {
		v.Team = slices.Contains(member.Permissions, public.PermTeam)
		if !v.Team && v.Viewer == nil {
			return v, Forbidden()
		}
		if v.Team && !member.Owner {
			v.TeamSubject = subject
		}
	}
	return v, nil
}

// MemberAccess returns a live membership under the caller's transaction.
func (b *Base) MemberAccess(ctx context.Context, r db.Reader, tenant, user uuid.UUID) (iampub.MemberAccess, error) {
	if b.Members == nil || user == uuid.Nil() {
		return iampub.MemberAccess{}, Forbidden()
	}
	return b.Members.MemberAccessTx(ctx, r, iampub.TenantActor{TenantID: iampub.TenantIDFromUUID(tenant), ActorID: iampub.UserIDFromUUID(user)})
}

// Visibility is the intersection of the route action and the caller's resource scope.
// A key may carry action permissions, but is never an individual device owner.
func Visibility(ctx context.Context, tenant uuid.UUID, action authctx.Permission) (domain.Visibility, error) {
	var v domain.Visibility
	if err := authctx.AuthorizeTenant(ctx, true, action); err != nil {
		return v, err
	}
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return v, err
	}
	if ac.TenantID != tenant || ac.TenantSuspended || ac.CredentialKind == authctx.CredentialWorkspace {
		return v, Forbidden()
	}
	// The authenticated issuer can only narrow a tenant key's scope. Never
	// use the issuer as the viewer or the principal for process ownership.
	switch {
	case ac.Plane == authctx.PlaneMachine && ac.CredentialKind == authctx.CredentialTenantAPIKey:
		v.TeamSubject = &ac.CredentialIssuerID
	case ac.IsCustomerActor():
		v.TeamSubject = &ac.ActorID
	default:
		return v, Forbidden()
	}
	v.Team = slices.Contains(ac.Permissions, public.PermTeam)
	if ac.Plane == authctx.PlaneCustomer && ac.CredentialKind == authctx.CredentialSession && ac.ActorID != uuid.Nil() {
		v.Viewer = &ac.ActorID
	}
	if v.Viewer == nil && !v.Team {
		return v, Forbidden()
	}
	return v, nil
}

func Forbidden() error {
	return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "workspace access denied")
}

// Accessible returns no registration metadata when visibility is missing.
func (b *Base) Accessible(ctx context.Context, r db.Reader, tenant uuid.UUID, id public.WorkspaceID, action authctx.Permission) (domain.Registration, error) {
	var empty domain.Registration
	v, err := Visibility(ctx, tenant, action)
	if err != nil {
		return empty, err
	}
	// Team-scoped keys may register a team machine, never administer its credentials.
	if action == public.PermManage && v.Viewer == nil {
		return empty, Forbidden()
	}
	w, err := b.Store.GetWorkspace(ctx, r, tenant, id)
	if err != nil {
		return empty, err
	}
	return b.checkRegistrationAccess(ctx, r, w, v, action)
}

// LockForManagement locks after the tenant membership lock and before
// credentials, grants or processes. Check permissions on the locked record.
func (b *Base) LockForManagement(ctx context.Context, tx db.Tx, tenant uuid.UUID, id public.WorkspaceID) (domain.Registration, error) {
	var empty domain.Registration
	v, err := Visibility(ctx, tenant, public.PermManage)
	if err != nil {
		return empty, err
	}
	if v.Viewer == nil {
		return empty, Forbidden()
	}
	if err = b.LockActor(ctx, tx, tenant); err != nil {
		return empty, err
	}
	w, err := b.Store.LockRegistration(ctx, tx, tenant, id)
	if err != nil {
		return empty, err
	}
	return b.checkRegistrationAccess(ctx, tx, w, v, public.PermManage)
}

func (b *Base) checkRegistrationAccess(ctx context.Context, r db.Reader, w domain.Registration, v domain.Visibility, action authctx.Permission) (domain.Registration, error) {
	var empty domain.Registration
	// Team scope never applies to personal registrations, even when a
	// retained request still carries the caller's previous role.
	v.Team = v.Team && w.Owner == nil
	current, err := b.CurrentVisibility(ctx, r, w.TenantID, v, action)
	if err != nil {
		return empty, err
	}
	if err = b.checkScope(ctx, r, w, current, action); err != nil {
		// A retained handle that relied on a lost role reports lost access.
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == public.CodeNotFound && v.Team != current.Team {
			return empty, Forbidden()
		}
		return empty, err
	}
	return w, nil
}

// CheckDispatch revalidates the caller scope captured before dispatch, under
// the lock that serializes grant changes. No bearer token crosses servers.
func (b *Base) CheckDispatch(ctx context.Context, tx db.Tx, record domain.Registration, command SpawnCommand) error {
	if record.AccessRevision != command.AccessRevision {
		return public.ErrWorkspaceRestarted
	}
	_, err := b.checkRegistrationAccess(ctx, tx, record, command.Scope, public.PermExecute)
	return err
}

// Explicit grants cover use only, never credential or grant administration.
func (b *Base) checkScope(ctx context.Context, r db.Reader, w domain.Registration, v domain.Visibility, action authctx.Permission) error {
	// Only a member session can own a personal workspace.
	if w.Owner != nil {
		if v.Viewer != nil && *w.Owner == *v.Viewer {
			return nil
		}
		return public.ErrNotFound()
	}
	if v.Team {
		if v.TeamSubject == nil {
			return nil
		}
		return b.checkGrant(ctx, r, w, *v.TeamSubject, action, true)
	}
	if v.Viewer == nil || action == public.PermManage {
		return public.ErrNotFound()
	}
	return b.checkGrant(ctx, r, w, *v.Viewer, action, false)
}

func (b *Base) checkGrant(ctx context.Context, r db.Reader, w domain.Registration, subject uuid.UUID, action authctx.Permission, teamDefault bool) error {
	grant, err := b.Store.WorkspaceGrant(ctx, r, w.TenantID, w.ID, subject)
	if err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == public.CodeNotFound && teamDefault {
			return nil
		}
		return err
	}
	if teamDefault && !grant.RestrictTeam {
		return nil
	}
	if grant.Denied {
		return public.ErrNotFound()
	}
	if !permits(grant, action) {
		return Forbidden()
	}
	return nil
}

func permits(grant domain.Grant, action authctx.Permission) bool {
	switch action {
	case public.PermRead:
		return true
	case public.PermWrite:
		return grant.Write
	case public.PermExecute:
		return grant.Execute
	default:
		return false
	}
}
