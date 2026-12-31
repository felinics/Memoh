package pairing

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

type receiptMember struct {
	use, manage bool
	err         error
}

func (m receiptMember) HasMemberPermissionTx(_ context.Context, _ db.Reader, _ iampub.TenantActor, perm authctx.Permission) (bool, error) {
	return perm == public.PermUse && m.use || perm == public.PermManage && m.manage, m.err
}

func (receiptMember) LockMemberForPermissionTx(context.Context, db.Tx, iampub.TenantActor, authctx.Permission) (bool, error) {
	panic("read-only enrollment operations must not lock members")
}

func TestEnrollmentRegistrationAndReceipt(t *testing.T) {
	t.Parallel()
	tenant, actor, attempt := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	locked := store.Enrollment{
		ID: uuid.NewV7(), TenantID: tenant, CreatedByActorID: actor,
	}
	for _, tc := range []struct {
		scope                  domain.OwnerScope
		owner                  uuid.UUID
		preset, fallback, want string
	}{
		{domain.OwnerScopeUser, actor, "preset", "host", "preset"},
		{domain.OwnerScopeTenant, uuid.Nil(), "", "host", "host"},
		{domain.OwnerScopeUser, actor, "", "", "workspace-" + locked.ID.String()[:8]},
	} {
		locked.OwnerScope, locked.DisplayName = tc.scope, tc.preset
		ws, err := registrationFromEnrollment(locked, tc.fallback, attempt, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if ws.RegistrationAttemptID == nil || *ws.RegistrationAttemptID != attempt || ws.ID.IsZero() ||
			ws.OwnerUserID != tc.owner || ws.Lifecycle != domain.Registered {
			t.Fatalf("unexpected enrollment registration: %+v", ws)
		}
		want := EnrollmentReceipt{
			WorkspaceID: ws.ID, WorkspaceName: tc.want, TenantID: tenant, OwnerScope: tc.scope, AttemptID: attempt,
		}
		if got := receiptFromRegistration(ws, attempt); got != want {
			t.Fatalf("receipt = %+v, want %+v", got, want)
		}
	}
}

func TestReceiptRequiresSessionAndAttemptBeforeStorage(t *testing.T) {
	t.Parallel()
	tx := dbtest.NewFakeTransactor()
	svc := New(Dependencies{Base: shared.New(shared.Deps{Store: store.New(), TenantTx: tx})})
	actor, tenant := uuid.NewV7(), uuid.NewV7()
	ctx := authctxtest.WithCustomer(t.Context(), actor, tenant, public.PermUse)
	_, err := svc.GetWorkspaceEnrollmentReceipt(ctx, tenant, uuid.Nil())
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	for _, kind := range []authctx.CredentialKind{authctx.CredentialPAT, authctx.CredentialTenantAPIKey} {
		machine := authctxtest.Machine(actor, tenant, kind, public.PermUse, public.PermManage)
		machine.SessionID = iampub.NewSessionID().String()
		_, err = svc.GetWorkspaceEnrollmentReceipt(authctx.WithContext(t.Context(), machine), tenant, uuid.NewV7())
		_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeForbidden)
	}
	if len(tx.WriteCalls)+len(tx.ReadCalls) != 0 {
		t.Fatal("rejected receipt request reached storage")
	}
}

func TestReceiptRecoveryRequiresOriginalRegistrationAndCurrentRights(t *testing.T) {
	t.Parallel()
	actor, tenant, attempt := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	caller := domain.Caller{MemberID: actor, Session: true}
	user := authctxtest.WithCustomer(t.Context(), actor, tenant, public.PermUse)
	manager := authctxtest.WithCustomer(t.Context(), actor, tenant, public.PermUse, public.PermManage)
	private, err := domain.NewRegistration(tenant, "host", domain.OwnerScopeUser, actor, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	private.RegistrationAttemptID = &attempt
	team := private
	team.OwnerScope, team.OwnerUserID = domain.OwnerScopeTenant, uuid.Nil()
	member := receiptMember{use: true}
	admin := receiptMember{use: true, manage: true}
	check := func(ctx context.Context, grants receiptMember, ws domain.Registration) error {
		svc := New(Dependencies{Base: shared.New(shared.Deps{Members: grants})})
		return svc.checkReceiptAccess(ctx, dbtest.FakeReader(), caller, tenant, attempt, ws)
	}
	if err = check(user, member, private); err != nil {
		t.Fatalf("private owner: %v", err)
	}
	if err = check(manager, admin, team); err != nil {
		t.Fatalf("team manager: %v", err)
	}
	missing := func(err error) {
		t.Helper()
		_ = apperrtest.RequireError(t, err, apperr.KindNotFound, public.CodeNotFound)
	}
	missing(check(user, admin, team))
	missing(check(manager, member, team))
	missing(check(manager, receiptMember{manage: true}, team))
	missing(check(user, receiptMember{}, private))
	for _, mutate := range []func(*domain.Registration){
		func(ws *domain.Registration) { ws.TenantID = uuid.NewV7() },
		func(ws *domain.Registration) { ws.OwnerUserID = uuid.NewV7() },
		func(ws *domain.Registration) { ws.Lifecycle = domain.Deleted },
		func(ws *domain.Registration) { ws.RegistrationAttemptID = nil },
		func(ws *domain.Registration) { ws.RegistrationAttemptID = new(uuid.NewV7()) },
		func(ws *domain.Registration) { ws.AccessRevision = 2 },
	} {
		ws := private
		mutate(&ws)
		missing(check(manager, admin, ws))
	}
	team.AccessRevision = 1
	missing(check(manager, admin, team))
	outage := errors.New("membership unavailable")
	if err = check(user, receiptMember{err: outage}, private); !errors.Is(err, outage) {
		t.Fatalf("membership dependency error = %v, want %v", err, outage)
	}
}
