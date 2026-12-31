package shared

import (
	"context"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// Caller identifies the member behind an authenticated tenant request.
func Caller(ctx context.Context, tenant uuid.UUID) (domain.Caller, error) {
	caller, _, err := ExecutionActor(ctx, tenant)
	return caller, err
}

// SessionCaller requires a login for registration changes and credential management.
func SessionCaller(ctx context.Context, tenant uuid.UUID) (domain.Caller, error) {
	caller, err := Caller(ctx, tenant)
	if err != nil {
		return domain.Caller{}, err
	}
	if !caller.Session {
		return domain.Caller{}, Forbidden()
	}
	return caller, nil
}

// PersonalCaller requires a user login session or personal access token (never a tenant API key).
func PersonalCaller(ctx context.Context, tenant uuid.UUID) (domain.Caller, error) {
	caller, err := Caller(ctx, tenant)
	if err != nil {
		return domain.Caller{}, err
	}
	if caller.TenantKey {
		return domain.Caller{}, Forbidden()
	}
	return caller, nil
}

// NativeBindingCaller authorizes explicit workspace native-session binding for an authenticated
// human customer holding either an interactive browser session or a short-lived native API ticket
// bound to an IAM session. Static machine credentials (mc_wk_*), tenant API keys, and legacy PATs
// without a bound session are always rejected.
func NativeBindingCaller(ctx context.Context, tenant uuid.UUID) (domain.Caller, error) {
	if err := authctx.AuthorizeTenant(ctx, true, public.PermUse); err != nil {
		return domain.Caller{}, err
	}
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return domain.Caller{}, err
	}
	if ac.TenantID != tenant || ac.TenantSuspended || ac.ActorID == uuid.Nil() {
		return domain.Caller{}, Forbidden()
	}
	switch {
	case ac.Plane == authctx.PlaneCustomer && ac.CredentialKind == authctx.CredentialSession:
		return domain.Caller{MemberID: ac.ActorID, Session: true}, nil
	case ac.Plane == authctx.PlaneMachine && ac.CredentialKind == authctx.CredentialPAT && ac.SessionID != "":
		if _, parseErr := iampub.ParseSessionID(ac.SessionID); parseErr != nil {
			return domain.Caller{}, Forbidden()
		}
		return domain.Caller{MemberID: ac.ActorID, Session: true}, nil
	default:
		return domain.Caller{}, Forbidden()
	}
}

// ExecutionActor keeps the member to recheck separate from the submitting principal.
func ExecutionActor(ctx context.Context, tenant uuid.UUID) (domain.Caller, authctx.TenantAuditActor, error) {
	if err := authctx.AuthorizeTenant(ctx, true, public.PermUse); err != nil {
		return domain.Caller{}, authctx.TenantAuditActor{}, err
	}
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return domain.Caller{}, authctx.TenantAuditActor{}, err
	}
	if ac.TenantID != tenant || ac.TenantSuspended {
		return domain.Caller{}, authctx.TenantAuditActor{}, Forbidden()
	}
	actor := authctx.ResolveTenantAuditActor(ctx, uuid.Nil())
	var caller domain.Caller
	switch {
	case ac.Plane == authctx.PlaneCustomer && ac.CredentialKind == authctx.CredentialSession:
		caller = domain.Caller{MemberID: ac.ActorID, Session: true}
	case ac.Plane == authctx.PlaneMachine && ac.CredentialKind == authctx.CredentialPAT:
		// The audit resolver only sets the holder for a distinct PAT identity.
		caller.MemberID = actor.OwnerUserID
	case ac.Plane == authctx.PlaneMachine && ac.CredentialKind == authctx.CredentialTenantAPIKey:
		caller = domain.Caller{MemberID: ac.CredentialIssuerID, TenantKey: true}
	default:
		return domain.Caller{}, authctx.TenantAuditActor{}, Forbidden()
	}
	if caller.MemberID == uuid.Nil() || actor.ActorID == uuid.Nil() {
		return domain.Caller{}, authctx.TenantAuditActor{}, Forbidden()
	}
	return caller, actor, nil
}

func Forbidden() error {
	return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "workspace access denied")
}

// CheckMember rechecks the live member without widening the scope verified at ingress.
func (b *Base) CheckMember(ctx context.Context, r db.Reader, tenant uuid.UUID, caller domain.Caller) error {
	return b.CheckMemberPermission(ctx, r, tenant, caller, public.PermUse)
}

func (b *Base) lockMember(ctx context.Context, tx db.Tx, tenant uuid.UUID, caller domain.Caller) error {
	return b.LockMemberPermission(ctx, tx, tenant, caller, public.PermUse)
}

// CheckMemberPermission rechecks the live member's current grant for required.
func (b *Base) CheckMemberPermission(ctx context.Context, r db.Reader, tenant uuid.UUID, caller domain.Caller, required authctx.Permission) error {
	if b.Members == nil || tenant == uuid.Nil() || caller.MemberID == uuid.Nil() || required == "" {
		return Forbidden()
	}
	return memberDecision(b.Members.HasMemberPermissionTx(ctx, r, memberActor(tenant, caller), required))
}

// LockMemberPermission locks the tenant and verifies the member's live grant for required.
func (b *Base) LockMemberPermission(ctx context.Context, tx db.Tx, tenant uuid.UUID, caller domain.Caller, required authctx.Permission) error {
	if b.Members == nil || tenant == uuid.Nil() || caller.MemberID == uuid.Nil() || required == "" {
		return Forbidden()
	}
	return memberDecision(b.Members.LockMemberForPermissionTx(ctx, tx, memberActor(tenant, caller), required))
}

// RequireCreateScope validates that caller is permitted to create a workspace in the requested scope
// and returns the live IAM permission that must be verified inside the write transaction.
func RequireCreateScope(ctx context.Context, caller domain.Caller, scope domain.OwnerScope) (authctx.Permission, error) {
	switch scope {
	case "", domain.OwnerScopeUser:
		if caller.TenantKey {
			return "", Forbidden()
		}
		return public.PermUse, nil
	case domain.OwnerScopeTenant:
		if err := authctx.AuthorizeTenant(ctx, true, public.PermManage); err != nil {
			return "", Forbidden()
		}
		return public.PermManage, nil
	default:
		return "", apperr.FieldError(public.CodeInvalidInput, "invalid owner_scope", "owner_scope", apperr.ViolationInvalidEnum, "owner_scope must be user or tenant")
	}
}

func memberActor(tenant uuid.UUID, caller domain.Caller) iampub.TenantActor {
	return iampub.TenantActor{TenantID: iampub.TenantIDFromUUID(tenant), ActorID: iampub.UserIDFromUUID(caller.MemberID)}
}

func memberDecision(allowed bool, err error) error {
	if err != nil {
		return err
	}
	if !allowed {
		return Forbidden()
	}
	return nil
}

// CheckDispatch revalidates the original member and revision under the registration lock.
func (b *Base) CheckDispatch(ctx context.Context, tx db.Tx, record domain.Registration, command SpawnCommand) error {
	if record.AccessRevision != command.AccessRevision {
		return public.ErrWorkspaceRestarted
	}
	if !record.VisibleTo(command.Scope) {
		return public.ErrNotFound()
	}
	return b.CheckMember(ctx, tx, record.TenantID, command.Scope)
}
