package credential_test

import (
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

func TestCredentialResolutionEnvironmentScopingNegativeCacheAndPagination(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser()
	userID := user.ID
	teamID := public.NewTeamID()

	sessionToken, err := crypto.RandomBase62(public.SessionTokenLength)
	if err != nil {
		t.Fatal(err)
	}
	sessionDigest := crypto.SHA256Sum(sessionToken)

	livePAT, _, liveDigest, err := crypto.GenerateStructuredToken("mc_pat_live", 0)
	if err != nil {
		t.Fatal(err)
	}
	testPAT, _, _, err := crypto.GenerateStructuredToken("mc_pat_test", 0)
	if err != nil {
		t.Fatal(err)
	}
	unknownPAT, _, _, err := crypto.GenerateStructuredToken("mc_pat_live", 0)
	if err != nil {
		t.Fatal(err)
	}

	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.Sessions.SeedResolved(sessionDigest, ports.ResolvedUserCredential{
		ID:         uuid.NewV4(),
		UserID:     userID,
		UserStatus: public.UserActive,
		ExpiresAt:  now.Add(time.Hour),
		TeamStatus: public.TeamPendingDeletion,
		TeamRole:   public.RoleOwner,
	})
	st.PATs.SeedResolved(liveDigest, ports.ResolvedUserCredential{
		ID:         uuid.NewV7(),
		UserID:     userID,
		UserStatus: public.UserActive,
		Scopes:     []string{string(authctx.SelfRead), "notifications:inbox:read", string(public.PermTeamRead)},
		ExpiresAt:  now.Add(time.Hour),
		TeamStatus: public.TeamActive,
		TeamRole:   public.RoleMember,
	})
	st.PATs.Seed(
		iamtest.NewTestPAT(userID, func(p *public.PersonalAccessToken) {
			p.Name = "pat-2"
			p.CreatedAt = now.Add(-time.Minute)
		}),
		iamtest.NewTestPAT(userID, func(p *public.PersonalAccessToken) {
			p.Name = "pat-1"
			p.CreatedAt = now.Add(-2 * time.Minute)
		}),
	)

	negCache := iamtest.NewFakeNegativeCache()
	clock := shared.NewClock(func() time.Time { return now })

	// Register ExtraAccountPermissions via SPI PermissionContributor.
	extPerm := authctx.Permission("notifications:inbox:read")
	contrib := iamspi.FromRolePermissionSet(app.RolePermissionSet{
		AccountPerms: []authctx.Permission{extPerm},
	})
	policy := shared.NewPolicy([]iamspi.PermissionContributor{contrib}, public.EnvLive)
	tx := &dbtest.FakeTeamTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), nil, nil, nil, clock, shared.CustomerSettings{})

	svc := credential.New(credential.Deps{
		Tx:           tx,
		GlobalTx:     globalTx,
		SessionRepo:  st.Sessions,
		TeamAPIKeys:  st.TeamAPIKeys,
		PATs:         st.PATs,
		NegCache:     negCache,
		Sessions:     sessions,
		Policy:       policy,
		CursorSealer: iamtest.NewTestCursorSealer(),
		Clock:        clock,
		Settings: shared.CustomerSettings{
			PATDefaultTTL: 24 * time.Hour,
			PATMaxTTL:     30 * 24 * time.Hour,
		},
	})

	// 1. Account-level session carries SelfRead + ExtraAccountPermissions (SPI).
	ac, err := svc.ResolveCredential(t.Context(), public.CredentialRequest{
		Token: sessionToken,
		Kind:  authctx.CredentialSession,
	})
	if err != nil {
		t.Fatalf("ResolveCredential(session) failed: %v", err)
	}
	if !slices.Contains(ac.Permissions, authctx.SelfRead) || !slices.Contains(ac.Permissions, extPerm) {
		t.Fatalf("expected account session permissions to include SelfRead + %s, got %v", extPerm, ac.Permissions)
	}

	// 2. RestoreTeam: true grants PermTeamDelete for OWNER of PENDING_DELETION team.
	restoreAC, err := svc.ResolveCredential(t.Context(), public.CredentialRequest{
		Token:        sessionToken,
		Kind:         authctx.CredentialSession,
		TeamID:       teamID.UUID(),
		TeamSupplied: true,
		RestoreTeam:  true,
	})
	if err != nil {
		t.Fatalf("ResolveCredential(RestoreTeam) failed: %v", err)
	}
	if !slices.Contains(restoreAC.Permissions, public.PermTeamDelete) {
		t.Fatalf("expected RestoreTeam to grant PermTeamDelete, got %v", restoreAC.Permissions)
	}

	// 3. Account-level PAT intersects scopes with AccountPerms (SelfRead + ExtraAccountPermissions).
	patAC, err := svc.ResolveCredential(t.Context(), public.CredentialRequest{
		Token: livePAT,
		Kind:  authctx.CredentialPAT,
	})
	if err != nil {
		t.Fatalf("ResolveCredential(account PAT) failed: %v", err)
	}
	if !slices.Contains(patAC.Permissions, authctx.SelfRead) || !slices.Contains(patAC.Permissions, extPerm) || slices.Contains(patAC.Permissions, public.PermTeamRead) {
		t.Fatalf("unexpected account PAT intersected permissions: %v", patAC.Permissions)
	}

	// 4. Test PAT is rejected on live deployment without querying DB.
	hitsBefore := st.PATs.ResolveHits()
	_, err = svc.ResolveCredential(t.Context(), public.CredentialRequest{
		Token: testPAT,
		Kind:  authctx.CredentialPAT,
	})
	_ = apperrtest.RequireKind(t, err, apperr.KindUnauthenticated)
	if st.PATs.ResolveHits() != hitsBefore {
		t.Fatal("test PAT should fail fast before DB lookup")
	}

	// 5. CreatePersonalAccessToken rejects "test" environment on live deployment.
	_, err = svc.CreatePersonalAccessToken(t.Context(), public.CreatePersonalAccessTokenInput{
		UserID:      userID,
		Name:        "bad-env",
		Environment: "test",
		Scopes:      []string{string(authctx.SelfRead)},
	})
	_ = apperrtest.RequireKind(t, err, apperr.KindInvalidInput)

	// 6. NegativeCache sheds repeat invalid PAT DB lookups.
	hitsBefore = st.PATs.ResolveHits()
	_, _ = svc.ResolveCredential(t.Context(), public.CredentialRequest{Token: unknownPAT, Kind: authctx.CredentialPAT})
	_, _ = svc.ResolveCredential(t.Context(), public.CredentialRequest{Token: unknownPAT, Kind: authctx.CredentialPAT})
	if st.PATs.ResolveHits() != hitsBefore+1 || negCache.Hits() != 1 {
		t.Fatalf("expected 1 DB lookup + 1 negative cache hit, got dbHits=%d negHits=%d", st.PATs.ResolveHits()-hitsBefore, negCache.Hits())
	}

	// 7. Bidirectional keyset pagination & AAD filter-binding on ListPersonalAccessTokens.
	p1, err := svc.ListPersonalAccessTokens(t.Context(), public.ListPersonalAccessTokensInput{UserID: userID, PageSize: 1})
	if err != nil || len(p1.Items) != 1 || p1.NextPageToken == "" || p1.PrevPageToken != "" {
		t.Fatalf("ListPersonalAccessTokens page1 = (%d items, next=%q, prev=%q, err=%v)", len(p1.Items), p1.NextPageToken, p1.PrevPageToken, err)
	}
	p2, err := svc.ListPersonalAccessTokens(t.Context(), public.ListPersonalAccessTokensInput{UserID: userID, PageSize: 1, PageToken: p1.NextPageToken})
	if err != nil || len(p2.Items) != 1 || p2.NextPageToken != "" || p2.PrevPageToken == "" {
		t.Fatalf("ListPersonalAccessTokens page2 = (%d items, next=%q, prev=%q, err=%v)", len(p2.Items), p2.NextPageToken, p2.PrevPageToken, err)
	}
	backToP1, err := svc.ListPersonalAccessTokens(t.Context(), public.ListPersonalAccessTokensInput{UserID: userID, PageSize: 1, PageToken: p2.PrevPageToken})
	if err != nil || len(backToP1.Items) != 1 || backToP1.Items[0].ID != p1.Items[0].ID || backToP1.PrevPageToken != "" || backToP1.NextPageToken == "" {
		t.Fatalf("ListPersonalAccessTokens prev->page1 = (%+v, err=%v)", backToP1, err)
	}
	// Replaying a cursor with changed filters must fail AAD verification with pagination.invalid_page_token.
	_, err = svc.ListPersonalAccessTokens(t.Context(), public.ListPersonalAccessTokensInput{UserID: userID, Environment: public.EnvLive, PageSize: 1, PageToken: p1.NextPageToken})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, pagination.CodeInvalidPageToken)

	// 8. Negative page_size returns 400 (KindInvalidInput / pagination.invalid_page_size) on credential list APIs.
	_, err = svc.ListPersonalAccessTokens(t.Context(), public.ListPersonalAccessTokensInput{UserID: userID, PageSize: -1})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, pagination.CodeInvalidPageSize)
	_, err = svc.ListTeamAPIKeys(t.Context(), public.ListTeamAPIKeysInput{TeamID: teamID, ActorID: userID, PageSize: -1})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, pagination.CodeInvalidPageSize)
}

func TestCredentialResolutionOrthogonalTeamSuspension(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser()
	teamID := public.NewTeamID()

	suspSessionToken, err := crypto.RandomBase62(public.SessionTokenLength)
	if err != nil {
		t.Fatal(err)
	}
	suspSessionDigest := crypto.SHA256Sum(suspSessionToken)

	pendSuspSessionToken, err := crypto.RandomBase62(public.SessionTokenLength)
	if err != nil {
		t.Fatal(err)
	}
	pendSuspSessionDigest := crypto.SHA256Sum(pendSuspSessionToken)

	suspPAT, _, suspPATDigest, err := crypto.GenerateStructuredToken("mc_pat_live", 0)
	if err != nil {
		t.Fatal(err)
	}

	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.Sessions.SeedResolved(suspSessionDigest, ports.ResolvedUserCredential{
		ID:            uuid.NewV4(),
		UserID:        user.ID,
		UserStatus:    public.UserActive,
		ExpiresAt:     now.Add(time.Hour),
		TeamStatus:    public.TeamActive,
		TeamSuspended: true,
		TeamRole:      public.RoleOwner,
	})
	st.Sessions.SeedResolved(pendSuspSessionDigest, ports.ResolvedUserCredential{
		ID:            uuid.NewV4(),
		UserID:        user.ID,
		UserStatus:    public.UserActive,
		ExpiresAt:     now.Add(time.Hour),
		TeamStatus:    public.TeamPendingDeletion,
		TeamSuspended: true,
		TeamRole:      public.RoleOwner,
	})
	st.PATs.SeedResolved(suspPATDigest, ports.ResolvedUserCredential{
		ID:            uuid.NewV7(),
		UserID:        user.ID,
		UserStatus:    public.UserActive,
		Scopes:        []string{string(authctx.SelfRead), string(public.PermTeamRead)},
		ExpiresAt:     now.Add(time.Hour),
		TeamStatus:    public.TeamActive,
		TeamSuspended: true,
		TeamRole:      public.RoleOwner,
	})

	clock := shared.NewClock(func() time.Time { return now })
	policy := shared.NewPolicy(nil, public.EnvLive)
	tx := &dbtest.FakeTeamTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), nil, nil, nil, clock, shared.CustomerSettings{})
	svc := credential.New(credential.Deps{
		Tx:          tx,
		GlobalTx:    globalTx,
		SessionRepo: st.Sessions,
		TeamAPIKeys: st.TeamAPIKeys,
		PATs:        st.PATs,
		Sessions:    sessions,
		Policy:      policy,
		Clock:       clock,
	})

	// 1. Session on suspended ACTIVE team gets lifeline read perms + TeamSuspended=true, never write perms.
	ac, err := svc.ResolveCredential(t.Context(), public.CredentialRequest{
		Token:        suspSessionToken,
		Kind:         authctx.CredentialSession,
		TeamID:       teamID.UUID(),
		TeamSupplied: true,
	})
	if err != nil {
		t.Fatalf("ResolveCredential(suspended active session) failed: %v", err)
	}
	if ac.TeamID != teamID.UUID() || !ac.TeamSuspended || ac.TeamStatus != string(public.TeamActive) {
		t.Fatalf("unexpected suspended AuthContext: %+v", ac)
	}
	if !slices.Contains(ac.Permissions, public.PermTeamRead) || slices.Contains(ac.Permissions, public.PermTeamWrite) {
		t.Fatalf("expected lifeline read without write on suspended team, got %v", ac.Permissions)
	}

	// 2. ResolveAccess rejects suspended ACTIVE team on data-plane gateway calls.
	accessRes, err := svc.ResolveAccess(t.Context(), ports.ResolveAccessInput{
		BearerToken:         suspSessionToken,
		TeamID:              teamID,
		TeamSupplied:        true,
		RequiredPermissions: []string{string(public.PermTeamRead)},
	})
	if err != nil {
		t.Fatalf("ResolveAccess failed: %v", err)
	}
	if !accessRes.Valid || accessRes.Allowed {
		t.Fatalf("expected Valid=true Allowed=false on suspended team, got %+v", accessRes)
	}

	// 3. PAT cannot bind team scope on a suspended ACTIVE team.
	patAC, err := svc.ResolveCredential(t.Context(), public.CredentialRequest{
		Token:        suspPAT,
		Kind:         authctx.CredentialPAT,
		TeamID:       teamID.UUID(),
		TeamSupplied: true,
	})
	if err != nil {
		t.Fatalf("ResolveCredential(suspended active PAT) failed: %v", err)
	}
	if patAC.TeamID != uuid.Nil() || slices.Contains(patAC.Permissions, public.PermTeamRead) {
		t.Fatalf("expected PAT team scope to be denied on suspended team, got %+v", patAC)
	}

	// 4. RestoreTeam cannot bind team scope when PENDING_DELETION team is also suspended.
	restoreAC, err := svc.ResolveCredential(t.Context(), public.CredentialRequest{
		Token:        pendSuspSessionToken,
		Kind:         authctx.CredentialSession,
		TeamID:       teamID.UUID(),
		TeamSupplied: true,
		RestoreTeam:  true,
	})
	if err != nil {
		t.Fatalf("ResolveCredential(suspended pending deletion RestoreTeam) failed: %v", err)
	}
	if restoreAC.TeamID != uuid.Nil() || slices.Contains(restoreAC.Permissions, public.PermTeamDelete) {
		t.Fatalf("expected suspended PENDING_DELETION team not to grant RestoreTeam scope, got %+v", restoreAC)
	}
}

func TestTeamScopedPATRejectsAndStripsNonSelfAccountPermissions(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser()
	teamA := iamtest.NewTestTeam(user.ID)
	teamB := iamtest.NewTestTeam(user.ID, func(tm *public.Team) { tm.Slug = "other-team" })

	scopedPAT, _, scopedDigest, err := crypto.GenerateStructuredToken("mc_pat_live", 0)
	if err != nil {
		t.Fatal(err)
	}

	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.Teams.SeedTeam(teamA)
	st.Teams.SeedTeam(teamB)
	st.Teams.SeedMember(public.TeamMember{TeamID: teamA.ID, UserID: user.ID, Role: public.RoleOwner})
	st.Teams.SeedMember(public.TeamMember{TeamID: teamB.ID, UserID: user.ID, Role: public.RoleOwner})
	st.PATs.SeedResolved(scopedDigest, ports.ResolvedUserCredential{
		ID:           uuid.NewV7(),
		UserID:       user.ID,
		UserStatus:   public.UserActive,
		Scopes:       []string{string(authctx.SelfRead), "notifications:inbox:read", "notifications:inbox:write", "announcements:dismiss", string(public.PermTeamRead)},
		ScopedTeamID: new(teamA.ID),
		ExpiresAt:    now.Add(time.Hour),
		TeamStatus:   public.TeamActive,
		TeamRole:     public.RoleOwner,
	})

	clock := shared.NewClock(func() time.Time { return now })
	contrib := iamspi.FromRolePermissionSet(app.RolePermissionSet{
		AccountPerms: []authctx.Permission{"notifications:inbox:read", "notifications:inbox:write", "announcements:dismiss"},
	})
	policy := shared.NewPolicy([]iamspi.PermissionContributor{contrib}, public.EnvLive)
	tx := &dbtest.FakeTeamTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), nil, nil, nil, clock, shared.CustomerSettings{})
	security := shared.NewSecurityRecorder(st.SecurityEvents, nil, nil, nil, nil, clock)
	svc := credential.New(credential.Deps{
		Tx:          tx,
		GlobalTx:    globalTx,
		Teams:       st.Teams,
		TeamMembers: st.Teams,
		SessionRepo: st.Sessions,
		TeamAPIKeys: st.TeamAPIKeys,
		PATs:        st.PATs,
		Sessions:    sessions,
		Security:    security,
		Policy:      policy,
		Clock:       clock,
		Settings: shared.CustomerSettings{
			PATDefaultTTL: 24 * time.Hour,
			PATMaxTTL:     30 * 24 * time.Hour,
		},
	})

	// 1. Creating a team-scoped PAT with cross-team/account-wide AccountPerms fails closed.
	for _, forbidden := range []string{"notifications:inbox:read", "notifications:inbox:write", "announcements:dismiss"} {
		_, err = svc.CreatePersonalAccessToken(t.Context(), public.CreatePersonalAccessTokenInput{
			UserID:       user.ID,
			Name:         "scoped-pat-forbidden",
			Scopes:       []string{string(authctx.SelfRead), forbidden},
			ScopedTeamID: new(teamA.ID),
		})
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	}

	// 2. Creating a team-scoped PAT with SelfRead + team role scopes succeeds.
	if _, err = svc.CreatePersonalAccessToken(t.Context(), public.CreatePersonalAccessTokenInput{
		UserID:       user.ID,
		Name:         "scoped-pat-ok",
		Scopes:       []string{string(authctx.SelfRead), string(public.PermTeamRead)},
		ScopedTeamID: new(teamA.ID),
	}); err != nil {
		t.Fatalf("CreatePersonalAccessToken(team-scoped valid) failed: %v", err)
	}

	// 3. Creating an unscoped personal PAT with AccountPerms succeeds.
	if _, err = svc.CreatePersonalAccessToken(t.Context(), public.CreatePersonalAccessTokenInput{
		UserID: user.ID,
		Name:   "unscoped-pat-ok",
		Scopes: []string{string(authctx.SelfRead), "notifications:inbox:read", "notifications:inbox:write", "announcements:dismiss"},
	}); err != nil {
		t.Fatalf("CreatePersonalAccessToken(unscoped account perms) failed: %v", err)
	}

	// 4. Even if a team-scoped PAT DB row carries non-SelfRead AccountPerms, runtime resolution strips them
	// across headerless, foreign-team, and matching-team requests.
	for _, tc := range []struct {
		name         string
		teamID       uuid.UUID
		teamSupplied bool
		wantTeam     uuid.UUID
		wantTeamRead bool
	}{
		{name: "no_team_header"},
		{name: "foreign_team_header", teamID: teamB.ID.UUID(), teamSupplied: true},
		{name: "pinned_team_header", teamID: teamA.ID.UUID(), teamSupplied: true, wantTeam: teamA.ID.UUID(), wantTeamRead: true},
	} {
		ac, resolveErr := svc.ResolveCredential(t.Context(), public.CredentialRequest{
			Token:        scopedPAT,
			Kind:         authctx.CredentialPAT,
			TeamID:       tc.teamID,
			TeamSupplied: tc.teamSupplied,
		})
		if resolveErr != nil {
			t.Fatalf("ResolveCredential(%s) failed: %v", tc.name, resolveErr)
		}
		if ac.TeamID != tc.wantTeam {
			t.Fatalf("%s: TeamID = %s, want %s", tc.name, ac.TeamID, tc.wantTeam)
		}
		if !slices.Contains(ac.Permissions, authctx.SelfRead) {
			t.Fatalf("%s: expected SelfRead, got %v", tc.name, ac.Permissions)
		}
		for _, stripped := range []authctx.Permission{"notifications:inbox:read", "notifications:inbox:write", "announcements:dismiss"} {
			if slices.Contains(ac.Permissions, stripped) {
				t.Fatalf("%s: team-scoped PAT leaked account permission %q: %v", tc.name, stripped, ac.Permissions)
			}
		}
		if slices.Contains(ac.Permissions, public.PermTeamRead) != tc.wantTeamRead {
			t.Fatalf("%s: PermTeamRead presence = %v, want %v (perms=%v)", tc.name, !tc.wantTeamRead, tc.wantTeamRead, ac.Permissions)
		}
	}
}

func TestCredentialListsAuthenticateBeforeOpeningCursor(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	st := iamtest.NewMemStore()
	owner := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "cred-owner@example.com", "cred-owner@example.com"
	})
	outsider := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "cred-outsider@example.com", "cred-outsider@example.com"
	})
	suspended := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "cred-suspended@example.com", "cred-suspended@example.com"
		u.Status = public.UserSuspended
	})
	st.Users.Seed(owner, outsider, suspended)

	teamRec := public.Team{
		ID: public.NewTeamID(), Slug: "cred-auth-team", DisplayName: "Cred Auth Team",
		CreatedBy: owner.ID, Status: public.TeamActive, CreatedAt: now,
	}
	st.Teams.SeedTeam(teamRec)
	st.Teams.SeedMember(public.TeamMember{
		TeamID: teamRec.ID, UserID: owner.ID, Role: public.RoleOwner, JoinedAt: now,
	})

	clock := shared.NewClock(func() time.Time { return now })
	policy := shared.NewPolicy(nil, public.EnvLive)
	tx := &dbtest.FakeTeamTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), nil, nil, nil, clock, shared.CustomerSettings{})
	svc := credential.New(credential.Deps{
		Tx:           tx,
		GlobalTx:     globalTx,
		Teams:        st.Teams,
		TeamMembers:  st.Teams,
		SessionRepo:  st.Sessions,
		TeamAPIKeys:  st.TeamAPIKeys,
		PATs:         st.PATs,
		Sessions:     sessions,
		Policy:       policy,
		CursorSealer: iamtest.NewTestCursorSealer(),
		Clock:        clock,
	})

	// Missing team_id must fail with required-field validation before touching page_token.
	_, err := svc.ListTeamAPIKeys(t.Context(), public.ListTeamAPIKeysInput{
		ActorID:   owner.ID,
		PageToken: "tampered-cursor",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	// Non-member callers must receive PermissionDenied rather than InvalidPageToken (no AAD guessing oracle).
	_, err = svc.ListTeamAPIKeys(t.Context(), public.ListTeamAPIKeysInput{
		TeamID:    teamRec.ID,
		ActorID:   outsider.ID,
		PageToken: "tampered-cursor",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTeamForbidden)

	// Suspended user calling ListPersonalAccessTokens must receive UserInactive before page_token is opened.
	_, err = svc.ListPersonalAccessTokens(t.Context(), public.ListPersonalAccessTokensInput{
		UserID:    suspended.ID,
		PageToken: "tampered-cursor",
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeUserInactive)
}
