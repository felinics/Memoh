package transport_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	iamauthzv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1/iamauthzv1connect"
	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

func TestIAMConnectTransportRoundTrip(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	ownerID := public.NewUserID()
	stepUpExp := now.Add(5 * time.Minute)
	stub := &stubTransportService{
		users:           []public.User{{ID: ownerID, Email: "ada@memoh.ai", DisplayName: "Ada Lovelace", CreatedAt: now}},
		teams:           make(map[public.TeamID]public.Team),
		stepUpExpiresAt: &stepUpExp,
	}
	h := transport.New(stub.services(nil), transport.Options{})

	var activeTeamUUID uuid.UUID
	activeActorUUID := ownerID.UUID()

	pubSrv := rpckittest.NewEdgeServer(
		t,
		h.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithAuthenticator(httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
			if r.Header.Get("Authorization") == "Bearer owner-tok" {
				ac := authctxtest.Customer(activeActorUUID, activeTeamUUID, append(public.PermissionsForRole(public.RoleOwner), authctx.SelfRead)...)
				ac.SessionID = uuid.NewV7().String()
				return ac, nil
			}
			return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
		})),
	)

	pubCli := pubSrv.ConnectClient()
	teamClient := iamv1connect.NewTeamServiceClient(pubCli)
	credClient := iamv1connect.NewCredentialServiceClient(pubCli)
	accountClient := iamv1connect.NewAccountServiceClient(pubCli)

	ownerCtx := func() context.Context {
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set("Authorization", "Bearer owner-tok")
		return ctx
	}
	ownerHeaderCtx := func() (context.Context, *connect.CallInfo) {
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set("Authorization", "Bearer owner-tok")
		return ctx, info
	}

	createResp, err := teamClient.CreateTeam(ownerCtx(), &iamv1.CreateTeamRequest{Slug: "ada-labs", DisplayName: "Ada Labs"})
	if err != nil {
		t.Fatalf("CreateTeam failed: %v", err)
	}
	parsedTeamID, err := public.ParseTeamID(createResp.GetMembership().GetTeam().GetId())
	if err != nil {
		t.Fatalf("ParseTeamID: %v", err)
	}
	activeTeamUUID = parsedTeamID.UUID()

	getCtx, getInfo := ownerHeaderCtx()
	getResp, err := teamClient.GetCurrentTeam(getCtx, &iamv1.GetCurrentTeamRequest{})
	if err != nil || getResp.GetTeam().GetId() != parsedTeamID.String() ||
		getResp.GetMyRole() != string(public.RoleOwner) ||
		!slices.Contains(getResp.GetPermissions(), string(public.PermTeamWrite)) ||
		getInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("GetCurrentTeam failed: resp=%+v err=%v", getResp, err)
	}

	// GetMe returns step_up_expires_at with no-store header.
	meCtx, meInfo := ownerHeaderCtx()
	meResp, err := accountClient.GetMe(meCtx, &iamv1.GetMeRequest{})
	if err != nil || meResp.GetUser().GetId() != ownerID.String() ||
		meResp.GetStepUpExpiresAt() == nil || !meResp.GetStepUpExpiresAt().AsTime().Equal(stepUpExp) ||
		meInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("GetMe failed: resp=%+v err=%v", meResp, err)
	}

	// AbortPendingEmailChange succeeds for authenticated browser session.
	if _, abortErr := accountClient.AbortPendingEmailChange(ownerCtx(), &iamv1.AbortPendingEmailChangeRequest{}); abortErr != nil || !stub.abortedChange {
		t.Fatalf("AbortPendingEmailChange failed: aborted=%v err=%v", stub.abortedChange, abortErr)
	}

	// ListMyTeams forwards optional status filters and bidirectional keyset pagination.
	myTeamsResp, err := teamClient.ListMyTeams(ownerCtx(), &iamv1.ListMyTeamsRequest{Statuses: []string{"active"}, PageSize: 12, PageToken: "tok-0"})
	if err != nil || len(myTeamsResp.GetItems()) != 1 || myTeamsResp.GetNextPageToken() != "next-teams" || myTeamsResp.GetPrevPageToken() != "prev-teams" ||
		len(stub.lastMyTeamsIn.Statuses) != 1 || stub.lastMyTeamsIn.Statuses[0] != public.TeamActive ||
		stub.lastMyTeamsIn.PageSize != 12 || stub.lastMyTeamsIn.PageToken != "tok-0" {
		t.Fatalf("ListMyTeams failed: resp=%+v in=%+v err=%v", myTeamsResp, stub.lastMyTeamsIn, err)
	}

	// ListSessions forwards keyset pagination and preserves IsCurrent.
	sessResp, err := accountClient.ListSessions(ownerCtx(), &iamv1.ListSessionsRequest{PageSize: 8, PageToken: "tok-sess"})
	if err != nil || len(sessResp.GetItems()) != 1 || !sessResp.GetItems()[0].GetIsCurrent() ||
		sessResp.GetNextPageToken() != "next-sessions" || sessResp.GetPrevPageToken() != "prev-sessions" ||
		stub.lastSessionsIn.PageSize != 8 || stub.lastSessionsIn.PageToken != "tok-sess" {
		t.Fatalf("ListSessions failed: resp=%+v in=%+v err=%v", sessResp, stub.lastSessionsIn, err)
	}

	// Paginated ListTeamMembers (with hydrated email/display_name/user_status), ListTeamInvitations, ResendTeamInvitation, ListTeamAPIKeys, ListPersonalAccessTokens.
	memResp, err := teamClient.ListTeamMembers(ownerCtx(), &iamv1.ListTeamMembersRequest{Roles: []string{"OWNER"}, Query: "ada", PageSize: 25, PageToken: "tok-1"})
	if err != nil || memResp.GetNextPageToken() != "next-members" || memResp.GetPrevPageToken() != "prev-members" ||
		stub.lastMembersIn.PageSize != 25 || stub.lastMembersIn.PageToken != "tok-1" || stub.lastMembersIn.Query != "ada" ||
		len(memResp.GetItems()) != 1 || memResp.GetItems()[0].GetEmail() != "ada@memoh.ai" ||
		memResp.GetItems()[0].GetDisplayName() != "Ada Lovelace" || memResp.GetItems()[0].GetUserStatus() != string(public.UserActive) {
		t.Fatalf("ListTeamMembers failed: resp=%+v in=%+v err=%v", memResp, stub.lastMembersIn, err)
	}

	resendID := public.NewTeamInvitationID()
	resendResp, err := teamClient.ResendTeamInvitation(ownerCtx(), &iamv1.ResendTeamInvitationRequest{InvitationId: resendID.String()})
	if err != nil || resendResp.GetInvitation().GetId() != resendID.String() || stub.resentInviteID != resendID {
		t.Fatalf("ResendTeamInvitation failed: resp=%+v err=%v", resendResp, err)
	}

	invResp, err := teamClient.ListTeamInvitations(ownerCtx(), &iamv1.ListTeamInvitationsRequest{Statuses: []string{"PENDING"}, Query: "guest", PageSize: 15, PageToken: "tok-2"})
	if err != nil || invResp.GetNextPageToken() != "next-invites" || invResp.GetPrevPageToken() != "prev-invites" ||
		stub.lastInvitesIn.PageSize != 15 || stub.lastInvitesIn.PageToken != "tok-2" {
		t.Fatalf("ListTeamInvitations failed: resp=%+v in=%+v err=%v", invResp, stub.lastInvitesIn, err)
	}

	keyResp, err := credClient.ListTeamAPIKeys(ownerCtx(), &iamv1.ListTeamAPIKeysRequest{Statuses: []string{"ACTIVE"}, Query: "CI", PageSize: 20, PageToken: "tok-3"})
	if err != nil || keyResp.GetNextPageToken() != "next-keys" || keyResp.GetPrevPageToken() != "prev-keys" ||
		stub.lastTeamKeysIn.PageSize != 20 || stub.lastTeamKeysIn.Query != "CI" || stub.lastTeamKeysIn.PageToken != "tok-3" {
		t.Fatalf("ListTeamAPIKeys failed: resp=%+v in=%+v err=%v", keyResp, stub.lastTeamKeysIn, err)
	}

	patResp, err := credClient.ListPersonalAccessTokens(ownerCtx(), &iamv1.ListPersonalAccessTokensRequest{Statuses: []string{"ACTIVE"}, ScopedTeamId: parsedTeamID.String(), Query: "CLI", PageSize: 10, PageToken: "tok-4"})
	if err != nil || patResp.GetNextPageToken() != "next-pats" || patResp.GetPrevPageToken() != "prev-pats" ||
		stub.lastPATsIn.PageSize != 10 || stub.lastPATsIn.ScopedTeamID == nil || *stub.lastPATsIn.ScopedTeamID != parsedTeamID {
		t.Fatalf("ListPersonalAccessTokens failed: resp=%+v in=%+v err=%v", patResp, stub.lastPATsIn, err)
	}

	// GetGrantableScopes forwards team-key and PAT queries with Cache-Control: no-store.
	stub.grantableScopes = []string{"iam:member:read", "iam:team:read"}
	tkScopeCtx, tkScopeInfo := ownerHeaderCtx()
	tkScopeResp, err := credClient.GetGrantableScopes(tkScopeCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_TEAM_API_KEY})
	if err != nil || !slices.Equal(tkScopeResp.GetScopes(), stub.grantableScopes) ||
		stub.lastGrantableIn.Kind != public.CredentialKindTeamAPIKey ||
		stub.lastGrantableIn.UserID != ownerID ||
		stub.lastGrantableIn.TeamID != parsedTeamID ||
		stub.lastGrantableIn.ScopedTeamID != nil ||
		tkScopeInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("GetGrantableScopes(TEAM_API_KEY) failed: resp=%+v in=%+v err=%v", tkScopeResp, stub.lastGrantableIn, err)
	}

	stub.grantableScopes = []string{"iam:self:read", "iam:team:read"}
	patScopeCtx, patScopeInfo := ownerHeaderCtx()
	patScopeResp, err := credClient.GetGrantableScopes(patScopeCtx, &iamv1.GetGrantableScopesRequest{
		Kind:         iamv1.CredentialKind_CREDENTIAL_KIND_PERSONAL_ACCESS_TOKEN,
		ScopedTeamId: parsedTeamID.String(),
	})
	if err != nil || !slices.Equal(patScopeResp.GetScopes(), stub.grantableScopes) ||
		stub.lastGrantableIn.Kind != public.CredentialKindPersonalAccessToken ||
		stub.lastGrantableIn.UserID != ownerID ||
		stub.lastGrantableIn.ScopedTeamID == nil || *stub.lastGrantableIn.ScopedTeamID != parsedTeamID ||
		patScopeInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("GetGrantableScopes(PERSONAL_ACCESS_TOKEN) failed: resp=%+v in=%+v err=%v", patScopeResp, stub.lastGrantableIn, err)
	}

	// GetGrantableScopes rejects UNSPECIFIED/unknown kinds and malformed scoped_team_id.
	_, err = credClient.GetGrantableScopes(ownerCtx(), &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_UNSPECIFIED})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	_, err = credClient.GetGrantableScopes(ownerCtx(), &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind(99)})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	_, err = credClient.GetGrantableScopes(ownerCtx(), &iamv1.GetGrantableScopesRequest{
		Kind:         iamv1.CredentialKind_CREDENTIAL_KIND_PERSONAL_ACCESS_TOKEN,
		ScopedTeamId: "not-a-team-id",
	})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)

	// UpdateTeam updates display_name and slug.
	newName, newSlug := "Ada Research", "ada-research"
	updateResp, err := teamClient.UpdateTeam(ownerCtx(), &iamv1.UpdateTeamRequest{DisplayName: &newName, Slug: &newSlug})
	if err != nil || updateResp.GetTeam().GetDisplayName() != "Ada Research" || updateResp.GetTeam().GetSlug() != "ada-research" {
		t.Fatalf("UpdateTeam failed: resp=%+v err=%v", updateResp, err)
	}

	// InspectTeamInvitation works publicly with no-store header and masked email.
	inspectCtx, inspectInfo := connect.NewClientContext(t.Context())
	inspectResp, err := teamClient.InspectTeamInvitation(inspectCtx, &iamv1.InspectTeamInvitationRequest{Token: "mc_tinv_demo"})
	if err != nil || inspectResp.GetMaskedEmail() != "b***@example.com" || inspectInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("InspectTeamInvitation failed: resp=%+v err=%v", inspectResp, err)
	}

	// DeclineTeamInvitation succeeds for authenticated customer.
	if _, decErr := teamClient.DeclineTeamInvitation(ownerCtx(), &iamv1.DeclineTeamInvitationRequest{Token: "mc_tinv_decline"}); decErr != nil || stub.declinedToken != "mc_tinv_decline" {
		t.Fatalf("DeclineTeamInvitation failed: token=%q err=%v", stub.declinedToken, decErr)
	}

	// GetPendingEmailChange returns nil pending when absent, and structured pending when present.
	pendingCtx, pendingInfo := ownerHeaderCtx()
	emptyPending, err := accountClient.GetPendingEmailChange(pendingCtx, &iamv1.GetPendingEmailChangeRequest{})
	if err != nil || emptyPending.GetPending() != nil || pendingInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("empty GetPendingEmailChange failed: resp=%+v err=%v", emptyPending, err)
	}
	changeID := uuid.NewV7()
	stub.pendingChange = &public.PendingEmailChange{
		RequestID: changeID, NewEmail: "new@memoh.ai", RequiresOldEmailConfirm: true,
		ExpiresAt: now.Add(20 * time.Minute), CreatedAt: now,
	}
	gotPending, err := accountClient.GetPendingEmailChange(ownerCtx(), &iamv1.GetPendingEmailChangeRequest{})
	if err != nil || gotPending.GetPending().GetRequestId() != changeID.String() || gotPending.GetPending().GetNewEmail() != "new@memoh.ai" || !gotPending.GetPending().GetRequiresOldEmailConfirm() {
		t.Fatalf("populated GetPendingEmailChange failed: resp=%+v err=%v", gotPending, err)
	}
}

func TestIAMAuthCookieFlagsAndTypedAdmissionOutcomes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		outcome public.AuthOutcome
		want    iamv1.AuthOutcome
		tls     bool
	}{
		{"secure", public.AuthOutcomeAuthenticated, iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED, true},
		{"localhost exception", public.AuthOutcomeAuthenticated, iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED, false},
		{"mfa required", public.AuthOutcomeMFARequired, iamv1.AuthOutcome_AUTH_OUTCOME_MFA_REQUIRED, false},
		{"waitlist", public.AuthOutcomeWaitlistRequired, iamv1.AuthOutcome_AUTH_OUTCOME_WAITLIST_REQUIRED, false},
		{"invite required", public.AuthOutcomeInviteRequired, iamv1.AuthOutcome_AUTH_OUTCOME_INVITE_REQUIRED, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			expires := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
			user := public.User{ID: public.NewUserID()}
			membership := public.Membership{Team: public.Team{ID: public.NewTeamID()}}
			stub := &stubTransportService{loginResult: public.LoginResult{
				Outcome: tc.outcome, User: user, Teams: []public.Membership{membership},
				Session: public.Session{ID: uuid.NewV4(), ExpiresAt: expires}, SessionToken: strings.Repeat("X", public.SessionTokenLength),
				MFATicket: "mc_mfa_tok", MFAMethods: []string{"totp", "passkey"},
			}}
			h := transport.New(stub.services(nil), transport.Options{})

			// Verify wide-event auth backfill directly on AuthHandler.VerifyEmailOTP for authenticated outcome.
			if tc.outcome == public.AuthOutcomeAuthenticated {
				ctx, we := telemetry.NewWideEvent(httpkit.WithRequestMeta(t.Context(), httpkit.RequestMeta{LocalPlainHTTP: !tc.tls}))
				if _, weErr := h.Auth.VerifyEmailOTP(ctx, &iamv1.VerifyEmailOTPRequest{ChallengeId: uuid.NewV4().String()}); weErr != nil {
					t.Fatalf("direct VerifyEmailOTP failed: %v", weErr)
				}
				attrs, _ := we.Snapshot()
				if attrs["plane"] != string(authctx.PlaneCustomer) || attrs["actor_id"] != user.ID.UUID().String() || attrs["team_id"] != membership.Team.ID.UUID().String() {
					t.Fatalf("wide event auth was not backfilled with canonical UUIDs: %+v", attrs)
				}
			}

			edgeCfg := httpkit.DefaultEdgeConfig()
			edgeCfg.AllowLocalPlainHTTP = !tc.tls
			srvOpts := []rpckittest.Option{
				rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
				rpckittest.WithEdgeConfig(edgeCfg),
				rpckittest.WithAuthenticator(httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
					if r.Header.Get("Cookie") != "" {
						ac := authctxtest.Customer(user.ID.UUID(), uuid.Nil())
						ac.SessionID = stub.loginResult.Session.ID.String()
						return ac, nil
					}
					return authctx.AuthContext{Plane: authctx.PlaneAnonymous}, nil
				})),
			}
			if tc.tls {
				srvOpts = append(srvOpts, rpckittest.WithTLS())
			}
			srv := rpckittest.NewEdgeServer(t, h.RegisterPublic, srvOpts...)
			client := iamv1connect.NewAuthServiceClient(srv.ConnectClient())
			verifyCtx, verifyInfo := connect.NewClientContext(t.Context())
			resp, err := client.VerifyEmailOTP(verifyCtx, &iamv1.VerifyEmailOTPRequest{ChallengeId: uuid.NewV4().String()})
			if err != nil || resp.GetOutcome() != tc.want || verifyInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
				t.Fatalf("VerifyEmailOTP response=%v error=%v", resp, err)
			}
			if tc.outcome == public.AuthOutcomeMFARequired {
				if resp.GetMfaTicket() != "mc_mfa_tok" || len(resp.GetMfaMethods()) != 2 || verifyInfo.ResponseHeader().Get("Set-Cookie") != "" {
					t.Fatalf("unexpected MFA_REQUIRED response: %+v", resp)
				}
				return
			}
			if tc.outcome != public.AuthOutcomeAuthenticated {
				if verifyInfo.ResponseHeader().Get("Set-Cookie") != "" || resp.GetUser() != nil || len(resp.GetTeams()) != 0 || resp.GetActiveTeamId() != "" {
					t.Fatal("denied login response exposed identity or session")
				}
				return
			}
			if resp.GetUser().GetId() != user.ID.String() || resp.GetActiveTeamId() != membership.Team.ID.String() || len(resp.GetTeams()) != 1 {
				t.Fatal("authenticated login did not return the user and active team")
			}
			if strings.Contains(resp.String(), stub.loginResult.SessionToken) {
				t.Fatal("browser session token was serialized in the protobuf body")
			}
			cookies := (&http.Response{Header: http.Header{httpkit.HeaderSetCookie: verifyInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)}}).Cookies()
			wantName := "memoh_sid"
			if tc.tls {
				wantName = "__Host-memoh_sid"
			}
			if len(cookies) == 0 {
				t.Fatal("authenticated response did not set a cookie")
			}
			cookie := cookies[0]
			if cookie.Name != wantName || cookie.Value != stub.loginResult.SessionToken || cookie.Secure != tc.tls || !cookie.HttpOnly ||
				cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || cookie.Domain != "" || !cookie.Expires.Equal(expires) {
				t.Fatal("session cookie flags or scope incorrect")
			}
			logoutCtx, logoutInfo := connect.NewClientContext(t.Context())
			logoutInfo.RequestHeader().Set("Cookie", cookie.Name+"="+cookie.Value)
			if _, err := client.Logout(logoutCtx, &iamv1.LogoutRequest{}); err != nil {
				t.Fatal(err)
			}
			cleared := (&http.Response{Header: http.Header{httpkit.HeaderSetCookie: logoutInfo.ResponseHeader().Values(httpkit.HeaderSetCookie)}}).Cookies()
			if len(cleared) == 0 || cleared[0].Name != wantName || cleared[0].Value != "" || cleared[0].MaxAge != -1 || cleared[0].Secure != tc.tls {
				t.Fatal("Logout did not expire the same browser cookie")
			}
			if !tc.tls && (len(cleared) != 2 || cleared[1].Name != "__Host-memoh_sid" || !cleared[1].Secure || cleared[1].MaxAge != -1) {
				t.Fatal("local Logout did not expire an existing secure cookie")
			}
		})
	}
}

func TestInternalIAMTransportRoundTrip(t *testing.T) {
	t.Parallel()

	teamID := public.NewTeamID()
	stub := &stubTransportService{}
	h := transport.New(stub.services(nil), transport.Options{})

	internalSecret := config.NewSecret("test-internal-secret")
	internalReg, internalRouter := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL, rpckit.NewInternalServerInterceptor(internalSecret)), httpkit.NewRouter()
	h.RegisterInternal(internalReg, internalRouter)

	internalSrv := httptest.NewTestServer(t, httpkit.InternalEdgeMiddleware(internalRouter, nil))
	internalSrv.Start()

	internalClient := iamauthzv1connect.NewAuthzServiceClient(rpckit.NewClient(internalSrv.Client(), internalSrv.URL))

	internalCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	internalCtx, resolveInfo := connect.NewClientContext(internalCtx)
	resolveInfo.RequestHeader().Set("X-Memoh-Internal-Token", internalSecret.ExposeSecret())
	resAccess, err := internalClient.ResolveAccess(internalCtx, &iamauthzv1.ResolveAccessRequest{BearerToken: "good", TeamId: teamID.String()})
	if err != nil || !resAccess.GetAllowed() || resAccess.GetTeamId() != teamID.String() {
		t.Fatalf("ResolveAccess failed: resp=%+v err=%v", resAccess, err)
	}

	teamState, err := internalClient.GetTeamLifecycleState(internalCtx, &iamauthzv1.GetTeamLifecycleStateRequest{TeamId: teamID.String()})
	if err != nil || !teamState.GetFound() || teamState.GetTeamId() != teamID.String() ||
		teamState.GetStatus() != string(public.TeamPendingDeletion) || teamState.GetSuspended() ||
		teamState.GetDeleteAfter() == nil || teamState.GetResolvedAt() == nil {
		t.Fatalf("GetTeamLifecycleState failed: resp=%+v err=%v", teamState, err)
	}
	_, err = internalClient.GetTeamLifecycleState(internalCtx, &iamauthzv1.GetTeamLifecycleStateRequest{TeamId: ""})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)

	userID := public.NewUserID()
	userState, err := internalClient.GetUserLifecycleState(internalCtx, &iamauthzv1.GetUserLifecycleStateRequest{UserId: userID.String()})
	if err != nil || !userState.GetFound() || userState.GetUserId() != userID.String() ||
		userState.GetStatus() != string(public.UserSuspended) || !userState.GetSuspended() ||
		userState.GetSuspendedAt() == nil || userState.GetResolvedAt() == nil {
		t.Fatalf("GetUserLifecycleState failed: resp=%+v err=%v", userState, err)
	}
	_, err = internalClient.GetUserLifecycleState(internalCtx, &iamauthzv1.GetUserLifecycleStateRequest{UserId: "not-a-user-id"})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
}

func TestGetGrantableScopesTransportAuthBoundaries(t *testing.T) {
	t.Parallel()

	userID := public.NewUserID()
	teamID := public.NewTeamID()
	stub := &stubTransportService{
		grantableScopes: []string{"iam:self:read", "iam:team:read"},
	}
	h := transport.New(stub.services(nil), transport.Options{})

	noTeamSession := authctxtest.Customer(userID.UUID(), uuid.Nil(), authctx.SelfRead)
	noTeamSession.SessionID = uuid.NewV7().String()
	patWithSelfRead := authctxtest.Machine(userID.UUID(), uuid.Nil(), authctx.CredentialPAT, authctx.SelfRead)
	patNoSelfRead := authctxtest.Machine(userID.UUID(), teamID.UUID(), authctx.CredentialPAT, public.PermTeamRead)
	teamAPIKey := authctxtest.Machine(uuid.NewV7(), teamID.UUID(), authctx.CredentialTeamAPIKey, public.PermissionsForRole(public.RoleOwner)...)

	srv := rpckittest.NewEdgeServer(
		t,
		h.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithHeaderAuth("Authorization", map[string]authctx.AuthContext{
			"Bearer no-team-session": noTeamSession,
			"Bearer pat-self":        patWithSelfRead,
			"Bearer pat-no-self":     patNoSelfRead,
			"Bearer team-key":        teamAPIKey,
		}),
	)
	credClient := iamv1connect.NewCredentialServiceClient(srv.ConnectClient())

	authCtx := func(tok string) (context.Context, *connect.CallInfo) {
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set("Authorization", "Bearer "+tok)
		return ctx, info
	}

	// 1. Account-level session without active team succeeds for PERSONAL_ACCESS_TOKEN, fails with auth.team_required for TEAM_API_KEY.
	patCtx, patInfo := authCtx("no-team-session")
	resp, err := credClient.GetGrantableScopes(patCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_PERSONAL_ACCESS_TOKEN})
	if err != nil || !slices.Equal(resp.GetScopes(), stub.grantableScopes) ||
		stub.lastGrantableIn.UserID != userID || stub.lastGrantableIn.ScopedTeamID != nil ||
		patInfo.ResponseHeader().Get("Cache-Control") != "no-store" {
		t.Fatalf("GetGrantableScopes(PAT, no-team session) failed: resp=%+v in=%+v err=%v", resp, stub.lastGrantableIn, err)
	}

	tkCtx, _ := authCtx("no-team-session")
	_, err = credClient.GetGrantableScopes(tkCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_TEAM_API_KEY})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeTeamRequired)

	// 2. PAT with iam:self:read succeeds for PERSONAL_ACCESS_TOKEN; PAT without iam:self:read is rejected with auth.forbidden.
	patMachCtx, _ := authCtx("pat-self")
	if _, err = credClient.GetGrantableScopes(patMachCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_PERSONAL_ACCESS_TOKEN}); err != nil {
		t.Fatalf("GetGrantableScopes(PAT caller with iam:self:read) failed: %v", err)
	}
	patNoSelfCtx, _ := authCtx("pat-no-self")
	_, err = credClient.GetGrantableScopes(patNoSelfCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_PERSONAL_ACCESS_TOKEN})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)

	// 3. Team API Key caller is rejected at auth boundary and directly in handler defense-in-depth.
	keyCtx, _ := authCtx("team-key")
	_, err = credClient.GetGrantableScopes(keyCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_TEAM_API_KEY})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)

	directKeyCtx := authctx.WithContext(t.Context(), teamAPIKey)
	if _, err = h.Credential.GetGrantableScopes(directKeyCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_TEAM_API_KEY}); err == nil {
		t.Fatal("expected direct CredentialTeamAPIKey call for TEAM_API_KEY to fail")
	}
	if _, err = h.Credential.GetGrantableScopes(directKeyCtx, &iamv1.GetGrantableScopesRequest{Kind: iamv1.CredentialKind_CREDENTIAL_KIND_PERSONAL_ACCESS_TOKEN}); err == nil {
		t.Fatal("expected direct CredentialTeamAPIKey call for PERSONAL_ACCESS_TOKEN to fail")
	}
}
