package credential_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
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

	// 1. Account-level session carries SelfRead + ExtraAccountPermissions (SPI) and canonical ses_ IDs.
	ac, err := svc.ResolveCredential(t.Context(), public.CredentialRequest{
		Token: sessionToken,
		Kind:  authctx.CredentialSession,
	})
	if err != nil {
		t.Fatalf("ResolveCredential(session) failed: %v", err)
	}
	if _, sesErr := public.ParseSessionID(ac.SessionID); sesErr != nil || ac.CredentialID != ac.SessionID {
		t.Fatalf("expected canonical ses_ SessionID/CredentialID, got session=%q cred=%q err=%v", ac.SessionID, ac.CredentialID, sesErr)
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

	// 5. NegativeCache sheds repeat invalid PAT DB lookups.
	hitsBefore = st.PATs.ResolveHits()
	_, _ = svc.ResolveCredential(t.Context(), public.CredentialRequest{Token: unknownPAT, Kind: authctx.CredentialPAT})
	_, _ = svc.ResolveCredential(t.Context(), public.CredentialRequest{Token: unknownPAT, Kind: authctx.CredentialPAT})
	if st.PATs.ResolveHits() != hitsBefore+1 || negCache.Hits() != 1 {
		t.Fatalf("expected 1 DB lookup + 1 negative cache hit, got dbHits=%d negHits=%d", st.PATs.ResolveHits()-hitsBefore, negCache.Hits())
	}

	// 6. Bidirectional keyset pagination & AAD filter-binding on ListPersonalAccessTokens.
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
	_, err = svc.ListPersonalAccessTokens(t.Context(), public.ListPersonalAccessTokensInput{UserID: userID, Query: "pat", PageSize: 1, PageToken: p1.NextPageToken})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, pagination.CodeInvalidPageToken)

	// 7. Negative page_size returns 400 (KindInvalidInput / pagination.invalid_page_size) on credential list APIs.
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
	security := shared.NewSecurityRecorder(st.SecurityEvents, nil, nil, nil, clock)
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

func TestCredentialCreationStampsActiveEnvironmentAndEnforcesIsolation(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser()
	team := iamtest.NewTestTeam(user.ID)

	st := iamtest.NewMemStore()
	st.Users.Seed(user)
	st.Teams.SeedTeam(team)
	st.Teams.SeedMember(public.TeamMember{TeamID: team.ID, UserID: user.ID, Role: public.RoleOwner, JoinedAt: now})

	clock := shared.NewClock(func() time.Time { return now })
	tx := &dbtest.FakeTeamTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), nil, nil, nil, clock, shared.CustomerSettings{})
	security := shared.NewSecurityRecorder(st.SecurityEvents, nil, nil, nil, clock)

	newSvc := func(credEnv string) *credential.Service {
		return credential.New(credential.Deps{
			Tx:          tx,
			GlobalTx:    globalTx,
			Teams:       st.Teams,
			TeamMembers: st.Teams,
			SessionRepo: st.Sessions,
			TeamAPIKeys: st.TeamAPIKeys,
			PATs:        st.PATs,
			Sessions:    sessions,
			Security:    security,
			Policy:      shared.NewPolicy(nil, credEnv),
			Clock:       clock,
			Settings: shared.CustomerSettings{
				PATDefaultTTL: 24 * time.Hour,
				PATMaxTTL:     30 * 24 * time.Hour,
			},
		})
	}

	liveSvc := newSvc(public.EnvLive)
	testSvc := newSvc(public.EnvTest)

	// 1. Live deployment stamps "live" on both Team API Key and PAT.
	liveKey, err := liveSvc.CreateTeamAPIKey(t.Context(), public.CreateTeamAPIKeyInput{
		TeamID:  team.ID,
		ActorID: user.ID,
		Name:    "live-key",
		Scopes:  []string{string(public.PermTeamRead)},
	})
	if err != nil {
		t.Fatalf("live CreateTeamAPIKey failed: %v", err)
	}
	if liveKey.Key.Environment != public.EnvLive || !strings.HasPrefix(liveKey.Token, "mc_tk_live_") || domain.MachineCredentialEnvironment(liveKey.Token) != public.EnvLive {
		t.Fatalf("live TeamAPIKey env mismatch: env=%q prefix=%q token=%q", liveKey.Key.Environment, liveKey.Key.KeyPrefix, liveKey.Token)
	}

	livePAT, err := liveSvc.CreatePersonalAccessToken(t.Context(), public.CreatePersonalAccessTokenInput{
		UserID: user.ID,
		Name:   "live-pat",
		Scopes: []string{string(authctx.SelfRead)},
	})
	if err != nil {
		t.Fatalf("live CreatePersonalAccessToken failed: %v", err)
	}
	if livePAT.PAT.Environment != public.EnvLive || !strings.HasPrefix(livePAT.Token, "mc_pat_live_") || domain.MachineCredentialEnvironment(livePAT.Token) != public.EnvLive {
		t.Fatalf("live PAT env mismatch: env=%q prefix=%q token=%q", livePAT.PAT.Environment, livePAT.PAT.TokenPrefix, livePAT.Token)
	}

	// 2. Test deployment authoritatively stamps "test" (never hardcoded "live") on both Team API Key and PAT.
	testKey, err := testSvc.CreateTeamAPIKey(t.Context(), public.CreateTeamAPIKeyInput{
		TeamID:  team.ID,
		ActorID: user.ID,
		Name:    "test-key",
		Scopes:  []string{string(public.PermTeamRead)},
	})
	if err != nil {
		t.Fatalf("test CreateTeamAPIKey failed: %v", err)
	}
	if testKey.Key.Environment != public.EnvTest || !strings.HasPrefix(testKey.Token, "mc_tk_test_") || domain.MachineCredentialEnvironment(testKey.Token) != public.EnvTest {
		t.Fatalf("test TeamAPIKey env mismatch: env=%q prefix=%q token=%q", testKey.Key.Environment, testKey.Key.KeyPrefix, testKey.Token)
	}

	testPAT, err := testSvc.CreatePersonalAccessToken(t.Context(), public.CreatePersonalAccessTokenInput{
		UserID: user.ID,
		Name:   "test-pat",
		Scopes: []string{string(authctx.SelfRead)},
	})
	if err != nil {
		t.Fatalf("test CreatePersonalAccessToken failed: %v", err)
	}
	if testPAT.PAT.Environment != public.EnvTest || !strings.HasPrefix(testPAT.Token, "mc_pat_test_") || domain.MachineCredentialEnvironment(testPAT.Token) != public.EnvTest {
		t.Fatalf("test PAT env mismatch: env=%q prefix=%q token=%q", testPAT.PAT.Environment, testPAT.PAT.TokenPrefix, testPAT.Token)
	}

	// Seed resolved rows so any accidental DB lookup during cross-environment resolution would succeed.
	st.PATs.SeedResolved(crypto.SHA256Sum(livePAT.Token), ports.ResolvedUserCredential{
		ID: livePAT.PAT.ID, UserID: user.ID, UserStatus: public.UserActive, Scopes: livePAT.PAT.Scopes, ExpiresAt: livePAT.PAT.ExpiresAt,
	})
	st.PATs.SeedResolved(crypto.SHA256Sum(testPAT.Token), ports.ResolvedUserCredential{
		ID: testPAT.PAT.ID, UserID: user.ID, UserStatus: public.UserActive, Scopes: testPAT.PAT.Scopes, ExpiresAt: testPAT.PAT.ExpiresAt,
	})

	// 3. Zero-IO cross-environment rejection in resolver works in both directions.
	hitsBefore := st.PATs.ResolveHits()
	_, err = liveSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: testPAT.Token, Kind: authctx.CredentialPAT})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	_, err = testSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: livePAT.Token, Kind: authctx.CredentialPAT})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	if st.PATs.ResolveHits() != hitsBefore {
		t.Fatalf("cross-environment PAT resolution hit DB: before=%d after=%d", hitsBefore, st.PATs.ResolveHits())
	}

	_, err = liveSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: testKey.Token, Kind: authctx.CredentialTeamAPIKey})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)
	_, err = testSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: liveKey.Token, Kind: authctx.CredentialTeamAPIKey})
	_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, authctx.CodeInvalidToken)

	// Matching-environment credentials resolve cleanly with canonical TypeID CredentialIDs and ResolveAccess outputs.
	patAC, err := testSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: testPAT.Token, Kind: authctx.CredentialPAT})
	if err != nil {
		t.Fatalf("testSvc ResolveCredential(testPAT) failed: %v", err)
	}
	if patAC.CredentialID != public.FormatPersonalAccessTokenID(testPAT.PAT.ID) {
		t.Fatalf("PAT CredentialID = %q, want %q", patAC.CredentialID, public.FormatPersonalAccessTokenID(testPAT.PAT.ID))
	}
	keyAC, err := testSvc.ResolveCredential(t.Context(), public.CredentialRequest{Token: testKey.Token, Kind: authctx.CredentialTeamAPIKey})
	if err != nil {
		t.Fatalf("testSvc ResolveCredential(testKey) failed: %v", err)
	}
	wantKeyID := public.FormatTeamAPIKeyID(testKey.Key.ID)
	if keyAC.CredentialID != wantKeyID {
		t.Fatalf("TeamAPIKey CredentialID = %q, want %q", keyAC.CredentialID, wantKeyID)
	}
	accessRes, err := testSvc.ResolveAccess(t.Context(), ports.ResolveAccessInput{
		BearerToken: testKey.Token,
	})
	if err != nil || !accessRes.Valid || !accessRes.Allowed ||
		accessRes.CredentialID != wantKeyID || accessRes.ActorID != wantKeyID || accessRes.TeamID != team.ID.String() {
		t.Fatalf("ResolveAccess(testKey) = (%+v, %v), want tak_/tm_ canonical TypeIDs", accessRes, err)
	}

	// 4. Rotating a foreign-environment credential is still refused.
	_, err = liveSvc.RotateTeamAPIKey(t.Context(), public.TeamActor{TeamID: team.ID, ActorID: user.ID}, public.RotateCredentialInput{ID: testKey.Key.ID})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, err = liveSvc.RotatePersonalAccessToken(t.Context(), user.ID, public.RotateCredentialInput{ID: testPAT.PAT.ID})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
}

func TestGetGrantableScopes(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	owner := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "scopes-owner@example.com", "scopes-owner@example.com"
	})
	admin := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "scopes-admin@example.com", "scopes-admin@example.com"
	})
	member := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "scopes-member@example.com", "scopes-member@example.com"
	})
	outsider := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "scopes-outsider@example.com", "scopes-outsider@example.com"
	})
	suspendedUser := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "scopes-suspended@example.com", "scopes-suspended@example.com"
		u.Status = public.UserSuspended
	})

	activeTeam := iamtest.NewTestTeam(owner.ID, func(tm *public.Team) { tm.Slug = "scopes-active" })
	suspendedAt := now.Add(-time.Minute)
	suspendedTeam := iamtest.NewTestTeam(owner.ID, func(tm *public.Team) {
		tm.Slug = "scopes-suspended"
		tm.SuspendedAt = &suspendedAt
	})
	deleteAfter := now.Add(24 * time.Hour)
	pendingTeam := iamtest.NewTestTeam(owner.ID, func(tm *public.Team) {
		tm.Slug = "scopes-pending"
		tm.Status = public.TeamPendingDeletion
		tm.DeleteAfter = &deleteAfter
	})
	deletedTeam := iamtest.NewTestTeam(owner.ID, func(tm *public.Team) {
		tm.Slug = "scopes-deleted"
		tm.Status = public.TeamDeleted
	})

	st := iamtest.NewMemStore()
	st.Users.Seed(owner, admin, member, outsider, suspendedUser)
	st.Teams.SeedTeam(activeTeam)
	st.Teams.SeedTeam(suspendedTeam)
	st.Teams.SeedTeam(pendingTeam)
	st.Teams.SeedTeam(deletedTeam)
	st.Teams.SeedMember(public.TeamMember{TeamID: activeTeam.ID, UserID: owner.ID, Role: public.RoleOwner, JoinedAt: now})
	st.Teams.SeedMember(public.TeamMember{TeamID: activeTeam.ID, UserID: admin.ID, Role: public.RoleAdmin, JoinedAt: now})
	st.Teams.SeedMember(public.TeamMember{TeamID: activeTeam.ID, UserID: member.ID, Role: public.RoleMember, JoinedAt: now})
	st.Teams.SeedMember(public.TeamMember{TeamID: suspendedTeam.ID, UserID: owner.ID, Role: public.RoleOwner, JoinedAt: now})
	st.Teams.SeedMember(public.TeamMember{TeamID: pendingTeam.ID, UserID: owner.ID, Role: public.RoleOwner, JoinedAt: now})
	st.Teams.SeedMember(public.TeamMember{TeamID: deletedTeam.ID, UserID: owner.ID, Role: public.RoleOwner, JoinedAt: now})

	const (
		extOwnerPerm   authctx.Permission = "ext:team:owner_only"
		extAdminPerm   authctx.Permission = "ext:team:manage"
		extMemberPerm  authctx.Permission = "ext:team:read"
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
	policy := shared.NewPolicy([]iamspi.PermissionContributor{contrib}, public.EnvLive)
	clock := shared.NewClock(func() time.Time { return now })
	tx := &dbtest.FakeTeamTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), nil, nil, nil, clock, shared.CustomerSettings{})
	security := shared.NewSecurityRecorder(st.SecurityEvents, nil, nil, nil, clock)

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

	// 1. TEAM_API_KEY as OWNER returns RolePermissions(OWNER) (includes SPI ExtraTeamPermissions, excludes AccountPerms).
	ownerTeamScopes, err := svc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind:   public.CredentialKindTeamAPIKey,
		UserID: owner.ID,
		TeamID: activeTeam.ID,
	})
	if err != nil {
		t.Fatalf("GetGrantableScopes(TEAM_API_KEY, OWNER) failed: %v", err)
	}
	wantOwnerTeamScopes := sortedStrings(policy.RolePermissions(public.RoleOwner)...)
	if !slices.Equal(ownerTeamScopes, wantOwnerTeamScopes) {
		t.Fatalf("OWNER TEAM_API_KEY scopes = %v, want %v", ownerTeamScopes, wantOwnerTeamScopes)
	}
	if !slices.Contains(ownerTeamScopes, string(extOwnerPerm)) || !slices.Contains(ownerTeamScopes, string(extAdminPerm)) {
		t.Fatalf("OWNER TEAM_API_KEY missing SPI ExtraTeamPermissions: %v", ownerTeamScopes)
	}
	if slices.Contains(ownerTeamScopes, string(authctx.SelfRead)) || slices.Contains(ownerTeamScopes, string(extAccountPerm)) {
		t.Fatalf("OWNER TEAM_API_KEY leaked AccountPerms: %v", ownerTeamScopes)
	}

	// 2. TEAM_API_KEY as ADMIN returns RolePermissions(ADMIN) (includes SPI ExtraTeamPermissions, excludes OWNER-only and AccountPerms).
	adminTeamScopes, err := svc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind:   public.CredentialKindTeamAPIKey,
		UserID: admin.ID,
		TeamID: activeTeam.ID,
	})
	if err != nil {
		t.Fatalf("GetGrantableScopes(TEAM_API_KEY, ADMIN) failed: %v", err)
	}
	wantAdminTeamScopes := sortedStrings(policy.RolePermissions(public.RoleAdmin)...)
	if !slices.Equal(adminTeamScopes, wantAdminTeamScopes) {
		t.Fatalf("ADMIN TEAM_API_KEY scopes = %v, want %v", adminTeamScopes, wantAdminTeamScopes)
	}
	if slices.Contains(adminTeamScopes, string(public.PermTeamDelete)) || slices.Contains(adminTeamScopes, string(extOwnerPerm)) ||
		slices.Contains(adminTeamScopes, string(authctx.SelfRead)) || slices.Contains(adminTeamScopes, string(extAccountPerm)) {
		t.Fatalf("ADMIN TEAM_API_KEY leaked elevated or account scopes: %v", adminTeamScopes)
	}

	// Verify SSOT parity: every scope returned by GetGrantableScopes is accepted by CreateTeamAPIKey.
	if _, err = svc.CreateTeamAPIKey(t.Context(), public.CreateTeamAPIKeyInput{
		TeamID:  activeTeam.ID,
		ActorID: admin.ID,
		Name:    "admin-full",
		Scopes:  adminTeamScopes,
	}); err != nil {
		t.Fatalf("CreateTeamAPIKey rejected scopes returned by GetGrantableScopes: %v", err)
	}

	// 3. TEAM_API_KEY rejects MEMBER (lacks iam:team_key:manage), outsider, suspended/pending/deleted teams, missing team_id, and under-scoped PAT.
	_, err = svc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind: public.CredentialKindTeamAPIKey, UserID: member.ID, TeamID: activeTeam.ID,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTeamForbidden)

	_, err = svc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind: public.CredentialKindTeamAPIKey, UserID: outsider.ID, TeamID: activeTeam.ID,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTeamForbidden)

	_, err = svc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind: public.CredentialKindTeamAPIKey, UserID: owner.ID, TeamID: suspendedTeam.ID,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTeamForbidden)

	_, err = svc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind: public.CredentialKindTeamAPIKey, UserID: owner.ID, TeamID: pendingTeam.ID,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTeamForbidden)

	_, err = svc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind: public.CredentialKindTeamAPIKey, UserID: owner.ID, TeamID: deletedTeam.ID,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindNotFound, public.CodeTeamNotFound)

	_, err = svc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind: public.CredentialKindTeamAPIKey, UserID: owner.ID,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	patCtxNoManage := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane: authctx.PlaneMachine, CredentialKind: authctx.CredentialPAT,
		ActorID: owner.ID.UUID(), TeamID: activeTeam.ID.UUID(),
		Permissions: []authctx.Permission{authctx.SelfRead, public.PermTeamRead},
	})
	_, err = svc.GetGrantableScopes(patCtxNoManage, public.GetGrantableScopesInput{
		Kind: public.CredentialKindTeamAPIKey, UserID: owner.ID, TeamID: activeTeam.ID,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTeamForbidden)

	// 4. PERSONAL_ACCESS_TOKEN unscoped returns RolePermissions(OWNER) U AccountPerms().
	unscopedPATScopes, err := svc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind:   public.CredentialKindPersonalAccessToken,
		UserID: outsider.ID,
	})
	if err != nil {
		t.Fatalf("GetGrantableScopes(PAT, unscoped) failed: %v", err)
	}
	wantUnscopedPAT := sortedStrings(slices.Concat(policy.RolePermissions(public.RoleOwner), policy.AccountPerms())...)
	if !slices.Equal(unscopedPATScopes, wantUnscopedPAT) {
		t.Fatalf("unscoped PAT scopes = %v, want %v", unscopedPATScopes, wantUnscopedPAT)
	}
	if !slices.Contains(unscopedPATScopes, string(extOwnerPerm)) || !slices.Contains(unscopedPATScopes, string(extAccountPerm)) || !slices.Contains(unscopedPATScopes, string(authctx.SelfRead)) {
		t.Fatalf("unscoped PAT missing expected owner/account scopes: %v", unscopedPATScopes)
	}

	// Verify SSOT parity: every unscoped PAT scope is accepted by CreatePersonalAccessToken.
	if _, err = svc.CreatePersonalAccessToken(t.Context(), public.CreatePersonalAccessTokenInput{
		UserID: outsider.ID,
		Name:   "pat-unscoped-full",
		Scopes: unscopedPATScopes,
	}); err != nil {
		t.Fatalf("CreatePersonalAccessToken(unscoped) rejected scopes returned by GetGrantableScopes: %v", err)
	}

	// 5. PERSONAL_ACCESS_TOKEN with scoped_team_id returns RolePermissions(teamRole) U {iam:self:read}, excluding non-self AccountPerms.
	memberScopedPAT, err := svc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind:         public.CredentialKindPersonalAccessToken,
		UserID:       member.ID,
		ScopedTeamID: new(activeTeam.ID),
	})
	if err != nil {
		t.Fatalf("GetGrantableScopes(PAT, scoped MEMBER) failed: %v", err)
	}
	wantMemberScopedPAT := sortedStrings(append(policy.RolePermissions(public.RoleMember), authctx.SelfRead)...)
	if !slices.Equal(memberScopedPAT, wantMemberScopedPAT) {
		t.Fatalf("scoped MEMBER PAT scopes = %v, want %v", memberScopedPAT, wantMemberScopedPAT)
	}
	if !slices.Contains(memberScopedPAT, string(authctx.SelfRead)) || !slices.Contains(memberScopedPAT, string(extMemberPerm)) {
		t.Fatalf("scoped MEMBER PAT missing expected scopes: %v", memberScopedPAT)
	}
	if slices.Contains(memberScopedPAT, string(extAccountPerm)) || slices.Contains(memberScopedPAT, string(extAdminPerm)) || slices.Contains(memberScopedPAT, string(public.PermTeamWrite)) {
		t.Fatalf("scoped MEMBER PAT leaked non-self account or elevated role scopes: %v", memberScopedPAT)
	}

	// Verify SSOT parity: every team-scoped PAT scope is accepted by CreatePersonalAccessToken.
	if _, err = svc.CreatePersonalAccessToken(t.Context(), public.CreatePersonalAccessTokenInput{
		UserID:       member.ID,
		ScopedTeamID: new(activeTeam.ID),
		Name:         "pat-scoped-member",
		Scopes:       memberScopedPAT,
	}); err != nil {
		t.Fatalf("CreatePersonalAccessToken(scoped) rejected scopes returned by GetGrantableScopes: %v", err)
	}

	// 6. PERSONAL_ACCESS_TOKEN rejects non-member, suspended team, zero scoped_team_id, and inactive user.
	_, err = svc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind: public.CredentialKindPersonalAccessToken, UserID: outsider.ID, ScopedTeamID: new(activeTeam.ID),
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTeamForbidden)

	_, err = svc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind: public.CredentialKindPersonalAccessToken, UserID: owner.ID, ScopedTeamID: new(suspendedTeam.ID),
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeTeamForbidden)

	_, err = svc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind: public.CredentialKindPersonalAccessToken, UserID: owner.ID, ScopedTeamID: new(public.TeamID),
	})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	_, err = svc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
		Kind: public.CredentialKindPersonalAccessToken, UserID: suspendedUser.ID,
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPermissionDenied, public.CodeUserInactive)

	// 7. Unspecified or invalid CredentialKind returns CodeInvalidInput field error on kind.
	for _, badKind := range []public.CredentialKind{"", "BOGUS"} {
		_, err = svc.GetGrantableScopes(t.Context(), public.GetGrantableScopesInput{
			Kind:   badKind,
			UserID: owner.ID,
			TeamID: activeTeam.ID,
		})
		ae := apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
		if len(ae.Violations) == 0 || ae.Violations[0].Field != "kind" {
			t.Fatalf("kind=%q: expected field violation on kind, got %+v", badKind, ae.Violations)
		}
	}
}

func TestMachineCredentialMutationsRejectRevokedOrExpiredInteractiveSession(t *testing.T) {
	t.Parallel()

	now := iamtest.DefaultNow()
	user := iamtest.NewTestUser()
	other := iamtest.NewTestUser(func(u *public.User) {
		u.Email, u.EmailNormalized = "other-sess@example.com", "other-sess@example.com"
	})
	team := iamtest.NewTestTeam(user.ID)

	liveSess := public.Session{
		ID:        uuid.NewV4(),
		UserID:    user.ID,
		CreatedAt: now.Add(-time.Minute),
		ExpiresAt: now.Add(time.Hour),
	}
	revokedSess := public.Session{
		ID:        uuid.NewV4(),
		UserID:    user.ID,
		CreatedAt: now.Add(-time.Minute),
		ExpiresAt: now.Add(time.Hour),
		RevokedAt: new(now.Add(-time.Second)),
	}
	expiredSess := public.Session{
		ID:        uuid.NewV4(),
		UserID:    user.ID,
		CreatedAt: now.Add(-2 * time.Hour),
		ExpiresAt: now.Add(-time.Second),
	}
	otherSess := public.Session{
		ID:        uuid.NewV4(),
		UserID:    other.ID,
		CreatedAt: now.Add(-time.Minute),
		ExpiresAt: now.Add(time.Hour),
	}

	st := iamtest.NewMemStore()
	st.Users.Seed(user, other)
	st.Teams.SeedTeam(team)
	st.Teams.SeedMember(public.TeamMember{TeamID: team.ID, UserID: user.ID, Role: public.RoleOwner, JoinedAt: now})
	st.Sessions.Seed(liveSess, revokedSess, expiredSess, otherSess)

	clock := shared.NewClock(func() time.Time { return now })
	tx := &dbtest.FakeTeamTransactor{}
	globalTx := &dbtest.FakeGlobalTransactor{}
	sessions := shared.NewSessionHelper(globalTx, st.Repositories(), nil, nil, nil, clock, shared.CustomerSettings{})
	security := shared.NewSecurityRecorder(st.SecurityEvents, nil, nil, nil, clock)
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
		Policy:      shared.NewPolicy(nil, public.EnvLive),
		Clock:       clock,
		Settings: shared.CustomerSettings{
			PATDefaultTTL: 24 * time.Hour,
			PATMaxTTL:     30 * 24 * time.Hour,
		},
	})

	sessCtx := func(sessionID string) context.Context {
		return authctx.WithContext(t.Context(), authctx.AuthContext{
			Plane:          authctx.PlaneCustomer,
			CredentialKind: authctx.CredentialSession,
			ActorID:        user.ID.UUID(),
			TeamID:         team.ID.UUID(),
			SessionID:      sessionID,
			Permissions:    public.PermissionsForRole(public.RoleOwner),
		})
	}

	// Seed a PAT and a Team API key using the live session.
	pat, err := svc.CreatePersonalAccessToken(sessCtx(public.FormatSessionID(liveSess.ID)), public.CreatePersonalAccessTokenInput{
		UserID:    user.ID,
		SessionID: liveSess.ID,
		Name:      "live-pat",
		Scopes:    []string{string(authctx.SelfRead)},
	})
	if err != nil {
		t.Fatalf("CreatePersonalAccessToken with live session failed: %v", err)
	}
	if secEvts := st.SecurityEvents.Events(); len(secEvts) == 0 || secEvts[len(secEvts)-1].TargetID != public.FormatPersonalAccessTokenID(pat.PAT.ID) {
		t.Fatalf("expected canonical pat_ target_id on PAT create security event, got %+v", secEvts)
	}
	teamKey, err := svc.CreateTeamAPIKey(sessCtx(public.FormatSessionID(liveSess.ID)), public.CreateTeamAPIKeyInput{
		TeamID:    team.ID,
		ActorID:   user.ID,
		SessionID: liveSess.ID,
		Name:      "live-key",
		Scopes:    []string{string(public.PermTeamRead)},
	})
	if err != nil {
		t.Fatalf("CreateTeamAPIKey with live session failed: %v", err)
	}

	// Revoked, expired, foreign-user, bare-UUID, and empty interactive sessions must all be rejected in-tx.
	badCases := []struct {
		name      string
		ctxSessID string
		explicit  uuid.UUID
	}{
		{name: "revoked_session", ctxSessID: public.FormatSessionID(revokedSess.ID), explicit: revokedSess.ID},
		{name: "expired_session", ctxSessID: public.FormatSessionID(expiredSess.ID), explicit: expiredSess.ID},
		{name: "foreign_session", ctxSessID: public.FormatSessionID(otherSess.ID), explicit: otherSess.ID},
		{name: "bare_uuid_session", ctxSessID: liveSess.ID.String(), explicit: uuid.Nil()},
		{name: "missing_session_id", ctxSessID: "", explicit: uuid.Nil()},
	}
	for _, tc := range badCases {
		ctx := sessCtx(tc.ctxSessID)
		_, err = svc.CreatePersonalAccessToken(ctx, public.CreatePersonalAccessTokenInput{
			UserID:    user.ID,
			SessionID: tc.explicit,
			Name:      "blocked-pat",
			Scopes:    []string{string(authctx.SelfRead)},
		})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeSessionNotFound)

		_, err = svc.RotatePersonalAccessToken(ctx, user.ID, public.RotateCredentialInput{ID: pat.PAT.ID, SessionID: tc.explicit})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeSessionNotFound)

		err = svc.RevokePersonalAccessToken(ctx, user.ID, pat.PAT.ID)
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeSessionNotFound)

		_, err = svc.CreateTeamAPIKey(ctx, public.CreateTeamAPIKeyInput{
			TeamID:    team.ID,
			ActorID:   user.ID,
			SessionID: tc.explicit,
			Name:      "blocked-key",
			Scopes:    []string{string(public.PermTeamRead)},
		})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeSessionNotFound)

		_, err = svc.RotateTeamAPIKey(ctx, public.TeamActor{TeamID: team.ID, ActorID: user.ID}, public.RotateCredentialInput{ID: teamKey.Key.ID, SessionID: tc.explicit})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeSessionNotFound)

		err = svc.RevokeTeamAPIKey(ctx, public.TeamActor{TeamID: team.ID, ActorID: user.ID}, teamKey.Key.ID)
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeSessionNotFound)
	}

	// Non-session callers (PAT or direct Go service calls) must still lock and verify the actor is ACTIVE
	// before entering team scope.
	suspended := user
	suspended.Status = public.UserSuspended
	st.Users.Seed(suspended)
	patCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialPAT,
		ActorID:        user.ID.UUID(),
		TeamID:         team.ID.UUID(),
		Permissions:    public.PermissionsForRole(public.RoleOwner),
	})
	for _, ctx := range []context.Context{patCtx, t.Context()} {
		_, err = svc.CreateTeamAPIKey(ctx, public.CreateTeamAPIKeyInput{
			TeamID: team.ID, ActorID: user.ID, Name: "suspended-direct-key", Scopes: []string{string(public.PermTeamRead)},
		})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeUserInactive)

		_, err = svc.RotateTeamAPIKey(ctx, public.TeamActor{TeamID: team.ID, ActorID: user.ID}, public.RotateCredentialInput{ID: teamKey.Key.ID})
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeUserInactive)

		err = svc.RevokeTeamAPIKey(ctx, public.TeamActor{TeamID: team.ID, ActorID: user.ID}, teamKey.Key.ID)
		_ = apperrtest.RequireError(t, err, apperr.KindUnauthenticated, public.CodeUserInactive)
	}
}
