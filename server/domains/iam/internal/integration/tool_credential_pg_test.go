package integration_test

import (
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

func TestToolCredentialRechecksExecutionOriginPG(t *testing.T) {
	t.Parallel()

	const required authctx.Permission = "ext:resource:use"
	contrib := iamspi.FromRolePermissionSet(app.RolePermissionSet{
		TenantRoles: map[string][]authctx.Permission{string(public.RoleOwner): {required}},
	})
	h := newIAMServiceHarness(t, withPermContributors(contrib))
	ctx, now := t.Context(), h.currentNow()
	user := h.seedUser()
	other := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "other@example.com", "other@example.com" })
	tenant := h.seedTenant(user.ID)
	second := h.seedTenant(user.ID, func(tm *public.Tenant) { tm.Slug = "second-tenant" })
	h.seedMember(tenant.ID, user.ID, public.RoleOwner, now)
	h.seedMember(tenant.ID, other.ID, public.RoleOwner, now)
	h.seedMember(second.ID, user.ID, public.RoleOwner, now)
	actor := public.TenantActor{TenantID: tenant.ID, ActorID: user.ID}
	session, _ := h.seedSession(user.ID)
	issue := func(scope authctx.Permission, expiry *time.Time) (uuid.UUID, uuid.UUID) {
		t.Helper()
		in := public.CreateCredentialInput{Name: string(scope), Scopes: []string{string(scope)}, ExpiresAt: expiry}
		pat, err := h.credSvc.CreatePersonalAccessToken(ctx, public.CreatePersonalAccessTokenInput{
			UserID: user.ID, ScopedTenantID: &tenant.ID, CreateCredentialInput: in,
		})
		okResult(t, err)
		key, err := h.credSvc.CreateTenantAPIKey(ctx, public.CreateTenantAPIKeyInput{TenantActor: actor, CreateCredentialInput: in})
		okResult(t, err)
		return pat.PAT.ID, key.Key.ID
	}
	pat, key := issue(required, nil)
	limitedPAT, limitedKey := issue(public.PermTenantRead, nil)
	member, otherMember := user.ID.UUID(), other.ID.UUID()
	check := func(tenantID public.TenantID, userID, principal uuid.UUID, kind authctx.CredentialKind, id string) error {
		return h.credSvc.CheckMemberCredential(ctx, tenantID.UUID(), userID, principal, kind, id, required)
	}
	deny := func(err error) {
		t.Helper()
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	}
	sid := public.FormatSessionID(session.ID)
	pid, kid := public.FormatPersonalAccessTokenID(pat), public.FormatTenantAPIKeyID(key)
	h.advance(2 * time.Minute)
	origins := []struct {
		kind      authctx.CredentialKind
		id        string
		principal uuid.UUID
	}{
		{authctx.CredentialSession, sid, member},
		{authctx.CredentialPAT, pid, pat},
		{authctx.CredentialTenantAPIKey, kid, key},
	}
	for _, tc := range origins {
		okResult(t, check(tenant.ID, member, tc.principal, tc.kind, tc.id))
		deny(h.credSvc.CheckMemberCredential(ctx, tenant.ID.UUID(), member, tc.principal, tc.kind, tc.id, ""))
		deny(check(tenant.ID, otherMember, tc.principal, tc.kind, tc.id))
		deny(check(tenant.ID, member, tc.principal, tc.kind, tc.principal.String()))
		if tc.kind == authctx.CredentialSession {
			deny(check(tenant.ID, otherMember, otherMember, tc.kind, tc.id))
		} else {
			deny(check(tenant.ID, member, member, tc.kind, tc.id))
			deny(check(second.ID, member, tc.principal, tc.kind, tc.id))
		}
	}
	deny(check(tenant.ID, member, limitedPAT, authctx.CredentialPAT, public.FormatPersonalAccessTokenID(limitedPAT)))
	deny(check(tenant.ID, member, limitedKey, authctx.CredentialTenantAPIKey, public.FormatTenantAPIKeyID(limitedKey)))
	deny(check(tenant.ID, member, pat, authctx.CredentialPAT, kid))
	deny(check(tenant.ID, member, member, "unknown", sid))
	if got := h.getSession(user.ID, session.ID); !got.LastSeenAt.Equal(session.LastSeenAt) || !got.ExpiresAt.Equal(session.ExpiresAt) {
		t.Fatal("checking a credential refreshed the session")
	}

	checkAll := func(allowed bool) {
		t.Helper()
		for _, tc := range origins {
			err := check(tenant.ID, member, tc.principal, tc.kind, tc.id)
			if allowed {
				okResult(t, err)
			} else {
				deny(err)
			}
		}
	}
	tenant.SuspendedAt = &now
	h.updateTenantRow(tenant)
	checkAll(false)
	tenant.SuspendedAt = nil
	h.updateTenantRow(tenant)
	h.setUserStatus(user.ID, public.UserSuspended)
	checkAll(false)
	h.setUserStatus(user.ID, public.UserActive)
	h.deleteMember(tenant.ID, user.ID)
	checkAll(false)
	h.seedMember(tenant.ID, user.ID, public.RoleMember, now)
	checkAll(false)
	h.deleteMember(tenant.ID, user.ID)
	h.seedMember(tenant.ID, user.ID, public.RoleOwner, now)
	checkAll(true)

	session.RevokedAt = new(h.currentNow())
	h.updateSessionRow(session)
	okResult(t, h.credSvc.RevokePersonalAccessToken(ctx, user.ID, pat))
	okResult(t, h.credSvc.RevokeTenantAPIKey(ctx, actor, key))
	checkAll(false)

	// A new login or key cannot extend the original records' lifetimes.
	login, _ := h.seedSession(user.ID)
	shortPAT, oldKey := issue(required, &login.ExpiresAt)
	_, err := h.credSvc.RotateTenantAPIKey(ctx, actor, public.RotateCredentialInput{ID: oldKey, Grace: new(time.Minute)})
	okResult(t, err)
	checkAll(false)
	oldKeyID := public.FormatTenantAPIKeyID(oldKey)
	okResult(t, check(tenant.ID, member, oldKey, authctx.CredentialTenantAPIKey, oldKeyID))
	h.advance(time.Minute)
	deny(check(tenant.ID, member, oldKey, authctx.CredentialTenantAPIKey, oldKeyID))
	shortID := public.FormatPersonalAccessTokenID(shortPAT)
	loginID := public.FormatSessionID(login.ID)
	okResult(t, check(tenant.ID, member, shortPAT, authctx.CredentialPAT, shortID))
	okResult(t, check(tenant.ID, member, member, authctx.CredentialSession, loginID))
	h.advance(59 * time.Minute)
	deny(check(tenant.ID, member, shortPAT, authctx.CredentialPAT, shortID))
	deny(check(tenant.ID, member, member, authctx.CredentialSession, loginID))
}
