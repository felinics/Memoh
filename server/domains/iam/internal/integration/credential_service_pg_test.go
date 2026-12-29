package integration_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

func TestCredentialResolutionEnvironmentScopingNegativeCacheAndPaginationPG(t *testing.T) {
	t.Parallel()

	const extPerm authctx.Permission = "notifications:inbox:read"
	contrib := iamspi.FromRolePermissionSet(app.RolePermissionSet{
		AccountPerms: []authctx.Permission{extPerm},
	})
	h := newIAMServiceHarness(t, withPermContributors(contrib))
	now := h.currentNow()

	user := h.seedUser()
	pendingTenant := h.seedTenant(user.ID, func(tm *public.Tenant) {
		tm.Slug = "pending-restore"
		tm.Status = public.TenantPendingDeletion
		tm.DeleteAfter = new(now.Add(24 * time.Hour))
	})
	h.seedMember(pendingTenant.ID, user.ID, public.RoleOwner, now)

	_, sessionToken := h.seedSession(user.ID, func(s *public.Session) {
		s.ExpiresAt = now.Add(time.Hour)
	})
	livePAT := h.seedPAT(user.ID, []string{string(authctx.SelfRead), string(extPerm), string(public.PermTenantRead)}, nil, func(p *public.PersonalAccessToken) {
		p.Name = "pat-2"
		p.CreatedAt = now.Add(-time.Minute)
	})
	h.seedPAT(user.ID, []string{string(authctx.SelfRead)}, nil, func(p *public.PersonalAccessToken) {
		p.Name = "pat-1"
		p.CreatedAt = now.Add(-2 * time.Minute)
	})
	testPAT, _, _, err := crypto.GenerateStructuredToken("mc_pat_test", 0)
	okResult(t, err)
	unknownPAT, _, _, err := crypto.GenerateStructuredToken("mc_pat_live", 0)
	okResult(t, err)

	// 1. Account-level session carries SelfRead + ExtraAccountPermissions (SPI) and canonical ses_ IDs.
	ac, _, err := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{
		Token: sessionToken,
		Kind:  authctx.CredentialSession,
	})
	okResult(t, err)
	if _, sesErr := public.ParseSessionID(ac.SessionID); sesErr != nil || ac.CredentialID != ac.SessionID {
		t.Fatalf("expected canonical ses_ SessionID/CredentialID, got session=%q cred=%q err=%v", ac.SessionID, ac.CredentialID, sesErr)
	}
	if !slices.Contains(ac.Permissions, authctx.SelfRead) || !slices.Contains(ac.Permissions, extPerm) {
		t.Fatalf("expected account session permissions to include SelfRead + %s, got %v", extPerm, ac.Permissions)
	}

	// 2. RestoreTenant: true grants PermTenantDelete for OWNER of PENDING_DELETION tenant.
	restoreAC, _, err := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{
		Token:                      sessionToken,
		Kind:                       authctx.CredentialSession,
		TenantID:                   pendingTenant.ID.UUID(),
		TenantSupplied:             true,
		AllowPendingDeletionTenant: true,
	})
	okResult(t, err)
	if !slices.Contains(restoreAC.Permissions, public.PermTenantDelete) {
		t.Fatalf("expected RestoreTenant to grant PermTenantDelete, got %v", restoreAC.Permissions)
	}

	// 3. Account-level PAT intersects scopes with AccountPerms (SelfRead + ExtraAccountPermissions).
	patAC, _, err := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{
		Token: livePAT,
		Kind:  authctx.CredentialPAT,
	})
	okResult(t, err)
	if !slices.Contains(patAC.Permissions, authctx.SelfRead) || !slices.Contains(patAC.Permissions, extPerm) || slices.Contains(patAC.Permissions, public.PermTenantRead) {
		t.Fatalf("unexpected account PAT intersected permissions: %v", patAC.Permissions)
	}

	// 4. Test PAT is rejected on live deployment before negative-cache/DB lookup.
	_, _, err = h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{
		Token: testPAT,
		Kind:  authctx.CredentialPAT,
	})
	_ = apperrtest.RequireKind(t, err, apperr.KindUnauthenticated)
	if h.negCache.Hits() != 0 {
		t.Fatalf("test PAT should fail fast before negative cache/DB, got negHits=%d", h.negCache.Hits())
	}

	// 5. NegativeCache sheds repeat invalid PAT DB lookups.
	_, _, err = h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: unknownPAT, Kind: authctx.CredentialPAT})
	_ = apperrtest.RequireKind(t, err, apperr.KindUnauthenticated)
	_, _, err = h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: unknownPAT, Kind: authctx.CredentialPAT})
	_ = apperrtest.RequireKind(t, err, apperr.KindUnauthenticated)
	if h.negCache.Hits() != 1 {
		t.Fatalf("expected 1 negative cache hit on repeat invalid PAT, got %d", h.negCache.Hits())
	}

	// 6. Bidirectional keyset pagination & AAD filter-binding on ListPersonalAccessTokens.
	p1, err := h.credSvc.ListPersonalAccessTokens(t.Context(), public.ListPersonalAccessTokensInput{UserID: user.ID, PageSize: 1})
	if err != nil || len(p1.Items) != 1 || p1.NextPageToken == "" || p1.PrevPageToken != "" {
		t.Fatalf("ListPersonalAccessTokens page1 = (%d items, next=%q, prev=%q, err=%v)", len(p1.Items), p1.NextPageToken, p1.PrevPageToken, err)
	}
	p2, err := h.credSvc.ListPersonalAccessTokens(t.Context(), public.ListPersonalAccessTokensInput{UserID: user.ID, PageSize: 1, PageToken: p1.NextPageToken})
	if err != nil || len(p2.Items) != 1 || p2.NextPageToken != "" || p2.PrevPageToken == "" {
		t.Fatalf("ListPersonalAccessTokens page2 = (%d items, next=%q, prev=%q, err=%v)", len(p2.Items), p2.NextPageToken, p2.PrevPageToken, err)
	}
	backToP1, err := h.credSvc.ListPersonalAccessTokens(t.Context(), public.ListPersonalAccessTokensInput{UserID: user.ID, PageSize: 1, PageToken: p2.PrevPageToken})
	if err != nil || len(backToP1.Items) != 1 || backToP1.Items[0].ID != p1.Items[0].ID || backToP1.PrevPageToken != "" || backToP1.NextPageToken == "" {
		t.Fatalf("ListPersonalAccessTokens prev->page1 = (%+v, err=%v)", backToP1, err)
	}
	_, err = h.credSvc.ListPersonalAccessTokens(t.Context(), public.ListPersonalAccessTokensInput{UserID: user.ID, Query: "pat", PageSize: 1, PageToken: p1.NextPageToken})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, pagination.CodeInvalidPageToken)

	// 7. Negative page_size returns pagination.invalid_page_size on credential list APIs.
	_, err = h.credSvc.ListPersonalAccessTokens(t.Context(), public.ListPersonalAccessTokensInput{UserID: user.ID, PageSize: -1})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, pagination.CodeInvalidPageSize)
	_, err = h.credSvc.ListTenantAPIKeys(t.Context(), public.ListTenantAPIKeysInput{TenantID: pendingTenant.ID, ActorID: user.ID, PageSize: -1})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, pagination.CodeInvalidPageSize)
}

func TestCredentialResolutionOrthogonalTenantSuspensionPG(t *testing.T) {
	t.Parallel()

	h := newIAMServiceHarness(t)
	now := h.currentNow()
	user := h.seedUser()

	suspTenant := h.seedTenant(user.ID, func(tm *public.Tenant) {
		tm.Slug = "susp-active"
		tm.Status = public.TenantActive
		tm.SuspendedAt = new(now.Add(-time.Minute))
	})
	pendSuspTenant := h.seedTenant(user.ID, func(tm *public.Tenant) {
		tm.Slug = "pend-susp"
		tm.Status = public.TenantPendingDeletion
		tm.SuspendedAt = new(now.Add(-time.Minute))
		tm.DeleteAfter = new(now.Add(24 * time.Hour))
	})
	h.seedMember(suspTenant.ID, user.ID, public.RoleOwner, now)
	h.seedMember(pendSuspTenant.ID, user.ID, public.RoleOwner, now)

	_, sessionToken := h.seedSession(user.ID)
	suspPAT := h.seedPAT(user.ID, []string{string(authctx.SelfRead), string(public.PermTenantRead)}, nil)

	// 1. Session on suspended ACTIVE tenant gets lifeline read perms + TenantSuspended=true, never write perms.
	ac, _, err := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{
		Token:          sessionToken,
		Kind:           authctx.CredentialSession,
		TenantID:       suspTenant.ID.UUID(),
		TenantSupplied: true,
	})
	okResult(t, err)
	if ac.TenantID != suspTenant.ID.UUID() || !ac.TenantSuspended || ac.TenantStatus != string(public.TenantActive) {
		t.Fatalf("unexpected suspended AuthContext: %+v", ac)
	}
	if !slices.Contains(ac.Permissions, public.PermTenantRead) || slices.Contains(ac.Permissions, public.PermTenantWrite) {
		t.Fatalf("expected lifeline read without write on suspended tenant, got %v", ac.Permissions)
	}

	// 2. ResolveAccess rejects suspended ACTIVE tenant on data-plane gateway calls.
	accessRes, err := h.credSvc.ResolveAccess(t.Context(), credential.ResolveAccessInput{
		BearerToken:         sessionToken,
		TenantID:            suspTenant.ID,
		TenantSupplied:      true,
		RequiredPermissions: []string{string(public.PermTenantRead)},
	})
	okResult(t, err)
	if !accessRes.Valid || accessRes.Allowed {
		t.Fatalf("expected Valid=true Allowed=false on suspended tenant, got %+v", accessRes)
	}

	// 3. PAT cannot bind tenant scope on a suspended ACTIVE tenant.
	patAC, _, err := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{
		Token:          suspPAT,
		Kind:           authctx.CredentialPAT,
		TenantID:       suspTenant.ID.UUID(),
		TenantSupplied: true,
	})
	okResult(t, err)
	if patAC.TenantID != uuid.Nil() || slices.Contains(patAC.Permissions, public.PermTenantRead) {
		t.Fatalf("expected PAT tenant scope denied on suspended tenant, got %+v", patAC)
	}

	// 4. RestoreTenant cannot bind tenant scope when PENDING_DELETION tenant is also suspended.
	restoreAC, _, err := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{
		Token:                      sessionToken,
		Kind:                       authctx.CredentialSession,
		TenantID:                   pendSuspTenant.ID.UUID(),
		TenantSupplied:             true,
		AllowPendingDeletionTenant: true,
	})
	okResult(t, err)
	if restoreAC.TenantID != uuid.Nil() || slices.Contains(restoreAC.Permissions, public.PermTenantDelete) {
		t.Fatalf("expected suspended PENDING_DELETION tenant not to grant RestoreTenant scope, got %+v", restoreAC)
	}
}

func TestTenantScopedPATRejectsAndStripsNonSelfAccountPermissionsPG(t *testing.T) {
	t.Parallel()

	contrib := iamspi.FromRolePermissionSet(app.RolePermissionSet{
		AccountPerms: []authctx.Permission{"notifications:inbox:read", "notifications:inbox:write", "announcements:dismiss"},
	})
	h := newIAMServiceHarness(t, withPermContributors(contrib))
	now := h.currentNow()

	user := h.seedUser()
	tenantA := h.seedTenant(user.ID, func(tm *public.Tenant) { tm.Slug = "scoped-a" })
	tenantB := h.seedTenant(user.ID, func(tm *public.Tenant) { tm.Slug = "scoped-b" })
	h.seedMember(tenantA.ID, user.ID, public.RoleOwner, now)
	h.seedMember(tenantB.ID, user.ID, public.RoleOwner, now)

	scopedPAT := h.seedPAT(
		user.ID,
		[]string{string(authctx.SelfRead), "notifications:inbox:read", "notifications:inbox:write", "announcements:dismiss", string(public.PermTenantRead)},
		new(tenantA.ID),
	)

	// 1. Creating a tenant-scoped PAT with cross-tenant/account-wide AccountPerms fails closed.
	for _, forbidden := range []string{"notifications:inbox:read", "notifications:inbox:write", "announcements:dismiss"} {
		_, err := h.credSvc.CreatePersonalAccessToken(t.Context(), public.CreatePersonalAccessTokenInput{
			UserID:         user.ID,
			Name:           "scoped-pat-forbidden",
			Scopes:         []string{string(authctx.SelfRead), forbidden},
			ScopedTenantID: new(tenantA.ID),
		})
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	}

	// 2. Creating a tenant-scoped PAT with SelfRead + tenant role scopes succeeds.
	_, err := h.credSvc.CreatePersonalAccessToken(t.Context(), public.CreatePersonalAccessTokenInput{
		UserID:         user.ID,
		Name:           "scoped-pat-ok",
		Scopes:         []string{string(authctx.SelfRead), string(public.PermTenantRead)},
		ScopedTenantID: new(tenantA.ID),
	})
	okResult(t, err)

	// 3. Creating an unscoped personal PAT with AccountPerms succeeds.
	_, err = h.credSvc.CreatePersonalAccessToken(t.Context(), public.CreatePersonalAccessTokenInput{
		UserID: user.ID,
		Name:   "unscoped-pat-ok",
		Scopes: []string{string(authctx.SelfRead), "notifications:inbox:read", "notifications:inbox:write", "announcements:dismiss"},
	})
	okResult(t, err)

	// 4. Even if a tenant-scoped PAT DB row carries non-SelfRead AccountPerms, runtime resolution strips them.
	for _, tc := range []struct {
		name           string
		tenantID       uuid.UUID
		tenantSupplied bool
		wantTenant     uuid.UUID
		wantTenantRead bool
	}{
		{name: "no_tenant_header"},
		{name: "foreign_tenant_header", tenantID: tenantB.ID.UUID(), tenantSupplied: true},
		{name: "pinned_tenant_header", tenantID: tenantA.ID.UUID(), tenantSupplied: true, wantTenant: tenantA.ID.UUID(), wantTenantRead: true},
	} {
		ac, _, resolveErr := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{
			Token:          scopedPAT,
			Kind:           authctx.CredentialPAT,
			TenantID:       tc.tenantID,
			TenantSupplied: tc.tenantSupplied,
		})
		okResult(t, resolveErr)
		if ac.TenantID != tc.wantTenant {
			t.Fatalf("%s: TenantID = %s, want %s", tc.name, ac.TenantID, tc.wantTenant)
		}
		if !slices.Contains(ac.Permissions, authctx.SelfRead) {
			t.Fatalf("%s: expected SelfRead, got %v", tc.name, ac.Permissions)
		}
		for _, stripped := range []authctx.Permission{"notifications:inbox:read", "notifications:inbox:write", "announcements:dismiss"} {
			if slices.Contains(ac.Permissions, stripped) {
				t.Fatalf("%s: tenant-scoped PAT leaked account permission %q: %v", tc.name, stripped, ac.Permissions)
			}
		}
		if slices.Contains(ac.Permissions, public.PermTenantRead) != tc.wantTenantRead {
			t.Fatalf("%s: PermTenantRead presence = %v, want %v (perms=%v)", tc.name, !tc.wantTenantRead, tc.wantTenantRead, ac.Permissions)
		}
	}
}

func TestCredentialListsAuthenticateBeforeOpeningCursorPG(t *testing.T) {
	t.Parallel()

	h := newIAMServiceHarness(t)
	now := h.currentNow()

	owner := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "cred-owner@example.com", "cred-owner@example.com" })
	outsider := h.seedUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "cred-outsider@example.com", "cred-outsider@example.com"
	})
	suspended := h.seedUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "cred-suspended@example.com", "cred-suspended@example.com"
		u.Status = public.UserSuspended
	})
	tenantRec := h.seedTenant(owner.ID, func(tm *public.Tenant) { tm.Slug = "cred-auth-tenant" })
	h.seedMember(tenantRec.ID, owner.ID, public.RoleOwner, now)

	_, err := h.credSvc.ListTenantAPIKeys(t.Context(), public.ListTenantAPIKeysInput{
		ActorID:   owner.ID,
		PageToken: "tampered-cursor",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	_, err = h.credSvc.ListTenantAPIKeys(t.Context(), public.ListTenantAPIKeysInput{
		TenantID:  tenantRec.ID,
		ActorID:   outsider.ID,
		PageToken: "tampered-cursor",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTenantForbidden)

	_, err = h.credSvc.ListPersonalAccessTokens(t.Context(), public.ListPersonalAccessTokensInput{
		UserID:    suspended.ID,
		PageToken: "tampered-cursor",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeUserInactive)
}

func TestCredentialCreationStampsActiveEnvironmentAndEnforcesIsolationPG(t *testing.T) {
	t.Parallel()

	h := newIAMServiceHarness(t)
	now := h.currentNow()
	user := h.seedUser()
	tenantRec := h.seedTenant(user.ID)
	h.seedMember(tenantRec.ID, user.ID, public.RoleOwner, now)

	liveSvc := h.credSvc
	testSvc := credential.New(credential.Deps{
		Tx:           h.appPool,
		GlobalTx:     h.appPool,
		GlobalRead:   h.appPool,
		GlobalExec:   h.appPool,
		Store:        h.store,
		NegCache:     h.negCache,
		Sessions:     h.sessions,
		Security:     h.security,
		Policy:       shared.NewPolicy(nil, public.EnvTest),
		CursorSealer: h.cursor,
		Clock:        h.clock,
		Settings:     h.settings,
	})

	// 1. Live deployment stamps "live" on both Tenant API Key and PAT.
	liveKey, err := liveSvc.CreateTenantAPIKey(t.Context(), public.CreateTenantAPIKeyInput{
		TenantID: tenantRec.ID, ActorID: user.ID, Name: "live-key", Scopes: []string{string(public.PermTenantRead)},
	})
	okResult(t, err)
	if liveKey.Key.Environment != public.EnvLive || !strings.HasPrefix(liveKey.Token, "mc_tk_live_") || domain.MachineCredentialEnvironment(liveKey.Token) != public.EnvLive {
		t.Fatalf("live TenantAPIKey env mismatch: env=%q prefix=%q", liveKey.Key.Environment, liveKey.Key.KeyPrefix)
	}

	livePAT, err := liveSvc.CreatePersonalAccessToken(t.Context(), public.CreatePersonalAccessTokenInput{
		UserID: user.ID, Name: "live-pat", Scopes: []string{string(authctx.SelfRead)},
	})
	okResult(t, err)
	if livePAT.PAT.Environment != public.EnvLive || !strings.HasPrefix(livePAT.Token, "mc_pat_live_") || domain.MachineCredentialEnvironment(livePAT.Token) != public.EnvLive {
		t.Fatalf("live PAT env mismatch: env=%q prefix=%q", livePAT.PAT.Environment, livePAT.PAT.TokenPrefix)
	}

	// 2. Test deployment authoritatively stamps "test" on both Tenant API Key and PAT.
	testKey, err := testSvc.CreateTenantAPIKey(t.Context(), public.CreateTenantAPIKeyInput{
		TenantID: tenantRec.ID, ActorID: user.ID, Name: "test-key", Scopes: []string{string(public.PermTenantRead)},
	})
	okResult(t, err)
	if testKey.Key.Environment != public.EnvTest || !strings.HasPrefix(testKey.Token, "mc_tk_test_") || domain.MachineCredentialEnvironment(testKey.Token) != public.EnvTest {
		t.Fatalf("test TenantAPIKey env mismatch: env=%q prefix=%q", testKey.Key.Environment, testKey.Key.KeyPrefix)
	}

	testPAT, err := testSvc.CreatePersonalAccessToken(t.Context(), public.CreatePersonalAccessTokenInput{
		UserID: user.ID, Name: "test-pat", Scopes: []string{string(authctx.SelfRead)},
	})
	okResult(t, err)
	if testPAT.PAT.Environment != public.EnvTest || !strings.HasPrefix(testPAT.Token, "mc_pat_test_") || domain.MachineCredentialEnvironment(testPAT.Token) != public.EnvTest {
		t.Fatalf("test PAT env mismatch: env=%q prefix=%q", testPAT.PAT.Environment, testPAT.PAT.TokenPrefix)
	}

	// 3. Cross-environment rejection in both directions.
	_, _, err = liveSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: testPAT.Token, Kind: authctx.CredentialPAT})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	_, _, err = testSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: livePAT.Token, Kind: authctx.CredentialPAT})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)

	_, _, err = liveSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: testKey.Token, Kind: authctx.CredentialTenantAPIKey})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	_, _, err = testSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: liveKey.Token, Kind: authctx.CredentialTenantAPIKey})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)

	// Matching-environment credentials resolve cleanly with canonical TypeID CredentialIDs and ResolveAccess outputs.
	patAC, _, err := testSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: testPAT.Token, Kind: authctx.CredentialPAT})
	okResult(t, err)
	if patAC.CredentialID != public.FormatPersonalAccessTokenID(testPAT.PAT.ID) {
		t.Fatalf("PAT CredentialID = %q, want %q", patAC.CredentialID, public.FormatPersonalAccessTokenID(testPAT.PAT.ID))
	}
	keyAC, _, err := testSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: testKey.Token, Kind: authctx.CredentialTenantAPIKey})
	okResult(t, err)
	wantKeyID := public.FormatTenantAPIKeyID(testKey.Key.ID)
	if keyAC.CredentialID != wantKeyID {
		t.Fatalf("TenantAPIKey CredentialID = %q, want %q", keyAC.CredentialID, wantKeyID)
	}
	accessRes, err := testSvc.ResolveAccess(t.Context(), credential.ResolveAccessInput{BearerToken: testKey.Token})
	if err != nil || !accessRes.Valid || !accessRes.Allowed ||
		accessRes.CredentialID != wantKeyID || accessRes.ActorID != wantKeyID ||
		accessRes.CredentialIssuerID != user.ID.String() || accessRes.TenantID != tenantRec.ID.String() {
		t.Fatalf("ResolveAccess(testKey) = (%+v, %v), want tak_/usr_/tnt_ canonical TypeIDs", accessRes, err)
	}

	// 4. Rotating a foreign-environment credential is refused.
	_, err = liveSvc.RotateTenantAPIKey(t.Context(), public.TenantActor{TenantID: tenantRec.ID, ActorID: user.ID}, public.RotateCredentialInput{ID: testKey.Key.ID})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, err = liveSvc.RotatePersonalAccessToken(t.Context(), user.ID, public.RotateCredentialInput{ID: testPAT.PAT.ID})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
}

func TestGetGrantableScopesPG(t *testing.T) {
	t.Parallel()

	const (
		extOwnerPerm   authctx.Permission = "ext:tenant:owner_only"
		extAdminPerm   authctx.Permission = "ext:tenant:manage"
		extMemberPerm  authctx.Permission = "ext:tenant:read"
		extAccountPerm authctx.Permission = "notifications:inbox:read"
	)
	contrib := iamspi.FromRolePermissionSet(app.RolePermissionSet{
		TenantRoles: map[string][]authctx.Permission{
			string(public.RoleOwner):  {extOwnerPerm, extAdminPerm, extMemberPerm},
			string(public.RoleAdmin):  {extAdminPerm, extMemberPerm},
			string(public.RoleMember): {extMemberPerm},
		},
		AccountPerms: []authctx.Permission{extAccountPerm},
	})
	h := newIAMServiceHarness(t, withPermContributors(contrib))
	now := h.currentNow()

	owner := h.seedUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "scopes-owner@example.com", "scopes-owner@example.com"
	})
	admin := h.seedUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "scopes-admin@example.com", "scopes-admin@example.com"
	})
	member := h.seedUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "scopes-member@example.com", "scopes-member@example.com"
	})
	outsider := h.seedUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "scopes-outsider@example.com", "scopes-outsider@example.com"
	})
	suspendedUser := h.seedUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "scopes-suspended@example.com", "scopes-suspended@example.com"
		u.Status = public.UserSuspended
	})

	activeTenant := h.seedTenant(owner.ID, func(tm *public.Tenant) { tm.Slug = "scopes-active" })
	suspendedTenant := h.seedTenant(owner.ID, func(tm *public.Tenant) {
		tm.Slug = "scopes-suspended"
		tm.SuspendedAt = new(now.Add(-time.Minute))
	})
	pendingTenant := h.seedTenant(owner.ID, func(tm *public.Tenant) {
		tm.Slug = "scopes-pending"
		tm.Status = public.TenantPendingDeletion
		tm.DeleteAfter = new(now.Add(24 * time.Hour))
	})
	deletedTenant := h.seedTenant(owner.ID, func(tm *public.Tenant) {
		tm.Slug = "scopes-deleted"
		tm.Status = public.TenantDeleted
	})

	h.seedMember(activeTenant.ID, owner.ID, public.RoleOwner, now)
	h.seedMember(activeTenant.ID, admin.ID, public.RoleAdmin, now)
	h.seedMember(activeTenant.ID, member.ID, public.RoleMember, now)
	h.seedMember(suspendedTenant.ID, owner.ID, public.RoleOwner, now)
	h.seedMember(pendingTenant.ID, owner.ID, public.RoleOwner, now)
	h.seedMember(deletedTenant.ID, owner.ID, public.RoleOwner, now)

	sortedStrings := func(perms ...authctx.Permission) []string {
		out := make([]string, 0, len(perms))
		for _, p := range perms {
			if s := string(p); !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
		slices.Sort(out)
		return out
	}

	// 1. TENANT_API_KEY as OWNER.
	ownerTenantScopes, err := h.credSvc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind: public.CredentialKindTenantAPIKey, UserID: owner.ID, TenantID: activeTenant.ID,
	})
	okResult(t, err)
	if !slices.Equal(ownerTenantScopes, sortedStrings(h.policy.RolePermissions(public.RoleOwner)...)) {
		t.Fatalf("OWNER TENANT_API_KEY scopes = %v", ownerTenantScopes)
	}
	if !slices.Contains(ownerTenantScopes, string(extOwnerPerm)) || slices.Contains(ownerTenantScopes, string(extAccountPerm)) {
		t.Fatalf("OWNER TENANT_API_KEY unexpected scopes: %v", ownerTenantScopes)
	}

	// 2. TENANT_API_KEY as ADMIN + SSOT parity with CreateTenantAPIKey.
	adminTenantScopes, err := h.credSvc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind: public.CredentialKindTenantAPIKey, UserID: admin.ID, TenantID: activeTenant.ID,
	})
	okResult(t, err)
	if !slices.Equal(adminTenantScopes, sortedStrings(h.policy.RolePermissions(public.RoleAdmin)...)) {
		t.Fatalf("ADMIN TENANT_API_KEY scopes = %v", adminTenantScopes)
	}
	_, err = h.credSvc.CreateTenantAPIKey(t.Context(), public.CreateTenantAPIKeyInput{
		TenantID: activeTenant.ID, ActorID: admin.ID, Name: "admin-full", Scopes: adminTenantScopes,
	})
	okResult(t, err)

	// 3. TENANT_API_KEY rejections.
	for _, tc := range []struct {
		userID   public.UserID
		tenantID public.TenantID
		kind     apperr.Kind
		code     string
	}{
		{member.ID, activeTenant.ID, apperr.KindPermissionDenied, public.CodeTenantForbidden},
		{outsider.ID, activeTenant.ID, apperr.KindPermissionDenied, public.CodeTenantForbidden},
		{owner.ID, suspendedTenant.ID, apperr.KindPermissionDenied, public.CodeTenantForbidden},
		{owner.ID, pendingTenant.ID, apperr.KindPermissionDenied, public.CodeTenantForbidden},
		{owner.ID, deletedTenant.ID, apperr.KindNotFound, public.CodeTenantNotFound},
		{owner.ID, public.TenantID{}, apperr.KindInvalidInput, public.CodeInvalidInput},
	} {
		_, err = h.credSvc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
			Kind: public.CredentialKindTenantAPIKey, UserID: tc.userID, TenantID: tc.tenantID,
		})
		_ = apperrtest.RequireError(t, err, tc.kind, tc.code)
	}

	patCtxNoManage := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane: authctx.PlaneMachine, CredentialKind: authctx.CredentialPAT,
		ActorID: owner.ID.UUID(), TenantID: activeTenant.ID.UUID(),
		Permissions: []authctx.Permission{authctx.SelfRead, public.PermTenantRead},
	})
	_, err = h.credSvc.GetGrantableScopes(patCtxNoManage, public.GetGrantableScopesInput{
		Kind: public.CredentialKindTenantAPIKey, UserID: owner.ID, TenantID: activeTenant.ID,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTenantForbidden)

	// 4. PERSONAL_ACCESS_TOKEN unscoped + SSOT parity.
	unscopedPATScopes, err := h.credSvc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind: public.CredentialKindPersonalAccessToken, UserID: outsider.ID,
	})
	okResult(t, err)
	wantUnscopedPAT := sortedStrings(slices.Concat(h.policy.RolePermissions(public.RoleOwner), h.policy.AccountPerms())...)
	if !slices.Equal(unscopedPATScopes, wantUnscopedPAT) {
		t.Fatalf("unscoped PAT scopes = %v, want %v", unscopedPATScopes, wantUnscopedPAT)
	}
	_, err = h.credSvc.CreatePersonalAccessToken(t.Context(), public.CreatePersonalAccessTokenInput{
		UserID: outsider.ID, Name: "pat-unscoped-full", Scopes: unscopedPATScopes,
	})
	okResult(t, err)

	// 5. PERSONAL_ACCESS_TOKEN scoped MEMBER + SSOT parity.
	memberScopedPAT, err := h.credSvc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind: public.CredentialKindPersonalAccessToken, UserID: member.ID, ScopedTenantID: new(activeTenant.ID),
	})
	okResult(t, err)
	wantMemberScopedPAT := sortedStrings(append(h.policy.RolePermissions(public.RoleMember), authctx.SelfRead)...)
	if !slices.Equal(memberScopedPAT, wantMemberScopedPAT) {
		t.Fatalf("scoped MEMBER PAT scopes = %v, want %v", memberScopedPAT, wantMemberScopedPAT)
	}
	_, err = h.credSvc.CreatePersonalAccessToken(t.Context(), public.CreatePersonalAccessTokenInput{
		UserID: member.ID, ScopedTenantID: new(activeTenant.ID), Name: "pat-scoped-member", Scopes: memberScopedPAT,
	})
	okResult(t, err)

	// 6. PERSONAL_ACCESS_TOKEN rejections.
	_, err = h.credSvc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind: public.CredentialKindPersonalAccessToken, UserID: outsider.ID, ScopedTenantID: new(activeTenant.ID),
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTenantForbidden)

	_, err = h.credSvc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind: public.CredentialKindPersonalAccessToken, UserID: owner.ID, ScopedTenantID: new(suspendedTenant.ID),
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTenantForbidden)

	_, err = h.credSvc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind: public.CredentialKindPersonalAccessToken, UserID: owner.ID, ScopedTenantID: new(public.TenantID),
	})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	_, err = h.credSvc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind: public.CredentialKindPersonalAccessToken, UserID: suspendedUser.ID,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeUserInactive)

	// 7. Invalid CredentialKind field violation on kind.
	for _, badKind := range []public.CredentialKind{"", "BOGUS"} {
		_, err = h.credSvc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
			Kind: badKind, UserID: owner.ID, TenantID: activeTenant.ID,
		})
		ae := apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
		if len(ae.Violations) == 0 || ae.Violations[0].Field != "kind" {
			t.Fatalf("kind=%q: expected field violation on kind, got %+v", badKind, ae.Violations)
		}
	}
}

func TestMachineCredentialMutationsRejectRevokedOrExpiredInteractiveSessionPG(t *testing.T) {
	t.Parallel()

	h := newIAMServiceHarness(t)
	now := h.currentNow()

	user := h.seedUser()
	other := h.seedUser(func(u *public.User) { u.Email, u.EmailNormalized = "other-sess@example.com", "other-sess@example.com" })
	tenantRec := h.seedTenant(user.ID)
	h.seedMember(tenantRec.ID, user.ID, public.RoleOwner, now)

	liveSess, _ := h.seedSession(user.ID, func(s *public.Session) { s.CreatedAt = now.Add(-time.Minute) })
	revokedSess, _ := h.seedSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now.Add(-time.Minute)
		s.RevokedAt = new(now.Add(-time.Second))
	})
	expiredSess, _ := h.seedSession(user.ID, func(s *public.Session) {
		s.CreatedAt = now.Add(-2 * time.Hour)
		s.ExpiresAt = now.Add(-time.Second)
	})
	otherSess, _ := h.seedSession(other.ID, func(s *public.Session) { s.CreatedAt = now.Add(-time.Minute) })

	sessCtx := func(sessionID string) context.Context {
		return authctx.WithContext(t.Context(), authctx.AuthContext{
			Plane:          authctx.PlaneCustomer,
			CredentialKind: authctx.CredentialSession,
			ActorID:        user.ID.UUID(),
			TenantID:       tenantRec.ID.UUID(),
			SessionID:      sessionID,
			Permissions:    public.PermissionsForRole(public.RoleOwner),
		})
	}

	pat, err := h.credSvc.CreatePersonalAccessToken(sessCtx(public.FormatSessionID(liveSess.ID)), public.CreatePersonalAccessTokenInput{
		UserID: user.ID, SessionID: liveSess.ID, Name: "live-pat", Scopes: []string{string(authctx.SelfRead)},
	})
	okResult(t, err)
	secEvts := h.securityEvents()
	if len(secEvts) == 0 || secEvts[len(secEvts)-1].TargetID != public.FormatPersonalAccessTokenID(pat.PAT.ID) {
		t.Fatalf("expected canonical pat_ target_id on PAT create security event, got %+v", secEvts)
	}
	tenantKey, err := h.credSvc.CreateTenantAPIKey(sessCtx(public.FormatSessionID(liveSess.ID)), public.CreateTenantAPIKeyInput{
		TenantID: tenantRec.ID, ActorID: user.ID, SessionID: liveSess.ID, Name: "live-key", Scopes: []string{string(public.PermTenantRead)},
	})
	okResult(t, err)

	for _, tc := range []struct {
		name      string
		ctxSessID string
		explicit  uuid.UUID
	}{
		{name: "revoked_session", ctxSessID: public.FormatSessionID(revokedSess.ID), explicit: revokedSess.ID},
		{name: "expired_session", ctxSessID: public.FormatSessionID(expiredSess.ID), explicit: expiredSess.ID},
		{name: "foreign_session", ctxSessID: public.FormatSessionID(otherSess.ID), explicit: otherSess.ID},
		{name: "bare_uuid_session", ctxSessID: liveSess.ID.String(), explicit: uuid.Nil()},
		{name: "missing_session_id", ctxSessID: "", explicit: uuid.Nil()},
	} {
		ctx := sessCtx(tc.ctxSessID)
		_, err = h.credSvc.CreatePersonalAccessToken(ctx, public.CreatePersonalAccessTokenInput{
			UserID: user.ID, SessionID: tc.explicit, Name: "blocked-pat", Scopes: []string{string(authctx.SelfRead)},
		})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeSessionNotFound)

		_, err = h.credSvc.RotatePersonalAccessToken(ctx, user.ID, public.RotateCredentialInput{ID: pat.PAT.ID, SessionID: tc.explicit})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeSessionNotFound)

		err = h.credSvc.RevokePersonalAccessToken(ctx, user.ID, pat.PAT.ID)
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeSessionNotFound)

		_, err = h.credSvc.CreateTenantAPIKey(ctx, public.CreateTenantAPIKeyInput{
			TenantID: tenantRec.ID, ActorID: user.ID, SessionID: tc.explicit, Name: "blocked-key", Scopes: []string{string(public.PermTenantRead)},
		})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeSessionNotFound)

		_, err = h.credSvc.RotateTenantAPIKey(ctx, public.TenantActor{TenantID: tenantRec.ID, ActorID: user.ID}, public.RotateCredentialInput{ID: tenantKey.Key.ID, SessionID: tc.explicit})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeSessionNotFound)

		err = h.credSvc.RevokeTenantAPIKey(ctx, public.TenantActor{TenantID: tenantRec.ID, ActorID: user.ID}, tenantKey.Key.ID)
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeSessionNotFound)
	}

	// Non-session callers (PAT or direct Go service calls) lock and verify the actor is ACTIVE.
	h.setUserStatus(user.ID, public.UserSuspended)
	patCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialPAT,
		ActorID:        user.ID.UUID(),
		TenantID:       tenantRec.ID.UUID(),
		Permissions:    public.PermissionsForRole(public.RoleOwner),
	})
	for _, ctx := range []context.Context{patCtx, t.Context()} {
		_, err = h.credSvc.CreateTenantAPIKey(ctx, public.CreateTenantAPIKeyInput{
			TenantID: tenantRec.ID, ActorID: user.ID, Name: "suspended-direct-key", Scopes: []string{string(public.PermTenantRead)},
		})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeUserInactive)

		_, err = h.credSvc.RotateTenantAPIKey(ctx, public.TenantActor{TenantID: tenantRec.ID, ActorID: user.ID}, public.RotateCredentialInput{ID: tenantKey.Key.ID})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeUserInactive)

		err = h.credSvc.RevokeTenantAPIKey(ctx, public.TenantActor{TenantID: tenantRec.ID, ActorID: user.ID}, tenantKey.Key.ID)
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeUserInactive)
	}
}

func TestPATLifecycleCapturesLiveClientMetaPG(t *testing.T) {
	t.Parallel()

	h := newIAMServiceHarness(t)
	user := h.seedUser()
	sess, _ := h.seedSession(user.ID)

	browserCtx := authctx.WithClientMeta(authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		ActorID:        user.ID.UUID(),
		SessionID:      public.FormatSessionID(sess.ID),
	}), authctx.ClientMeta{
		ClientIP:  "203.0.113.31",
		UserAgent: "PortalBrowser/1.0",
	})

	created, err := h.credSvc.CreatePersonalAccessToken(browserCtx, public.CreatePersonalAccessTokenInput{
		UserID: user.ID, SessionID: sess.ID, Name: "cli-pat", Scopes: []string{string(authctx.SelfRead)},
	})
	okResult(t, err)
	h.advance(time.Second)

	rotated, err := h.credSvc.RotatePersonalAccessToken(browserCtx, user.ID, public.RotateCredentialInput{
		ID: created.PAT.ID, SessionID: sess.ID,
	})
	okResult(t, err)
	h.advance(time.Second)

	patCtx := authctx.WithClientMeta(authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialPAT,
		CredentialID:   public.FormatPersonalAccessTokenID(rotated.PAT.ID),
		ActorID:        user.ID.UUID(),
	}), authctx.ClientMeta{
		ClientIP:  "198.51.100.64",
		UserAgent: "memoh-cli/2.1",
	})
	okResult(t, h.credSvc.RevokePersonalAccessToken(patCtx, user.ID, rotated.PAT.ID))

	evts := h.securityEvents()
	if len(evts) != 3 {
		t.Fatalf("got %d security events, want 3: %+v", len(evts), evts)
	}
	want := []struct {
		action string
		ip     string
		ua     string
	}{
		{action: shared.AuditPATCreate, ip: "203.0.113.0/24", ua: "PortalBrowser/1.0"},
		{action: shared.AuditPATRotate, ip: "203.0.113.0/24", ua: "PortalBrowser/1.0"},
		{action: shared.AuditPATRevoke, ip: "198.51.100.0/24", ua: "memoh-cli/2.1"},
	}
	for i, w := range want {
		if evts[i].Action != w.action || evts[i].IPMasked != w.ip || evts[i].UserAgentSummary != w.ua {
			t.Errorf("event[%d] = (%q, %q, %q), want (%q, %q, %q)",
				i, evts[i].Action, evts[i].IPMasked, evts[i].UserAgentSummary, w.action, w.ip, w.ua)
		}
	}
}

func TestSessionActivitySlidingRenewalCommitGuardAndExpiredNegativeCachePG(t *testing.T) {
	t.Parallel()

	// Idle=24h, Max=72h => renewal step=6h.
	h := newIAMServiceHarness(t, withSettings(func(s *shared.CustomerSettings) {
		s.SessionIdleTTL = 24 * time.Hour
		s.SessionMaxTTL = 72 * time.Hour
	}))
	baseNow := h.currentNow()

	user := h.seedUser()
	suspendedUser := h.seedUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "susp-cache@example.com", "susp-cache@example.com"
		u.Status = public.UserSuspended
	})

	steadySess, steadyTok := h.seedSession(user.ID, func(s *public.Session) {
		s.ExpiresAt = baseNow.Add(23 * time.Hour)
		s.AbsoluteExpiresAt = baseNow.Add(72 * time.Hour)
		s.LastSeenAt = baseNow.Add(-10 * time.Second)
	})
	touchSess, touchTok := h.seedSession(user.ID, func(s *public.Session) {
		s.ExpiresAt = baseNow.Add(23 * time.Hour)
		s.AbsoluteExpiresAt = baseNow.Add(72 * time.Hour)
		s.LastSeenAt = baseNow.Add(-5 * time.Minute)
	})
	renewSess, renewTok := h.seedSession(user.ID, func(s *public.Session) {
		s.ExpiresAt = baseNow.Add(17 * time.Hour)
		s.AbsoluteExpiresAt = baseNow.Add(72 * time.Hour)
		s.LastSeenAt = baseNow.Add(-10 * time.Second)
	})
	raceSess, raceTok := h.seedSession(user.ID, func(s *public.Session) {
		s.ExpiresAt = baseNow.Add(17 * time.Hour)
		s.AbsoluteExpiresAt = baseNow.Add(72 * time.Hour)
		s.LastSeenAt = baseNow.Add(-10 * time.Second)
	})
	_, pastAbsTok := h.seedSession(user.ID, func(s *public.Session) {
		s.ExpiresAt = baseNow.Add(-time.Second)
		s.AbsoluteExpiresAt = baseNow.Add(-time.Second)
	})
	_, idleGraceTok := h.seedSession(user.ID, func(s *public.Session) {
		s.ExpiresAt = baseNow.Add(-5 * time.Second)
		s.AbsoluteExpiresAt = baseNow.Add(24 * time.Hour)
	})
	_, suspTok := h.seedSession(suspendedUser.ID, func(s *public.Session) {
		s.ExpiresAt = baseNow.Add(24 * time.Hour)
		s.AbsoluteExpiresAt = baseNow.Add(72 * time.Hour)
	})

	// 1. Steady-state session (!renewDue && !touchDue) returns nil recorder and leaves DB untouched.
	ac, rec, err := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: steadyTok, Kind: authctx.CredentialSession})
	if err != nil || ac.ActorID != user.ID.UUID() || rec != nil {
		t.Fatalf("steady-state ResolveCredential = (actor=%s, rec=%v, err=%v)", ac.ActorID, rec != nil, err)
	}
	if got := h.getSession(user.ID, steadySess.ID); !got.LastSeenAt.Equal(steadySess.LastSeenAt) || !got.ExpiresAt.Equal(steadySess.ExpiresAt) {
		t.Fatalf("steady-state session unexpectedly mutated: %+v", got)
	}

	// 2. Touch-only session defers TouchSession until recorder runs, forgets lastUsed on error,
	//    and TouchSession enforces token_sha256 CAS.
	_, touchRec, err := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: touchTok, Kind: authctx.CredentialSession})
	if err != nil || touchRec == nil {
		t.Fatalf("touch-only ResolveCredential = (rec=%v, err=%v)", touchRec != nil, err)
	}
	if got := h.getSession(user.ID, touchSess.ID); !got.LastSeenAt.Equal(touchSess.LastSeenAt) {
		t.Fatalf("ResolveCredential mutated last_seen_at eagerly: got %v, want %v", got.LastSeenAt, touchSess.LastSeenAt)
	}
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, recErr := touchRec(canceledCtx); recErr == nil {
		t.Fatal("expected canceled context touch error to propagate")
	}
	// Wrong digest CAS must be a no-op.
	wrongDigest := crypto.SHA256Sum("wrong-session-token-for-cas-check")
	touchedWrong, err := h.store.TouchSession(t.Context(), h.appPool, user.ID, touchSess.ID, wrongDigest[:], baseNow, baseNow.Add(-time.Minute))
	if err != nil || touchedWrong {
		t.Fatalf("TouchSession(wrong digest) = (%v, %v), want (false, nil)", touchedWrong, err)
	}
	// Retry after transient failure succeeds because lastUsed cleared its entry on error.
	_, retryRec, err := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: touchTok, Kind: authctx.CredentialSession})
	if err != nil || retryRec == nil {
		t.Fatalf("expected retry touch recorder after transient failure, got (rec=%v, err=%v)", retryRec != nil, err)
	}
	res, err := retryRec(t.Context())
	if err != nil || res.Renewed {
		t.Fatalf("retry touch = (%+v, %v), want Renewed=false", res, err)
	}
	if got := h.getSession(user.ID, touchSess.ID); !got.LastSeenAt.Equal(baseNow) || !got.ExpiresAt.Equal(touchSess.ExpiresAt) {
		t.Fatalf("after touch session = (lastSeen=%v, exp=%v), want (%v, %v)", got.LastSeenAt, got.ExpiresAt, baseNow, touchSess.ExpiresAt)
	}

	// 3. ResolveCredential is strictly read-only when renewal is due; ResolveAccess never touches or renews.
	_, renewRec, err := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: renewTok, Kind: authctx.CredentialSession})
	if err != nil || renewRec == nil {
		t.Fatalf("ResolveCredential(due) = (rec=%v, err=%v)", renewRec != nil, err)
	}
	accessRes, err := h.credSvc.ResolveAccess(t.Context(), credential.ResolveAccessInput{
		BearerToken:    renewTok,
		CredentialKind: string(authctx.CredentialSession),
	})
	if err != nil || !accessRes.Valid || !accessRes.Allowed {
		t.Fatalf("ResolveAccess(due) = (%+v, %v)", accessRes, err)
	}
	if got := h.getSession(user.ID, renewSess.ID); !got.ExpiresAt.Equal(renewSess.ExpiresAt) || !got.LastSeenAt.Equal(renewSess.LastSeenAt) {
		t.Fatalf("ResolveCredential/ResolveAccess mutated due session eagerly: %+v", got)
	}

	// 4. Invoking the renewal recorder extends expires_at and updates last_seen_at.
	renewOut, err := renewRec(t.Context())
	wantTarget := baseNow.Add(24 * time.Hour)
	if err != nil || !renewOut.Renewed || !renewOut.ExpiresAt.Equal(wantTarget) {
		t.Fatalf("renewRec = (%+v, %v), want Renewed=true ExpiresAt=%v", renewOut, err, wantTarget)
	}
	if got := h.getSession(user.ID, renewSess.ID); !got.ExpiresAt.Equal(wantTarget) || !got.LastSeenAt.Equal(baseNow) {
		t.Fatalf("renewed session row = (exp=%v, lastSeen=%v), want (%v, %v)", got.ExpiresAt, got.LastSeenAt, wantTarget, baseNow)
	}

	// 5. Concurrent tab race: first tab wins renewal; second tab reading the same pre-renewal snapshot returns Renewed=false.
	_, raceRec1, err := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: raceTok, Kind: authctx.CredentialSession})
	if err != nil || raceRec1 == nil {
		t.Fatalf("race tab1 ResolveCredential = (rec=%v, err=%v)", raceRec1 != nil, err)
	}
	_, raceRec2, err := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: raceTok, Kind: authctx.CredentialSession})
	if err != nil || raceRec2 == nil {
		t.Fatalf("race tab2 ResolveCredential = (rec=%v, err=%v)", raceRec2 != nil, err)
	}
	raceOut1, err := raceRec1(t.Context())
	if err != nil || !raceOut1.Renewed || !raceOut1.ExpiresAt.Equal(wantTarget) {
		t.Fatalf("race tab1 = (%+v, %v), want Renewed=true", raceOut1, err)
	}
	raceOut2, err := raceRec2(t.Context())
	if err != nil || raceOut2.Renewed {
		t.Fatalf("race tab2 = (%+v, %v), want Renewed=false", raceOut2, err)
	}
	if got := h.getSession(user.ID, raceSess.ID); !got.ExpiresAt.Equal(wantTarget) {
		t.Fatalf("race session expires_at = %v, want %v", got.ExpiresAt, wantTarget)
	}

	// 6. Negative-cache distinction:
	//    - Expired session past absolute_expires_at is immediately negative-cached.
	//    - Suspended user session is NOT negative-cached.
	//    - Idle-expired sliding session (expires_at <= now < absolute_expires_at) is NOT negative-cached
	//      during the 15s clock-skew grace window, and IS negative-cached once past the grace window.
	negBefore := h.negCache.Hits()
	_, _, err1 := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: pastAbsTok, Kind: authctx.CredentialSession})
	_, _, err2 := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: pastAbsTok, Kind: authctx.CredentialSession})
	_ = apperrtest.RequireError(t, err1, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	_ = apperrtest.RequireError(t, err2, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	if h.negCache.Hits() != negBefore+1 {
		t.Fatalf("past-absolute expired session negHits delta = %d, want 1", h.negCache.Hits()-negBefore)
	}

	negBefore = h.negCache.Hits()
	_, _, suspErr1 := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: suspTok, Kind: authctx.CredentialSession})
	_, _, suspErr2 := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: suspTok, Kind: authctx.CredentialSession})
	_ = apperrtest.RequireError(t, suspErr1, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	_ = apperrtest.RequireError(t, suspErr2, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	if h.negCache.Hits() != negBefore {
		t.Fatalf("suspended user session must not be negative-cached, got delta=%d", h.negCache.Hits()-negBefore)
	}

	negBefore = h.negCache.Hits()
	_, _, graceErr1 := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: idleGraceTok, Kind: authctx.CredentialSession})
	_, _, graceErr2 := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: idleGraceTok, Kind: authctx.CredentialSession})
	_ = apperrtest.RequireError(t, graceErr1, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	_ = apperrtest.RequireError(t, graceErr2, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	if h.negCache.Hits() != negBefore {
		t.Fatalf("idle-expired sliding session within grace window must not be negative-cached, got delta=%d", h.negCache.Hits()-negBefore)
	}

	// 7. Commit-time clock guard: if a session expires between ResolveCredential and deferred
	//    activity commit, neither renewal nor touch may resurrect or mutate the expired row.
	lateRenewSess, lateRenewTok := h.seedSession(user.ID, func(s *public.Session) {
		s.ExpiresAt = h.currentNow().Add(500 * time.Millisecond)
		s.AbsoluteExpiresAt = h.currentNow().Add(72 * time.Hour)
		s.LastSeenAt = h.currentNow().Add(-5 * time.Minute)
	})
	lateTouchSess, lateTouchTok := h.seedSession(user.ID, func(s *public.Session) {
		s.ExpiresAt = h.currentNow().Add(500 * time.Millisecond)
		s.AbsoluteExpiresAt = h.currentNow().Add(500 * time.Millisecond)
		s.LastSeenAt = h.currentNow().Add(-5 * time.Minute)
	})
	_, lateRenewRec, err := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: lateRenewTok, Kind: authctx.CredentialSession})
	if err != nil || lateRenewRec == nil {
		t.Fatalf("ResolveCredential(lateRenew) = (rec=%v, err=%v)", lateRenewRec != nil, err)
	}
	_, lateTouchRec, err := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: lateTouchTok, Kind: authctx.CredentialSession})
	if err != nil || lateTouchRec == nil {
		t.Fatalf("ResolveCredential(lateTouch) = (rec=%v, err=%v)", lateTouchRec != nil, err)
	}

	h.advance(time.Second)

	lateRenewRes, err := lateRenewRec(t.Context())
	if err != nil || lateRenewRes.Renewed {
		t.Fatalf("late renewal after expiry = (%+v, %v), want Renewed=false", lateRenewRes, err)
	}
	if got := h.getSession(user.ID, lateRenewSess.ID); !got.ExpiresAt.Equal(lateRenewSess.ExpiresAt) {
		t.Fatalf("late renewal resurrected expired session: got %v, want %v", got.ExpiresAt, lateRenewSess.ExpiresAt)
	}
	lateTouchRes, err := lateTouchRec(t.Context())
	if err != nil || lateTouchRes.Renewed {
		t.Fatalf("late touch after expiry = (%+v, %v), want Renewed=false", lateTouchRes, err)
	}
	if got := h.getSession(user.ID, lateTouchSess.ID); !got.LastSeenAt.Equal(lateTouchSess.LastSeenAt) {
		t.Fatalf("late touch mutated expired session last_seen_at: got %v, want %v", got.LastSeenAt, lateTouchSess.LastSeenAt)
	}

	// Advancing past the 15s grace window enables negative caching for idleGraceTok.
	h.advance(15 * time.Second)
	negBefore = h.negCache.Hits()
	_, _, postGrace1 := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: idleGraceTok, Kind: authctx.CredentialSession})
	_, _, postGrace2 := h.credSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: idleGraceTok, Kind: authctx.CredentialSession})
	_ = apperrtest.RequireError(t, postGrace1, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	_ = apperrtest.RequireError(t, postGrace2, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	if h.negCache.Hits() != negBefore+1 {
		t.Fatalf("idle-expired sliding session past grace window negHits delta = %d, want 1", h.negCache.Hits()-negBefore)
	}
}

func TestPATCredentialManagementPreventsScopeEscalationPG(t *testing.T) {
	t.Parallel()

	h := newIAMServiceHarness(t)
	now := h.now
	owner := h.seedUser()
	tenantRec := h.seedTenant(owner.ID)
	h.seedMember(tenantRec.ID, owner.ID, public.RoleOwner, now)

	narrowIssued, err := h.credSvc.CreatePersonalAccessToken(t.Context(), public.CreatePersonalAccessTokenInput{
		UserID: owner.ID,
		Name:   "narrow-pat",
		Scopes: []string{
			string(authctx.SelfRead),
			string(public.PermPATManage),
			string(public.PermTenantRead),
			string(public.PermTenantKeyManage),
		},
	})
	okResult(t, err)
	wideIssued, err := h.credSvc.CreatePersonalAccessToken(t.Context(), public.CreatePersonalAccessTokenInput{
		UserID: owner.ID,
		Name:   "wide-pat",
		Scopes: []string{
			string(authctx.SelfRead),
			string(public.PermTenantRead),
			string(public.PermTenantWrite),
		},
	})
	okResult(t, err)
	selfOnlyIssued, err := h.credSvc.CreatePersonalAccessToken(t.Context(), public.CreatePersonalAccessTokenInput{
		UserID: owner.ID,
		Name:   "self-only-pat",
		Scopes: []string{
			string(authctx.SelfRead),
			string(public.PermTenantRead),
		},
	})
	okResult(t, err)
	narrowPAT := narrowIssued.PAT
	widePAT := wideIssued.PAT
	selfOnlyPAT := selfOnlyIssued.PAT

	narrowCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialPAT,
		CredentialID:   public.FormatPersonalAccessTokenID(narrowPAT.ID),
		ActorID:        owner.ID.UUID(),
		TenantID:       tenantRec.ID.UUID(),
		Permissions:    []authctx.Permission{authctx.SelfRead, public.PermPATManage, public.PermTenantRead, public.PermTenantKeyManage},
	})
	selfOnlyCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialPAT,
		CredentialID:   public.FormatPersonalAccessTokenID(selfOnlyPAT.ID),
		ActorID:        owner.ID.UUID(),
		TenantID:       tenantRec.ID.UUID(),
		Permissions:    []authctx.Permission{authctx.SelfRead, public.PermTenantRead},
	})

	// 1. PAT with iam:pat:manage can mint subset PATs, cannot escalate to scopes it lacks, and cannot rotate wider PATs.
	subPAT, err := h.credSvc.CreatePersonalAccessToken(narrowCtx, public.CreatePersonalAccessTokenInput{
		UserID: owner.ID, Name: "child-pat", Scopes: []string{string(authctx.SelfRead), string(public.PermTenantRead)},
	})
	okResult(t, err)
	_, err = h.credSvc.CreatePersonalAccessToken(narrowCtx, public.CreatePersonalAccessTokenInput{
		UserID: owner.ID, Name: "escalated-pat", Scopes: []string{string(authctx.SelfRead), string(public.PermTenantWrite)},
	})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, err = h.credSvc.RotatePersonalAccessToken(narrowCtx, owner.ID, public.RotateCredentialInput{ID: widePAT.ID})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTenantForbidden)
	rotatedSub, err := h.credSvc.RotatePersonalAccessToken(narrowCtx, owner.ID, public.RotateCredentialInput{ID: subPAT.PAT.ID})
	okResult(t, err)
	okResult(t, h.credSvc.RevokePersonalAccessToken(narrowCtx, owner.ID, rotatedSub.PAT.ID))

	// 2. PAT without iam:pat:manage can revoke itself (logout), cannot revoke another PAT or create/rotate PATs.
	_, err = h.credSvc.CreatePersonalAccessToken(selfOnlyCtx, public.CreatePersonalAccessTokenInput{
		UserID: owner.ID, Name: "blocked", Scopes: []string{string(authctx.SelfRead)},
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTenantForbidden)
	err = h.credSvc.RevokePersonalAccessToken(selfOnlyCtx, owner.ID, widePAT.ID)
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, authctx.CodeForbidden)
	okResult(t, h.credSvc.RevokePersonalAccessToken(selfOnlyCtx, owner.ID, selfOnlyPAT.ID))

	// 3. PAT with iam:tenant_key:manage can create/rotate/revoke subset tenant API keys, cannot escalate tenant key scopes.
	actor := public.TenantActor{TenantID: tenantRec.ID, ActorID: owner.ID}
	subKey, err := h.credSvc.CreateTenantAPIKey(narrowCtx, public.CreateTenantAPIKeyInput{
		TenantActor: actor, Name: "sub-key", Scopes: []string{string(public.PermTenantRead)},
	})
	okResult(t, err)
	_, err = h.credSvc.CreateTenantAPIKey(narrowCtx, public.CreateTenantAPIKeyInput{
		TenantActor: actor, Name: "escalated-key", Scopes: []string{string(public.PermTenantWrite)},
	})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	rotatedKey, err := h.credSvc.RotateTenantAPIKey(narrowCtx, actor, public.RotateCredentialInput{ID: subKey.Key.ID})
	okResult(t, err)
	okResult(t, h.credSvc.RevokeTenantAPIKey(narrowCtx, actor, rotatedKey.Key.ID))
}
