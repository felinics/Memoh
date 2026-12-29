package shared

import (
	"context"
	"errors"
	"testing"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type membership struct {
	tenant, member  uuid.UUID
	active, allowed bool
	err             error
}

func (m *membership) LockMemberForPermissionTx(ctx context.Context, tx db.Tx, actor iampub.TenantActor, required authctx.Permission) (bool, error) {
	return m.HasMemberPermissionTx(ctx, tx, actor, required)
}

func (m *membership) HasMemberPermissionTx(_ context.Context, _ db.Reader, actor iampub.TenantActor, required authctx.Permission) (bool, error) {
	return actor.TenantID.UUID() == m.tenant && actor.ActorID.UUID() == m.member && required == public.PermUse && m.active && m.allowed, m.err
}

func TestWorkspaceCallerKeepsMemberAndPrincipalSeparate(t *testing.T) {
	t.Parallel()
	tenant, user := uuid.NewV7(), uuid.NewV7()
	session := authctxtest.Customer(user, tenant, public.PermUse)
	patID := iampub.NewPersonalAccessTokenID()
	pat := authctxtest.Machine(user, tenant, authctx.CredentialPAT, public.PermUse)
	pat.CredentialID = patID.String()
	keyID := iampub.NewTenantAPIKeyID()
	key := authctxtest.Machine(keyID.UUID(), tenant, authctx.CredentialTenantAPIKey, public.PermUse)
	key.CredentialID, key.CredentialIssuerID = keyID.String(), user
	for _, tc := range []struct {
		ac        authctx.AuthContext
		principal uuid.UUID
		session   bool
	}{
		{session, user, true},
		{pat, patID.UUID(), false},
		{key, keyID.UUID(), false},
	} {
		t.Run(string(tc.ac.CredentialKind), func(t *testing.T) {
			ctx := authctx.WithContext(t.Context(), tc.ac)
			caller, actor, err := ExecutionActor(ctx, tenant)
			if err != nil || caller.MemberID != user || caller.Session != tc.session || actor.ActorID != tc.principal || actor.ActorType != string(tc.ac.Plane) {
				t.Fatalf("wrong member or execution principal: %v, %v, %v", caller, actor, err)
			}
			m := &membership{tenant: tenant, member: user, active: true, allowed: true}
			b := New(Deps{Members: m})
			if err = b.lockMember(ctx, db.Tx{}, tenant, caller); err != nil {
				t.Fatalf("did not lock the member behind the request: %v", err)
			}
			w := domain.Registration{OwnerScope: domain.OwnerScopeTenant, TenantID: tenant, ID: public.NewWorkspaceID(), AccessRevision: 5}
			a := ForwardAccess{Tenant: tenant, Scope: caller, Principal: actor.ActorID, Revision: w.AccessRevision}
			if err = b.CheckForwardAccess(t.Context(), db.Tx{}, w, a); err != nil || a.ValidClientScope() != tc.session {
				t.Fatalf("incorrect forwarded identity: %v", err)
			}
			if !tc.session {
				_, err = b.LockForChange(ctx, db.Tx{}, tenant, w.ID, caller)
				_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
			}
			tc.ac.Permissions = []authctx.Permission{public.PermConnect}
			_, err = Caller(authctx.WithContext(t.Context(), tc.ac), tenant)
			_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
			m.active = false
			_ = apperrtest.RequireCode(t, b.lockMember(ctx, db.Tx{}, tenant, caller), authctx.CodeForbidden)
			_ = apperrtest.RequireCode(t, b.CheckForwardAccess(t.Context(), db.Tx{}, w, a), authctx.CodeForbidden)
		})
	}
}

func TestWorkspaceCallerRejectsUnverifiedIdentities(t *testing.T) {
	t.Parallel()
	tenant, user := uuid.NewV7(), uuid.NewV7()
	suspended := authctxtest.Customer(user, tenant, public.PermUse)
	suspended.TenantSuspended = true
	for _, ac := range []authctx.AuthContext{
		suspended,
		authctxtest.Customer(user, uuid.NewV7(), public.PermUse),
		{Plane: authctx.PlaneCustomer, ActorID: user, TenantID: tenant, Permissions: []authctx.Permission{public.PermUse}},
		authctxtest.Machine(user, tenant, authctx.CredentialMachine, public.PermUse, public.PermConnect),
		authctxtest.Machine(user, tenant, authctx.CredentialTenantAPIKey, public.PermUse),
		authctxtest.Machine(user, tenant, authctx.CredentialPAT, public.PermUse),
	} {
		caller, actor, err := ExecutionActor(authctx.WithContext(t.Context(), ac), tenant)
		_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
		if caller != (domain.Caller{}) || actor != (authctx.TenantAuditActor{}) {
			t.Fatal("denied request retained an identity")
		}
	}
	_, err := Caller(t.Context(), tenant)
	_ = apperrtest.RequireCode(t, err, authctx.CodeUnauthenticated)
}

func TestWorkspaceRechecksMembershipAndRevisionAtDispatchAndDelivery(t *testing.T) {
	t.Parallel()
	tenant, user := uuid.NewV7(), uuid.NewV7()
	m := &membership{tenant: tenant, member: user, active: true, allowed: true}
	b := New(Deps{Members: m})
	w := domain.Registration{OwnerScope: domain.OwnerScopeTenant, TenantID: tenant, ID: public.NewWorkspaceID(), Lifecycle: domain.Registered, AccessRevision: 7}
	a := ForwardAccess{Tenant: tenant, Principal: user, Scope: domain.Caller{MemberID: user, Session: true}, Revision: w.AccessRevision}
	cmd := SpawnCommand{Scope: a.Scope, AccessRevision: a.Revision}
	ctx, tx := t.Context(), db.Tx{}
	if err := b.CheckDispatch(ctx, tx, w, cmd); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*ForwardAccess){
		func(a *ForwardAccess) { a.Tenant = uuid.NewV7() },
		func(a *ForwardAccess) { a.Principal = uuid.NewV7() },
		func(a *ForwardAccess) { a.Scope.MemberID = uuid.Nil() },
		func(a *ForwardAccess) { a.Revision++ },
	} {
		other := a
		change(&other)
		_ = apperrtest.RequireCode(t, b.CheckForwardAccess(ctx, tx, w, other), authctx.CodeForbidden)
	}
	stale := cmd
	stale.AccessRevision--
	if err := b.CheckDispatch(ctx, tx, w, stale); !errors.Is(err, public.ErrWorkspaceRestarted) {
		t.Fatalf("dispatch with an obsolete revision: %v", err)
	}
	m.allowed = false
	_ = apperrtest.RequireCode(t, b.lockMember(ctx, tx, tenant, a.Scope), authctx.CodeForbidden)
	_ = apperrtest.RequireCode(t, b.CheckDispatch(ctx, tx, w, cmd), authctx.CodeForbidden)
	_ = apperrtest.RequireCode(t, b.CheckForwardAccess(ctx, tx, w, a), authctx.CodeForbidden)
	m.err = context.DeadlineExceeded
	if err := b.CheckForwardAccess(ctx, tx, w, a); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("membership lookup failure became a denial: %v", err)
	}
}
