package integration_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/nativesession"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

type nativeHookLog struct {
	txTargets   []iamspi.NativeSessionRevocationTarget
	postCommits []public.SessionID
}

type expectedBinding struct {
	tenant     public.TenantID
	session    public.SessionID
	credential uuid.UUID
}

func (b *expectedBinding) VerifyNativeLinkCredentialTx(_ context.Context, r db.Reader, tenant public.TenantID, session public.SessionID, id uuid.UUID) (bool, error) {
	return r != nil && tenant == b.tenant && session == b.session && id == b.credential, nil
}

func newNativeSessionForHarness(
	h *iamServiceHarness,
	hooks []iamspi.NativeSessionRevocationHook,
	linkChecker iamspi.NativeLinkCredentialChecker,
) *nativesession.Service {
	revoker := shared.NewNativeRevocationCoordinator(h.store, hooks, h.negCache, nil)
	svc := nativesession.New(nativesession.Deps{
		Store:            h.store,
		Sessions:         h.sessions,
		NativeRevoker:    revoker,
		LinkCredChecker:  linkChecker,
		Security:         h.security,
		Rates:            h.rates,
		Policy:           h.policy,
		Clock:            h.clock,
		CustomerSettings: h.settings,
		FedSettings:      h.fedSettings,
	})
	return svc
}

func TestGlobalNativeResolversSeeExpiredConfirmationPG18(t *testing.T) {
	t.Parallel()
	h := newIAMServiceHarness(t, withFakeLimiter())
	ctx := t.Context()
	user := h.seedUser()
	session, grant := h.seedSession(user.ID)
	rootHash := sha256.Sum256([]byte(grant))
	ticketHash := sha256.Sum256([]byte(uuid.NewV7().String()))
	_, err := h.observer.Exec(ctx, `WITH parent AS (
		UPDATE public.iam_sessions SET session_source='native',link_tenant_id=uuidv7()
		WHERE id=$1 RETURNING id,user_id,link_tenant_id
	), pending AS (
		INSERT INTO public.iam_native_session_pending_confirmations
			(session_id,user_id,link_tenant_id,enrollment_id,workspace_id,workspace_credential_id,confirm_expires_at)
		SELECT id,user_id,link_tenant_id,uuidv7(),uuidv7(),uuidv7(),now()-interval '1 second' FROM parent RETURNING *
	)
	INSERT INTO public.iam_native_tickets
		(id,token_sha256,session_id,user_id,tenant_id,audience,context_generation,workspace_credential_id,expires_at)
	SELECT uuidv7(),$2,session_id,user_id,link_tenant_id,'LINK',1,workspace_credential_id,now()+interval '1 minute' FROM pending`, session.ID, ticketHash[:])
	okResult(t, err)
	okResult(t, h.appPool.WithinGlobalRead(ctx, nil, func(c context.Context, r db.GlobalReader) error {
		_, rootErr := h.store.ResolveNativeRootGrant(c, r, rootHash[:])
		_, ticketErr := h.store.ResolveNativeTicketByHash(c, r, ticketHash[:])
		for name, resolveErr := range map[string]error{"root": rootErr, "ticket": ticketErr} {
			expired, ok := errors.AsType[*store.ExpiredConfirmationError](resolveErr)
			if !ok || expired.SessionID.UUID() != session.ID || expired.UserID != user.ID {
				t.Errorf("%s missed the pending confirmation: %v", name, resolveErr)
			}
		}
		return nil
	}))
}

func TestNativeSessionLifecycleIsolationTicketsTeamSwitchAndRevocationHooksPG18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	h := newIAMServiceHarness(t, withFakeLimiter())
	ctx := t.Context()

	var hookLog nativeHookLog
	hook := func(_ context.Context, _ db.GlobalTx, target iamspi.NativeSessionRevocationTarget) (iamspi.PostCommitFunc, error) {
		hookLog.txTargets = append(hookLog.txTargets, target)
		sid := target.SessionID
		return func(context.Context) error {
			hookLog.postCommits = append(hookLog.postCommits, sid)
			return nil
		}, nil
	}
	checker := &expectedBinding{}
	nativeSvc := newNativeSessionForHarness(h, []iamspi.NativeSessionRevocationHook{hook}, checker)

	owner := h.seedUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "native-owner@example.com", "native-owner@example.com"
	})
	member := h.seedUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "native-member@example.com", "native-member@example.com"
	})
	teamA := h.seedTenant(owner.ID, func(tm *public.Tenant) { tm.Slug = "native-team-a"; tm.DisplayName = "Native Team A" })
	teamB := h.seedTenant(owner.ID, func(tm *public.Tenant) { tm.Slug = "native-team-b"; tm.DisplayName = "Native Team B" })
	h.seedMember(teamA.ID, member.ID, public.RoleMember, h.currentNow())
	h.seedMember(teamB.ID, member.ID, public.RoleAdmin, h.currentNow())

	stepUpAt := h.currentNow()
	browserSess, _ := h.seedSession(member.ID, func(s *public.Session) {
		s.AAL = shared.AAL2
		s.StepUpVerifiedAt = &stepUpAt
	})
	browserActor := public.SessionActor{UserID: member.ID, SessionID: browserSess.ID}

	// 1. StartNativeLogin + InspectNativeLogin + ApproveNativeLogin + PollNativeLogin (PKCE + single-use).
	verifier := strings.Repeat("k", 43)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	startRes, err := nativeSvc.StartNativeLogin(ctx, public.StartNativeLoginInput{
		ClientName:        "MacBook Pro Daemon",
		VerifierChallenge: challenge,
		ClientIP:          "198.51.100.42",
		UserAgent:         "memohd/2.0",
	})
	if err != nil {
		t.Fatalf("StartNativeLogin: %v", err)
	}

	details, err := nativeSvc.InspectNativeLogin(ctx, browserActor, startRes.UserCode, "203.0.113.10")
	if err != nil || details.ClientName != "MacBook Pro Daemon" || len(details.AvailableTeams) != 2 {
		t.Fatalf("InspectNativeLogin = (%+v, %v)", details, err)
	}

	if approveErr := nativeSvc.ApproveNativeLogin(ctx, browserActor, startRes.UserCode, &teamA.ID, "203.0.113.10"); approveErr != nil {
		t.Fatalf("ApproveNativeLogin: %v", approveErr)
	}

	// Wrong PKCE verifier fails without consuming the approved ceremony.
	_, wrongVerErr := nativeSvc.PollNativeLogin(ctx, startRes.DeviceCode, strings.Repeat("x", 43), "198.51.100.42")
	_ = apperrtest.RequireError(t, wrongVerErr, apperr.KindUnauthenticated, public.CodeNativeLoginInvalidVerifier)

	// Matching PKCE verifier redeems once and creates a native session without copying browser Step-Up.
	pollRes, err := nativeSvc.PollNativeLogin(ctx, startRes.DeviceCode, verifier, "198.51.100.42")
	if err != nil || pollRes.Status != public.NativeLoginPollApproved || pollRes.GrantToken == "" || pollRes.TenantID != teamA.ID || pollRes.ContextGeneration != 1 {
		t.Fatalf("PollNativeLogin = (%+v, %v)", pollRes, err)
	}

	// Single-use enforcement: replay of PollNativeLogin fails.
	_, replayErr := nativeSvc.PollNativeLogin(ctx, startRes.DeviceCode, verifier, "198.51.100.42")
	_ = apperrtest.RequireError(t, replayErr, apperr.KindPrecondition, public.CodeDeviceAlreadyConsumed)

	// Browser Step-Up timestamp must never be copied onto the native session, and native session cannot approve logins.
	storedNative := h.getSession(member.ID, pollRes.SessionID.UUID())
	if storedNative.StepUpVerifiedAt != nil || storedNative.SessionSource != domain.SessionSourceNative {
		t.Fatalf("native session metadata = %+v, want nil StepUpVerifiedAt and session_source=native", storedNative)
	}
	_, nativeInspectErr := nativeSvc.InspectNativeLogin(ctx, public.SessionActor{UserID: member.ID, SessionID: pollRes.SessionID.UUID()}, startRes.UserCode, "198.51.100.42")
	_ = apperrtest.RequireError(t, nativeInspectErr, apperr.KindPermissionDenied, authctx.CodeCustomerOnly)

	// 2. Browser cookie query path strictly rejects native root grant (session_source = 'browser' filter).
	_, _, cookieErr := h.credSvc.ResolveCredential(ctx, public.CredentialRequest{
		Token: pollRes.GrantToken, Kind: authctx.CredentialSession,
	})
	_ = apperrtest.RequireError(t, cookieErr, apperr.KindUnauthenticated, authctx.CodeInvalidToken)

	// 3. Issue API ticket (MEMBER in teamA): same permissions as web frontend, never admin, never renews parent session.
	apiTicket, err := nativeSvc.IssueNativeTicket(ctx, public.IssueNativeTicketInput{
		UserID: member.ID, SessionID: pollRes.SessionID, Audience: public.NativeTicketAudienceAPI, ExpectedContextGeneration: 1,
	})
	if err != nil {
		t.Fatalf("IssueNativeTicket(API): %v", err)
	}
	ac, rec, err := h.credSvc.ResolveCredential(ctx, public.CredentialRequest{
		Token: apiTicket.AccessToken, Kind: authctx.CredentialSession,
		TenantID: teamA.ID.UUID(), TenantSupplied: true, TenantHeaderExplicit: true,
		NativeTicketAudience: public.NativeTicketAudienceAPI,
	})
	if err != nil || rec != nil {
		t.Fatalf("ResolveCredential(API ticket) = (%+v, rec=%v, err=%v)", ac, rec != nil, err)
	}
	if ac.Plane != authctx.PlaneCustomer || ac.CredentialKind != authctx.CredentialSession ||
		ac.ActorID != member.ID.UUID() || ac.SessionID != pollRes.SessionID.String() || ac.TenantID != teamA.ID.UUID() {
		t.Fatalf("unexpected API ticket AuthContext: %+v", ac)
	}
	if !slices.Contains(ac.Permissions, public.PermTenantRead) || slices.Contains(ac.Permissions, public.PermTenantWrite) {
		t.Fatalf("MEMBER API ticket permissions = %v, want PermTenantRead without PermTenantWrite", ac.Permissions)
	}

	// Mismatched tenant header on API ticket is rejected with CodeTenantForbidden.
	_, _, mismatchErr := h.credSvc.ResolveCredential(ctx, public.CredentialRequest{
		Token: apiTicket.AccessToken, Kind: authctx.CredentialSession,
		TenantID: teamB.ID.UUID(), TenantSupplied: true, TenantHeaderExplicit: true,
		NativeTicketAudience: public.NativeTicketAudienceAPI,
	})
	_ = apperrtest.RequireError(t, mismatchErr, apperr.KindPermissionDenied, public.CodeTenantForbidden)

	// 4. Bind link_tenant_id via NativeSessionLinkCoordinator, mint LINK ticket, and verify via NativeLinkTicketResolver.
	wsCredID := uuid.NewV7()
	if bindErr := h.appPool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		snap, coordErr := nativeSvc.LockAndSetNativeLinkTenantTx(txCtx, tx, pollRes.SessionID, member.ID, teamA.ID, h.currentNow())
		if coordErr != nil {
			return coordErr
		}
		if !snap.Found || snap.LinkTenantID != teamA.ID || !snap.IsActiveAt(h.currentNow()) {
			t.Fatalf("unexpected bound NativeSessionSnapshot: %+v", snap)
		}
		return nil
	}); bindErr != nil {
		t.Fatalf("LockAndSetNativeLinkTenantTx: %v", bindErr)
	}
	*checker = expectedBinding{tenant: teamA.ID, session: pollRes.SessionID, credential: wsCredID}
	linkInput := public.IssueNativeTicketInput{
		UserID: member.ID, SessionID: pollRes.SessionID, Audience: public.NativeTicketAudienceLink,
		ExpectedContextGeneration: 1, TenantID: &teamA.ID, WorkspaceCredentialID: &wsCredID,
	}
	t.Run("missing checker fails closed only for link", func(t *testing.T) {
		unwired := newNativeSessionForHarness(h, nil, nil)
		denied, issueErr := unwired.IssueNativeTicket(ctx, linkInput)
		_ = apperrtest.RequireError(t, issueErr, apperr.KindInternal, public.CodeStoreFailed)
		if denied.AccessToken != "" {
			t.Fatal("unwired service issued a link ticket")
		}
		for _, audience := range []public.NativeTicketAudience{public.NativeTicketAudienceAPI, public.NativeTicketAudienceConnector} {
			ticket, ticketErr := unwired.IssueNativeTicket(ctx, public.IssueNativeTicketInput{
				UserID: member.ID, SessionID: pollRes.SessionID, Audience: audience, ExpectedContextGeneration: 1,
			})
			if ticketErr != nil || ticket.AccessToken == "" {
				t.Fatalf("issue %v: %v", audience, ticketErr)
			}
		}
	})
	linkTicket, err := nativeSvc.IssueNativeTicket(ctx, linkInput)
	if err != nil {
		t.Fatalf("IssueNativeTicket(LINK): %v", err)
	}
	resolvedLink, err := h.credSvc.ResolveNativeLinkTicket(ctx, linkTicket.AccessToken, wsCredID)
	if err != nil || resolvedLink.SessionID != pollRes.SessionID || resolvedLink.TenantID != teamA.ID || resolvedLink.WorkspaceCredentialID != wsCredID {
		t.Fatalf("ResolveNativeLinkTicket = (%+v, %v)", resolvedLink, err)
	}
	if _, wrongCredErr := h.credSvc.ResolveNativeLinkTicket(ctx, linkTicket.AccessToken, uuid.NewV7()); wrongCredErr == nil {
		t.Fatal("expected wrong expectedCredentialID to fail ResolveNativeLinkTicket")
	}

	// 5. SwitchNativeTeam increments context_generation and immediately invalidates prior API ticket.
	switched, err := nativeSvc.SwitchNativeTeam(ctx, public.SwitchNativeTeamInput{
		UserID: member.ID, SessionID: pollRes.SessionID, TargetTenantID: teamB.ID, ExpectedContextGeneration: 1,
	})
	if err != nil || switched.TenantID != teamB.ID || switched.ContextGeneration != 2 {
		t.Fatalf("SwitchNativeTeam = (%+v, %v)", switched, err)
	}
	_, _, staleTicketErr := h.credSvc.ResolveCredential(ctx, public.CredentialRequest{
		Token: apiTicket.AccessToken, Kind: authctx.CredentialSession,
		TenantID: teamA.ID.UUID(), TenantSupplied: true, TenantHeaderExplicit: true,
		NativeTicketAudience: public.NativeTicketAudienceAPI,
	})
	_ = apperrtest.RequireError(t, staleTicketErr, apperr.KindUnauthenticated, authctx.CodeInvalidToken)

	// 6. Second native device D2 stays live when D1 is revoked via RevokeNativeSession,
	// and D1 revocation fires NativeSessionRevocationHooks + PostCommitFunc strictly after commit.
	d2Digest := sha256.Sum256([]byte("second-native-device"))
	d2ID := uuid.NewV4()
	if createErr := h.appPool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		_, errCreate := h.store.CreateNativeSession(
			txCtx, tx, d2ID, member.ID, d2Digest[:], "memohd/2.0", "198.51.100.0/24",
			&teamB.ID, h.currentNow(), h.currentNow().Add(24*time.Hour), h.currentNow().Add(72*time.Hour),
		)
		return errCreate
	}); createErr != nil {
		t.Fatalf("seed second native session: %v", createErr)
	}

	revoked, err := nativeSvc.RevokeNativeSession(ctx, member.ID, pollRes.SessionID, pollRes.SessionID)
	if err != nil || !revoked {
		t.Fatalf("RevokeNativeSession(D1) = (%v, %v), want (true, nil)", revoked, err)
	}
	if len(hookLog.txTargets) != 1 || hookLog.txTargets[0].SessionID != pollRes.SessionID || hookLog.txTargets[0].LinkTenantID != teamA.ID {
		t.Fatalf("txTargets = %+v, want D1 with link_tenant=teamA", hookLog.txTargets)
	}
	if !slices.Equal(hookLog.postCommits, []public.SessionID{pollRes.SessionID}) {
		t.Fatalf("postCommits = %v, want [%s]", hookLog.postCommits, pollRes.SessionID)
	}
	// Verify sibling native device D2 and browser session remain active.
	d2After := h.getSession(member.ID, d2ID)
	browserAfter := h.getSession(member.ID, browserSess.ID)
	if d2After.RevokedAt != nil || browserAfter.RevokedAt != nil {
		t.Fatalf("single-device revoke must not affect other sessions: d2=%v browser=%v", d2After.RevokedAt, browserAfter.RevokedAt)
	}
}

func TestNativeSnapshotsAndMemberAccessHooksPG18(t *testing.T) {
	t.Parallel()
	var called, committed []bool
	var target public.TenantMemberInput
	hook := func(_ context.Context, _ db.Tx, tenant public.TenantID, user public.UserID, sharedOnly bool) (iamspi.PostCommitFunc, error) {
		if tenant != target.TenantID || user != target.UserID {
			return nil, shared.NotConfigured("expected revocation scope")
		}
		called = append(called, sharedOnly)
		return func(context.Context) error {
			committed = append(committed, sharedOnly)
			return nil
		}, nil
	}
	h := newIAMServiceHarness(t, withPermContributors(iamspi.FromRolePermissionSet(app.RolePermissionSet{
		TenantRoles: map[string][]authctx.Permission{
			"OWNER": {"workspace:use", "workspace:manage"}, "ADMIN": {"workspace:use", "workspace:manage"}, "MEMBER": {"workspace:use"},
		},
	})), func(c *harnessConfig) { c.memberAccessHooks = []iamspi.MemberAccessRevocationHook{hook} })
	ctx, now := t.Context(), h.currentNow()
	owner := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "owner@example.org", "owner@example.org" })
	admin := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "admin@example.org", "admin@example.org" })
	tenant := h.seedTenant(owner.ID, func(tm *public.Tenant) { tm.Slug, tm.DisplayName = "snapshots", "Snapshots" })
	target = public.TenantMemberInput{TenantID: tenant.ID, ActorID: owner.ID, UserID: admin.ID}
	h.seedMember(tenant.ID, owner.ID, public.RoleOwner, now)
	h.seedMember(tenant.ID, admin.ID, public.RoleAdmin, now)
	native := newNativeSessionForHarness(h, nil, nil)
	ids := []public.SessionID{public.NewSessionID(), public.NewSessionID(), public.NewSessionID()}
	for i, user := range []public.UserID{owner.ID, admin.ID} {
		digest := sha256.Sum256([]byte(ids[i].String()))
		okResult(t, h.appPool.WithinGlobalTx(ctx, nil, func(c context.Context, tx db.GlobalTx) error {
			_, err := h.store.CreateNativeSession(c, tx, ids[i].UUID(), user, digest[:], "device", "198.51.100.0/24",
				&tenant.ID, now, now.Add(time.Hour), now.Add(2*time.Hour))
			return err
		}))
	}
	check := func(present, manage bool) {
		t.Helper()
		okResult(t, h.appPool.WithinTenantRead(ctx, tenant.ID.UUID(), func(c context.Context, r db.Reader) error {
			rows, err := native.ListNativeSessionAuthSnapshots(c, r, tenant.ID, append(slices.Clone(ids), ids[1]))
			if err != nil {
				return err
			}
			row, found := rows[ids[1]]
			if found != present || row.CanUse != present || row.CanManage != manage ||
				!rows[ids[0]].CanManage || !rows[ids[0]].CanUse || rows[ids[2]].SessionID != (public.SessionID{}) {
				t.Fatalf("unexpected snapshot grants: %+v", rows)
			}
			return nil
		}))
	}
	check(true, true)
	for _, role := range []public.Role{public.RoleMember, public.RoleAdmin} {
		_, err := h.tenantSvc.UpdateMemberRole(ctx, public.UpdateMemberRoleInput{TenantMemberInput: target, Role: role})
		okResult(t, err)
		check(true, role == public.RoleAdmin)
	}
	okResult(t, h.tenantSvc.RemoveMember(ctx, target))
	check(false, false)
	if !slices.Equal(called, []bool{true, false}) || !slices.Equal(committed, called) {
		t.Fatalf("revocation scopes: transaction=%v post-commit=%v", called, committed)
	}
}
